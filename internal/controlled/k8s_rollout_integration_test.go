package controlled

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/xielforever/MCPGuard/internal/metadata"
	"github.com/xielforever/MCPGuard/internal/runtimeconfig"
)

func TestKubernetesRolloutRestartApprovalWorkflow(t *testing.T) {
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

	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	org := uuid.NewString()
	seed("INSERT INTO mcpguard.authorization_heads(org_id) VALUES($1)", org)
	seed("INSERT INTO mcpguard.control_heads(org_id) VALUES($1)", org)
	seed("INSERT INTO mcpguard.control_resources(org_id,id,name,enabled) VALUES($1,$2,'kubernetes',true)", org, uuid.NewString())

	newActor := func(displayName string, canRead bool) metadata.Principal {
		t.Helper()
		id := uuid.NewString()
		token := uuid.NewString() + uuid.NewString()
		hash := sha256.Sum256([]byte(token))
		seed(`INSERT INTO mcpguard.principals(org_id,id,display_name,token_hash,expires_at,can_read,scope_id)
			VALUES($1,$2,$3,$4,clock_timestamp()+interval '1 hour',$5,'k8s_test')`, org, id, displayName, hash[:], canRead)
		actor, err := store.VerifyToken(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		return actor
	}

	caller := newActor("k8s caller", true)
	reviewer := newActor("k8s reviewer", true)
	seed("INSERT INTO mcpguard.tool_grants(org_id,principal_id,tool_name,allowed) VALUES($1,$2,$3,true)", org, caller.ID, K8sRolloutRestartTool)
	seed("INSERT INTO mcpguard.reviewer_grants(org_id,principal_id,resource_name,allowed) VALUES($1,$2,'kubernetes',true)", org, reviewer.ID)

	svc, err := New(store, nil, "http://127.0.0.1:18080")
	if err != nil {
		t.Fatal(err)
	}

	connectorID := uuid.NewString()
	var currentRev atomic.Int64
	currentRev.Store(1)
	var executedDeploy string

	if err := svc.AttachKubernetesRolloutApps(func(_ context.Context, _ pgx.Tx, p metadata.Principal, id string) (K8sRolloutTarget, error) {
		if p.ID != caller.ID || id != connectorID {
			return K8sRolloutTarget{}, ErrDenied
		}
		rev := currentRev.Load()
		return K8sRolloutTarget{
			Binding:   "k8s-app-v1/" + id + "/" + string(rune('0'+rev)) + "/prod",
			Revision:  rev,
			Namespace: "prod",
			Execute: func(_ context.Context, deployment string) (any, error) {
				executedDeploy = deployment
				return map[string]any{
					"namespace":   "prod",
					"deployment":  deployment,
					"restartedAt": "2026-12-08T12:00:00Z",
				}, nil
			},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}

	if vis, err := svc.KubernetesRolloutVisible(ctx, caller); err != nil || !vis {
		t.Fatalf("expected k8s.rollout_restart visible to caller, got vis=%v err=%v", vis, err)
	}

	raw, _ := json.Marshal(map[string]any{
		"connectorId": connectorID,
		"deployment":  "payments-api",
		"requestKey":  "rollout-payments-0001",
	})
	deferred, err := svc.SubmitKubernetesRolloutRestart(ctx, caller, raw)
	if err != nil {
		t.Fatalf("SubmitKubernetesRolloutRestart failed: %v", err)
	}
	actionID, _ := deferred["actionId"].(string)
	if actionID == "" || deferred["kind"] != "DEFERRED" || deferred["state"] != "PENDING_APPROVAL" {
		t.Fatalf("expected DEFERRED action, got %+v", deferred)
	}
	if owned, err := svc.OwnsKubernetesRolloutAction(ctx, caller, actionID); err != nil || !owned {
		t.Fatalf("expected caller to own action, owned=%v err=%v", owned, err)
	}

	reviewView, err := svc.Review(ctx, reviewer, actionID)
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}
	planHash, _ := reviewView["planHash"].(string)

	// Self-approval must be denied
	if _, err := svc.Decide(ctx, caller, actionID, "APPROVE", planHash, `"1"`, uuid.NewString()); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied on self-approval, got %v", err)
	}

	// Independent reviewer approves
	if _, err := svc.Decide(ctx, reviewer, actionID, "APPROVE", planHash, `"1"`, uuid.NewString()); err != nil {
		t.Fatalf("reviewer approval failed: %v", err)
	}

	// Caller resumes -> executes rollout restart
	resumed, err := svc.Control(ctx, caller, actionID, "RESUME")
	if err != nil {
		t.Fatalf("Control RESUME failed: %v", err)
	}
	if resumed["outcome"] != "RESULT_RETURNED" {
		t.Fatalf("expected RESULT_RETURNED, got %+v", resumed)
	}
	if executedDeploy != "payments-api" {
		t.Fatalf("expected payments-api executed, got %q", executedDeploy)
	}
	resMap, _ := resumed["result"].(map[string]any)
	if resMap["requestStatus"] != "SUCCEEDED" {
		t.Fatalf("expected SUCCEEDED result, got %+v", resMap)
	}

	// Second request invalidated if connector revision drifts before resume
	raw2, _ := json.Marshal(map[string]any{
		"connectorId": connectorID,
		"deployment":  "orders-api",
		"requestKey":  "rollout-orders-0002",
	})
	deferred2, err := svc.SubmitKubernetesRolloutRestart(ctx, caller, raw2)
	if err != nil {
		t.Fatalf("second submit failed: %v", err)
	}
	actionID2, _ := deferred2["actionId"].(string)
	reviewView2, err := svc.Review(ctx, reviewer, actionID2)
	if err != nil {
		t.Fatalf("second Review failed: %v", err)
	}
	planHash2, _ := reviewView2["planHash"].(string)
	if _, err := svc.Decide(ctx, reviewer, actionID2, "APPROVE", planHash2, `"1"`, uuid.NewString()); err != nil {
		t.Fatalf("second review failed: %v", err)
	}
	currentRev.Store(2)
	resumed2, err := svc.Control(ctx, caller, actionID2, "RESUME")
	if err != nil {
		t.Fatalf("Control RESUME after drift failed: %v", err)
	}
	if resumed2["outcome"] != "NOT_RESUMABLE" {
		t.Fatalf("expected NOT_RESUMABLE after connector revision drift, got %+v", resumed2)
	}
}
