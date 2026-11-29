package securitypgp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNormalizeKeyserverHost(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
		valid bool
	}{
		{input: " keys.openpgp.org ", want: "keys.openpgp.org", valid: true},
		{input: "KEYSERVER.EXAMPLE.TEST", want: "keyserver.example.test", valid: true},
		{input: "localhost"},
		{input: "127.0.0.1"},
		{input: "https://keys.example.test"},
		{input: "bad..example.test"},
		{input: "user@keys.example.test"},
	} {
		got, err := normalizeKeyserverHost(test.input)
		if test.valid && (err != nil || got != test.want) {
			t.Errorf("normalizeKeyserverHost(%q) = %q, %v; want %q", test.input, got, err, test.want)
		}
		if !test.valid && err == nil {
			t.Errorf("normalizeKeyserverHost(%q) unexpectedly accepted as %q", test.input, got)
		}
	}
}

func TestKeyserverResultAndErrorSanitization(t *testing.T) {
	now := time.Now().UTC()
	state := keyserverState{Status: "pending", Attempts: 2, NextAttempt: now.Add(time.Minute), LastError: "temporary"}
	result := resultFor("keys.example.test", "ABCDEF", state)
	if result.Host != "keys.example.test" || result.Fingerprint != "ABCDEF" || result.Status != "pending" || result.Attempts != 2 || result.Error != "temporary" || !result.NextAttempt.Equal(state.NextAttempt) {
		t.Fatalf("keyserver result = %#v", result)
	}
	if safePublishError(nil) != "" || safePublishError(errors.New("\x00 unavailable\n")) != "unavailable" {
		t.Fatal("keyserver error sanitization failed")
	}
}

func TestApplyPublishResultAndRetrySchedule(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	pending := applyPublishResult(keyserverState{}, PublishResult{Host: "keys.example.test", Error: "temporary network error"}, now)
	if pending.Status != "pending" || pending.Attempts != 1 || !pending.NextAttempt.Equal(now.Add(time.Minute)) {
		t.Fatalf("first retry state = %+v", pending)
	}
	published := applyPublishResult(pending, PublishResult{Host: "keys.example.test", Status: "published"}, now.Add(time.Minute))
	if published.Status != "published" || published.PublishedAt.IsZero() || !published.NextAttempt.IsZero() {
		t.Fatalf("published state = %+v", published)
	}
	if !isFinalPublishError("keyserver returned HTTP 400") || isFinalPublishError("keyserver returned HTTP 429") || isFinalPublishError("connection refused") {
		t.Fatal("final error classification does not preserve retryable network and 429 errors")
	}
	final := applyPublishResult(keyserverState{Attempts: keyserverMaxAttempts - 1}, PublishResult{Host: "keys.example.test", Error: "temporary error"}, now)
	if final.Status != "failed_final" || !final.NextAttempt.IsZero() {
		t.Fatalf("attempt limit state = %+v", final)
	}
	if got := keyserverRetryDelay(1); got != time.Minute {
		t.Fatalf("first retry delay = %s", got)
	}
	if got := keyserverRetryDelay(3); got != 4*time.Minute {
		t.Fatalf("third retry delay = %s", got)
	}
	if got := keyserverRetryDelay(20); got != 6*time.Hour {
		t.Fatalf("capped retry delay = %s", got)
	}
}

func TestKeyserverStateIsAtomicAndRejectsUnsafeFiles(t *testing.T) {
	directory := t.TempDir()
	manager, err := New(directory, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	state := keyserverStateFile{Version: 1}
	state.set("ABCD", "keys.example.test", keyserverState{Status: "published", Attempts: 1})
	if err := manager.writeKeyserverState(state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(directory, keyserverStateFilename))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("state file mode = %04o, want 0600", info.Mode().Perm())
	}
	loaded, err := manager.readKeyserverState()
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Keyservers["ABCD"]["keys.example.test"]; got.Status != "published" || got.Attempts != 1 {
		t.Fatalf("loaded state = %+v", got)
	}
	path := filepath.Join(directory, keyserverStateFilename)
	if err := os.WriteFile(path, []byte("not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.readKeyserverState(); err == nil {
		t.Fatal("invalid state JSON was accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(directory, "missing"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.readKeyserverState(); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink state error = %v, want unsafe-file error", err)
	}
}

func TestKeyserverStateRejectsUnsupportedAndOversizedFiles(t *testing.T) {
	manager, err := New(t.TempDir(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(manager.directory, keyserverStateFilename)
	for _, data := range [][]byte{
		[]byte(`{"version":2,"keyservers":{}}`),
		[]byte(fmt.Sprintf(`{"padding":"%s"}`, strings.Repeat("x", keyserverMaxStateBytes))),
	} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.readKeyserverState(); err == nil {
			t.Fatal("unsupported or oversized keyserver state was accepted")
		}
	}
}

func TestRetryKeyserversWithoutKeyAndNilManagers(t *testing.T) {
	manager, err := New(t.TempDir(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	results, err := manager.RetryKeyservers(context.Background(), []string{"keys.example.test"})
	if err != nil || len(results) != 0 {
		t.Fatalf("retry without a key = (%+v, %v), want no results", results, err)
	}
	if _, err := (*Manager)(nil).PublishToKeyservers(context.Background(), nil); err == nil {
		t.Fatal("nil manager accepted a publish request")
	}
	if _, err := (*Manager)(nil).RetryKeyservers(context.Background(), nil); err == nil {
		t.Fatal("nil manager accepted a retry request")
	}
}
