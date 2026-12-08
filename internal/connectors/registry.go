package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/xielforever/MCPGuard/internal/metadata"
	connector "github.com/xielforever/MCPGuard/pkg/connectors"
)

const (
	maxConnectors   = 128
	maxGrantees     = 64
	maxConfigSize   = 65536
	summaryFields   = "c.id::text,c.name,c.kind,c.revision,c.enabled,c.test_status,c.tested_at"
	summaryFieldsV9 = "c.id::text,c.name,c.kind,c.revision,c.enabled,c.test_status,c.tested_at,coalesce(c.probe_code,''),c.archived_at"
)

type Registry struct {
	store              *metadata.Store
	schemaVersion      int
	mysqlAvailable     bool
	lifecycleAvailable bool
}

func NewRegistry(s *metadata.Store) *Registry { return &Registry{store: s} }

// MySQLAvailable reports the capability established by the startup check.
func (r *Registry) MySQLAvailable() bool { return r.mysqlAvailable }

// PluggableProvidersAvailable reports whether schema migration 008+ is applied.
func (r *Registry) PluggableProvidersAvailable() bool { return r.schemaVersion >= 8 }

// LifecycleAvailable reports whether schema migration 009+ (edit/rotate, group
// grants, soft-delete archive, and probe diagnostic codes) is applied.
func (r *Registry) LifecycleAvailable() bool { return r.lifecycleAvailable }

// KindAllowed reports whether kind is permitted by the active metadata schema.
func (r *Registry) KindAllowed(kind connector.Kind) bool {
	if r.schemaVersion >= 8 {
		return connector.ValidKind(kind)
	}
	switch kind {
	case connector.PostgreSQL, connector.Redis, connector.Jenkins, connector.Kubernetes:
		return true
	case connector.MySQL:
		return r.mysqlAvailable
	default:
		return false
	}
}

func (r *Registry) summarySelect() string {
	if r.lifecycleAvailable {
		return summaryFieldsV9
	}
	return summaryFields
}

func (r *Registry) Check(ctx context.Context) error {
	if r == nil || r.store == nil || r.store.Pool == nil || r.store.Vault == nil {
		return ErrUnavailable
	}
	var version int
	err := r.store.Pool.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM mcpguard.schema_versions`).Scan(&version)
	if err != nil || version < 6 || version > 9 {
		return ErrUnavailable
	}
	var ready bool
	if version >= 9 {
		err = r.store.Pool.QueryRow(ctx, `SELECT
			current_setting('transaction_read_only')='off'
			AND has_table_privilege('mcpguard.connectors','SELECT')
			AND has_table_privilege('mcpguard.connectors','INSERT')
			AND has_column_privilege('mcpguard.connectors','revision','UPDATE')
			AND has_column_privilege('mcpguard.connectors','enabled','UPDATE')
			AND has_column_privilege('mcpguard.connectors','test_status','UPDATE')
			AND has_column_privilege('mcpguard.connectors','tested_at','UPDATE')
			AND has_column_privilege('mcpguard.connectors','config_ciphertext','UPDATE')
			AND has_column_privilege('mcpguard.connectors','probe_code','UPDATE')
			AND has_column_privilege('mcpguard.connectors','archived_at','UPDATE')
			AND NOT has_table_privilege('mcpguard.connectors','DELETE,TRUNCATE')
			AND has_table_privilege('mcpguard.connector_grants','SELECT')
			AND has_table_privilege('mcpguard.connector_grants','INSERT')
			AND has_table_privilege('mcpguard.connector_grants','DELETE')
			AND has_table_privilege('mcpguard.connector_group_grants','SELECT')
			AND has_table_privilege('mcpguard.connector_group_grants','INSERT')
			AND has_table_privilege('mcpguard.connector_group_grants','DELETE')
			AND has_table_privilege('mcpguard.connector_audit','SELECT')
			AND has_table_privilege('mcpguard.connector_audit','INSERT')
			AND NOT has_table_privilege('mcpguard.connector_audit','UPDATE,DELETE,TRUNCATE')
			AND has_sequence_privilege(pg_get_serial_sequence('mcpguard.audit_events','seq'),'USAGE')`).Scan(&ready)
	} else {
		err = r.store.Pool.QueryRow(ctx, `SELECT
			current_setting('transaction_read_only')='off'
			AND has_table_privilege('mcpguard.connectors','SELECT')
			AND has_table_privilege('mcpguard.connectors','INSERT')
			AND has_column_privilege('mcpguard.connectors','revision','UPDATE')
			AND has_column_privilege('mcpguard.connectors','enabled','UPDATE')
			AND has_column_privilege('mcpguard.connectors','test_status','UPDATE')
			AND has_column_privilege('mcpguard.connectors','tested_at','UPDATE')
			AND NOT has_column_privilege('mcpguard.connectors','config_ciphertext','UPDATE')
			AND NOT has_table_privilege('mcpguard.connectors','DELETE,TRUNCATE')
			AND has_table_privilege('mcpguard.connector_grants','SELECT')
			AND has_table_privilege('mcpguard.connector_grants','INSERT')
			AND has_table_privilege('mcpguard.connector_audit','SELECT')
			AND has_table_privilege('mcpguard.connector_audit','INSERT')
			AND NOT has_table_privilege('mcpguard.connector_audit','UPDATE,DELETE,TRUNCATE')
			AND has_sequence_privilege(pg_get_serial_sequence('mcpguard.audit_events','seq'),'USAGE')`).Scan(&ready)
	}
	if err != nil || !ready {
		return ErrUnavailable
	}
	r.schemaVersion = version
	r.mysqlAvailable = version >= 7
	r.lifecycleAvailable = version >= 9
	return nil
}

func rollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}

func registryError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var failure *pgconn.PgError
	if errors.As(err, &failure) && (failure.Code == "23505" || failure.Code == "40001" || failure.Code == "55P03") {
		return ErrConflict
	}
	return ErrUnavailable
}

// Access is checked under the authorization epoch lock. Mutations take its
// exclusive form before the control head, matching other control-plane writers.
func (r *Registry) begin(ctx context.Context, p metadata.Principal, admin, write bool) (tx pgx.Tx, canRead bool, err error) {
	if uuid.Validate(p.OrgID) != nil || uuid.Validate(p.ID) != nil {
		return nil, false, ErrDenied
	}
	tx, err = r.store.Pool.Begin(ctx)
	if err != nil {
		return nil, false, ErrUnavailable
	}
	defer func() {
		if err != nil {
			rollback(tx)
		}
	}()
	lock := "SELECT mcpguard.lock_auth_epoch($1)"
	if write {
		lock = "SELECT mcpguard.lock_auth_epoch_exclusive($1)"
	}
	if _, e := tx.Exec(ctx, lock, p.OrgID); e != nil {
		return tx, false, ErrUnavailable
	}
	var isAdmin bool
	e := tx.QueryRow(ctx, `SELECT p.can_read,coalesce(m.is_admin,false)
		FROM mcpguard.principals p LEFT JOIN mcpguard.control_members m
		ON m.org_id=p.org_id AND m.principal_id=p.id
		WHERE p.org_id=$1 AND p.id=$2 AND p.token_hash=$3 AND p.enabled AND p.expires_at>clock_timestamp()`,
		p.OrgID, p.ID, p.TokenHash).Scan(&canRead, &isAdmin)
	if errors.Is(e, pgx.ErrNoRows) || e == nil && admin && !isAdmin {
		return tx, false, ErrDenied
	}
	if e != nil {
		return tx, false, ErrUnavailable
	}
	if write {
		var head int64
		if e = tx.QueryRow(ctx, `SELECT revision FROM mcpguard.control_heads WHERE org_id=$1 FOR UPDATE`, p.OrgID).Scan(&head); e != nil {
			return tx, false, registryError(e)
		}
	}
	return tx, canRead, nil
}

func (r *Registry) scanSummary(row pgx.Row, ciphertext *[]byte) (Summary, error) {
	var s Summary
	var kind string
	dest := []any{&s.ID, &s.Name, &kind, &s.Revision, &s.Enabled, &s.TestStatus, &s.TestedAt}
	if r.lifecycleAvailable {
		dest = append(dest, &s.ProbeCode, &s.ArchivedAt)
	}
	if ciphertext != nil {
		dest = append(dest, ciphertext)
	}
	err := row.Scan(dest...)
	s.Type = connector.Kind(kind)
	return s, err
}

func (r *Registry) ListAdmin(ctx context.Context, p metadata.Principal) ([]Summary, error) {
	return r.list(ctx, p, true)
}

// GetAdmin returns one connector's metadata, non-secret configuration, and
// current principal/group grants for console edit/grant pre-population.
func (r *Registry) GetAdmin(ctx context.Context, p metadata.Principal, id string) (Detail, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Detail{}, ErrInput
	}
	tx, _, err := r.begin(ctx, p, true, false)
	if err != nil {
		return Detail{}, err
	}
	defer rollback(tx)
	query := "SELECT " + r.summarySelect() + ",c.config_ciphertext FROM mcpguard.connectors c WHERE c.org_id=$1 AND c.id=$2"
	if r.lifecycleAvailable {
		query += " AND c.archived_at IS NULL"
	}
	var ciphertext []byte
	summary, err := r.scanSummary(tx.QueryRow(ctx, query, p.OrgID, id), &ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return Detail{}, ErrNotFound
	}
	if err != nil {
		return Detail{}, ErrUnavailable
	}
	def, err := r.definition(p.OrgID, summary, ciphertext)
	if err != nil {
		return Detail{}, ErrUnavailable
	}
	rawCfg := def.RawConfig
	if len(rawCfg) == 0 {
		rawCfg, err = json.Marshal(def.Config)
		if err != nil {
			return Detail{}, ErrUnavailable
		}
	}
	principalIDs := make([]string, 0)
	rows, err := tx.Query(ctx, `SELECT principal_id::text FROM mcpguard.connector_grants WHERE org_id=$1 AND connector_id=$2 ORDER BY principal_id`, p.OrgID, id)
	if err != nil {
		return Detail{}, ErrUnavailable
	}
	for rows.Next() {
		var pid string
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			return Detail{}, ErrUnavailable
		}
		principalIDs = append(principalIDs, pid)
	}
	rows.Close()
	if rows.Err() != nil {
		return Detail{}, ErrUnavailable
	}
	groupIDs := make([]string, 0)
	if r.lifecycleAvailable {
		grows, err := tx.Query(ctx, `SELECT group_id::text FROM mcpguard.connector_group_grants WHERE org_id=$1 AND connector_id=$2 ORDER BY group_id`, p.OrgID, id)
		if err != nil {
			return Detail{}, ErrUnavailable
		}
		for grows.Next() {
			var gid string
			if err := grows.Scan(&gid); err != nil {
				grows.Close()
				return Detail{}, ErrUnavailable
			}
			groupIDs = append(groupIDs, gid)
		}
		grows.Close()
		if grows.Err() != nil {
			return Detail{}, ErrUnavailable
		}
	}
	return Detail{Summary: summary, Config: rawCfg, PrincipalIDs: principalIDs, GroupIDs: groupIDs}, nil
}

func (r *Registry) IsAdmin(ctx context.Context, p metadata.Principal) (bool, error) {
	tx, _, err := r.begin(ctx, p, true, false)
	if errors.Is(err, ErrDenied) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rollback(tx)
	return true, nil
}

func (r *Registry) ListUsable(ctx context.Context, p metadata.Principal) ([]Summary, error) {
	return r.list(ctx, p, false)
}

func (r *Registry) list(ctx context.Context, p metadata.Principal, admin bool) ([]Summary, error) {
	tx, canRead, err := r.begin(ctx, p, admin, false)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	out := make([]Summary, 0)
	if !admin && !canRead {
		return out, nil
	}
	query := "SELECT " + r.summarySelect() + " FROM mcpguard.connectors c WHERE c.org_id=$1"
	if r.lifecycleAvailable {
		query += " AND c.archived_at IS NULL"
	}
	args := []any{p.OrgID}
	if !admin {
		if r.lifecycleAvailable {
			query += ` AND c.enabled AND (
				EXISTS (SELECT 1 FROM mcpguard.connector_grants g WHERE g.org_id=c.org_id AND g.connector_id=c.id AND g.principal_id=$2)
				OR EXISTS (SELECT 1 FROM mcpguard.connector_group_grants gg
					JOIN mcpguard.group_members gm ON gm.org_id=gg.org_id AND gm.group_id=gg.group_id
					WHERE gg.org_id=c.org_id AND gg.connector_id=c.id AND gm.principal_id=$2)
			)`
		} else {
			query += ` AND c.enabled AND EXISTS (
				SELECT 1 FROM mcpguard.connector_grants g WHERE g.org_id=c.org_id AND g.connector_id=c.id AND g.principal_id=$2)`
		}
		args = append(args, p.ID)
	}
	rows, err := tx.Query(ctx, query+" ORDER BY c.name,c.id", args...)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer rows.Close()
	for rows.Next() {
		summary, err := r.scanSummary(rows, nil)
		if err != nil {
			return nil, ErrUnavailable
		}
		out = append(out, summary)
	}
	if rows.Err() != nil {
		return nil, ErrUnavailable
	}
	return out, nil
}

type protectedConfig struct {
	Config      json.RawMessage       `json:"config"`
	Credentials connector.Credentials `json:"credentials"`
}

func binding(orgID, id string, kind connector.Kind) string {
	return orgID + "/" + id + "/" + string(kind) + "/connector-config-v1"
}

func (r *Registry) definition(orgID string, summary Summary, ciphertext []byte) (connector.Definition, error) {
	account, err := r.store.Vault.Open(ciphertext, binding(orgID, summary.ID, summary.Type))
	if err != nil {
		return connector.Definition{}, ErrUnavailable
	}
	defer clear(account)
	var plain protectedConfig
	if err := json.Unmarshal(account, &plain); err != nil {
		return connector.Definition{}, ErrUnavailable
	}
	var legacyCfg connector.Config
	_ = json.Unmarshal(plain.Config, &legacyCfg)
	return connector.Definition{
		ID: summary.ID, OrgID: orgID, Type: summary.Type, Revision: summary.Revision,
		Config: legacyCfg, RawConfig: plain.Config, Credentials: plain.Credentials,
	}, nil
}

func (r *Registry) GetUsable(ctx context.Context, p metadata.Principal, id string) (connector.Definition, error) {
	if uuid.Validate(id) != nil {
		return connector.Definition{}, ErrInput
	}
	tx, canRead, err := r.begin(ctx, p, false, false)
	if err != nil {
		return connector.Definition{}, err
	}
	defer rollback(tx)
	p.CanRead = canRead
	return r.GetUsableInTx(ctx, tx, p, id)
}

// GetUsableInTx shares the authorization snapshot of an action creation or
// execution claim. The caller must hold the organization's auth epoch lock
// and pass a principal whose identity and read privilege were verified there.
func (r *Registry) GetUsableInTx(ctx context.Context, tx pgx.Tx, p metadata.Principal, id string) (connector.Definition, error) {
	if uuid.Validate(id) != nil {
		return connector.Definition{}, ErrInput
	}
	if !p.CanRead {
		return connector.Definition{}, ErrNotFound
	}
	var ciphertext []byte
	var q string
	if r.lifecycleAvailable {
		q = "SELECT " + r.summarySelect() + `,c.config_ciphertext FROM mcpguard.connectors c
		WHERE c.org_id=$1 AND c.id=$2 AND c.enabled AND c.archived_at IS NULL AND (
			EXISTS (SELECT 1 FROM mcpguard.connector_grants g WHERE g.org_id=c.org_id AND g.connector_id=c.id AND g.principal_id=$3)
			OR EXISTS (SELECT 1 FROM mcpguard.connector_group_grants gg
				JOIN mcpguard.group_members gm ON gm.org_id=gg.org_id AND gm.group_id=gg.group_id
				WHERE gg.org_id=c.org_id AND gg.connector_id=c.id AND gm.principal_id=$3)
		)`
	} else {
		q = "SELECT " + r.summarySelect() + `,c.config_ciphertext FROM mcpguard.connectors c
		JOIN mcpguard.connector_grants g ON (g.org_id,g.connector_id)=(c.org_id,c.id)
		WHERE c.org_id=$1 AND c.id=$2 AND g.principal_id=$3 AND c.enabled`
	}
	summary, err := r.scanSummary(tx.QueryRow(ctx, q, p.OrgID, id, p.ID), &ciphertext)
	if err != nil {
		return connector.Definition{}, registryError(err)
	}
	return r.definition(p.OrgID, summary, ciphertext)
}

func normalizeUUIDList(ids []string, allowEmpty bool) ([]string, error) {
	if len(ids) == 0 {
		if allowEmpty {
			return nil, nil
		}
		return nil, ErrInput
	}
	if len(ids) > maxGrantees {
		return nil, ErrInput
	}
	out := make([]string, len(ids))
	for i, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil {
			return nil, ErrInput
		}
		out[i] = id.String()
	}
	slices.Sort(out)
	if len(slices.Compact(out)) != len(out) {
		return nil, ErrInput
	}
	return out, nil
}

func validKey(key string) bool { return len(key) >= 16 && len(key) <= 128 }

func (r *Registry) replay(ctx context.Context, tx pgx.Tx, p metadata.Principal, route, key, hash string) (Summary, bool, error) {
	var digest string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT payload_hash,response FROM mcpguard.control_operations
		WHERE org_id=$1 AND actor_id=$2 AND route=$3 AND key=$4`, p.OrgID, p.ID, route, key).Scan(&digest, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, false, nil
	}
	if err != nil {
		return Summary{}, false, ErrUnavailable
	}
	if digest != hash {
		return Summary{}, false, ErrConflict
	}
	var result Summary
	if json.Unmarshal(raw, &result) != nil {
		return Summary{}, false, ErrUnavailable
	}
	return result, true, nil
}

func save(ctx context.Context, tx pgx.Tx, p metadata.Principal, route, key, hash string, summary Summary) error {
	b, err := json.Marshal(summary)
	if err != nil {
		return ErrUnavailable
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mcpguard.control_operations(org_id,actor_id,route,key,payload_hash,response)
		VALUES($1,$2,$3,$4,$5,$6)`, p.OrgID, p.ID, route, key, hash, b); err != nil {
		return registryError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (r *Registry) audit(ctx context.Context, tx pgx.Tx, p metadata.Principal, summary Summary, event, detailCode string) error {
	var err error
	if r.lifecycleAvailable {
		var code *string
		if detailCode != "" {
			code = &detailCode
		}
		_, err = tx.Exec(ctx, `INSERT INTO mcpguard.connector_audit(org_id,connector_id,principal_id,revision,event_type,detail_code)
			VALUES($1,$2,$3,$4,$5,$6)`, p.OrgID, summary.ID, p.ID, summary.Revision, event, code)
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO mcpguard.connector_audit(org_id,connector_id,principal_id,revision,event_type)
			VALUES($1,$2,$3,$4,$5)`, p.OrgID, summary.ID, p.ID, summary.Revision, event)
	}
	if err != nil {
		return ErrUnavailable
	}
	return nil
}

func (r *Registry) Create(ctx context.Context, p metadata.Principal, input CreateInput, key string) (Summary, error) {
	const route = "connectors/create"
	if !validKey(key) || input.Name == "" || utf8.RuneCountInString(input.Name) > 100 {
		return Summary{}, ErrInput
	}
	if !connector.ValidKind(input.Type) || (r.schemaVersion > 0 && !r.KindAllowed(input.Type)) {
		return Summary{}, ErrInput
	}
	if len(input.GroupIDs) > 0 && !r.lifecycleAvailable {
		return Summary{}, ErrUnavailable
	}
	grantees, err := normalizeUUIDList(input.PrincipalIDs, r.lifecycleAvailable && len(input.GroupIDs) > 0)
	if err != nil {
		return Summary{}, err
	}
	groups, err := normalizeUUIDList(input.GroupIDs, true)
	if err != nil {
		return Summary{}, err
	}
	if len(grantees) == 0 && len(groups) == 0 {
		return Summary{}, ErrInput
	}
	input.PrincipalIDs = grantees
	input.GroupIDs = groups
	payload, err := json.Marshal(input)
	if err != nil || len(payload) > maxConfigSize {
		return Summary{}, ErrInput
	}
	hash := r.store.Vault.Hash(payload)
	clear(payload)

	tx, _, err := r.begin(ctx, p, true, true)
	if err != nil {
		return Summary{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, err
	}
	var count, granteeCount, groupCount int
	countClause := "(SELECT count(*) FROM mcpguard.connectors WHERE org_id=$1)"
	if r.lifecycleAvailable {
		countClause = "(SELECT count(*) FROM mcpguard.connectors WHERE org_id=$1 AND archived_at IS NULL)"
	}
	if err = tx.QueryRow(ctx, `SELECT `+countClause+`,
		(SELECT count(*) FROM mcpguard.principals WHERE org_id=$1 AND id::text=ANY($2::text[])),
		(SELECT count(*) FROM mcpguard.control_groups WHERE org_id=$1 AND id::text=ANY($3::text[]))`,
		p.OrgID, grantees, groups).Scan(&count, &granteeCount, &groupCount); err != nil {
		return Summary{}, ErrUnavailable
	}
	if count >= maxConnectors {
		return Summary{}, ErrConflict
	}
	if granteeCount != len(grantees) || groupCount != len(groups) {
		return Summary{}, ErrInput
	}
	rawCfg := input.RawConfig
	if len(rawCfg) == 0 {
		rawCfg, err = json.Marshal(input.Config)
		if err != nil {
			return Summary{}, ErrInput
		}
	}
	plain, err := json.Marshal(protectedConfig{Config: rawCfg, Credentials: input.Credentials})
	if err != nil {
		return Summary{}, ErrInput
	}
	id := uuid.NewString()
	ciphertext := r.store.Vault.Seal(plain, binding(p.OrgID, id, input.Type))
	clear(plain)
	summary, err := r.scanSummary(tx.QueryRow(ctx, `INSERT INTO mcpguard.connectors AS c(org_id,id,name,kind,config_ciphertext)
		VALUES($1,$2,$3,$4,$5) RETURNING `+r.summarySelect(), p.OrgID, id, input.Name, input.Type, ciphertext), nil)
	if err != nil {
		return Summary{}, registryError(err)
	}
	if len(grantees) > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.connector_grants(org_id,connector_id,principal_id)
			SELECT org_id,$2,id FROM mcpguard.principals WHERE org_id=$1 AND id::text=ANY($3::text[])`,
			p.OrgID, id, grantees); err != nil {
			return Summary{}, registryError(err)
		}
	}
	if len(groups) > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.connector_group_grants(org_id,connector_id,group_id)
			SELECT org_id,$2,id FROM mcpguard.control_groups WHERE org_id=$1 AND id::text=ANY($3::text[])`,
			p.OrgID, id, groups); err != nil {
			return Summary{}, registryError(err)
		}
	}
	if err = r.audit(ctx, tx, p, summary, "CREATED", ""); err != nil {
		return Summary{}, err
	}
	return summary, save(ctx, tx, p, route, key, hash, summary)
}

// UpdateConfig edits a disabled connector's configuration and/or rotates its
// credentials, resetting test_status to NOT_TESTED and bumping revision.
func (r *Registry) UpdateConfig(ctx context.Context, p metadata.Principal, id string, revision int64, input UpdateInput, key string, validate func(context.Context, connector.Kind, json.RawMessage, connector.Credentials) (json.RawMessage, error)) (Summary, error) {
	if !r.lifecycleAvailable {
		return Summary{}, ErrUnavailable
	}
	if uuid.Validate(id) != nil || revision < 1 || !validKey(key) || validate == nil {
		return Summary{}, ErrInput
	}
	const route = "connectors/update"
	payload, err := json.Marshal(struct {
		ID          string
		Revision    int64
		RawConfig   json.RawMessage
		Config      connector.Config
		Credentials *connector.Credentials
	}{id, revision, input.RawConfig, input.Config, input.Credentials})
	if err != nil || len(payload) > maxConfigSize {
		return Summary{}, ErrInput
	}
	hash := r.store.Vault.Hash(payload)
	clear(payload)

	// Read current connector and credentials without holding a write lock during validation.
	summary, def, err := r.testInput(ctx, p, id, revision, route, key, hash)
	if err != nil || def.ID == "" {
		return summary, err
	}
	creds := def.Credentials
	if input.Credentials != nil {
		creds = *input.Credentials
	}
	rawCfg := input.RawConfig
	if len(rawCfg) == 0 {
		rawCfg, err = json.Marshal(input.Config)
		if err != nil {
			return Summary{}, ErrInput
		}
	}
	normalized, err := validate(ctx, def.Type, rawCfg, creds)
	if err != nil {
		return Summary{}, err
	}

	tx, _, err := r.begin(ctx, p, true, true)
	if err != nil {
		return Summary{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, err
	}
	plain, err := json.Marshal(protectedConfig{Config: normalized, Credentials: creds})
	if err != nil {
		return Summary{}, ErrInput
	}
	ciphertext := r.store.Vault.Seal(plain, binding(p.OrgID, id, def.Type))
	clear(plain)

	summary, err = r.scanSummary(tx.QueryRow(ctx, `UPDATE mcpguard.connectors AS c
		SET config_ciphertext=$4,test_status='NOT_TESTED',tested_at=NULL,probe_code=NULL,revision=c.revision+1
		WHERE c.org_id=$1 AND c.id=$2 AND c.revision=$3 AND NOT c.enabled AND c.archived_at IS NULL
		RETURNING `+r.summarySelect(), p.OrgID, id, revision, ciphertext), nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, ErrConflict
	}
	if err != nil {
		return Summary{}, registryError(err)
	}
	if err = r.audit(ctx, tx, p, summary, "UPDATED", ""); err != nil {
		return Summary{}, err
	}
	return summary, save(ctx, tx, p, route, key, hash, summary)
}

// SetGrants replaces the direct principal grants and group grants of a connector.
func (r *Registry) SetGrants(ctx context.Context, p metadata.Principal, id string, revision int64, input GrantsInput, key string) (Summary, error) {
	if !r.lifecycleAvailable {
		return Summary{}, ErrUnavailable
	}
	if uuid.Validate(id) != nil || revision < 1 || !validKey(key) {
		return Summary{}, ErrInput
	}
	grantees, err := normalizeUUIDList(input.PrincipalIDs, true)
	if err != nil {
		return Summary{}, err
	}
	groups, err := normalizeUUIDList(input.GroupIDs, true)
	if err != nil {
		return Summary{}, err
	}
	if len(grantees) == 0 && len(groups) == 0 {
		return Summary{}, ErrInput
	}
	const route = "connectors/grants"
	payload, _ := json.Marshal(struct {
		ID       string
		Revision int64
		Users    []string
		Groups   []string
	}{id, revision, grantees, groups})
	hash := r.store.Vault.Hash(payload)

	tx, _, err := r.begin(ctx, p, true, true)
	if err != nil {
		return Summary{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, err
	}
	var granteeCount, groupCount int
	if err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM mcpguard.principals WHERE org_id=$1 AND id::text=ANY($2::text[])),
		(SELECT count(*) FROM mcpguard.control_groups WHERE org_id=$1 AND id::text=ANY($3::text[]))`,
		p.OrgID, grantees, groups).Scan(&granteeCount, &groupCount); err != nil {
		return Summary{}, ErrUnavailable
	}
	if granteeCount != len(grantees) || groupCount != len(groups) {
		return Summary{}, ErrInput
	}
	summary, err := r.scanSummary(tx.QueryRow(ctx, `UPDATE mcpguard.connectors AS c
		SET revision=c.revision+1
		WHERE c.org_id=$1 AND c.id=$2 AND c.revision=$3 AND c.archived_at IS NULL
		RETURNING `+r.summarySelect(), p.OrgID, id, revision), nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, ErrConflict
	}
	if err != nil {
		return Summary{}, registryError(err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM mcpguard.connector_grants WHERE org_id=$1 AND connector_id=$2`, p.OrgID, id); err != nil {
		return Summary{}, registryError(err)
	}
	if _, err = tx.Exec(ctx, `DELETE FROM mcpguard.connector_group_grants WHERE org_id=$1 AND connector_id=$2`, p.OrgID, id); err != nil {
		return Summary{}, registryError(err)
	}
	if len(grantees) > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.connector_grants(org_id,connector_id,principal_id)
			SELECT org_id,$2,id FROM mcpguard.principals WHERE org_id=$1 AND id::text=ANY($3::text[])`,
			p.OrgID, id, grantees); err != nil {
			return Summary{}, registryError(err)
		}
	}
	if len(groups) > 0 {
		if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.connector_group_grants(org_id,connector_id,group_id)
			SELECT org_id,$2,id FROM mcpguard.control_groups WHERE org_id=$1 AND id::text=ANY($3::text[])`,
			p.OrgID, id, groups); err != nil {
			return Summary{}, registryError(err)
		}
	}
	if err = r.audit(ctx, tx, p, summary, "GRANTS_UPDATED", ""); err != nil {
		return Summary{}, err
	}
	return summary, save(ctx, tx, p, route, key, hash, summary)
}

// Archive soft-deletes a disabled connector, freeing its name and quota while
// preserving its immutable audit history.
func (r *Registry) Archive(ctx context.Context, p metadata.Principal, id string, revision int64, key string) (Summary, error) {
	if !r.lifecycleAvailable {
		return Summary{}, ErrUnavailable
	}
	if uuid.Validate(id) != nil || revision < 1 || !validKey(key) {
		return Summary{}, ErrInput
	}
	const route = "connectors/archive"
	hash := r.operationHash(id, revision, false)
	tx, _, err := r.begin(ctx, p, true, true)
	if err != nil {
		return Summary{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, err
	}
	summary, err := r.scanSummary(tx.QueryRow(ctx, `UPDATE mcpguard.connectors AS c
		SET archived_at=clock_timestamp(),revision=c.revision+1
		WHERE c.org_id=$1 AND c.id=$2 AND c.revision=$3 AND NOT c.enabled AND c.archived_at IS NULL
		RETURNING `+r.summarySelect(), p.OrgID, id, revision), nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, ErrConflict
	}
	if err != nil {
		return Summary{}, registryError(err)
	}
	if err = r.audit(ctx, tx, p, summary, "ARCHIVED", ""); err != nil {
		return Summary{}, err
	}
	return summary, save(ctx, tx, p, route, key, hash, summary)
}

func (r *Registry) Test(ctx context.Context, p metadata.Principal, id string, revision int64, key string, probe func(context.Context, connector.Definition) error) (Summary, error) {
	if probe == nil {
		return Summary{}, ErrInput
	}
	return r.TestDetail(ctx, p, id, revision, key, func(c context.Context, def connector.Definition) connector.ProbeResult {
		if err := probe(c, def); err != nil {
			return connector.ProbeResult{OK: false, Code: connector.ProbeUnavailable}
		}
		return connector.ProbeResult{OK: true, Code: connector.ProbeOK}
	})
}

func (r *Registry) TestDetail(ctx context.Context, p metadata.Principal, id string, revision int64, key string, probe func(context.Context, connector.Definition) connector.ProbeResult) (Summary, error) {
	if uuid.Validate(id) != nil || revision < 1 || !validKey(key) || probe == nil {
		return Summary{}, ErrInput
	}
	const route = "connectors/test"
	hash := r.operationHash(id, revision, false)
	summary, def, err := r.testInput(ctx, p, id, revision, route, key, hash)
	if err != nil || def.ID == "" {
		return summary, err
	}

	// Provider I/O does not hold a database transaction or lock. A stale
	// probe cannot mark a connector enabled or overwrite a newer status.
	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	outcome := probe(probeCtx, def)
	cancel()

	status := "PASSED"
	event := "TEST_PASSED"
	if !outcome.OK {
		status, event = "FAILED", "TEST_FAILED"
	}

	tx, _, err := r.begin(ctx, p, true, true)
	if err != nil {
		return Summary{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, err
	}
	if r.lifecycleAvailable {
		summary, err = r.scanSummary(tx.QueryRow(ctx, `UPDATE mcpguard.connectors AS c
			SET test_status=$4,probe_code=$5,tested_at=clock_timestamp(),revision=c.revision+1
			WHERE c.org_id=$1 AND c.id=$2 AND c.revision=$3 AND NOT c.enabled AND c.archived_at IS NULL RETURNING `+r.summarySelect(),
			p.OrgID, id, revision, status, string(outcome.Code)), nil)
	} else {
		summary, err = r.scanSummary(tx.QueryRow(ctx, `UPDATE mcpguard.connectors AS c
			SET test_status=$4,tested_at=clock_timestamp(),revision=c.revision+1
			WHERE c.org_id=$1 AND c.id=$2 AND c.revision=$3 AND NOT c.enabled RETURNING `+r.summarySelect(),
			p.OrgID, id, revision, status), nil)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Summary{}, ErrConflict
	}
	if err != nil {
		return Summary{}, registryError(err)
	}
	if err = r.audit(ctx, tx, p, summary, event, string(outcome.Code)); err != nil {
		return Summary{}, err
	}
	return summary, save(ctx, tx, p, route, key, hash, summary)
}

func (r *Registry) testInput(ctx context.Context, p metadata.Principal, id string, revision int64, route, key, hash string) (Summary, connector.Definition, error) {
	tx, _, err := r.begin(ctx, p, true, false)
	if err != nil {
		return Summary{}, connector.Definition{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, connector.Definition{}, err
	}
	var ciphertext []byte
	q := "SELECT " + r.summarySelect() + `,c.config_ciphertext FROM mcpguard.connectors c WHERE c.org_id=$1 AND c.id=$2`
	if r.lifecycleAvailable {
		q += ` AND c.archived_at IS NULL`
	}
	summary, err := r.scanSummary(tx.QueryRow(ctx, q, p.OrgID, id), &ciphertext)
	if err != nil {
		return Summary{}, connector.Definition{}, registryError(err)
	}
	if summary.Revision != revision || summary.Enabled {
		return Summary{}, connector.Definition{}, ErrConflict
	}
	def, err := r.definition(p.OrgID, summary, ciphertext)
	return summary, def, err
}

func (r *Registry) operationHash(id string, revision int64, enabled bool) string {
	payload, _ := json.Marshal(struct {
		ID       string
		Revision int64
		Enabled  bool
	}{ID: id, Revision: revision, Enabled: enabled})
	return r.store.Vault.Hash(payload)
}

func (r *Registry) SetEnabled(ctx context.Context, p metadata.Principal, id string, revision int64, key string, enabled bool) (Summary, error) {
	if uuid.Validate(id) != nil || revision < 1 || !validKey(key) {
		return Summary{}, ErrInput
	}
	const route = "connectors/set-enabled"
	hash := r.operationHash(id, revision, enabled)
	tx, _, err := r.begin(ctx, p, true, true)
	if err != nil {
		return Summary{}, err
	}
	defer rollback(tx)
	if result, found, err := r.replay(ctx, tx, p, route, key, hash); err != nil || found {
		return result, err
	}
	q := "SELECT " + r.summarySelect() + ` FROM mcpguard.connectors c WHERE c.org_id=$1 AND c.id=$2`
	if r.lifecycleAvailable {
		q += ` AND c.archived_at IS NULL`
	}
	summary, err := r.scanSummary(tx.QueryRow(ctx, q, p.OrgID, id), nil)
	if err != nil {
		return Summary{}, registryError(err)
	}
	if summary.Revision != revision || enabled && summary.TestStatus != "PASSED" {
		return Summary{}, ErrConflict
	}
	if summary.Enabled == enabled {
		return summary, save(ctx, tx, p, route, key, hash, summary)
	}
	summary, err = r.scanSummary(tx.QueryRow(ctx, `UPDATE mcpguard.connectors AS c SET enabled=$3,revision=c.revision+1
		WHERE c.org_id=$1 AND c.id=$2 RETURNING `+r.summarySelect(), p.OrgID, id, enabled), nil)
	if err != nil {
		return Summary{}, registryError(err)
	}
	event := "DISABLED"
	if enabled {
		event = "ENABLED"
	}
	if err = r.audit(ctx, tx, p, summary, event, ""); err != nil {
		return Summary{}, err
	}
	return summary, save(ctx, tx, p, route, key, hash, summary)
}

func (r *Registry) Events(ctx context.Context, p metadata.Principal, id string) ([]Event, error) {
	if uuid.Validate(id) != nil {
		return nil, ErrInput
	}
	tx, _, err := r.begin(ctx, p, true, false)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mcpguard.connectors WHERE org_id=$1 AND id=$2)`,
		p.OrgID, id).Scan(&exists); err != nil {
		return nil, ErrUnavailable
	}
	if !exists {
		return nil, ErrNotFound
	}
	q := `SELECT event_type,revision,principal_id::text,created_at FROM mcpguard.connector_audit
		WHERE org_id=$1 AND connector_id=$2 ORDER BY seq DESC LIMIT 100`
	if r.lifecycleAvailable {
		q = `SELECT event_type,revision,principal_id::text,coalesce(detail_code,''),created_at FROM mcpguard.connector_audit
			WHERE org_id=$1 AND connector_id=$2 ORDER BY seq DESC LIMIT 100`
	}
	rows, err := tx.Query(ctx, q, p.OrgID, id)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer rows.Close()
	out := make([]Event, 0)
	for rows.Next() {
		var event Event
		var scanErr error
		if r.lifecycleAvailable {
			scanErr = rows.Scan(&event.Type, &event.Revision, &event.ActorID, &event.DetailCode, &event.At)
		} else {
			scanErr = rows.Scan(&event.Type, &event.Revision, &event.ActorID, &event.At)
		}
		if scanErr != nil {
			return nil, ErrUnavailable
		}
		out = append(out, event)
	}
	if rows.Err() != nil {
		return nil, ErrUnavailable
	}
	return out, nil
}
