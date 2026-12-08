package connectors

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestMySQLVersionCompatibilityMatrix(t *testing.T) {
	cases := []struct {
		raw        string
		cte        bool
		readOnlyTx bool
	}{
		{"5.6.4", false, false},
		{"5.6.5", false, true},
		{"5.6.51-log", false, true},
		{"5.7.44", false, true},
		{"8.0.36-0ubuntu0.22.04.1", true, true},
		{"8.4.11", true, true},
	}
	for _, tc := range cases {
		v := ParseServerVersion(tc.raw)
		if v.SupportsMySQLCTE() != tc.cte {
			t.Fatalf("version %q: SupportsMySQLCTE=%v, want %v", tc.raw, v.SupportsMySQLCTE(), tc.cte)
		}
		if v.SupportsMySQLReadOnlyTx() != tc.readOnlyTx {
			t.Fatalf("version %q: SupportsMySQLReadOnlyTx=%v, want %v", tc.raw, v.SupportsMySQLReadOnlyTx(), tc.readOnlyTx)
		}
	}
}

func TestRedis5LegacyAuthCompatibility(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Simulated Redis 5.x server: rejects 2-arg AUTH, accepts 1-arg AUTH.
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					header, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(header, "*") {
						return
					}
					argc, _ := strconv.Atoi(strings.TrimSpace(header[1:]))
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						lenLine, err := r.ReadString('\n')
						if err != nil {
							return
						}
						n, _ := strconv.Atoi(strings.TrimSpace(lenLine[1:]))
						buf := make([]byte, n+2)
						if _, err := io.ReadFull(r, buf); err != nil {
							return
						}
						args = append(args, string(buf[:n]))
					}
					if len(args) == 0 {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "AUTH":
						if len(args) == 3 {
							_, _ = c.Write([]byte("-ERR wrong number of arguments for 'auth' command\r\n"))
						} else if len(args) == 2 && args[1] == "legacy-pass" {
							_, _ = c.Write([]byte("+OK\r\n"))
						} else {
							_, _ = c.Write([]byte("-WRONGPASS invalid password\r\n"))
						}
					case "TYPE":
						_, _ = c.Write([]byte("+string\r\n"))
					case "TTL":
						_, _ = c.Write([]byte(":120\r\n"))
					}
				}
			}(conn)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	providers := testProviders(t)
	ctx := context.Background()

	// 1. Validate accepts empty username for Redis 5.x password-only mode
	if _, err := providers.Validate(ctx, Redis, Config{
		Host: host, Port: port, TLS: false, KeyPrefix: "orders:", ProbeKey: "orders:1",
	}, Credentials{Username: "", Secret: "legacy-pass"}); err != nil {
		t.Fatalf("Validate rejected empty Redis username for 5.x compat: %v", err)
	}

	// 2. Empty username -> direct 1-arg AUTH
	defEmpty := Definition{
		ID: "r5-empty", Revision: 1, Type: Redis,
		Config:      Config{Host: host, Port: port, TLS: false, KeyPrefix: "orders:"},
		Credentials: Credentials{Username: "", Secret: "legacy-pass"},
	}
	resType, err := providers.Read(ctx, defEmpty, KeyType, ReadInput{Key: "orders:1"})
	if err != nil || resType.(KeyTypeResult).Type != "string" {
		t.Fatalf("Redis 5.x empty-user TYPE failed: %+v err=%v", resType, err)
	}

	// 3. Username "default" -> 2-arg AUTH rejected by Redis 5.x, falls back to 1-arg AUTH
	defDefault := Definition{
		ID: "r5-default", Revision: 1, Type: Redis,
		Config:      Config{Host: host, Port: port, TLS: false, KeyPrefix: "orders:"},
		Credentials: Credentials{Username: "default", Secret: "legacy-pass"},
	}
	resTTL, err := providers.Read(ctx, defDefault, KeyTTL, ReadInput{Key: "orders:1"})
	if err != nil || resTTL.(KeyTTLResult).TTLSeconds != 120 {
		t.Fatalf("Redis 5.x default-user fallback TTL failed: %+v err=%v", resTTL, err)
	}
}

func TestKubernetesRolloutRestartControlledCapability(t *testing.T) {
	providers := testProviders(t)
	var patched bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch &&
			r.URL.Path == "/apis/apps/v1/namespaces/orders/deployments/orders-api" &&
			r.Header.Get("Content-Type") == "application/strategic-merge-patch+json" &&
			r.Header.Get("Authorization") == "Bearer k8s-tok" {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "kubectl.kubernetes.io/restartedAt") {
				patched = true
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{}`)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()

	ctx := context.Background()
	// Default read-only K8s connector must deny restarts
	roDef := Definition{
		ID: "k8s-ro", Revision: 1, Type: Kubernetes,
		Config:      Config{BaseURL: upstream.URL, Namespace: "orders", AllowRestarts: false},
		Credentials: Credentials{Secret: "k8s-tok"},
	}
	if _, err := providers.RestartKubernetesDeployment(ctx, roDef, "orders-api"); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected read-only K8s connector to deny restart, got %v", err)
	}

	// Restart-enabled K8s connector executes strategic merge patch
	rwDef := roDef
	rwDef.ID = "k8s-rw"
	rwDef.Config.AllowRestarts = true
	res, err := providers.RestartKubernetesDeployment(ctx, rwDef, "orders-api")
	if err != nil || !patched || res.Deployment != "orders-api" || res.Namespace != "orders" || res.RestartedAt == "" {
		t.Fatalf("RestartKubernetesDeployment failed: res=%+v patched=%v err=%v", res, patched, err)
	}
}
