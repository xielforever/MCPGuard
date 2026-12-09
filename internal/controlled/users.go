package controlled

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/xielforever/MCPGuard/internal/metadata"
)

const (
	pbkdf2Prefix     = "pbkdf2-sha256"
	pbkdf2Iterations = 210000
	pbkdf2SaltBytes  = 16
	pbkdf2KeyBytes   = 32

	minConsolePasswordLen = 12
	maxConsolePasswordLen = 128
	defaultTokenDays      = 90
	maxTokenDays          = 3650
)

var consoleUsernamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{1,63}$`)

func generateMCPToken() (string, []byte, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	token := "mg_" + base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(token))
	return token, sum[:], nil
}

func hashConsolePassword(password string) (string, error) {
	if len(password) < minConsolePasswordLen || len(password) > maxConsolePasswordLen {
		return "", ErrInput
	}
	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, pbkdf2KeyBytes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s", pbkdf2Prefix, pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

func verifyConsolePassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != pbkdf2Prefix {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < 100000 || iters > 2000000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) != pbkdf2SaltBytes {
		return false
	}
	expected, err := hex.DecodeString(parts[3])
	if err != nil || len(expected) != pbkdf2KeyBytes {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, iters, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

func (c *Console) authenticateDBLogin(ctx context.Context, username, password string) (orgID, principalID string, ok, handled bool) {
	if username == "" || len(username) > 64 {
		return "", "", false, false
	}
	var hash string
	var enabled bool
	err := c.Service.Store.Pool.QueryRow(ctx,
		`SELECT org_id::text,principal_id::text,password_hash,enabled FROM mcpguard.console_logins WHERE username=$1`,
		username).Scan(&orgID, &principalID, &hash, &enabled)
	if err != nil {
		return "", "", false, false
	}
	if !enabled || len(password) < minConsolePasswordLen || len(password) > maxConsolePasswordLen {
		return "", "", false, true
	}
	if !verifyConsolePassword(hash, password) {
		return "", "", false, true
	}
	return orgID, principalID, true, true
}

func (c *Console) hasDBLoginForPrincipal(ctx context.Context, orgID, principalID string) bool {
	var exists bool
	err := c.Service.Store.Pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM mcpguard.console_logins WHERE org_id=$1 AND principal_id=$2)`,
		orgID, principalID).Scan(&exists)
	if err != nil {
		return true
	}
	return exists
}

func (c *Console) revokeSessions(orgID, principalID, keepCookie string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, s := range c.sessions {
		if k == keepCookie {
			continue
		}
		if s.Principal.OrgID == orgID && s.Principal.ID == principalID {
			delete(c.sessions, k)
		}
	}
}

func (c *Console) updateSessionTokenHash(cookieVal, orgID, principalID string, newHash []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, s := range c.sessions {
		if s.Principal.OrgID == orgID && s.Principal.ID == principalID {
			if k == cookieVal {
				s.Principal.TokenHash = append([]byte(nil), newHash...)
				c.sessions[k] = s
			} else {
				delete(c.sessions, k)
			}
		}
	}
}

func (c *Console) handleUsersAPI(w http.ResponseWriter, r *http.Request, p metadata.Principal, cookieVal, path string) bool {
	if path == "me/password" && r.Method == http.MethodPost {
		c.handleChangeOwnPassword(w, r, p, cookieVal)
		return true
	}
	if path == "users" && r.Method == http.MethodPost {
		c.handleCreateUser(w, r, p)
		return true
	}
	if !strings.HasPrefix(path, "users/") {
		return false
	}
	rest := strings.TrimPrefix(path, "users/")
	if r.Method == http.MethodPatch && !strings.Contains(rest, "/") {
		c.handleUpdateUser(w, r, p, rest)
		return true
	}
	if r.Method == http.MethodPost && strings.HasSuffix(rest, "/rotate-token") {
		targetID := strings.TrimSuffix(rest, "/rotate-token")
		c.handleRotateUserToken(w, r, p, cookieVal, targetID)
		return true
	}
	if r.Method == http.MethodPost && strings.HasSuffix(rest, "/console-login") {
		targetID := strings.TrimSuffix(rest, "/console-login")
		c.handleManageConsoleLogin(w, r, p, cookieVal, targetID)
		return true
	}
	return false
}

func parseIntField(v map[string]any, key string) (int, bool, error) {
	raw, exists := v[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	switch n := raw.(type) {
	case float64:
		if n != float64(int(n)) {
			return 0, true, ErrInput
		}
		return int(n), true, nil
	case int:
		return n, true, nil
	default:
		return 0, true, ErrInput
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func (c *Console) handleCreateUser(w http.ResponseWriter, r *http.Request, p metadata.Principal) {
	v, err := readObject(w, r)
	if err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	displayName := strings.TrimSpace(text(v, "displayName"))
	scopeID := strings.TrimSpace(text(v, "scopeId"))
	canRead, okRead := v["canRead"].(bool)
	admin, okAdmin := v["admin"].(bool)
	if !okRead {
		canRead = true
	}
	if !okAdmin {
		admin = false
	}
	if displayName == "" || len([]rune(displayName)) > 100 || !scopePattern.MatchString(scopeID) {
		safeHTTPError(w, ErrInput)
		return
	}
	days, hasDays, err := parseIntField(v, "expiresInDays")
	if err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	if !hasDays || days == 0 {
		days = defaultTokenDays
	}
	if days < 1 || days > maxTokenDays {
		safeHTTPError(w, ErrInput)
		return
	}
	var groupIDs []string
	if rawGroups, ok := v["groupIds"]; ok && rawGroups != nil {
		arr, ok := rawGroups.([]any)
		if !ok || len(arr) > 50 {
			safeHTTPError(w, ErrInput)
			return
		}
		seen := map[string]bool{}
		for _, item := range arr {
			gid, ok := item.(string)
			if !ok {
				safeHTTPError(w, ErrInput)
				return
			}
			if _, err := uuid.Parse(gid); err != nil {
				safeHTTPError(w, ErrInput)
				return
			}
			if !seen[gid] {
				seen[gid] = true
				groupIDs = append(groupIDs, gid)
			}
		}
	}
	consoleUsername := strings.TrimSpace(text(v, "consoleUsername"))
	consolePassword := text(v, "consolePassword")
	if consoleUsername != "" {
		if !consoleUsernamePattern.MatchString(consoleUsername) {
			safeHTTPError(w, ErrInput)
			return
		}
		if consolePassword == "" {
			consolePassword = secret()
		} else if len(consolePassword) < minConsolePasswordLen || len(consolePassword) > maxConsolePasswordLen {
			safeHTTPError(w, ErrInput)
			return
		}
	} else if consolePassword != "" {
		safeHTTPError(w, ErrInput)
		return
	}

	out, err := c.Service.createUser(r.Context(), p, createUserInput{
		DisplayName:     displayName,
		ScopeID:         scopeID,
		CanRead:         canRead,
		Admin:           admin,
		ExpiresInDays:   days,
		GroupIDs:        groupIDs,
		ConsoleUsername: consoleUsername,
		ConsolePassword: consolePassword,
	}, r.Header.Get("If-Match"))
	if err != nil {
		safeHTTPError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonReply(w, out)
}

type createUserInput struct {
	DisplayName     string
	ScopeID         string
	CanRead         bool
	Admin           bool
	ExpiresInDays   int
	GroupIDs        []string
	ConsoleUsername string
	ConsolePassword string
}

func (s *Service) createUser(ctx context.Context, p metadata.Principal, in createUserInput, match string) (map[string]any, error) {
	token, tokenHash, err := generateMCPToken()
	if err != nil {
		return nil, err
	}
	var passwordHash string
	if in.ConsoleUsername != "" {
		passwordHash, err = hashConsolePassword(in.ConsolePassword)
		if err != nil {
			return nil, err
		}
	}

	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if _, err = tx.Exec(ctx, `SELECT mcpguard.lock_auth_epoch_exclusive($1)`, p.OrgID); err != nil {
		return nil, err
	}
	if _, err = s.current(ctx, tx, p); err != nil {
		return nil, err
	}
	var rev int64
	if err = tx.QueryRow(ctx, `SELECT revision FROM mcpguard.control_heads WHERE org_id=$1 FOR UPDATE`, p.OrgID).Scan(&rev); err != nil {
		return nil, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return nil, ErrDenied
	}
	if !revisionMatches(match, rev) {
		return nil, ErrConflict
	}

	newID := uuid.NewString()
	expiresAt := time.Now().UTC().Add(time.Duration(in.ExpiresInDays) * 24 * time.Hour)
	if _, err = tx.Exec(ctx,
		`INSERT INTO mcpguard.principals(org_id,id,display_name,token_hash,expires_at,enabled,can_read,scope_id) VALUES($1,$2,$3,$4,$5,true,$6,$7)`,
		p.OrgID, newID, in.DisplayName, tokenHash, expiresAt, in.CanRead, in.ScopeID); err != nil {
		return nil, err
	}
	if in.Admin {
		if _, err = tx.Exec(ctx,
			`INSERT INTO mcpguard.control_members(org_id,principal_id,is_admin) VALUES($1,$2,true)`,
			p.OrgID, newID); err != nil {
			return nil, err
		}
	}
	for _, gid := range in.GroupIDs {
		var exists bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mcpguard.control_groups WHERE org_id=$1 AND id=$2)`, p.OrgID, gid).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, ErrInput
		}
		if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.group_members(org_id,group_id,principal_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, p.OrgID, gid, newID); err != nil {
			return nil, err
		}
	}
	if in.ConsoleUsername != "" {
		if _, err = tx.Exec(ctx,
			`INSERT INTO mcpguard.console_logins(org_id,principal_id,username,password_hash,enabled) VALUES($1,$2,$3,$4,true)`,
			p.OrgID, newID, in.ConsoleUsername, passwordHash); err != nil {
			if isUniqueViolation(err) {
				return nil, ErrConflict
			}
			return nil, err
		}
	}
	if err = tx.QueryRow(ctx, `UPDATE mcpguard.control_heads SET revision=revision+1 WHERE org_id=$1 RETURNING revision`, p.OrgID).Scan(&rev); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'USER_CREATED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	res := map[string]any{
		"user": map[string]any{
			"id":              newID,
			"name":            in.DisplayName,
			"scopeId":         in.ScopeID,
			"enabled":         true,
			"canRead":         in.CanRead,
			"admin":           in.Admin,
			"expiresAt":       expiresAt,
			"consoleUsername": in.ConsoleUsername,
			"hasConsoleLogin": in.ConsoleUsername != "",
		},
		"token":    token,
		"revision": strconv.FormatInt(rev, 10),
	}
	if in.ConsoleUsername != "" {
		res["consoleUsername"] = in.ConsoleUsername
		res["consolePassword"] = in.ConsolePassword
	}
	return res, nil
}

func (c *Console) handleUpdateUser(w http.ResponseWriter, r *http.Request, p metadata.Principal, targetID string) {
	if _, err := uuid.Parse(targetID); err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	v, err := readObject(w, r)
	if err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	displayName := strings.TrimSpace(text(v, "displayName"))
	scopeID := strings.TrimSpace(text(v, "scopeId"))
	enabled, okEnabled := v["enabled"].(bool)
	canRead, okRead := v["canRead"].(bool)
	admin, okAdmin := v["admin"].(bool)
	if !okEnabled || !okRead || !okAdmin || displayName == "" || len([]rune(displayName)) > 100 || !scopePattern.MatchString(scopeID) {
		safeHTTPError(w, ErrInput)
		return
	}
	days, hasDays, err := parseIntField(v, "expiresInDays")
	if err != nil || (hasDays && (days < 0 || days > maxTokenDays)) {
		safeHTTPError(w, ErrInput)
		return
	}

	out, err := c.Service.updateUser(r.Context(), p, targetID, updateUserInput{
		DisplayName:   displayName,
		ScopeID:       scopeID,
		Enabled:       enabled,
		CanRead:       canRead,
		Admin:         admin,
		ExpiresInDays: days,
	}, r.Header.Get("If-Match"))
	if err != nil {
		safeHTTPError(w, err)
		return
	}
	if !enabled {
		c.revokeSessions(p.OrgID, targetID, "")
	}
	jsonReply(w, out)
}

type updateUserInput struct {
	DisplayName   string
	ScopeID       string
	Enabled       bool
	CanRead       bool
	Admin         bool
	ExpiresInDays int
}

func (s *Service) updateUser(ctx context.Context, p metadata.Principal, targetID string, in updateUserInput, match string) (map[string]any, error) {
	if targetID == p.ID && (!in.Enabled || !in.Admin) {
		return nil, ErrDenied
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if _, err = tx.Exec(ctx, `SELECT mcpguard.lock_auth_epoch_exclusive($1)`, p.OrgID); err != nil {
		return nil, err
	}
	if _, err = s.current(ctx, tx, p); err != nil {
		return nil, err
	}
	var rev int64
	if err = tx.QueryRow(ctx, `SELECT revision FROM mcpguard.control_heads WHERE org_id=$1 FOR UPDATE`, p.OrgID).Scan(&rev); err != nil {
		return nil, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return nil, ErrDenied
	}
	if !revisionMatches(match, rev) {
		return nil, ErrConflict
	}

	// Protect against removing or disabling the last active admin in the org.
	if !in.Admin || !in.Enabled {
		var otherAdmins int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM mcpguard.control_members m JOIN mcpguard.principals p ON (p.org_id,p.id)=(m.org_id,m.principal_id) WHERE m.org_id=$1 AND m.is_admin AND p.enabled AND p.expires_at>clock_timestamp() AND p.id<>$2`, p.OrgID, targetID).Scan(&otherAdmins); err != nil {
			return nil, err
		}
		if otherAdmins == 0 {
			return nil, ErrConflict
		}
	}

	var tag pgconn.CommandTag
	if in.ExpiresInDays > 0 {
		newExpiry := time.Now().UTC().Add(time.Duration(in.ExpiresInDays) * 24 * time.Hour)
		tag, err = tx.Exec(ctx,
			`UPDATE mcpguard.principals SET display_name=$3,scope_id=$4,enabled=$5,can_read=$6,expires_at=$7 WHERE org_id=$1 AND id=$2`,
			p.OrgID, targetID, in.DisplayName, in.ScopeID, in.Enabled, in.CanRead, newExpiry)
	} else {
		tag, err = tx.Exec(ctx,
			`UPDATE mcpguard.principals SET display_name=$3,scope_id=$4,enabled=$5,can_read=$6 WHERE org_id=$1 AND id=$2`,
			p.OrgID, targetID, in.DisplayName, in.ScopeID, in.Enabled, in.CanRead)
	}
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrInput
	}
	if _, err = tx.Exec(ctx,
		`INSERT INTO mcpguard.control_members(org_id,principal_id,is_admin) VALUES($1,$2,$3) ON CONFLICT(org_id,principal_id) DO UPDATE SET is_admin=EXCLUDED.is_admin`,
		p.OrgID, targetID, in.Admin); err != nil {
		return nil, err
	}
	if err = tx.QueryRow(ctx, `UPDATE mcpguard.control_heads SET revision=revision+1 WHERE org_id=$1 RETURNING revision`, p.OrgID).Scan(&rev); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'USER_UPDATED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"saved": true, "revision": strconv.FormatInt(rev, 10)}, nil
}

func (c *Console) handleRotateUserToken(w http.ResponseWriter, r *http.Request, p metadata.Principal, cookieVal, targetID string) {
	if _, err := uuid.Parse(targetID); err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	v, err := readObject(w, r)
	if err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	days, hasDays, err := parseIntField(v, "expiresInDays")
	if err != nil || (hasDays && (days < 0 || days > maxTokenDays)) {
		safeHTTPError(w, ErrInput)
		return
	}
	out, newHash, err := c.Service.rotateUserToken(r.Context(), p, targetID, days, r.Header.Get("If-Match"))
	if err != nil {
		safeHTTPError(w, err)
		return
	}
	if targetID == p.ID {
		c.updateSessionTokenHash(cookieVal, p.OrgID, targetID, newHash)
	} else {
		c.revokeSessions(p.OrgID, targetID, "")
	}
	w.Header().Set("Cache-Control", "no-store")
	jsonReply(w, out)
}

func (s *Service) rotateUserToken(ctx context.Context, p metadata.Principal, targetID string, expiresInDays int, match string) (map[string]any, []byte, error) {
	token, tokenHash, err := generateMCPToken()
	if err != nil {
		return nil, nil, err
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer rollback(tx)
	if _, err = tx.Exec(ctx, `SELECT mcpguard.lock_auth_epoch_exclusive($1)`, p.OrgID); err != nil {
		return nil, nil, err
	}
	if _, err = s.current(ctx, tx, p); err != nil {
		return nil, nil, err
	}
	var rev int64
	if err = tx.QueryRow(ctx, `SELECT revision FROM mcpguard.control_heads WHERE org_id=$1 FOR UPDATE`, p.OrgID).Scan(&rev); err != nil {
		return nil, nil, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return nil, nil, ErrDenied
	}
	if !revisionMatches(match, rev) {
		return nil, nil, ErrConflict
	}

	var expiresAt time.Time
	if expiresInDays > 0 {
		newExpiry := time.Now().UTC().Add(time.Duration(expiresInDays) * 24 * time.Hour)
		err = tx.QueryRow(ctx,
			`UPDATE mcpguard.principals SET token_hash=$3,expires_at=$4 WHERE org_id=$1 AND id=$2 RETURNING expires_at`,
			p.OrgID, targetID, tokenHash, newExpiry).Scan(&expiresAt)
	} else {
		err = tx.QueryRow(ctx,
			`UPDATE mcpguard.principals SET token_hash=$3 WHERE org_id=$1 AND id=$2 RETURNING expires_at`,
			p.OrgID, targetID, tokenHash).Scan(&expiresAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrInput
	}
	if err != nil {
		return nil, nil, err
	}
	if err = tx.QueryRow(ctx, `UPDATE mcpguard.control_heads SET revision=revision+1 WHERE org_id=$1 RETURNING revision`, p.OrgID).Scan(&rev); err != nil {
		return nil, nil, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'USER_TOKEN_ROTATED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return nil, nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return map[string]any{
		"principalId": targetID,
		"token":       token,
		"expiresAt":   expiresAt,
		"revision":    strconv.FormatInt(rev, 10),
	}, tokenHash, nil
}

func (c *Console) handleManageConsoleLogin(w http.ResponseWriter, r *http.Request, p metadata.Principal, cookieVal, targetID string) {
	if _, err := uuid.Parse(targetID); err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	v, err := readObject(w, r)
	if err != nil {
		safeHTTPError(w, ErrInput)
		return
	}
	enabled, ok := v["enabled"].(bool)
	if !ok {
		safeHTTPError(w, ErrInput)
		return
	}
	username := strings.TrimSpace(text(v, "username"))
	password := text(v, "password")
	resetPassword, _ := v["resetPassword"].(bool)
	if enabled {
		if !consoleUsernamePattern.MatchString(username) {
			safeHTTPError(w, ErrInput)
			return
		}
		if password != "" && (len(password) < minConsolePasswordLen || len(password) > maxConsolePasswordLen) {
			safeHTTPError(w, ErrInput)
			return
		}
	}
	out, err := c.Service.manageConsoleLogin(r.Context(), p, targetID, enabled, username, password, resetPassword, r.Header.Get("If-Match"))
	if err != nil {
		safeHTTPError(w, err)
		return
	}
	keep := ""
	if targetID == p.ID && enabled {
		keep = cookieVal
	}
	c.revokeSessions(p.OrgID, targetID, keep)
	w.Header().Set("Cache-Control", "no-store")
	jsonReply(w, out)
}

func (s *Service) manageConsoleLogin(ctx context.Context, p metadata.Principal, targetID string, enabled bool, username, password string, resetPassword bool, match string) (map[string]any, error) {
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if _, err = tx.Exec(ctx, `SELECT mcpguard.lock_auth_epoch_exclusive($1)`, p.OrgID); err != nil {
		return nil, err
	}
	if _, err = s.current(ctx, tx, p); err != nil {
		return nil, err
	}
	var rev int64
	if err = tx.QueryRow(ctx, `SELECT revision FROM mcpguard.control_heads WHERE org_id=$1 FOR UPDATE`, p.OrgID).Scan(&rev); err != nil {
		return nil, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return nil, ErrDenied
	}
	if !revisionMatches(match, rev) {
		return nil, ErrConflict
	}
	var targetExists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mcpguard.principals WHERE org_id=$1 AND id=$2)`, p.OrgID, targetID).Scan(&targetExists); err != nil {
		return nil, err
	}
	if !targetExists {
		return nil, ErrInput
	}
	issuedPassword := ""
	if enabled {
		var hasExisting bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mcpguard.console_logins WHERE org_id=$1 AND principal_id=$2)`, p.OrgID, targetID).Scan(&hasExisting); err != nil {
			return nil, err
		}
		if !hasExisting || password != "" || resetPassword {
			if password == "" {
				password = secret()
			}
			passwordHash, err := hashConsolePassword(password)
			if err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx,
				`INSERT INTO mcpguard.console_logins(org_id,principal_id,username,password_hash,enabled,updated_at) VALUES($1,$2,$3,$4,true,clock_timestamp())
				 ON CONFLICT(org_id,principal_id) DO UPDATE SET username=EXCLUDED.username,password_hash=EXCLUDED.password_hash,enabled=true,updated_at=clock_timestamp()`,
				p.OrgID, targetID, username, passwordHash); err != nil {
				if isUniqueViolation(err) {
					return nil, ErrConflict
				}
				return nil, err
			}
			issuedPassword = password
		} else {
			if _, err = tx.Exec(ctx,
				`UPDATE mcpguard.console_logins SET username=$3,enabled=true,updated_at=clock_timestamp() WHERE org_id=$1 AND principal_id=$2`,
				p.OrgID, targetID, username); err != nil {
				if isUniqueViolation(err) {
					return nil, ErrConflict
				}
				return nil, err
			}
		}
	} else {
		if targetID == p.ID {
			return nil, ErrDenied
		}
		if _, err = tx.Exec(ctx, `DELETE FROM mcpguard.console_logins WHERE org_id=$1 AND principal_id=$2`, p.OrgID, targetID); err != nil {
			return nil, err
		}
	}
	if err = tx.QueryRow(ctx, `UPDATE mcpguard.control_heads SET revision=revision+1 WHERE org_id=$1 RETURNING revision`, p.OrgID).Scan(&rev); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'USER_LOGIN_UPDATED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	res := map[string]any{
		"principalId": targetID,
		"enabled":     enabled,
		"revision":    strconv.FormatInt(rev, 10),
	}
	if enabled {
		res["consoleUsername"] = username
		if issuedPassword != "" {
			res["consolePassword"] = issuedPassword
		}
	}
	return res, nil
}

func (c *Console) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request, p metadata.Principal, cookieVal string) {
	v, err := readObject(w, r)
	if err != nil || !exact(v, "currentPassword", "newPassword") {
		safeHTTPError(w, ErrInput)
		return
	}
	currentPassword := text(v, "currentPassword")
	newPassword := text(v, "newPassword")
	if len(newPassword) < minConsolePasswordLen || len(newPassword) > maxConsolePasswordLen || newPassword == currentPassword {
		safeHTTPError(w, ErrInput)
		return
	}
	if err = c.Service.changeOwnPassword(r.Context(), p, currentPassword, newPassword); err != nil {
		safeHTTPError(w, err)
		return
	}
	c.revokeSessions(p.OrgID, p.ID, cookieVal)
	jsonReply(w, map[string]any{"changed": true})
}

func (s *Service) changeOwnPassword(ctx context.Context, p metadata.Principal, currentPassword, newPassword string) error {
	newHash, err := hashConsolePassword(newPassword)
	if err != nil {
		return err
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err = s.current(ctx, tx, p); err != nil {
		return err
	}
	var savedHash string
	err = tx.QueryRow(ctx, `SELECT password_hash FROM mcpguard.console_logins WHERE org_id=$1 AND principal_id=$2 AND enabled FOR UPDATE`, p.OrgID, p.ID).Scan(&savedHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDenied
	}
	if err != nil {
		return err
	}
	if !verifyConsolePassword(savedHash, currentPassword) {
		return ErrDenied
	}
	if _, err = tx.Exec(ctx, `UPDATE mcpguard.console_logins SET password_hash=$3,updated_at=clock_timestamp() WHERE org_id=$1 AND principal_id=$2`, p.OrgID, p.ID, newHash); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'USER_PASSWORD_CHANGED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
