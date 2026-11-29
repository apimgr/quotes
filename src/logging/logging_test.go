package logging

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSuccessfulHealthSuppression(t *testing.T) {
	for _, path := range []string{"/server/healthz", "/api/v1/server/healthz", "/api/healthz", "/healthz"} {
		if !successfulHealth(AccessEvent{Method: "GET", Path: path, Status: 204}) {
			t.Errorf("expected %s to be suppressed", path)
		}
		if successfulHealth(AccessEvent{Method: "GET", Path: path, Status: 503}) {
			t.Errorf("expected failed %s to be logged", path)
		}
	}
	if successfulHealth(AccessEvent{Method: "HEAD", Path: "/healthz", Status: 200}) {
		t.Error("non-GET request should not be suppressed")
	}
}

func TestAuditAppendAndChain(t *testing.T) {
	dir := t.TempDir()
	logger, err := Open(Config{Directory: dir, Logs: map[string]KindConfig{KindAudit: {Enabled: boolPointer(true)}}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := logger.Audit(AuditRecord{Event: "server.started", Category: "server", Severity: "info", Actor: Actor{Type: "system"}, Result: "success"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d audit lines", len(lines))
	}
	var first, second AuditRecord
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if first.Prev != zeroHash || second.Prev != hashLine(lines[0]) {
		t.Fatalf("audit chain did not link exact lines")
	}
	if !regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`).MatchString(first.ID) {
		t.Fatalf("invalid ULID %q", first.ID)
	}
	info, err := os.Stat(filepath.Join(dir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("audit mode = %o, want 640", info.Mode().Perm())
	}
	anchor, err := os.Stat(filepath.Join(dir, "audit.anchor"))
	if err == nil {
		t.Fatalf("unexpected anchor before rotation: %v", anchor)
	}
}

func TestAuditMirrorRunsAfterAppendWithAuditID(t *testing.T) {
	auditMirrorState.Lock()
	auditMirrorState.write = nil
	auditMirrorState.pending = nil
	auditMirrorState.buffer = false
	auditMirrorState.Unlock()
	t.Cleanup(func() {
		auditMirrorState.Lock()
		auditMirrorState.write = nil
		auditMirrorState.pending = nil
		auditMirrorState.buffer = false
		auditMirrorState.Unlock()
	})
	dir := t.TempDir()
	logger, err := Open(Config{Directory: dir, Logs: map[string]KindConfig{KindAudit: {Enabled: boolPointer(true)}}})
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	var mirrored AuditRecord
	if err := SetAuditMirror(func(record AuditRecord) error {
		if _, err := os.Stat(filepath.Join(dir, "audit.log")); err != nil {
			return err
		}
		mirrored = record
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := logger.Audit(AuditRecord{Event: "server.started", Category: "server", Severity: "info", Actor: Actor{Type: "system"}, Result: "success"}); err != nil {
		t.Fatal(err)
	}
	if mirrored.ID == "" || mirrored.Details["audit_id"] != mirrored.ID {
		t.Fatalf("mirror lacks matching audit ID: %#v", mirrored)
	}
}

func TestAuditMasking(t *testing.T) {
	got := sanitizeMap(map[string]any{"email": "person@example.org", "api_token": "secret-value"}, true)
	if got["email"] != "***@example.org" || got["api_token"] != "[REDACTED]" {
		t.Fatalf("unexpected masking: %#v", got)
	}
}

func boolPointer(value bool) *bool { return &value }
