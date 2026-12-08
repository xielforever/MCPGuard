package connectors

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestKubernetesExpandedReadTools(t *testing.T) {
	providers := testProviders(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/namespaces/orders/pods":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"PodList","metadata":{},"items":[
				{"metadata":{"name":"orders-api-1","namespace":"orders"},"spec":{"nodeName":"node-a"},
				 "status":{"phase":"Running","containerStatuses":[{"ready":true,"restartCount":2}]}}]}`)
		case "/api/v1/namespaces/orders/events":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"EventList","metadata":{},"items":[
				{"metadata":{"name":"ev-1","namespace":"orders"},"type":"Warning","reason":"BackOff",
				 "message":"restarting failed container","count":3,"involvedObject":{"kind":"Pod","name":"orders-api-1"}}]}`)
		case "/api/v1/namespaces/orders/pods/orders-api-1/log":
			if r.URL.Query().Get("tailLines") != "20" || r.URL.Query().Get("container") != "app" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, "line1\nline2\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	def := Definition{
		ID:          "k8s-1",
		Revision:    1,
		Type:        Kubernetes,
		Config:      Config{BaseURL: upstream.URL, Namespace: "orders"},
		Credentials: Credentials{Secret: "fixture-token"},
	}
	ctx := context.Background()

	// 1. list_pods
	podsAny, err := providers.Read(ctx, def, ListPods, ReadInput{})
	if err != nil {
		t.Fatalf("ListPods failed: %v", err)
	}
	pods := podsAny.(ListPodsResult)
	if len(pods.Pods) != 1 || pods.Pods[0].Name != "orders-api-1" || !pods.Pods[0].Ready || pods.Pods[0].Restarts != 2 {
		t.Fatalf("unexpected pods result: %+v", pods)
	}

	// 2. get_events
	eventsAny, err := providers.Read(ctx, def, GetEvents, ReadInput{})
	if err != nil {
		t.Fatalf("GetEvents failed: %v", err)
	}
	ev := eventsAny.(GetEventsResult)
	if len(ev.Events) != 1 || ev.Events[0].Reason != "BackOff" || ev.Events[0].Count != 3 {
		t.Fatalf("unexpected events result: %+v", ev)
	}

	// 3. get_pod_logs
	logsAny, err := providers.Read(ctx, def, GetPodLogs, ReadInput{Pod: "orders-api-1", Container: "app", TailLines: 20})
	if err != nil {
		t.Fatalf("GetPodLogs failed: %v", err)
	}
	logs := logsAny.(PodLogsResult)
	if !strings.Contains(logs.Logs, "line2") || logs.Truncated {
		t.Fatalf("unexpected logs result: %+v", logs)
	}

	// 4. Reject invalid pod name / oversized tailLines
	if _, err := providers.Read(ctx, def, GetPodLogs, ReadInput{Pod: "../other"}); !errors.Is(err, ErrInput) {
		t.Fatalf("expected path traversal pod name to be rejected, got %v", err)
	}
	if _, err := providers.Read(ctx, def, GetPodLogs, ReadInput{Pod: "orders-api-1", TailLines: 999}); !errors.Is(err, ErrInput) {
		t.Fatalf("expected oversized tailLines to be rejected, got %v", err)
	}
}

func TestRedisExpandedScopeChecks(t *testing.T) {
	providers := testProviders(t)
	def := Definition{
		ID:          "redis-1",
		Revision:    1,
		Type:        Redis,
		Config:      Config{Host: "192.0.2.1", Port: 6379, TLS: true, KeyPrefix: "orders:"},
		Credentials: Credentials{Username: "reader", Secret: "secret"},
	}
	ctx := context.Background()
	if _, err := providers.Read(ctx, def, KeyType, ReadInput{Key: "shipping:1"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected out-of-prefix KeyType to be denied before dialing, got %v", err)
	}
	if _, err := providers.Read(ctx, def, KeyTTL, ReadInput{Key: "shipping:1"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected out-of-prefix KeyTTL to be denied before dialing, got %v", err)
	}
	if _, err := providers.Read(ctx, def, ScanKeys, ReadInput{Pattern: "shipping:*"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("expected out-of-prefix ScanKeys to be denied before dialing, got %v", err)
	}
	if _, err := providers.Read(ctx, def, ScanKeys, ReadInput{Pattern: "orders:*", Count: 500}); !errors.Is(err, ErrInput) {
		t.Fatalf("expected oversized ScanKeys count to fail input check, got %v", err)
	}
}
