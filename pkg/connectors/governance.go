package connectors

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

var (
	ErrConnectorBusy = fmt.Errorf("%w: connector concurrency limit reached", ErrUnavailable)
	ErrCircuitOpen   = fmt.Errorf("%w: connector circuit breaker is open", ErrUnavailable)
)

type CircuitState string

const (
	CircuitClosed   CircuitState = "CLOSED"
	CircuitOpen     CircuitState = "OPEN"
	CircuitHalfOpen CircuitState = "HALF_OPEN"
)

// GovernanceConfig tunes per-connector concurrency limits and circuit breaking.
type GovernanceConfig struct {
	MaxConcurrentPerConnector int
	FailureThreshold          int
	OpenDuration              time.Duration
}

// DefaultGovernanceConfig returns conservative production defaults.
func DefaultGovernanceConfig() GovernanceConfig {
	return GovernanceConfig{
		MaxConcurrentPerConnector: 4,
		FailureThreshold:          5,
		OpenDuration:              30 * time.Second,
	}
}

// ConnectorMetrics is a sanitized runtime metrics snapshot for one connector.
type ConnectorMetrics struct {
	ConnectorID   string       `json:"connectorId"`
	Revision      int64        `json:"revision"`
	TotalCalls    int64        `json:"totalCalls"`
	Successes     int64        `json:"successes"`
	Failures      int64        `json:"failures"`
	Denied        int64        `json:"denied"`
	InFlight      int          `json:"inFlight"`
	CircuitState  CircuitState `json:"circuitState"`
	LastErrorCode ProbeCode    `json:"lastErrorCode,omitempty"`
}

type connectorState struct {
	revision            int64
	inFlight            int
	consecutiveFailures int
	openedAt            time.Time
	halfOpenProbe       bool
	totalCalls          int64
	successes           int64
	failures            int64
	denied              int64
	lastErrorCode       ProbeCode
	pooled              map[string]io.Closer
}

// Governor enforces per-connector concurrency limits, circuit breaking,
// versioned resource eviction, and sanitized runtime metrics.
type Governor struct {
	cfg    GovernanceConfig
	now    func() time.Time
	mu     sync.Mutex
	states map[string]*connectorState
}

func NewGovernor(cfg GovernanceConfig) *Governor {
	def := DefaultGovernanceConfig()
	if cfg.MaxConcurrentPerConnector <= 0 {
		cfg.MaxConcurrentPerConnector = def.MaxConcurrentPerConnector
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = def.FailureThreshold
	}
	if cfg.OpenDuration <= 0 {
		cfg.OpenDuration = def.OpenDuration
	}
	return &Governor{
		cfg:    cfg,
		now:    time.Now,
		states: make(map[string]*connectorState),
	}
}

func (g *Governor) stateLocked(id string, revision int64) (*connectorState, []io.Closer) {
	st, ok := g.states[id]
	if !ok {
		st = &connectorState{revision: revision, pooled: make(map[string]io.Closer)}
		g.states[id] = st
		return st, nil
	}
	if revision > 0 && st.revision != revision {
		var toClose []io.Closer
		for k, c := range st.pooled {
			toClose = append(toClose, c)
			delete(st.pooled, k)
		}
		st.revision = revision
		// Reset breaker on a new revision so a fixed config can recover immediately.
		st.consecutiveFailures = 0
		st.openedAt = time.Time{}
		st.halfOpenProbe = false
		return st, toClose
	}
	return st, nil
}

// Acquire checks the circuit breaker and per-connector concurrency limit.
// Callers MUST invoke the returned release function with the call error.
func (g *Governor) Acquire(ctx context.Context, connectorID string, revision int64) (func(error), error) {
	if g == nil || connectorID == "" {
		return func(error) {}, nil
	}
	g.mu.Lock()
	st, toClose := g.stateLocked(connectorID, revision)
	now := g.now()

	isHalfOpen := false
	if !st.openedAt.IsZero() {
		if now.Sub(st.openedAt) < g.cfg.OpenDuration {
			st.totalCalls++
			st.failures++
			st.lastErrorCode = ProbeUnavailable
			g.mu.Unlock()
			closeAll(toClose)
			return nil, ErrCircuitOpen
		}
		if st.halfOpenProbe {
			st.totalCalls++
			st.failures++
			st.lastErrorCode = ProbeUnavailable
			g.mu.Unlock()
			closeAll(toClose)
			return nil, ErrCircuitOpen
		}
		st.halfOpenProbe = true
		isHalfOpen = true
	}

	if st.inFlight >= g.cfg.MaxConcurrentPerConnector {
		if isHalfOpen {
			st.halfOpenProbe = false
		}
		st.totalCalls++
		st.failures++
		st.lastErrorCode = ProbeUnavailable
		g.mu.Unlock()
		closeAll(toClose)
		return nil, ErrConnectorBusy
	}

	st.inFlight++
	st.totalCalls++
	g.mu.Unlock()
	closeAll(toClose)

	var once sync.Once
	return func(callErr error) {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			cur, ok := g.states[connectorID]
			if !ok {
				return
			}
			if cur.inFlight > 0 {
				cur.inFlight--
			}
			if isHalfOpen {
				cur.halfOpenProbe = false
			}
			if callErr == nil {
				cur.successes++
				cur.consecutiveFailures = 0
				cur.openedAt = time.Time{}
				cur.lastErrorCode = ProbeOK
				return
			}
			code := classifyProbeError(ctx, callErr)
			cur.lastErrorCode = code
			if errors.Is(callErr, ErrDenied) || errors.Is(callErr, ErrInput) {
				cur.denied++
				return
			}
			cur.failures++
			cur.consecutiveFailures++
			if isHalfOpen || cur.consecutiveFailures >= g.cfg.FailureThreshold {
				cur.openedAt = g.now()
			}
		})
	}, nil
}

// GetOrPutResource retrieves or registers a version-bound reusable resource
// (such as a connection pool or transport) for (connectorID, revision).
func (g *Governor) GetOrPutResource(connectorID string, revision int64, key string, factory func() (io.Closer, error)) (io.Closer, error) {
	if g == nil || connectorID == "" {
		return factory()
	}
	g.mu.Lock()
	st, toClose := g.stateLocked(connectorID, revision)
	if existing, ok := st.pooled[key]; ok {
		g.mu.Unlock()
		closeAll(toClose)
		return existing, nil
	}
	g.mu.Unlock()
	closeAll(toClose)

	created, err := factory()
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	st, stale := g.stateLocked(connectorID, revision)
	if existing, ok := st.pooled[key]; ok {
		g.mu.Unlock()
		closeAll(stale)
		_ = created.Close()
		return existing, nil
	}
	st.pooled[key] = created
	g.mu.Unlock()
	closeAll(stale)
	return created, nil
}

// Evict immediately closes and removes all cached resources and breaker state
// for connectorID (e.g. when a connector is disabled or archived).
func (g *Governor) Evict(connectorID string) {
	if g == nil || connectorID == "" {
		return
	}
	g.mu.Lock()
	st, ok := g.states[connectorID]
	var toClose []io.Closer
	if ok {
		for _, c := range st.pooled {
			toClose = append(toClose, c)
		}
		delete(g.states, connectorID)
	}
	g.mu.Unlock()
	closeAll(toClose)
}

// Close evicts and closes all cached resources across all connectors.
func (g *Governor) Close() {
	if g == nil {
		return
	}
	g.mu.Lock()
	var toClose []io.Closer
	for id, st := range g.states {
		for _, c := range st.pooled {
			toClose = append(toClose, c)
		}
		delete(g.states, id)
	}
	g.mu.Unlock()
	closeAll(toClose)
}

// Metrics returns the sanitized runtime metrics for connectorID.
func (g *Governor) Metrics(connectorID string) (ConnectorMetrics, bool) {
	if g == nil {
		return ConnectorMetrics{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.states[connectorID]
	if !ok {
		return ConnectorMetrics{}, false
	}
	return g.snapshotLocked(connectorID, st), true
}

// AllMetrics returns sanitized runtime metrics for all tracked connectors.
func (g *Governor) AllMetrics() []ConnectorMetrics {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]ConnectorMetrics, 0, len(g.states))
	for id, st := range g.states {
		out = append(out, g.snapshotLocked(id, st))
	}
	return out
}

func (g *Governor) snapshotLocked(id string, st *connectorState) ConnectorMetrics {
	cState := CircuitClosed
	if !st.openedAt.IsZero() {
		if g.now().Sub(st.openedAt) < g.cfg.OpenDuration {
			cState = CircuitOpen
		} else {
			cState = CircuitHalfOpen
		}
	}
	return ConnectorMetrics{
		ConnectorID:   id,
		Revision:      st.revision,
		TotalCalls:    st.totalCalls,
		Successes:     st.successes,
		Failures:      st.failures,
		Denied:        st.denied,
		InFlight:      st.inFlight,
		CircuitState:  cState,
		LastErrorCode: st.lastErrorCode,
	}
}

func closeAll(closers []io.Closer) {
	for _, c := range closers {
		if c != nil {
			_ = c.Close()
		}
	}
}
