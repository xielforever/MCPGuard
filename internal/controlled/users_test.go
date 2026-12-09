package controlled

import (
	"crypto/sha256"
	"strings"
	"testing"
)

func TestGenerateMCPTokenAndPasswordHash(t *testing.T) {
	tok, hash, err := generateMCPToken()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "mg_") || len(tok) < 40 {
		t.Fatalf("unexpected token format: %q", tok)
	}
	sum := sha256.Sum256([]byte(tok))
	if string(hash) != string(sum[:]) {
		t.Fatal("token hash mismatch")
	}

	if _, err := hashConsolePassword("short"); err == nil {
		t.Fatal("expected short password rejection")
	}
	encoded, err := hashConsolePassword("CorrectHorseBatteryStaple99!")
	if err != nil {
		t.Fatal(err)
	}
	if !verifyConsolePassword(encoded, "CorrectHorseBatteryStaple99!") {
		t.Fatal("valid password rejected")
	}
	if verifyConsolePassword(encoded, "WrongHorseBatteryStaple99!") {
		t.Fatal("invalid password accepted")
	}
	if verifyConsolePassword("not-a-valid-hash", "CorrectHorseBatteryStaple99!") {
		t.Fatal("malformed hash accepted")
	}
}

func TestConsoleUsernamePattern(t *testing.T) {
	for _, valid := range []string{"alice", "alice.ops", "ops-admin@corp.io", "u_01"} {
		if !consoleUsernamePattern.MatchString(valid) {
			t.Fatalf("expected valid username %q", valid)
		}
	}
	for _, invalid := range []string{"", "a", "-bad", "has space", "bad/slash", strings.Repeat("a", 65)} {
		if consoleUsernamePattern.MatchString(invalid) {
			t.Fatalf("expected invalid username %q", invalid)
		}
	}
}

func TestRevisionMatchesRequiresNonEmptyQuotedMatch(t *testing.T) {
	if revisionMatches("", 1) {
		t.Fatal("empty If-Match must not match")
	}
	if revisionMatches("1", 1) {
		t.Fatal("unquoted If-Match must not match")
	}
	if revisionMatches(`"2"`, 1) {
		t.Fatal("mismatched revision must not match")
	}
	if !revisionMatches(`"1"`, 1) {
		t.Fatal("exact quoted revision should match")
	}
}
