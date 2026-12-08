package gateway

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/xielforever/MCPGuard/internal/controlled"
	"github.com/xielforever/MCPGuard/internal/metadata"
	"github.com/xielforever/MCPGuard/internal/nativepg"
	"github.com/xielforever/MCPGuard/internal/resources"
	"github.com/xielforever/MCPGuard/internal/wireids"
)

const Profile = "2025-11-25"

// Mirror of docs/specs/tool-result.schema.json, equality checked by a test.
//
//go:embed tool-result.schema.json
var resultSchema json.RawMessage
var itemPattern = regexp.MustCompile(`^item_demo_[a-z0-9_]{1,32}$`)

type Gateway struct {
	Store                  *metadata.Store
	Reader                 *nativepg.Reader
	Root                   context.Context
	MCP                    *mcp.Server
	slots                  chan struct{}
	Controlled             *controlled.Service
	Console                *controlled.Console
	Notifier               *controlled.Notifier
	connectors             *connectorRuntime
	Resources              *resources.Catalog
	Access                 *resources.AccessService
	Credentials            *resources.CredentialService
	Downloads              *resources.DownloadService
	Contexts               *resources.ContextService
	Reads                  *resources.ReadService
	Writes                 *resources.WriteService
	actionResumeRegistered bool
	jenkinsRegistered      bool
	k8sRolloutRegistered   bool
}

func New(root context.Context, s *metadata.Store, r *nativepg.Reader) *Gateway {
	g := &Gateway{Store: s, Reader: r, Root: root, slots: make(chan struct{}, 16)}
	g.MCP = mcp.NewServer(&mcp.Implementation{Name: "MCPGuard", Title: "执契", Version: "0.1.0-read-slice"}, &mcp.ServerOptions{SupportedProtocolVersions: []string{Profile}, Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})
	if r != nil {
		f := false
		g.MCP.AddTool(&mcp.Tool{Name: "pg.get_demo_item", Description: "Read one demo item in your authorized scope. Scope is injected by the gateway.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"itemId": map[string]any{"type": "string", "pattern": itemPattern.String(), "maxLength": 42}}, "required": []string{"itemId"}, "additionalProperties": false}, OutputSchema: resultSchema, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &f, OpenWorldHint: &f}}, g.call)
	}
	g.registerAuditTool()
	g.registerHealthTool()
	g.MCP.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/list" {
				return next(ctx, method, req)
			}
			p, ok := principal(req.GetExtra())
			if !ok {
				return nil, safeProtocolError("Authentication is required")
			}
			c, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			cur, e := g.Store.Current(c, p)
			if e != nil {
				return nil, safeProtocolError("Identity or authorization is unavailable")
			}
			res, e := next(ctx, method, req)
			if e != nil {
				return nil, e
			}
			if g.Controlled != nil {
				allowed := map[string]bool{"audit.list": true, "gateway.health": true, "action.status": true, "action.resume": true, "action.cancel": true, "history.list": true, "history.get_result": true}
				if cur.CanRead && g.connectors != nil {
					for _, name := range g.connectors.toolNames() {
						allowed[name] = true
					}
				}
				if g.Resources != nil {
					allowed["resource.list"] = true
					allowed["resource.get"] = true
				}
				if g.Access != nil {
					for _, name := range []string{"access.request", "access.status", "access.cancel", "access.grants"} {
						allowed[name] = true
					}
				}
				if g.Credentials != nil {
					allowed["credential.status"] = true
				}
				if g.Downloads != nil {
					allowed["credential.prepare_download"] = true
				}
				if g.Reads != nil {
					allowed["pg.get_item"] = true
				}
				if g.Writes != nil {
					allowed["pg.update_note"] = true
					if g.Writes.HighRisk != nil {
						allowed[resources.HighRiskToolName] = true
					}
				}
				if cur.CanRead && g.Reader != nil {
					var enabled bool
					if err := g.Store.Pool.QueryRow(c, `SELECT coalesce((SELECT enabled FROM mcpguard.control_resources WHERE org_id=$1 AND name='demo.pg'),true)`, cur.OrgID).Scan(&enabled); err != nil {
						return nil, safeProtocolError("Resource authorization is unavailable")
					}
					allowed["pg.get_demo_item"] = enabled
					visible, err := g.Controlled.Visible(c, cur)
					if err != nil {
						return nil, safeProtocolError("Tool authorization is unavailable")
					}
					for _, name := range visible {
						if name != controlled.JenkinsSubmitTool && name != controlled.K8sRolloutRestartTool {
							allowed[name] = true
						}
					}
				}
				if g.Controlled.JenkinsEnabled() {
					visible, err := g.Controlled.JenkinsVisible(c, cur)
					if err != nil {
						return nil, safeProtocolError("Jenkins tool authorization is unavailable")
					}
					if visible {
						allowed[controlled.JenkinsSubmitTool] = true
						allowed[jenkinsQueueTool] = true
					}
					legacy, err := g.Controlled.LegacyJenkinsVisible(c, cur)
					if err != nil {
						return nil, safeProtocolError("Jenkins tool authorization is unavailable")
					}
					if legacy {
						allowed[jenkinsListTool] = true
						allowed[jenkinsDescribeTool] = true
					}
				}
				if g.Controlled.KubernetesRolloutEnabled() {
					visible, err := g.Controlled.KubernetesRolloutVisible(c, cur)
					if err != nil {
						return nil, safeProtocolError("Kubernetes rollout tool authorization is unavailable")
					}
					if visible {
						allowed[controlled.K8sRolloutRestartTool] = true
					}
				}
				tools := []*mcp.Tool{}
				for _, tool := range res.(*mcp.ListToolsResult).Tools {
					if allowed[tool.Name] {
						tools = append(tools, tool)
					}
				}
				res.(*mcp.ListToolsResult).Tools = tools
			} else if !cur.CanRead {
				// Own audit and health are available to every current identity.
				// PG business reads still require the separate CanRead grant.
				allowed := []*mcp.Tool{}
				for _, tool := range res.(*mcp.ListToolsResult).Tools {
					if tool.Name == "audit.list" || tool.Name == "gateway.health" || (g.Resources != nil && (tool.Name == "resource.list" || tool.Name == "resource.get")) || (g.Access != nil && (tool.Name == "access.request" || tool.Name == "access.status" || tool.Name == "access.cancel" || tool.Name == "access.grants")) || (g.Credentials != nil && tool.Name == "credential.status") || (g.Downloads != nil && tool.Name == "credential.prepare_download") {
						allowed = append(allowed, tool)
					}
				}
				res.(*mcp.ListToolsResult).Tools = allowed
			}
			return res, nil
		}
	})
	return g
}
func safeProtocolError(message string) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: message}
}
func principal(extra *mcp.RequestExtra) (metadata.Principal, bool) {
	if extra == nil || extra.TokenInfo == nil {
		return metadata.Principal{}, false
	}
	p, ok := extra.TokenInfo.Extra["principal"].(metadata.Principal)
	return p, ok
}

// Strictly decode the one permitted field, including duplicate-key rejection.
func parseItem(raw []byte) (string, error) {
	if len(raw) > 256 {
		return "", errors.New("arguments too large")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	t, e := d.Token()
	if e != nil || t != json.Delim('{') {
		return "", errors.New("object required")
	}
	var item string
	seen := false
	for d.More() {
		k, e := d.Token()
		if e != nil || k != "itemId" || seen {
			return "", errors.New("unexpected or duplicate field")
		}
		seen = true
		if e = d.Decode(&item); e != nil {
			return "", e
		}
	}
	if _, e = d.Token(); e != nil {
		return "", e
	}
	if _, e = d.Token(); e != io.EOF {
		return "", errors.New("trailing input")
	}
	if !seen || !itemPattern.MatchString(item) {
		return "", errors.New("invalid item id")
	}
	return item, nil
}

func (g *Gateway) reject(p metadata.Principal, r Result, kind string) *mcp.CallToolResult {
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e := g.Store.Rejection(c, p, kind); e != nil {
		return failure("AUDIT_UNAVAILABLE", "DEPENDENCY", "Required audit storage is unavailable; nothing was dispatched.").MCP()
	}
	return r.MCP()
}

func (g *Gateway) call(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p, ok := principal(req.Extra)
	if !ok {
		return nil, safeProtocolError("Authentication is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(g.Root, cancel)
	defer stop()
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		return failure("BUSY", "DEPENDENCY", "Gateway concurrency limit reached; nothing was dispatched.").MCP(), nil
	}
	item, e := parseItem(req.Params.Arguments)
	if e != nil || req.Params.RequestState != "" || len(req.Params.InputResponses) > 0 {
		return g.reject(p, failure("INVALID_ARGUMENTS", "INPUT", "Expected exactly one valid itemId; scope and SQL cannot be supplied."), "INPUT_REJECTED"), nil
	}
	t, e := g.Store.Claim(ctx, p, item)
	if errors.Is(e, metadata.ErrDenied) {
		return g.reject(p, failure("ACCESS_DENIED", "AUTHORIZATION", "This tool is not authorized for the current principal."), "ACCESS_DENIED"), nil
	}
	if e != nil {
		return failure("METADATA_UNAVAILABLE", "DEPENDENCY", "Execution qualification could not be confirmed; nothing was dispatched.").MCP(), nil
	}
	r := failure("PLAN_INVALID", "EXECUTION", "The protected plan is unavailable; nothing was dispatched.")
	r.ActionID = &t.ActionID
	r.AttemptID = &t.AttemptID
	r.ExecutionID = &t.ExecutionID
	scope, plannedItem, e := g.Store.ReadPlan(t)
	if e == nil {
		nctx, ncancel := context.WithDeadline(ctx, t.Deadline)
		o := g.Reader.Read(nctx, scope, plannedItem)
		ncancel()
		r.DispatchState = o.Dispatch
		r.Metadata = observed()
		if o.Dispatch == "DISPATCH_UNKNOWN" {
			r = unknown(t)
		} else if o.Err == nil {
			r.RequestStatus = "SUCCEEDED"
			r.Error = nil
			r.Data = o.Data
		} else {
			var pe *pgconn.PgError
			if errors.Is(o.Err, context.Canceled) || errors.Is(o.Err, context.DeadlineExceeded) || errors.As(o.Err, &pe) && pe.Code == "57014" {
				r.RequestStatus = "CANCELLED"
				r.Error = &SafeError{"READ_CANCELLED", "CANCELLED", "The read was cancelled or exceeded its deadline.", "MANUAL_NEW_ACTION"}
			} else {
				r.Error = &SafeError{"NATIVE_READ_FAILED", "EXECUTION", "The native read failed; backend details are not disclosed.", "MANUAL_NEW_ACTION"}
			}
		}
	}
	b, _ := json.Marshal(r)
	if len(b) > 16384 {
		r.Data = nil
		r.RequestStatus = "FAILED"
		r.Error = &SafeError{"RESULT_LIMIT", "EXECUTION", "The result exceeded the allowed size.", "NEVER"}
		b, _ = json.Marshal(r)
	}
	// Completion must survive cancellation of the originating MCP request.
	fctx, fcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer fcancel()
	if e = g.Store.Finish(fctx, t, r.RequestStatus, r.DispatchState, b); e != nil {
		slog.Error("could not persist terminal read outcome", "actionId", t.ActionID)
		u := unknown(t)
		if r.DispatchState == "DISPATCHED" {
			u.DispatchState = "DISPATCHED"
		}
		return u.MCP(), nil
	}
	return r.MCP(), nil
}

type HTTPOptions struct {
	AuthMode, PublicOrigin, ResourceMetadataURL string
	Verifier                                    auth.TokenVerifier
	Register                                    func(*http.ServeMux)
}

func (g *Gateway) Handler() http.Handler {
	return g.HandlerWithOptions(HTTPOptions{AuthMode: "dev-tokens"})
}

func (g *Gateway) HandlerWithOptions(opts HTTPOptions) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "up", "auth": opts.AuthMode})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
		defer cancel()
		stop := context.AfterFunc(g.Root, cancel)
		defer stop()
		if g.Root.Err() != nil || g.Store == nil || g.Store.CheckReady(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		p, e := g.Store.VerifyToken(c, token)
		if errors.Is(e, metadata.ErrInvalidToken) {
			return nil, auth.ErrInvalidToken
		}
		if e != nil {
			return nil, errors.New("identity storage unavailable")
		}
		return &auth.TokenInfo{UserID: p.OrgID + "/" + p.ID, Expiration: p.ExpiresAt, Extra: map[string]any{"principal": p}}, nil
	}
	var authOptions *auth.RequireBearerTokenOptions
	if opts.Verifier != nil {
		verify = opts.Verifier
		authOptions = &auth.RequireBearerTokenOptions{ResourceMetadataURL: opts.ResourceMetadataURL, Scopes: []string{"mcp:read"}}
	}
	secured := auth.RequireBearerToken(verify, authOptions)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return g.MCP }, &mcp.StreamableHTTPOptions{JSONResponse: true, SessionTimeout: 2 * time.Minute, MaxRequestBodyBytes: 70 << 10})
	var transport http.Handler = wireids.HTTP(h)
	if opts.PublicOrigin != "" {
		// Standalone SSE is optional in Streamable HTTP. This temporary ingress
		// profile uses JSON POST responses; it does not claim SSE delivery.
		protected := transport
		transport = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("Allow", "POST, DELETE")
				http.Error(w, "standalone SSE is disabled for this fixture", 405)
				return
			}
			protected.ServeHTTP(w, r)
		})
	}
	mux.Handle("/mcp", secured(transport))
	if g.Resources != nil {
		mux.Handle("GET /api/v2/resources", secured(http.HandlerFunc(g.resourcesHTTP)))
		mux.Handle("GET /api/v2/resources/{id}", secured(http.HandlerFunc(g.resourceHTTP)))
	}
	if g.Access != nil {
		mux.Handle("POST /api/v2/access-requests", secured(http.HandlerFunc(g.accessHTTP)))
		mux.Handle("GET /api/v2/access-requests/{id}", secured(http.HandlerFunc(g.accessHTTP)))
		mux.Handle("POST /api/v2/access-requests/{id}/cancel", secured(http.HandlerFunc(g.accessHTTP)))
		mux.Handle("GET /api/v2/access-grants", secured(http.HandlerFunc(g.accessHTTP)))
		mux.Handle("GET /api/v2/access-grants/{id}", secured(http.HandlerFunc(g.accessHTTP)))
	}
	if g.Credentials != nil {
		mux.Handle("GET /api/v2/credentials/{id}", secured(http.HandlerFunc(g.credentialHTTP)))
	}
	if g.Downloads != nil {
		mux.Handle("POST /api/v2/credential-packages", secured(http.HandlerFunc(g.prepareDownloadHTTP)))
		mux.Handle("GET /api/v2/credential-downloads/{id}", secured(http.HandlerFunc(g.privateDownloadHTTP)))
		mux.Handle("POST /api/v2/credential-downloads/{id}/claim", secured(http.HandlerFunc(g.privateDownloadHTTP)))
	}
	if g.Contexts != nil {
		for _, route := range []string{"POST /api/v2/credential-contexts", "GET /api/v2/credential-contexts/{id}", "POST /api/v2/credential-contexts/{id}/renewals", "DELETE /api/v2/credential-contexts/{id}", "POST /api/v2/credential-contexts/{id}/activations", "POST /api/v2/credential-contexts/{id}/deactivations", "GET /api/v2/credential-downloads", "POST /api/v2/credential-downloads/{id}/replacements", "POST /api/v2/credentials/{id}/renewals"} {
			mux.Handle(route, secured(http.HandlerFunc(g.contextHTTP)))
		}
	}
	if opts.PublicOrigin == "" {
		mux.Handle("GET /api/v1/audit", secured(http.HandlerFunc(g.auditHTTP)))
		if g.Console != nil {
			g.Console.Register(mux)
		}
	}
	if opts.Register != nil {
		opts.Register(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		privateRoute := g.Downloads != nil && privateDownloadPath(r.URL.Path) || g.Contexts != nil && privateContextPath(r.URL.Path)
		queueQuery := g.Contexts != nil && r.Method == http.MethodGet && r.URL.Path == "/api/v2/credential-downloads"
		if privateRoute && (r.URL.RawQuery != "" && !queueQuery || r.Header.Get("Origin") != "" || r.Header.Get("Cookie") != "") {
			// Private credentials are never reflected into origin/query diagnostics.
			http.Error(w, "private delivery request rejected", http.StatusForbidden)
			return
		}
		origin := "http://" + r.Host
		if opts.PublicOrigin != "" {
			origin = opts.PublicOrigin
		}
		if r.Header.Get("Origin") != "" && r.Header.Get("Origin") != origin {
			if opts.PublicOrigin != "" {
				slog.Warn("OAuth fixture origin rejected", "origin", r.Header.Get("Origin"), "expected", origin, "path", r.URL.Path)
			}
			http.Error(w, "origin is not allowed", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}
func (g *Gateway) auditHTTP(w http.ResponseWriter, r *http.Request) {
	ti := auth.TokenInfoFromContext(r.Context())
	p, ok := ti.Extra["principal"].(metadata.Principal)
	if !ok {
		http.Error(w, "identity unavailable", 401)
		return
	}
	q := r.URL.Query()
	for k := range q {
		if (k != "after" && k != "limit") || len(q[k]) != 1 {
			http.Error(w, "unsupported audit selector", 400)
			return
		}
	}
	after := int64(0)
	limit := auditMaxLimit
	var e error
	if q.Has("after") {
		after, e = strconv.ParseInt(q.Get("after"), 10, 64)
		if e != nil || after < 0 {
			http.Error(w, "invalid cursor", 400)
			return
		}
	}
	if q.Has("limit") {
		limit, e = strconv.Atoi(q.Get("limit"))
		if e != nil || limit < 1 || limit > auditMaxLimit {
			http.Error(w, "invalid limit", 400)
			return
		}
	}
	page, e := g.listAudit(r.Context(), p, auditQuery{After: after, Limit: limit})
	if e != nil {
		http.Error(w, "audit unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(page)
}

// RunRecovery records stale claims as unknown. No execution is resumed here.
func (g *Gateway) RunRecovery(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		tickets, e := g.Store.Stale(c)
		if e == nil {
			for _, t := range tickets {
				b, _ := json.Marshal(unknown(t))
				if e = g.Store.Recover(c, t, b); e != nil {
					break
				}
			}
		}
		cancel()
		if g.Controlled != nil && ctx.Err() == nil {
			c, done := context.WithTimeout(ctx, 3*time.Second)
			if err := g.Controlled.Recover(c); err != nil {
				slog.Error("controlled recovery storage unavailable")
			}
			done()
		}
		if g.Notifier != nil && ctx.Err() == nil {
			c, done := context.WithTimeout(ctx, 4*time.Second)
			if err := g.Notifier.Deliver(c); err != nil {
				slog.Error("notification outbox unavailable")
			}
			done()
		}
		if g.Writes != nil && g.Writes.HighRisk != nil && ctx.Err() == nil {
			c, done := context.WithTimeout(ctx, 4*time.Second)
			if err := g.Writes.HighRisk.Notifier.Deliver(c); err != nil {
				slog.Error("high-risk notification outbox unavailable")
			}
			if err := g.Writes.RecoverHighRisk(c); err != nil {
				slog.Error("high-risk recovery storage unavailable")
			}
			done()
		}
		if e != nil && ctx.Err() == nil {
			slog.Error("stale read recovery storage unavailable")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
func (g *Gateway) Close() {
	for session := range g.MCP.Sessions() {
		_ = session.Close()
	}
	if g.connectors != nil && g.connectors.providers != nil {
		g.connectors.providers.Governor().Close()
	}
}
