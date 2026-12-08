package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/xielforever/MCPGuard/internal/metadata"
	"github.com/xielforever/MCPGuard/internal/runtimeconfig"
	connector "github.com/xielforever/MCPGuard/pkg/connectors"
)

func TestRegistryW4RA03LifecycleAndGroupGrants(t *testing.T) {
	dsn := os.Getenv("MCPGUARD_TEST_METADATA_ADMIN_DSN")
	if dsn == "" {
		t.Skip("isolated metadata fixture required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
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
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())

	registry := NewRegistry(store)
	if err := registry.Check(ctx); err != nil {
		t.Fatalf("connector schema unavailable: %v", err)
	}
	if !registry.LifecycleAvailable() {
		t.Fatal("expected migration 009 lifecycle schema to be active")
	}

	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	org := uuid.NewString()
	seed("INSERT INTO mcpguard.authorization_heads(org_id) VALUES($1)", org)
	seed("INSERT INTO mcpguard.control_heads(org_id) VALUES($1)", org)

	newActor := func(displayName string, isAdmin, canRead bool) metadata.Principal {
		t.Helper()
		id := uuid.NewString()
		token := uuid.NewString() + uuid.NewString()
		hash := sha256.Sum256([]byte(token))
		seed(`INSERT INTO mcpguard.principals(org_id,id,display_name,token_hash,expires_at,can_read,scope_id)
			VALUES($1,$2,$3,$4,clock_timestamp()+interval '1 hour',$5,'ra03_test')`, org, id, displayName, hash[:], canRead)
		if isAdmin {
			seed("INSERT INTO mcpguard.control_members(org_id,principal_id,is_admin) VALUES($1,$2,true)", org, id)
		}
		actor, err := store.VerifyToken(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		return actor
	}

	owner := newActor("ra03 admin", true, false)
	groupMember := newActor("ra03 group member", false, true)
	directUser := newActor("ra03 direct user", false, true)
	outsider := newActor("ra03 outsider", false, true)

	groupID := uuid.NewString()
	seed("INSERT INTO mcpguard.control_groups(org_id,id,name,enabled) VALUES($1,$2,'sre-team',true)", org, groupID)
	seed("INSERT INTO mcpguard.group_members(org_id,group_id,principal_id) VALUES($1,$2,$3)", org, groupID, groupMember.ID)

	// 1. Create connector granted only via group
	initialSecret := "initial-k8s-token-" + uuid.NewString()
	created, err := registry.Create(ctx, owner, CreateInput{
		Name:        "prod-k8s-ra03",
		Type:        connector.Kubernetes,
		Config:      connector.Config{BaseURL: "https://127.0.0.1:6443", Namespace: "prod", AllowRestarts: true},
		Credentials: connector.Credentials{Secret: initialSecret},
		GroupIDs:    []string{groupID},
	}, uuid.NewString())
	if err != nil {
		t.Fatalf("Create with group grant failed: %v", err)
	}
	detail, err := registry.GetAdmin(ctx, owner, created.ID)
	if err != nil || len(detail.GroupIDs) != 1 || detail.GroupIDs[0] != groupID || len(detail.Config) == 0 {
		t.Fatalf("GetAdmin returned unexpected detail: %+v err=%v", detail, err)
	}
	rawDetail, _ := json.Marshal(detail)
	if strings.Contains(string(rawDetail), initialSecret) {
		t.Fatal("GetAdmin leaked connector secret")
	}

	// 2. TestDetail failure records probeCode & audit detailCode
	failed, err := registry.TestDetail(ctx, owner, created.ID, created.Revision, uuid.NewString(), func(_ context.Context, _ connector.Definition) connector.ProbeResult {
		return connector.ProbeResult{OK: false, Code: connector.ProbeAuthFailed}
	})
	if err != nil {
		t.Fatalf("TestDetail (fail) returned error: %v", err)
	}
	if failed.TestStatus != "FAILED" || failed.ProbeCode != string(connector.ProbeAuthFailed) {
		t.Fatalf("expected FAILED + AUTH_FAILED, got %+v", failed)
	}

	// 3. TestDetail success records OK
	passed, err := registry.TestDetail(ctx, owner, created.ID, failed.Revision, uuid.NewString(), func(_ context.Context, def connector.Definition) connector.ProbeResult {
		if def.Credentials.Secret != initialSecret {
			t.Fatalf("secret mismatch during probe")
		}
		return connector.ProbeResult{OK: true, Code: connector.ProbeOK}
	})
	if err != nil || passed.TestStatus != "PASSED" || passed.ProbeCode != string(connector.ProbeOK) {
		t.Fatalf("expected PASSED + OK, got %+v err=%v", passed, err)
	}

	// 4. Enable and verify groupMember can use it while outsider cannot
	enabled, err := registry.SetEnabled(ctx, owner, created.ID, passed.Revision, uuid.NewString(), true)
	if err != nil || !enabled.Enabled {
		t.Fatalf("SetEnabled(true) failed: %+v err=%v", enabled, err)
	}
	usable, err := registry.ListUsable(ctx, groupMember)
	if err != nil || len(usable) != 1 || usable[0].ID != created.ID {
		t.Fatalf("groupMember expected to see connector, got %+v err=%v", usable, err)
	}
	if _, err := registry.GetUsable(ctx, outsider, created.ID); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrDenied) {
		t.Fatalf("outsider expected ErrDenied, got %v", err)
	}

	// 5. UpdateConfig rejected while enabled
	validateStub := func(_ context.Context, _ connector.Kind, raw json.RawMessage, _ connector.Credentials) (json.RawMessage, error) {
		return raw, nil
	}
	if _, err := registry.UpdateConfig(ctx, owner, created.ID, enabled.Revision, UpdateInput{
		Config: connector.Config{BaseURL: "https://127.0.0.1:6443", Namespace: "staging"},
	}, uuid.NewString(), validateStub); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict updating enabled connector, got %v", err)
	}

	// 6. Disable, then UpdateConfig WITHOUT credentials -> preserves existing secret & resets test_status
	disabled, err := registry.SetEnabled(ctx, owner, created.ID, enabled.Revision, uuid.NewString(), false)
	if err != nil || disabled.Enabled {
		t.Fatalf("SetEnabled(false) failed: %v", err)
	}
	updated, err := registry.UpdateConfig(ctx, owner, created.ID, disabled.Revision, UpdateInput{
		Config: connector.Config{BaseURL: "https://127.0.0.1:6443", Namespace: "staging", AllowRestarts: true},
	}, uuid.NewString(), validateStub)
	if err != nil || updated.TestStatus != "NOT_TESTED" || updated.Revision != disabled.Revision+1 {
		t.Fatalf("UpdateConfig failed: %+v err=%v", updated, err)
	}
	// Verify secret preserved by probing
	retested, err := registry.TestDetail(ctx, owner, created.ID, updated.Revision, uuid.NewString(), func(_ context.Context, def connector.Definition) connector.ProbeResult {
		if def.Credentials.Secret != initialSecret || def.Config.Namespace != "staging" {
			return connector.ProbeResult{OK: false, Code: connector.ProbeAuthFailed}
		}
		return connector.ProbeResult{OK: true, Code: connector.ProbeOK}
	})
	if err != nil || retested.TestStatus != "PASSED" {
		t.Fatalf("secret should have been preserved across UpdateConfig, got %+v err=%v", retested, err)
	}

	// 7. SetGrants: replace group grant with directUser only
	regranted, err := registry.SetGrants(ctx, owner, created.ID, retested.Revision, GrantsInput{
		PrincipalIDs: []string{directUser.ID},
	}, uuid.NewString())
	if err != nil {
		t.Fatalf("SetGrants failed: %v", err)
	}
	enabled2, err := registry.SetEnabled(ctx, owner, created.ID, regranted.Revision, uuid.NewString(), true)
	if err != nil {
		t.Fatalf("re-enable failed: %v", err)
	}
	if _, err := registry.GetUsable(ctx, directUser, created.ID); err != nil {
		t.Fatalf("directUser should now have access: %v", err)
	}
	if _, err := registry.GetUsable(ctx, groupMember, created.ID); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrDenied) {
		t.Fatalf("groupMember access should be revoked after SetGrants, got %v", err)
	}

	// 8. Archive: rejected while enabled, succeeds when disabled, releases name
	if _, err := registry.Archive(ctx, owner, created.ID, enabled2.Revision, uuid.NewString()); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict archiving enabled connector, got %v", err)
	}
	disabled2, err := registry.SetEnabled(ctx, owner, created.ID, enabled2.Revision, uuid.NewString(), false)
	if err != nil {
		t.Fatalf("disable before archive failed: %v", err)
	}
	archived, err := registry.Archive(ctx, owner, created.ID, disabled2.Revision, uuid.NewString())
	if err != nil || archived.ArchivedAt == nil {
		t.Fatalf("Archive failed: %+v err=%v", archived, err)
	}

	// Name should now be free to reuse
	recreated, err := registry.Create(ctx, owner, CreateInput{
		Name:         "prod-k8s-ra03",
		Type:         connector.Kubernetes,
		Config:       connector.Config{BaseURL: "https://127.0.0.1:6443", Namespace: "prod"},
		Credentials:  connector.Credentials{Secret: "new-token"},
		PrincipalIDs: []string{directUser.ID},
	}, uuid.NewString())
	if err != nil || recreated.ID == created.ID {
		t.Fatalf("re-creating archived name failed: %+v err=%v", recreated, err)
	}

	// Verify audit trail recorded detailCode and lifecycle events
	events, err := registry.Events(ctx, owner, created.ID)
	if err != nil || len(events) < 6 {
		t.Fatalf("expected rich audit trail, got %d events err=%v", len(events), err)
	}
	var sawArchived, sawProbeFail bool
	for _, ev := range events {
		if ev.Type == "ARCHIVED" {
			sawArchived = true
		}
		if ev.Type == "TEST_FAILED" && ev.DetailCode == string(connector.ProbeAuthFailed) {
			sawProbeFail = true
		}
	}
	if !sawArchived || !sawProbeFail {
		t.Fatalf("missing expected audit events: archived=%v probeFail=%v events=%+v", sawArchived, sawProbeFail, events)
	}
}
