package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"time"
)

const (
	maxTableNames = 100
	maxPGColumns  = 256
)

func (p *Providers) buildPGPoolConfig(def Definition) (*pgxpool.Config, error) {
	config := def.Config
	clientTLS, err := p.tlsConfig(config.Host, config)
	if err != nil {
		return nil, err
	}
	connection := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(def.Credentials.Username, def.Credentials.Secret),
		Host:     net.JoinHostPort(config.Host, strconv.Itoa(config.Port)),
		Path:     "/" + config.Database,
		RawQuery: "sslmode=disable&connect_timeout=3",
	}
	poolCfg, err := pgxpool.ParseConfig(connection.String())
	if err != nil {
		return nil, ErrInput
	}
	poolCfg.MaxConns = 4
	poolCfg.MinConns = 0
	poolCfg.MaxConnIdleTime = 30 * time.Second
	poolCfg.MaxConnLifetime = 2 * time.Minute
	poolCfg.ConnConfig.Database = config.Database
	poolCfg.ConnConfig.TLSConfig = clientTLS
	poolCfg.ConnConfig.Fallbacks = nil
	poolCfg.ConnConfig.LookupFunc = func(ctx context.Context, host string) ([]string, error) {
		addresses, err := p.policy.Resolve(ctx, host)
		if err != nil {
			return nil, err
		}
		result := make([]string, 0, len(addresses))
		for _, address := range addresses {
			result = append(result, address.String())
		}
		return result, nil
	}
	poolCfg.ConnConfig.DialFunc = p.policy.DialContext
	poolCfg.ConnConfig.RuntimeParams = map[string]string{
		"application_name":              "mcpguard-connector",
		"default_transaction_read_only": "on",
		"statement_timeout":             "3000",
		"search_path":                   "pg_catalog",
	}
	return poolCfg, nil
}

func (p *Providers) acquirePGConn(ctx context.Context, def Definition) (*pgx.Conn, func(), error) {
	if p.governor != nil && def.ID != "" && def.Revision > 0 {
		res, err := p.governor.GetOrPutResource(def.ID, def.Revision, "pg-pool", func() (io.Closer, error) {
			poolCfg, err := p.buildPGPoolConfig(def)
			if err != nil {
				return nil, err
			}
			pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
			if err != nil {
				return nil, postgresReadError(err)
			}
			return &closerPgPool{pool: pool}, nil
		})
		if err != nil {
			return nil, nil, err
		}
		pooled, err := res.(*closerPgPool).pool.Acquire(ctx)
		if err != nil {
			return nil, nil, postgresReadError(err)
		}
		return pooled.Conn(), pooled.Release, nil
	}
	poolCfg, err := p.buildPGPoolConfig(def)
	if err != nil {
		return nil, nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig)
	if err != nil {
		return nil, nil, postgresReadError(err)
	}
	return conn, func() { _ = conn.Close(context.Background()) }, nil
}

func verifyPGSchemaAccess(ctx context.Context, conn *pgx.Conn, schema string) error {
	var allowed bool
	err := conn.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_namespace
		WHERE nspname = $1 AND pg_catalog.has_schema_privilege(oid, 'USAGE')
	)`, schema).Scan(&allowed)
	if err != nil {
		return postgresReadError(err)
	}
	if !allowed {
		return ErrDenied
	}
	return nil
}

func (p *Providers) listTables(ctx context.Context, def Definition) (any, error) {
	conn, release, err := p.acquirePGConn(ctx, def)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := verifyPGSchemaAccess(ctx, conn, def.Config.Schema); err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, `SELECT relation.relname
		FROM pg_catalog.pg_class AS relation
		JOIN pg_catalog.pg_namespace AS schema ON schema.oid = relation.relnamespace
		WHERE schema.nspname = $1 AND relation.relkind IN ('r', 'p', 'v', 'm', 'f')
		AND pg_catalog.has_table_privilege(relation.oid, 'SELECT')
		ORDER BY relation.relname LIMIT $2`, def.Config.Schema, maxTableNames+1)
	if err != nil {
		return nil, postgresReadError(err)
	}
	defer rows.Close()
	tables := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil || !validText(name, 255) {
			return nil, ErrUnavailable
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, postgresReadError(err)
	}
	truncated := len(tables) > maxTableNames
	if truncated {
		tables = tables[:maxTableNames]
	}
	return ListTablesResult{Schema: def.Config.Schema, Tables: tables, Truncated: truncated}, nil
}

func (p *Providers) listPGColumns(ctx context.Context, def Definition, table string) (any, error) {
	if !validText(table, 63) || strings.ContainsAny(table, "./\\") {
		return nil, ErrInput
	}
	conn, release, err := p.acquirePGConn(ctx, def)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := verifyPGSchemaAccess(ctx, conn, def.Config.Schema); err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, `SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod), NOT a.attnotnull, a.attnum
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2
		AND c.relkind IN ('r', 'p', 'v', 'm', 'f')
		AND pg_catalog.has_table_privilege(c.oid, 'SELECT')
		AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum LIMIT $3`, def.Config.Schema, table, maxPGColumns+1)
	if err != nil {
		return nil, postgresReadError(err)
	}
	defer rows.Close()
	cols := make([]PGColumn, 0)
	for rows.Next() {
		var col PGColumn
		if err := rows.Scan(&col.Name, &col.DataType, &col.Nullable, &col.OrdinalPosition); err != nil {
			return nil, ErrUnavailable
		}
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		return nil, postgresReadError(err)
	}
	if len(cols) == 0 {
		return nil, ErrDenied
	}
	truncated := len(cols) > maxPGColumns
	if truncated {
		cols = cols[:maxPGColumns]
	}
	return PGColumnsResult{Schema: def.Config.Schema, Table: table, Columns: cols, Truncated: truncated}, nil
}

func (p *Providers) queryPG(ctx context.Context, def Definition, query string, limit int) (any, error) {
	safeSQL, err := validateReadOnlySQL(query)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultQueryRows
	}
	if limit > MaxReadOnlyQueryRows {
		return nil, ErrInput
	}
	conn, release, err := p.acquirePGConn(ctx, def)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := verifyPGSchemaAccess(ctx, conn, def.Config.Schema); err != nil {
		return nil, err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, postgresReadError(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('search_path', $1, true)", def.Config.Schema); err != nil {
		return nil, postgresReadError(err)
	}
	wrapped := fmt.Sprintf("SELECT * FROM (%s) AS _mcpguard_q LIMIT $1", safeSQL)
	rows, err := tx.Query(ctx, wrapped, limit+1)
	if err != nil {
		return nil, postgresReadError(err)
	}
	defer rows.Close()
	fds := rows.FieldDescriptions()
	columns := make([]string, len(fds))
	for i, fd := range fds {
		columns[i] = string(fd.Name)
	}
	resultRows := make([][]any, 0)
	totalBytes := 0
	truncated := false
	for rows.Next() {
		if len(resultRows) >= limit {
			truncated = true
			break
		}
		vals, err := rows.Values()
		if err != nil {
			return nil, ErrUnavailable
		}
		b, err := json.Marshal(vals)
		if err != nil {
			return nil, ErrUnavailable
		}
		if totalBytes+len(b) > MaxReadOnlyQueryBytes {
			truncated = true
			break
		}
		totalBytes += len(b)
		resultRows = append(resultRows, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, postgresReadError(err)
	}
	return QueryResult{Columns: columns, Rows: resultRows, Truncated: truncated}, nil
}

func postgresReadError(err error) error {
	var pgErr *pgconn.PgError
	if errors.Is(err, ErrEgressDenied) {
		return ErrEgressDenied
	}
	if errors.Is(err, ErrDenied) {
		return ErrDenied
	}
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "28P01", "28000":
			return ErrAuthFailed
		case "42501":
			return ErrDenied
		}
	}
	return ErrUnavailable
}
