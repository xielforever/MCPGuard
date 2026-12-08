package connectors

import (
	"regexp"
	"strings"
)

const (
	MaxReadOnlySQLBytes   = 2048
	MaxReadOnlyQueryRows  = 100
	DefaultQueryRows      = 50
	MaxReadOnlyQueryBytes = 32 << 10
)

var (
	forbiddenSQLKeywords = regexp.MustCompile(`(?i)\b(insert|update|delete|drop|alter|create|truncate|grant|revoke|copy|execute|exec|call|lock|unlock|set|reset|do|merge|replace|load|outfile|dumpfile|into)\b`)
	sqlStringLiteral     = regexp.MustCompile(`'([^']|'')*'`)
)

// validateReadOnlySQL enforces that query is a single read-only SELECT/WITH
// statement with no comments, semicolons, or write/DDL/admin keywords.
func validateReadOnlySQL(query string) (string, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" || len(trimmed) > MaxReadOnlySQLBytes || !validText(trimmed, MaxReadOnlySQLBytes) {
		return "", ErrInput
	}
	// Strip a single optional trailing semicolon, then reject any remaining semicolon.
	trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	if trimmed == "" || strings.Contains(trimmed, ";") {
		return "", ErrInput
	}
	if strings.Contains(trimmed, "--") || strings.Contains(trimmed, "/*") || strings.Contains(trimmed, "*/") || strings.Contains(trimmed, "#") {
		return "", ErrInput
	}
	// Strip string literals before keyword checks to avoid false positives on data values.
	scrubbed := sqlStringLiteral.ReplaceAllString(trimmed, "''")
	upper := strings.ToUpper(scrubbed)
	if !strings.HasPrefix(upper, "SELECT ") && !strings.HasPrefix(upper, "SELECT\t") && !strings.HasPrefix(upper, "SELECT\n") &&
		!strings.HasPrefix(upper, "WITH ") && !strings.HasPrefix(upper, "WITH\t") && !strings.HasPrefix(upper, "WITH\n") {
		return "", ErrDenied
	}
	if forbiddenSQLKeywords.MatchString(scrubbed) {
		return "", ErrDenied
	}
	return trimmed, nil
}
