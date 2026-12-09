package controlled

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/xielforever/MCPGuard/internal/metadata"
	"github.com/xielforever/MCPGuard/internal/runtimeconfig"
)

func TestUserManagementLifecycleIntegration(t *testing.T) {
	dsn := os.Getenv("MCPGUARD_TEST_METADATA_ADMIN_DSN")
	if dsn == "" {
		t.Skip("isolated metadata fixture required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg, err := runtimeconfig.Load()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := metadata.NewVault(cfg.EncryptionKey, cfg.PlanKey)
	if err != nil {
		t.Fatal(err)
	}
	store, err := metadata.Open(ctx, cfg.MetadataDSN, vault)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	adminConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer adminConn.Close(context.Background())

	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := adminConn.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	orgID := uuid.NewString()
	adminID := uuid.NewString()
	groupID := uuid.NewString()
	adminToken := uuid.NewString() + uuid.NewString()
	adminTokenHash := sha256.Sum256([]byte(adminToken))
	adminStaticPass := strings.Repeat("A", 36)
	adminPassHash := sha256.Sum256([]byte(adminStaticPass))

	seed("INSERT INTO mcpguard.authorization_heads(org_id) VALUES($1)", orgID)
	seed("INSERT INTO mcpguard.control_heads(org_id) VALUES($1)", orgID)
	seed(`INSERT INTO mcpguard.principals(org_id,id,display_name,token_hash,expires_at,enabled,can_read,scope_id)
		VALUES($1,$2,'Root Admin',$3,clock_timestamp()+interval '2 hours',true,true,'ops_root')`,
		orgID, adminID, adminTokenHash[:])
	seed("INSERT INTO mcpguard.control_members(org_id,principal_id,is_admin) VALUES($1,$2,true)", orgID, adminID)
	seed("INSERT INTO mcpguard.control_groups(org_id,id,name,enabled) VALUES($1,$2,'sre-team',true)", orgID, groupID)

	svc := &Service{Store: store, Origin: "http://127.0.0.1:18080"}
	console := &Console{
		Service:  svc,
		host:     "127.0.0.1:18080",
		sessions: map[string]session{},
		attempts: map[string][]time.Time{},
		Logins: []Login{{
			Username:     "root-admin",
			OrgID:        orgID,
			PrincipalID:  adminID,
			PasswordHash: hex.EncodeToString(adminPassHash[:]),
		}},
	}
	mux := http.NewServeMux()
	console.Register(mux)

	doReq := func(method, path, body string, cookie *http.Cookie, csrf, ifMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:18080"+path, strings.NewReader(body))
		req.Host = "127.0.0.1:18080"
		req.Header.Set("Origin", "http://127.0.0.1:18080")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		if ifMatch != "" {
			req.Header.Set("If-Match", ifMatch)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	loginAs := func(username, password string) (*http.Cookie, string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]string{"username": username, "password": password})
		w := doReq(http.MethodPost, "/console/login", string(payload), nil, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("login %s failed: %d %s", username, w.Code, w.Body.String())
		}
		var out struct {
			CSRF string `json:"csrf"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		var cookie *http.Cookie
		for _, c := range w.Result().Cookies() {
			if c.Name == "mcpguard_console" {
				cookie = c
			}
		}
		if cookie == nil {
			t.Fatal("missing session cookie")
		}
		return cookie, out.CSRF
	}

	// 1. Static admin login works and fetches revision.
	adminCookie, adminCSRF := loginAs("root-admin", adminStaticPass)
	stateResp := doReq(http.MethodGet, "/console/api/state", "", adminCookie, "", "")
	if stateResp.Code != http.StatusOK {
		t.Fatalf("state failed: %d %s", stateResp.Code, stateResp.Body.String())
	}
	var state struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(stateResp.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}

	// 2. Create a new user with DB-backed console login and group membership.
	createBody, _ := json.Marshal(map[string]any{
		"displayName":     "Alice SRE",
		"scopeId":         "sre_prod",
		"canRead":         true,
		"admin":           false,
		"expiresInDays":   30,
		"groupIds":        []string{groupID},
		"consoleUsername": "alice.sre." + orgID[:8],
	})
	createResp := doReq(http.MethodPost, "/console/api/users", string(createBody), adminCookie, adminCSRF, `"`+state.Revision+`"`)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create user failed: %d %s", createResp.Code, createResp.Body.String())
	}
	var created struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Token           string `json:"token"`
		ConsoleUsername string `json:"consoleUsername"`
		ConsolePassword string `json:"consolePassword"`
		Revision        string `json:"revision"`
	}
	if err := json.Unmarshal(createResp.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.User.ID == "" || !strings.HasPrefix(created.Token, "mg_") || len(created.ConsolePassword) < 32 {
		t.Fatalf("unexpected create response: %+v", created)
	}

	// Verify new MCP token works immediately.
	alicePrincipal, err := store.VerifyToken(ctx, created.Token)
	if err != nil || alicePrincipal.ID != created.User.ID || alicePrincipal.ScopeID != "sre_prod" {
		t.Fatalf("VerifyToken for new user failed: %v %+v", err, alicePrincipal)
	}

	// 3. New user logs into console via DB-backed credentials and changes own password.
	aliceCookie, aliceCSRF := loginAs(created.ConsoleUsername, created.ConsolePassword)
	aliceStateResp := doReq(http.MethodGet, "/console/api/state", "", aliceCookie, "", "")
	if aliceStateResp.Code != http.StatusOK || !strings.Contains(aliceStateResp.Body.String(), `"hasDbConsoleLogin":true`) {
		t.Fatalf("expected hasDbConsoleLogin=true for DB user, got %d %s", aliceStateResp.Code, aliceStateResp.Body.String())
	}
	newPass := "NewStrongPassword#2026!"
	pwdBody, _ := json.Marshal(map[string]string{
		"currentPassword": created.ConsolePassword,
		"newPassword":     newPass,
	})
	if w := doReq(http.MethodPost, "/console/api/me/password", string(pwdBody), aliceCookie, aliceCSRF, ""); w.Code != http.StatusOK {
		t.Fatalf("change own password failed: %d %s", w.Code, w.Body.String())
	}
	// Old password must fail; new password must succeed.
	badLogin, _ := json.Marshal(map[string]string{"username": created.ConsoleUsername, "password": created.ConsolePassword})
	if w := doReq(http.MethodPost, "/console/login", string(badLogin), nil, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected old password rejected, got %d", w.Code)
	}
	aliceCookie, _ = loginAs(created.ConsoleUsername, newPass)

	// 4. Rotate MCP token: old token must fail, new token must succeed.
	rotResp := doReq(http.MethodPost, "/console/api/users/"+created.User.ID+"/rotate-token", `{"expiresInDays":60}`, adminCookie, adminCSRF, `"`+created.Revision+`"`)
	if rotResp.Code != http.StatusOK {
		t.Fatalf("rotate token failed: %d %s", rotResp.Code, rotResp.Body.String())
	}
	var rotated struct {
		Token    string `json:"token"`
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal(rotResp.Body.Bytes(), &rotated); err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyToken(ctx, created.Token); !errors.Is(err, metadata.ErrInvalidToken) {
		t.Fatalf("expected old token invalid after rotation, got %v", err)
	}
	if _, err := store.VerifyToken(ctx, rotated.Token); err != nil {
		t.Fatalf("expected rotated token valid, got %v", err)
	}

	// 5. Last-admin protection: admin cannot disable or demote self.
	demoteSelf := `{"displayName":"Root Admin","scopeId":"ops_root","enabled":true,"canRead":true,"admin":false}`
	if w := doReq(http.MethodPatch, "/console/api/users/"+adminID, demoteSelf, adminCookie, adminCSRF, `"`+rotated.Revision+`"`); w.Code != http.StatusForbidden {
		t.Fatalf("expected self-demote forbidden, got %d %s", w.Code, w.Body.String())
	}

	// 6. Disable Alice: MCP token fails and existing console session is revoked.
	disableAlice := `{"displayName":"Alice SRE Disabled","scopeId":"sre_prod","enabled":false,"canRead":true,"admin":false}`
	updResp := doReq(http.MethodPatch, "/console/api/users/"+created.User.ID, disableAlice, adminCookie, adminCSRF, `"`+rotated.Revision+`"`)
	if updResp.Code != http.StatusOK {
		t.Fatalf("disable user failed: %d %s", updResp.Code, updResp.Body.String())
	}
	var updated struct {
		Revision string `json:"revision"`
	}
	_ = json.Unmarshal(updResp.Body.Bytes(), &updated)
	if _, err := store.VerifyToken(ctx, rotated.Token); !errors.Is(err, metadata.ErrInvalidToken) {
		t.Fatalf("expected disabled user token rejected, got %v", err)
	}
	if w := doReq(http.MethodGet, "/console/api/state", "", aliceCookie, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected disabled user session revoked (401), got %d", w.Code)
	}

	// 7. Disable Alice's console login.
	if w := doReq(http.MethodPost, "/console/api/users/"+created.User.ID+"/console-login", `{"enabled":false}`, adminCookie, adminCSRF, `"`+updated.Revision+`"`); w.Code != http.StatusOK {
		t.Fatalf("disable console login failed: %d %s", w.Code, w.Body.String())
	}

	// 8. Verify audit events were recorded.
	var auditCount int
	if err := adminConn.QueryRow(ctx,
		`SELECT count(DISTINCT event_type) FROM mcpguard.managed_audit WHERE org_id=$1 AND event_type IN ('USER_CREATED','USER_UPDATED','USER_TOKEN_ROTATED','USER_LOGIN_UPDATED','USER_PASSWORD_CHANGED')`,
		orgID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 5 {
		t.Fatalf("expected all 5 user lifecycle audit event types, got %d", auditCount)
	}
}
