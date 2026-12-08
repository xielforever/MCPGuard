package connectors_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/xielforever/MCPGuard/pkg/connectors"
)

type customProvider struct{}

type customConfig struct {
	Endpoint string `json:"endpoint"`
}

func (customProvider) Kind() connectors.Kind { return "custom_kv" }

func (customProvider) Descriptor() connectors.ProviderDescriptor {
	return connectors.ProviderDescriptor{
		Kind:  "custom_kv",
		Label: "Custom KV",
		ConfigFields: []connectors.FieldSpec{
			{Key: "endpoint", Label: "Endpoint", Type: "text", Required: true},
		},
		CredentialFields: []connectors.FieldSpec{
			{Key: "secret", Label: "Token", Type: "password", Required: true, Secret: true},
		},
		Tools: []connectors.ToolSpec{
			{
				Name:        "connector.custom_kv.ping",
				Description: "Ping custom kv backend",
				Operation:   "ping",
				ReadOnly:    true,
			},
		},
	}
}

func (customProvider) Validate(ctx context.Context, egress *connectors.EgressPolicy, rawConfig json.RawMessage, creds connectors.Credentials) (json.RawMessage, error) {
	var cfg customConfig
	if err := json.Unmarshal(rawConfig, &cfg); err != nil || cfg.Endpoint == "" || creds.Secret == "" {
		return nil, connectors.ErrInput
	}
	if _, err := egress.Resolve(ctx, cfg.Endpoint); err != nil {
		return nil, err
	}
	return json.Marshal(cfg)
}

func (customProvider) Probe(ctx context.Context, egress *connectors.EgressPolicy, def connectors.Definition) connectors.ProbeResult {
	var cfg customConfig
	if err := json.Unmarshal(def.RawConfig, &cfg); err != nil || cfg.Endpoint == "" {
		return connectors.ProbeResult{OK: false, Code: connectors.ProbeInvalidInput}
	}
	if _, err := egress.Resolve(ctx, cfg.Endpoint); err != nil {
		return connectors.ProbeResult{OK: false, Code: connectors.ProbeEgressDenied}
	}
	return connectors.ProbeResult{OK: true, Code: connectors.ProbeOK}
}

func (customProvider) Execute(ctx context.Context, egress *connectors.EgressPolicy, def connectors.Definition, operation string, rawArgs json.RawMessage) (any, error) {
	if operation != "ping" {
		return nil, connectors.ErrInput
	}
	return map[string]any{"pong": true, "id": def.ID}, nil
}

func TestPluggableProviderRegistryLifecycle(t *testing.T) {
	reg := connectors.DefaultRegistry()
	if len(reg.All()) != 5 {
		t.Fatalf("expected 5 built-in providers, got %d", len(reg.All()))
	}
	if err := reg.Register(customProvider{}); err != nil {
		t.Fatalf("failed to register custom provider: %v", err)
	}
	if err := reg.Register(customProvider{}); !errors.Is(err, connectors.ErrInput) {
		t.Fatalf("expected duplicate registration to fail with ErrInput, got %v", err)
	}

	policy, err := connectors.NewEgressPolicy("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	providers := connectors.NewProvidersWithRegistry(policy, reg)

	// Validate allowed endpoint
	norm, err := providers.ValidateRaw(context.Background(), "custom_kv", json.RawMessage(`{"endpoint":"127.0.0.1"}`), connectors.Credentials{Secret: "tok"})
	if err != nil {
		t.Fatalf("ValidateRaw failed: %v", err)
	}
	// Validate denied egress endpoint
	if _, err := providers.ValidateRaw(context.Background(), "custom_kv", json.RawMessage(`{"endpoint":"192.0.2.1"}`), connectors.Credentials{Secret: "tok"}); !errors.Is(err, connectors.ErrEgressDenied) || !errors.Is(err, connectors.ErrDenied) {
		t.Fatalf("expected ErrEgressDenied wrapping ErrDenied, got %v", err)
	}

	def := connectors.Definition{
		ID:        "conn-1",
		OrgID:     "org-1",
		Type:      "custom_kv",
		RawConfig: norm,
		Credentials: connectors.Credentials{
			Secret: "tok",
		},
	}
	// Verify RawConfig is omitted from JSON serialization
	encoded, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(encoded, &obj); err != nil {
		t.Fatal(err)
	}
	if len(obj) != 3 {
		t.Fatalf("Definition JSON leaked fields: %s", encoded)
	}

	probe := providers.ProbeDetail(context.Background(), def)
	if !probe.OK || probe.Code != connectors.ProbeOK {
		t.Fatalf("unexpected probe result: %+v", probe)
	}

	out, err := providers.Execute(context.Background(), def, "ping", nil)
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	m, ok := out.(map[string]any)
	if !ok || m["pong"] != true || m["id"] != "conn-1" {
		t.Fatalf("unexpected execute result: %#v", out)
	}
}

func TestBuiltinDescriptorsAndProbeDiagnostics(t *testing.T) {
	reg := connectors.DefaultRegistry()
	descs := reg.Descriptors()
	if len(descs) != 5 {
		t.Fatalf("expected 5 descriptors, got %d", len(descs))
	}
	toolCount := 0
	for _, d := range descs {
		if d.Kind == "" || d.Label == "" || len(d.ConfigFields) == 0 || len(d.CredentialFields) == 0 || len(d.Tools) == 0 {
			t.Fatalf("incomplete descriptor: %+v", d)
		}
		toolCount += len(d.Tools)
	}
	if toolCount != 16 {
		t.Fatalf("expected 16 provider-declared tools across 5 builtins, got %d", toolCount)
	}

	policy, err := connectors.NewEgressPolicy("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	providers := connectors.NewProviders(policy)
	res := providers.ProbeDetail(context.Background(), connectors.Definition{
		Type:        connectors.Redis,
		Config:      connectors.Config{Host: "192.0.2.1", Port: 6379, TLS: true, KeyPrefix: "orders:", ProbeKey: "orders:1"},
		Credentials: connectors.Credentials{Username: "r", Secret: "s"},
	})
	if res.OK || res.Code != connectors.ProbeEgressDenied {
		t.Fatalf("expected ProbeEgressDenied, got %+v", res)
	}
}
