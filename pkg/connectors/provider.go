package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"regexp"
	"strings"

	"github.com/xielforever/MCPGuard/internal/jenkins"
)

var validKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// ValidKind reports whether kind matches the pluggable provider identifier format.
func ValidKind(kind Kind) bool {
	return validKindPattern.MatchString(string(kind))
}

// ProbeCode classifies a connection test outcome without exposing credentials
// or internal network topology.
type ProbeCode string

const (
	ProbeOK           ProbeCode = "OK"
	ProbeInvalidInput ProbeCode = "INVALID_INPUT"
	ProbeEgressDenied ProbeCode = "EGRESS_DENIED"
	ProbeTLSError     ProbeCode = "TLS_ERROR"
	ProbeAuthFailed   ProbeCode = "AUTH_FAILED"
	ProbeScopeDenied  ProbeCode = "SCOPE_DENIED"
	ProbeTimeout      ProbeCode = "TIMEOUT"
	ProbeUnavailable  ProbeCode = "UNAVAILABLE"
)

// ProbeResult is the sanitized diagnostic outcome of a connector probe.
type ProbeResult struct {
	OK   bool      `json:"ok"`
	Code ProbeCode `json:"code"`
}

// FieldSpec describes one configuration or credential field for schema-driven
// console rendering.
type FieldSpec struct {
	Key       string `json:"key"`
	Label     string `json:"label"`
	Type      string `json:"type"` // text, number, boolean, url, password, textarea
	Required  bool   `json:"required,omitempty"`
	Default   any    `json:"default,omitempty"`
	MaxLength int    `json:"maxLength,omitempty"`
	Min       *int   `json:"min,omitempty"`
	Max       *int   `json:"max,omitempty"`
	Hint      string `json:"hint,omitempty"`
	Secret    bool   `json:"secret,omitempty"`
}

// ToolArgSpec describes a single argument of a provider-declared MCP tool.
type ToolArgSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Type        string `json:"type"` // string, integer, boolean
	Required    bool   `json:"required,omitempty"`
	MinLength   int    `json:"minLength,omitempty"`
	MaxLength   int    `json:"maxLength,omitempty"`
	Minimum     *int   `json:"minimum,omitempty"`
	Maximum     *int   `json:"maximum,omitempty"`
}

// ToolSpec declares an MCP tool exposed by a provider.
type ToolSpec struct {
	Name        string        `json:"name"`
	Description string        `json:"description"`
	Operation   string        `json:"operation"`
	Args        []ToolArgSpec `json:"args,omitempty"`
	ReadOnly    bool          `json:"readOnly"`
}

// ProviderDescriptor is the public metadata exported to the gateway and console
// so MCP tools and registration forms can be wired without hardcoded switches.
type ProviderDescriptor struct {
	Kind             Kind        `json:"kind"`
	Label            string      `json:"label"`
	DefaultPort      int         `json:"defaultPort,omitempty"`
	ConfigFields     []FieldSpec `json:"configFields"`
	CredentialFields []FieldSpec `json:"credentialFields"`
	Tools            []ToolSpec  `json:"tools"`
	SupportsBuilds   bool        `json:"supportsBuilds,omitempty"`
	SupportsRestarts bool        `json:"supportsRestarts,omitempty"`
}

// Provider is the pluggable backend contract for connector validation,
// connectivity probing, and bounded MCP tool execution.
type Provider interface {
	Kind() Kind
	Descriptor() ProviderDescriptor
	Validate(ctx context.Context, egress *EgressPolicy, rawConfig json.RawMessage, credentials Credentials) (json.RawMessage, error)
	Probe(ctx context.Context, egress *EgressPolicy, def Definition) ProbeResult
	Execute(ctx context.Context, egress *EgressPolicy, def Definition, operation string, rawArgs json.RawMessage) (any, error)
}

// KubernetesRolloutProvider is an optional capability implemented by Kubernetes
// providers to execute approved rollout restarts.
type KubernetesRolloutProvider interface {
	RestartDeployment(ctx context.Context, egress *EgressPolicy, def Definition, deployment string) (RolloutRestartResult, error)
}

// JenkinsBuildProvider is an optional capability implemented by providers that
// can supply a controlled Jenkins build client.
type JenkinsBuildProvider interface {
	JenkinsForBuild(egress *EgressPolicy, def Definition) (*jenkins.Client, error)
}

// classifyProbeError maps a provider error into a safe, sanitized ProbeCode.
func classifyProbeError(ctx context.Context, err error) ProbeCode {
	if err == nil {
		return ProbeOK
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ProbeTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ProbeTimeout
	}
	switch {
	case errors.Is(err, ErrInput):
		return ProbeInvalidInput
	case errors.Is(err, ErrEgressDenied):
		return ProbeEgressDenied
	case errors.Is(err, ErrTLSError):
		return ProbeTLSError
	case errors.Is(err, ErrAuthFailed):
		return ProbeAuthFailed
	case errors.Is(err, ErrDenied):
		return ProbeScopeDenied
	default:
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "tls") || strings.Contains(msg, "x509") || strings.Contains(msg, "certificate") {
			return ProbeTLSError
		}
		return ProbeUnavailable
	}
}

func intPtr(v int) *int { return &v }
