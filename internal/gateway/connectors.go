package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xielforever/MCPGuard/internal/connectors"
	"github.com/xielforever/MCPGuard/internal/controlled"
	"github.com/xielforever/MCPGuard/internal/jenkins"
	"github.com/xielforever/MCPGuard/internal/metadata"
	connector "github.com/xielforever/MCPGuard/pkg/connectors"
)

type connectorRuntime struct {
	registry   *connectors.Registry
	providers  *connector.Providers
	registered []string
}

type registeredConnectorTool struct {
	spec connector.ToolSpec
	kind connector.Kind
}

func (rt *connectorRuntime) toolNames() []string {
	if rt == nil {
		return nil
	}
	return rt.registered
}

func (g *Gateway) AttachConnectors(ctx context.Context, cidrs string) error {
	return g.AttachConnectorsWithRegistry(ctx, cidrs, nil)
}

// AttachConnectorsWithRegistry mounts the connector control plane and
// automatically registers MCP tools declared by every enabled provider in reg.
func (g *Gateway) AttachConnectorsWithRegistry(ctx context.Context, cidrs string, reg *connector.Registry) error {
	if g.Console == nil || g.Controlled == nil || g.connectors != nil {
		return errors.New("connector management requires a single configured console")
	}
	policy, err := connector.NewEgressPolicy(cidrs)
	if err != nil {
		return errors.New("invalid MCPGUARD_CONNECTOR_ALLOWED_CIDRS")
	}
	registry := connectors.NewRegistry(g.Store)
	if err := registry.Check(ctx); err != nil {
		return err
	}
	rt := &connectorRuntime{
		registry:  registry,
		providers: connector.NewProvidersWithRegistry(policy, reg),
	}
	if err := g.Controlled.AttachJenkinsApps(rt.jenkinsForBuild); err != nil {
		return err
	}
	if err := g.Controlled.AttachKubernetesRolloutApps(rt.k8sRolloutForRestart); err != nil {
		return err
	}
	g.connectors = rt
	g.Console.ConnectorRegistry = registry
	previous := g.Console.APIExtension
	g.Console.APIExtension = func(w http.ResponseWriter, r *http.Request, p metadata.Principal) bool {
		if rt.serveConsole(w, r, p) {
			return true
		}
		return previous != nil && previous(w, r, p)
	}
	// Always register the generic connector discovery tool.
	listTool := registeredConnectorTool{
		spec: connector.ToolSpec{
			Name:        "connector.list",
			Description: "List enabled connectors granted to the current caller. Use their IDs with the matching connector tools.",
			ReadOnly:    true,
		},
	}
	g.registerConnectorTool(rt, listTool)
	rt.registered = append(rt.registered, listTool.spec.Name)

	// Dynamically register every MCP tool declared by registered providers.
	for _, prov := range rt.providers.Registry().All() {
		if !rt.registry.KindAllowed(prov.Kind()) {
			continue
		}
		desc := prov.Descriptor()
		for _, spec := range desc.Tools {
			g.registerConnectorTool(rt, registeredConnectorTool{spec: spec, kind: prov.Kind()})
			rt.registered = append(rt.registered, spec.Name)
		}
	}
	g.registerJenkins(g.Controlled)
	g.registerK8sRollout(g.Controlled)
	g.registerActionControl(g.Controlled, "RESUME")
	return nil
}

func (rt *connectorRuntime) jenkinsForBuild(ctx context.Context, tx pgx.Tx, p metadata.Principal, id string) (*jenkins.Client, int64, error) {
	entry, err := rt.registry.GetUsableInTx(ctx, tx, p, id)
	if err != nil {
		return nil, 0, connectorManagedError(err)
	}
	if entry.Type != connector.Jenkins || !entry.Config.AllowBuilds {
		return nil, 0, controlled.ErrDenied
	}
	client, err := rt.providers.JenkinsForBuild(entry)
	return client, entry.Revision, connectorManagedError(err)
}

func (rt *connectorRuntime) k8sRolloutForRestart(ctx context.Context, tx pgx.Tx, p metadata.Principal, id string) (controlled.K8sRolloutTarget, error) {
	entry, err := rt.registry.GetUsableInTx(ctx, tx, p, id)
	if err != nil {
		return controlled.K8sRolloutTarget{}, connectorManagedError(err)
	}
	if entry.Type != connector.Kubernetes || !entry.Config.AllowRestarts {
		return controlled.K8sRolloutTarget{}, controlled.ErrDenied
	}
	revText := strconv.FormatInt(entry.Revision, 10)
	binding := "k8s-app-v1/" + entry.ID + "/" + revText + "/" + entry.Config.BaseURL + "/" + entry.Config.Namespace
	return controlled.K8sRolloutTarget{
		Binding:   binding,
		Revision:  entry.Revision,
		Namespace: entry.Config.Namespace,
		Execute: func(execCtx context.Context, deployment string) (any, error) {
			result, execErr := rt.providers.RestartKubernetesDeployment(execCtx, entry, deployment)
			if execErr != nil {
				return nil, connectorManagedError(execErr)
			}
			return result, nil
		},
	}, nil
}

func buildToolSchema(tool registeredConnectorTool) (map[string]any, []string) {
	fields := map[string]any{}
	required := []string{}
	if tool.kind != "" {
		fields["connectorId"] = map[string]any{"type": "string", "format": "uuid"}
		required = append(required, "connectorId")
	}
	for _, arg := range tool.spec.Args {
		prop := map[string]any{"type": arg.Type}
		if arg.Description != "" {
			prop["description"] = arg.Description
		}
		if arg.Type == "string" {
			if arg.MinLength > 0 {
				prop["minLength"] = arg.MinLength
			}
			if arg.MaxLength > 0 {
				prop["maxLength"] = arg.MaxLength
			}
		}
		if arg.Minimum != nil {
			prop["minimum"] = *arg.Minimum
		}
		if arg.Maximum != nil {
			prop["maximum"] = *arg.Maximum
		}
		fields[arg.Name] = prop
		if arg.Required {
			required = append(required, arg.Name)
		}
	}
	return fields, required
}

func (g *Gateway) registerConnectorTool(rt *connectorRuntime, tool registeredConnectorTool) {
	fields, required := buildToolSchema(tool)
	openWorld := true
	destructive := !tool.spec.ReadOnly
	g.MCP.AddTool(&mcp.Tool{
		Name:         tool.spec.Name,
		Description:  tool.spec.Description,
		InputSchema:  map[string]any{"type": "object", "properties": fields, "required": required, "additionalProperties": false},
		OutputSchema: map[string]any{"type": "object"},
		Annotations:  &mcp.ToolAnnotations{ReadOnlyHint: tool.spec.ReadOnly, IdempotentHint: tool.spec.ReadOnly, OpenWorldHint: &openWorld, DestructiveHint: &destructive},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, ok := principal(req.Extra)
		if !ok {
			return nil, safeProtocolError("Authentication is required")
		}
		if req.Params.RequestState != "" || len(req.Params.InputResponses) > 0 {
			return connectorToolError(connectors.ErrInput), nil
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		stop := context.AfterFunc(g.Root, cancel)
		defer stop()
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		default:
			return managedResult(map[string]any{"error": &SafeError{"BUSY", "DEPENDENCY", "Gateway concurrency limit reached.", "QUERY_STATUS"}}, true), nil
		}
		out, err := rt.call(ctx, p, tool, req.Params.Arguments)
		if err != nil {
			return connectorToolError(err), nil
		}
		return managedResult(out, false), nil
	})
}

func (rt *connectorRuntime) call(ctx context.Context, p metadata.Principal, tool registeredConnectorTool, raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	fields, err := controlled.Object(raw)
	if err != nil {
		return nil, connectors.ErrInput
	}
	if tool.kind == "" {
		if len(fields) != 0 {
			return nil, connectors.ErrInput
		}
		list, err := rt.registry.ListUsable(ctx, p)
		return map[string]any{"connectors": list}, err
	}
	allowedArgs := make(map[string]connector.ToolArgSpec, len(tool.spec.Args))
	for _, arg := range tool.spec.Args {
		allowedArgs[arg.Name] = arg
	}
	// Reject any unknown top-level argument.
	for k := range fields {
		if k == "connectorId" {
			continue
		}
		if _, ok := allowedArgs[k]; !ok {
			return nil, connectors.ErrInput
		}
	}
	id, _ := fields["connectorId"].(string)
	if _, err := uuid.Parse(id); err != nil {
		return nil, connectors.ErrInput
	}
	providerArgs := make(map[string]any, len(tool.spec.Args))
	for _, arg := range tool.spec.Args {
		val, present := fields[arg.Name]
		if !present {
			if arg.Required {
				return nil, connectors.ErrInput
			}
			continue
		}
		switch arg.Type {
		case "string":
			str, ok := val.(string)
			if !ok || (arg.MinLength > 0 && len(str) < arg.MinLength) || (arg.MaxLength > 0 && len(str) > arg.MaxLength) {
				return nil, connectors.ErrInput
			}
			providerArgs[arg.Name] = str
		case "integer":
			num, ok := val.(float64)
			if !ok || num != float64(int(num)) {
				return nil, connectors.ErrInput
			}
			iv := int(num)
			if (arg.Minimum != nil && iv < *arg.Minimum) || (arg.Maximum != nil && iv > *arg.Maximum) {
				return nil, connectors.ErrInput
			}
			providerArgs[arg.Name] = iv
		case "boolean":
			b, ok := val.(bool)
			if !ok {
				return nil, connectors.ErrInput
			}
			providerArgs[arg.Name] = b
		default:
			return nil, connectors.ErrInput
		}
	}
	entry, err := rt.registry.GetUsable(ctx, p, id)
	if err != nil {
		return nil, err
	}
	if entry.Type != tool.kind {
		return nil, connectors.ErrInput
	}
	rawProviderArgs, err := json.Marshal(providerArgs)
	if err != nil {
		return nil, connectors.ErrInput
	}
	return rt.providers.Execute(ctx, entry, tool.spec.Operation, rawProviderArgs)
}

func connectorToolError(err error) *mcp.CallToolResult {
	return managedResult(map[string]any{"error": managedError(connectorManagedError(err))}, true)
}

func connectorManagedError(err error) error {
	switch {
	case errors.Is(err, connectors.ErrInput):
		return controlled.ErrInput
	case errors.Is(err, connectors.ErrDenied), errors.Is(err, connectors.ErrNotFound):
		return controlled.ErrDenied
	case errors.Is(err, connectors.ErrConflict):
		return controlled.ErrConflict
	default:
		return err
	}
}

var connectorRequestKey = regexp.MustCompile(`^[A-Za-z0-9._-]{16,128}$`)

func (rt *connectorRuntime) serveConsole(w http.ResponseWriter, r *http.Request, p metadata.Principal) bool {
	const base = "/console/api/connectors"
	if r.URL.Path != base && !strings.HasPrefix(r.URL.Path, base+"/") {
		return false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 7*time.Second)
	defer cancel()
	admin, err := rt.registry.IsAdmin(ctx, p)
	if err != nil {
		writeConnectorReply(w, nil, err)
		return true
	}
	if !admin {
		writeConnectorReply(w, nil, connectors.ErrDenied)
		return true
	}
	out, err := rt.consoleCommand(ctx, w, r, p, strings.TrimPrefix(r.URL.Path, base))
	writeConnectorReply(w, out, err)
	return true
}

type consoleCreateRequest struct {
	Name         string                `json:"name"`
	Type         connector.Kind        `json:"type"`
	Config       json.RawMessage       `json:"config"`
	Credentials  connector.Credentials `json:"credentials"`
	PrincipalIDs []string              `json:"principalIds"`
	GroupIDs     []string              `json:"groupIds,omitempty"`
}

type consoleUpdateRequest struct {
	Config      json.RawMessage        `json:"config"`
	Credentials *connector.Credentials `json:"credentials,omitempty"`
}

func (rt *connectorRuntime) consoleCommand(ctx context.Context, w http.ResponseWriter, r *http.Request, p metadata.Principal, tail string) (any, error) {
	if tail == "" && r.Method == http.MethodGet {
		list, err := rt.registry.ListAdmin(ctx, p)
		return map[string]any{"connectors": list}, err
	}
	if tail == "/metrics" && r.Method == http.MethodGet {
		return map[string]any{"metrics": rt.providers.Governor().AllMetrics()}, nil
	}
	if tail == "/providers" && r.Method == http.MethodGet {
		all := rt.providers.Registry().Descriptors()
		available := make([]connector.ProviderDescriptor, 0, len(all))
		for _, desc := range all {
			if rt.registry.KindAllowed(desc.Kind) {
				available = append(available, desc)
			}
		}
		return map[string]any{"providers": available}, nil
	}
	parts := strings.Split(strings.TrimPrefix(tail, "/"), "/")
	id := parts[0]
	if len(parts) == 1 && r.Method == http.MethodGet {
		return rt.registry.GetAdmin(ctx, p, id)
	}
	if len(parts) == 2 && parts[1] == "events" && r.Method == http.MethodGet {
		events, err := rt.registry.Events(ctx, p, id)
		return map[string]any{"events": events}, err
	}
	key := r.Header.Get("Idempotency-Key")
	if !connectorRequestKey.MatchString(key) {
		return nil, connectors.ErrInput
	}
	if tail == "" && r.Method == http.MethodPost {
		var req consoleCreateRequest
		if err := decodeConnectorBody(w, r, &req); err != nil {
			return nil, err
		}
		if !rt.registry.KindAllowed(req.Type) {
			return nil, connectors.ErrUnavailable
		}
		normalized, err := rt.providers.ValidateRaw(ctx, req.Type, req.Config, req.Credentials)
		if err != nil {
			return nil, err
		}
		var legacyCfg connector.Config
		_ = json.Unmarshal(normalized, &legacyCfg)
		data := connectors.CreateInput{
			Name:         req.Name,
			Type:         req.Type,
			Config:       legacyCfg,
			RawConfig:    normalized,
			Credentials:  req.Credentials,
			PrincipalIDs: req.PrincipalIDs,
			GroupIDs:     req.GroupIDs,
		}
		return rt.registry.Create(ctx, p, data, key)
	}
	if _, err := uuid.Parse(id); err != nil {
		return nil, connectors.ErrInput
	}
	tag := r.Header.Get("If-Match")
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return nil, connectors.ErrInput
	}
	revision, err := strconv.ParseInt(tag[1:len(tag)-1], 10, 64)
	if err != nil || revision < 1 || strconv.FormatInt(revision, 10) != tag[1:len(tag)-1] {
		return nil, connectors.ErrInput
	}
	if len(parts) == 2 && parts[1] == "test" && r.Method == http.MethodPost {
		if err := decodeConnectorBody(w, r, &struct{}{}); err != nil {
			return nil, err
		}
		return rt.registry.TestDetail(ctx, p, id, revision, key, rt.providers.ProbeDetail)
	}
	if len(parts) == 1 && r.Method == http.MethodPut {
		var req consoleUpdateRequest
		if err := decodeConnectorBody(w, r, &req); err != nil {
			return nil, err
		}
		var legacyCfg connector.Config
		_ = json.Unmarshal(req.Config, &legacyCfg)
		summary, err := rt.registry.UpdateConfig(ctx, p, id, revision, connectors.UpdateInput{
			Config:      legacyCfg,
			RawConfig:   req.Config,
			Credentials: req.Credentials,
		}, key, rt.providers.ValidateRaw)
		if err == nil {
			rt.providers.Governor().Evict(id)
		}
		return summary, err
	}
	if len(parts) == 2 && parts[1] == "grants" && r.Method == http.MethodPut {
		var req connectors.GrantsInput
		if err := decodeConnectorBody(w, r, &req); err != nil {
			return nil, err
		}
		return rt.registry.SetGrants(ctx, p, id, revision, req, key)
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		summary, err := rt.registry.Archive(ctx, p, id, revision, key)
		if err == nil {
			rt.providers.Governor().Evict(id)
		}
		return summary, err
	}
	if len(parts) == 1 && r.Method == http.MethodPatch {
		var data struct {
			Enabled *bool `json:"enabled"`
		}
		if err := decodeConnectorBody(w, r, &data); err != nil || data.Enabled == nil {
			return nil, connectors.ErrInput
		}
		summary, err := rt.registry.SetEnabled(ctx, p, id, revision, key, *data.Enabled)
		if err == nil && !summary.Enabled {
			rt.providers.Governor().Evict(id)
		}
		return summary, err
	}
	return nil, connectors.ErrNotFound
}

func decodeConnectorBody(w http.ResponseWriter, r *http.Request, value any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return connectors.ErrInput
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return connectors.ErrInput
	}
	return nil
}

func writeConnectorReply(w http.ResponseWriter, value any, err error) {
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
	case errors.Is(err, connectors.ErrInput):
		http.Error(w, "连接器配置或请求无效", http.StatusBadRequest)
	case errors.Is(err, connectors.ErrDenied):
		http.Error(w, "未获准管理连接器，或目标地址超出允许范围", http.StatusForbidden)
	case errors.Is(err, connectors.ErrNotFound):
		http.Error(w, "连接器不存在", http.StatusNotFound)
	case errors.Is(err, connectors.ErrConflict):
		http.Error(w, "连接器状态已变化，或当前配置尚未通过测试", http.StatusConflict)
	default:
		http.Error(w, "连接器操作暂不可用", http.StatusServiceUnavailable)
	}
}
