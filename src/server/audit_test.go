package server

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/logging"
)

func TestAuditHelpers(t *testing.T) {
	for input, want := range map[string]string{
		"192.0.2.45":                             "192.0.2.0",
		"2001:db8:abcd:1234:5678:9abc:def0:1234": "2001:db8:abcd::",
		"tor":                                    "tor",
	} {
		if got := anonymizedAuditIP(input); got != want {
			t.Errorf("anonymizedAuditIP(%q) = %q, want %q", input, got, want)
		}
	}
	if got := tokenPrefix("  abcdef012345 "); got != "abcdef01" {
		t.Fatalf("tokenPrefix() = %q", got)
	}
	auditRequest(httptest.NewRequest("GET", "/", nil), logging.AuditRecord{Event: "ignored"})

	dir := t.TempDir()
	enabled := true
	logger, err := logging.Open(logging.Config{Directory: dir, Logs: map[string]logging.KindConfig{logging.KindAudit: {Enabled: &enabled}, logging.KindSecurity: {Enabled: &enabled}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	request := httptest.NewRequest("DELETE", "/api/v1/server/preferences/tokens/primary", nil)
	request.RemoteAddr = "192.0.2.45:1234"
	request = request.WithContext(context.WithValue(request.Context(), requestLoggerContextKey{}, logger))
	auditOwnerRevocation(request, "owner-random-id", "0190f000-0000-7000-8000-000000000012", "qts_1234", "api", 3, 0)
	content, err := os.ReadFile(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	line := string(content)
	for _, expected := range []string{"token.revoked", "owner-random-id", "qts_1234", `"scope":"owner"`, `"tokens":3`, `"resources":0`, `"source":"api"`} {
		if !strings.Contains(line, expected) {
			t.Errorf("audit event missing %q: %s", expected, line)
		}
	}
	auditSecurityReport(request, "sec_1234567890abcdef", true, "high", "Login at person@example.test")
	security, err := os.ReadFile(filepath.Join(dir, "security.log"))
	if err != nil {
		t.Fatal(err)
	}
	securityLine := string(security)
	if !strings.Contains(securityLine, "security.report_received") || !strings.Contains(securityLine, "sec_1234567890abcdef") || !strings.Contains(securityLine, "notified=true") || strings.Contains(securityLine, "person@example.test") {
		t.Fatalf("security report event is incomplete or contains PII: %s", securityLine)
	}
}
