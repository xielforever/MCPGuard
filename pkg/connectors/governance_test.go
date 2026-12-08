package connectors

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeCloser struct {
	closed atomic.Bool
}

func (f *fakeCloser) Close() error {
	f.closed.Store(true)
	return nil
}

func TestGovernorConcurrencyCircuitAndVersionEviction(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	gov := NewGovernor(GovernanceConfig{
		MaxConcurrentPerConnector: 2,
		FailureThreshold:          2,
		OpenDuration:              10 * time.Second,
	})
	gov.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	ctx := context.Background()

	// 1. Concurrency limit per connector (max 2)
	rel1, err := gov.Acquire(ctx, "c1", 1)
	if err != nil {
		t.Fatal(err)
	}
	rel2, err := gov.Acquire(ctx, "c1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gov.Acquire(ctx, "c1", 1); !errors.Is(err, ErrConnectorBusy) {
		t.Fatalf("expected ErrConnectorBusy, got %v", err)
	}
	// Another connector is unaffected
	relOther, err := gov.Acquire(ctx, "c2", 1)
	if err != nil {
		t.Fatalf("other connector should not be blocked: %v", err)
	}
	relOther(nil)
	rel1(nil)
	rel2(nil)

	// 2. Denied / Input errors do NOT trip the circuit breaker
	for i := 0; i < 4; i++ {
		rel, err := gov.Acquire(ctx, "c1", 1)
		if err != nil {
			t.Fatalf("unexpected breaker trip on denied error: %v", err)
		}
		rel(ErrDenied)
	}

	// 3. Consecutive availability failures trip the breaker
	for i := 0; i < 2; i++ {
		rel, err := gov.Acquire(ctx, "c1", 1)
		if err != nil {
			t.Fatal(err)
		}
		rel(ErrUnavailable)
	}
	if _, err := gov.Acquire(ctx, "c1", 1); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen, got %v", err)
	}
	m, ok := gov.Metrics("c1")
	if !ok || m.CircuitState != CircuitOpen {
		t.Fatalf("expected CircuitOpen metrics, got %+v", m)
	}

	// 4. Half-open probe recovers after OpenDuration
	mu.Lock()
	now = now.Add(11 * time.Second)
	mu.Unlock()
	relProbe, err := gov.Acquire(ctx, "c1", 1)
	if err != nil {
		t.Fatalf("expected half-open probe to be allowed, got %v", err)
	}
	// Second concurrent call during half-open must be rejected
	if _, err := gov.Acquire(ctx, "c1", 1); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected second half-open call to be rejected, got %v", err)
	}
	relProbe(nil)
	m, _ = gov.Metrics("c1")
	if m.CircuitState != CircuitClosed {
		t.Fatalf("expected CircuitClosed after successful probe, got %+v", m)
	}

	// 5. Versioned resource caching and automatic eviction on revision bump & Evict()
	res1 := &fakeCloser{}
	got, err := gov.GetOrPutResource("c1", 1, "pool", func() (io.Closer, error) { return res1, nil })
	if err != nil || got != res1 {
		t.Fatalf("unexpected pooled resource: %v %v", got, err)
	}
	// Revision bump evicts & closes res1
	res2 := &fakeCloser{}
	got2, err := gov.GetOrPutResource("c1", 2, "pool", func() (io.Closer, error) { return res2, nil })
	if err != nil || got2 != res2 || !res1.closed.Load() {
		t.Fatalf("expected old revision resource to be closed and replaced, closed=%v", res1.closed.Load())
	}
	gov.Evict("c1")
	if !res2.closed.Load() {
		t.Fatal("expected Evict to close active pooled resource")
	}
}

func TestValidateReadOnlySQL(t *testing.T) {
	good := []string{
		"SELECT id, name FROM orders WHERE status = 'delete'",
		"  WITH recent AS (SELECT id FROM orders) SELECT * FROM recent; ",
	}
	for _, q := range good {
		if _, err := validateReadOnlySQL(q); err != nil {
			t.Fatalf("expected query %q to be allowed, got %v", q, err)
		}
	}
	bad := []string{
		"",
		"DELETE FROM orders",
		"UPDATE orders SET status='x'",
		"SELECT 1; DROP TABLE orders",
		"SELECT * FROM orders -- comment",
		"SELECT * FROM orders /* block */",
		"SELECT * INTO OUTFILE '/tmp/x' FROM orders",
		"INSERT INTO orders VALUES (1)",
	}
	for _, q := range bad {
		if _, err := validateReadOnlySQL(q); err == nil {
			t.Fatalf("expected query %q to be rejected", q)
		}
	}
}

func TestGovernorCloseEvictsAllResources(t *testing.T) {
	gov := NewGovernor(GovernanceConfig{})
	c1, c2 := &fakeCloser{}, &fakeCloser{}
	if _, err := gov.GetOrPutResource("conn-a", 1, "pool", func() (io.Closer, error) { return c1, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := gov.GetOrPutResource("conn-b", 1, "pool", func() (io.Closer, error) { return c2, nil }); err != nil {
		t.Fatal(err)
	}
	gov.Close()
	if !c1.closed.Load() || !c2.closed.Load() {
		t.Fatalf("expected all pooled resources closed on Governor.Close, got c1=%v c2=%v", c1.closed.Load(), c2.closed.Load())
	}
	if len(gov.AllMetrics()) != 0 {
		t.Fatalf("expected empty metrics after Close, got %+v", gov.AllMetrics())
	}
}
