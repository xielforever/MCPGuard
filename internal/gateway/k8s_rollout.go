package gateway

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xielforever/MCPGuard/internal/controlled"
)

func (g *Gateway) registerK8sRollout(s *controlled.Service) {
	if g.k8sRolloutRegistered {
		return
	}
	g.k8sRolloutRegistered = true
	openWorld, destructive := true, true
	g.MCP.AddTool(&mcp.Tool{
		Name:        controlled.K8sRolloutRestartTool,
		Description: "Request independent console approval to trigger a rolling restart of a Kubernetes Deployment on a connector with allowRestarts enabled. Reuse requestKey only to retry the same request. After approval, call action.resume with the actionId.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"required": []string{"connectorId", "deployment", "requestKey"},
			"properties": map[string]any{
				"connectorId": map[string]any{"type": "string", "format": "uuid", "description": "Kubernetes connector ID from connector.list with allowRestarts enabled."},
				"deployment":  map[string]any{"type": "string", "pattern": "^[a-z0-9]([-a-z0-9]{0,251}[a-z0-9])?$", "maxLength": 253, "description": "Deployment name within the connector's allowed namespace."},
				"requestKey":  map[string]any{"type": "string", "pattern": "^[A-Za-z0-9._-]{16,128}$", "description": "Caller-generated idempotency key."},
			},
		},
		OutputSchema: map[string]any{"type": "object"},
		Annotations:  &mcp.ToolAnnotations{ReadOnlyHint: false, IdempotentHint: true, OpenWorldHint: &openWorld, DestructiveHint: &destructive},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, ok := principal(req.Extra)
		if !ok {
			return nil, safeProtocolError("Authentication is required")
		}
		if req.Params.RequestState != "" || len(req.Params.InputResponses) > 0 {
			return jenkinsToolError(controlled.ErrInput), nil
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(g.Root, cancel)
		defer stop()
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		default:
			return managedResult(map[string]any{"error": &SafeError{"BUSY", "DEPENDENCY", "Gateway concurrency limit reached.", "QUERY_STATUS"}}, true), nil
		}
		result, err := s.SubmitKubernetesRolloutRestart(ctx, p, req.Params.Arguments)
		if err != nil {
			return jenkinsToolError(err), nil
		}
		return managedResult(result, false), nil
	})
}
