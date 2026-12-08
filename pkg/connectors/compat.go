package connectors

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ServerVersion holds parsed major.minor.patch numbers from a backend banner
// (e.g. "5.6.51", "8.0.36-0ubuntu0.22.04.1", "8.4.11").
type ServerVersion struct {
	Major int
	Minor int
	Patch int
}

// ParseServerVersion extracts major.minor.patch from a version string.
func ParseServerVersion(raw string) ServerVersion {
	raw = strings.TrimSpace(raw)
	if idx := strings.IndexAny(raw, "- "); idx >= 0 {
		raw = raw[:idx]
	}
	parts := strings.Split(raw, ".")
	var v ServerVersion
	if len(parts) > 0 {
		v.Major, _ = strconv.Atoi(parts[0])
	}
	if len(parts) > 1 {
		v.Minor, _ = strconv.Atoi(parts[1])
	}
	if len(parts) > 2 {
		v.Patch, _ = strconv.Atoi(parts[2])
	}
	return v
}

// AtLeast reports whether v is greater than or equal to major.minor.
func (v ServerVersion) AtLeast(major, minor int) bool {
	if v.Major != major {
		return v.Major > major
	}
	return v.Minor >= minor
}

// SupportsMySQLCTE reports whether the MySQL server version supports WITH CTEs (8.0+).
func (v ServerVersion) SupportsMySQLCTE() bool {
	return v.AtLeast(8, 0)
}

// SupportsMySQLReadOnlyTx reports whether START TRANSACTION READ ONLY is supported (5.6.5+).
func (v ServerVersion) SupportsMySQLReadOnlyTx() bool {
	if v.Major != 5 || v.Minor != 6 {
		return v.AtLeast(5, 6)
	}
	return v.Patch >= 5
}

type closerPgPool struct {
	pool *pgxpool.Pool
}

func (c *closerPgPool) Close() error {
	if c != nil && c.pool != nil {
		c.pool.Close()
	}
	return nil
}

type closerHTTPTransport struct {
	transport *http.Transport
}

func (c *closerHTTPTransport) Close() error {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
	return nil
}

type governorCtxKey struct{}

func withGovernor(ctx context.Context, gov *Governor) context.Context {
	if gov == nil {
		return ctx
	}
	return context.WithValue(ctx, governorCtxKey{}, gov)
}

func governorFromContext(ctx context.Context) *Governor {
	if ctx == nil {
		return nil
	}
	gov, _ := ctx.Value(governorCtxKey{}).(*Governor)
	return gov
}
