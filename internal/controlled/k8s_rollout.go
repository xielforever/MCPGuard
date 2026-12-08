package controlled

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/xielforever/MCPGuard/internal/metadata"
)

const K8sRolloutRestartTool = "k8s.rollout_restart"
const k8sResource = "kubernetes"

var k8sDeploymentPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,251}[a-z0-9])?$`)

// K8sRolloutTarget binds one enabled Kubernetes connector (with allowRestarts
// enabled) at a specific revision for a controlled rollout restart action.
type K8sRolloutTarget struct {
	Binding   string
	Revision  int64
	Namespace string
	Execute   func(ctx context.Context, deployment string) (any, error)
}

// K8sRolloutAppResolver resolves an enabled Kubernetes connector granted to the
// current principal with AllowRestarts enabled. The caller holds the org lock in tx.
type K8sRolloutAppResolver func(context.Context, pgx.Tx, metadata.Principal, string) (K8sRolloutTarget, error)

type k8sRolloutIntegration struct {
	tool Tool
	app  K8sRolloutAppResolver
}

// AttachKubernetesRolloutApps attaches the connector-backed Kubernetes rollout
// restart workflow before serving requests.
func (s *Service) AttachKubernetesRolloutApps(resolve K8sRolloutAppResolver) error {
	if resolve == nil || s.k8sRollout != nil {
		return ErrInput
	}
	tool := Tool{
		Name:        K8sRolloutRestartTool,
		Resource:    k8sResource,
		Effect:      "WRITE",
		Description: "Request independent console approval to trigger a Kubernetes Deployment rollout restart on an authorized connector.",
		Input: map[string]any{
			"type": "object", "additionalProperties": false,
			"required": []string{"connectorId", "connectorRevision", "namespace", "deployment", "requestKey"},
			"properties": map[string]any{
				"connectorId":       map[string]any{"type": "string", "format": "uuid"},
				"connectorRevision": map[string]any{"type": "string", "pattern": "^[1-9][0-9]{0,18}$"},
				"namespace":         map[string]any{"type": "string", "minLength": 1, "maxLength": 63},
				"deployment":        map[string]any{"type": "string", "pattern": k8sDeploymentPattern.String(), "maxLength": 253},
				"requestKey":        map[string]any{"type": "string", "pattern": jenkinsRequestKey.String()},
			},
		},
	}
	compiled, err := compile(tool.Input)
	if err != nil {
		return err
	}
	tool.input = compiled
	tool.Limits.Timeout = 4500
	s.k8sRollout = &k8sRolloutIntegration{tool: tool, app: resolve}
	s.Tools = append(s.Tools, tool)
	return nil
}

func (s *Service) KubernetesRolloutEnabled() bool {
	return s.k8sRollout != nil && s.k8sRollout.app != nil
}

func (s *Service) k8sRolloutAccess(ctx context.Context, tx pgx.Tx, p metadata.Principal) (metadata.Principal, error) {
	if !s.KubernetesRolloutEnabled() {
		return p, ErrDenied
	}
	cur, err := s.current(ctx, tx, p)
	if err != nil {
		return p, err
	}
	if !cur.CanRead {
		return cur, ErrDenied
	}
	var granted bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM mcpguard.control_resources r
 WHERE r.org_id=$1 AND r.name=$2 AND r.enabled AND mcpguard.has_tool_grant($1,$3,$4))`,
		cur.OrgID, k8sResource, cur.ID, K8sRolloutRestartTool).Scan(&granted)
	if err != nil {
		return cur, err
	}
	if !granted {
		return cur, ErrDenied
	}
	return cur, nil
}

func (s *Service) KubernetesRolloutVisible(ctx context.Context, p metadata.Principal) (bool, error) {
	if !s.KubernetesRolloutEnabled() {
		return false, nil
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer rollback(tx)
	_, err = s.k8sRolloutAccess(ctx, tx, p)
	if errors.Is(err, ErrDenied) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) OwnsKubernetesRolloutAction(ctx context.Context, p metadata.Principal, id string) (bool, error) {
	if _, err := uuid.Parse(id); err != nil {
		return false, ErrInput
	}
	if !s.KubernetesRolloutEnabled() {
		return false, nil
	}
	var exists bool
	err := s.Store.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM mcpguard.managed_actions
 WHERE org_id=$1 AND id=$2 AND principal_id=$3 AND resource_name=$4 AND tool_name=$5)`,
		p.OrgID, id, p.ID, k8sResource, K8sRolloutRestartTool).Scan(&exists)
	return exists, err
}

func (s *Service) k8sRolloutTarget(ctx context.Context, tx pgx.Tx, p metadata.Principal, connectorID string) (K8sRolloutTarget, error) {
	if !s.KubernetesRolloutEnabled() || connectorID == "" {
		return K8sRolloutTarget{}, ErrDenied
	}
	target, err := s.k8sRollout.app(ctx, tx, p, connectorID)
	if err != nil {
		return K8sRolloutTarget{}, err
	}
	if target.Revision < 1 || target.Binding == "" || target.Namespace == "" || target.Execute == nil {
		return K8sRolloutTarget{}, ErrDenied
	}
	return target, nil
}

func (s *Service) k8sRolloutPlanTarget(ctx context.Context, tx pgx.Tx, owner metadata.Principal, a action, args map[string]any) (K8sRolloutTarget, error) {
	connectorID := text(args, "connectorId")
	revText := text(args, "connectorRevision")
	if connectorID == "" || revText == "" {
		return K8sRolloutTarget{}, ErrConflict
	}
	target, err := s.k8sRolloutTarget(ctx, tx, owner, connectorID)
	if err != nil {
		return K8sRolloutTarget{}, err
	}
	if target.Binding != a.Binding || strconv.FormatInt(target.Revision, 10) != revText || target.Namespace != text(args, "namespace") {
		return K8sRolloutTarget{}, ErrConflict
	}
	return target, nil
}

func (s *Service) SubmitKubernetesRolloutRestart(ctx context.Context, p metadata.Principal, raw []byte) (map[string]any, error) {
	input, err := Object(raw)
	if err != nil || !exact(input, "connectorId", "deployment", "requestKey") {
		return nil, ErrInput
	}
	id, err := uuid.Parse(text(input, "connectorId"))
	if err != nil {
		return nil, ErrInput
	}
	connectorID := id.String()
	input["connectorId"] = connectorID
	deployment := text(input, "deployment")
	key := text(input, "requestKey")
	if !k8sDeploymentPattern.MatchString(deployment) || !jenkinsRequestKey.MatchString(key) {
		return nil, ErrInput
	}

	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)

	cur, err := s.k8sRolloutAccess(ctx, tx, p)
	if err != nil {
		return nil, err
	}
	target, err := s.k8sRolloutTarget(ctx, tx, cur, connectorID)
	if err != nil {
		return nil, err
	}
	config, err := s.head(ctx, tx, p.OrgID)
	if err != nil {
		return nil, err
	}

	lockKey := p.OrgID + "/" + p.ID + "/" + K8sRolloutRestartTool + "/" + key
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 1854201951))`, lockKey); err != nil {
		return nil, err
	}
	previous, digest, err := s.operation(ctx, tx, p, K8sRolloutRestartTool, key, input)
	if err != nil || previous != nil {
		return previous, err
	}

	args := map[string]any{
		"connectorId":       connectorID,
		"connectorRevision": strconv.FormatInt(target.Revision, 10),
		"namespace":         target.Namespace,
		"deployment":        deployment,
		"requestKey":        key,
	}
	frozen, err := json.Marshal(args)
	if err != nil {
		return nil, ErrInput
	}
	if _, err = s.k8sRollout.tool.Arguments(frozen); err != nil {
		return nil, ErrInput
	}
	if _, err := s.authorize(ctx, tx, cur, s.k8sRollout.tool, args); err != nil {
		return nil, err
	}
	a, err := s.recordAction(ctx, tx, cur, s.k8sRollout.tool, config, true, target.Binding, args)
	if err != nil {
		return nil, err
	}
	out := s.deferred(a)
	if err := s.saveOperation(ctx, tx, p, K8sRolloutRestartTool, key, digest, out); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func executeK8sRollout(ctx context.Context, target K8sRolloutTarget, args map[string]any) Outcome {
	if target.Execute == nil {
		return Outcome{Dispatch: "NOT_DISPATCHED", SideEffect: "NONE", Code: "DEPENDENCY_UNAVAILABLE"}
	}
	data, err := target.Execute(ctx, text(args, "deployment"))
	if err == nil {
		return Outcome{Dispatch: "DISPATCHED", SideEffect: "APPLIED", Data: data}
	}
	switch {
	case errors.Is(err, ErrDenied):
		return Outcome{Dispatch: "NOT_DISPATCHED", SideEffect: "NONE", Code: "K8S_ROLLOUT_DENIED"}
	case errors.Is(err, ErrInput):
		return Outcome{Dispatch: "NOT_DISPATCHED", SideEffect: "NONE", Code: "K8S_ROLLOUT_INVALID"}
	default:
		return Outcome{Dispatch: "DISPATCH_UNKNOWN", SideEffect: "UNKNOWN", Code: "OUTCOME_UNKNOWN"}
	}
}
