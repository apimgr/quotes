package vulndb

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testOCIPuller struct {
	data  []byte
	calls int
	err   error
}

func (p *testOCIPuller) PullLayer(_ context.Context, _, mediaType string) (io.ReadCloser, error) {
	p.calls++
	if mediaType != TrivyLayerMediaType {
		return nil, errors.New("unexpected media type")
	}
	if p.err != nil {
		return nil, p.err
	}
	return io.NopCloser(bytes.NewReader(p.data)), nil
}

func makeTrivyLayer(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	writer := tar.NewWriter(zipper)
	for name, data := range files {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	return compressed.Bytes()
}

func TestUpdateTrivyInstallsFreshDatabaseAndSkipsFreshPull(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	puller := &testOCIPuller{data: makeTrivyLayer(t, map[string][]byte{
		"metadata.json": []byte(`{"NextUpdate":"2026-12-01T12:00:00Z"}`),
		"trivy.db":      []byte("database bytes"),
	})}
	manager, err := New(Config{Directory: t.TempDir(), Trivy: TrivyConfig{Enabled: true, Source: "ghcr.io/aquasecurity/trivy-db:2"}, OCIPuller: puller, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if err := manager.UpdateTrivy(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(manager.trivyDirectory(), "trivy.db"))
	if err != nil || string(data) != "database bytes" {
		t.Fatalf("installed Trivy database = %q, %v", data, err)
	}
	if checks := manager.Health(now); len(checks) != 2 || checks[1].Name != "trivy_db" || checks[1].Status != "ok" {
		t.Fatalf("health checks = %+v", checks)
	}
	if err := manager.UpdateTrivy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if puller.calls != 1 {
		t.Fatalf("fresh Trivy database was pulled %d times", puller.calls)
	}
}

func TestUpdateTrivyRejectsUnsafeOrIncompleteLayers(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	for _, files := range []map[string][]byte{
		{"../trivy.db": []byte("bad"), "metadata.json": []byte(`{"NextUpdate":"2026-12-01T12:00:00Z"}`)},
		{"trivy.db": []byte("database bytes"), "metadata.json": []byte(`{"NextUpdate":"not-a-date"}`)},
	} {
		puller := &testOCIPuller{data: makeTrivyLayer(t, files)}
		manager, err := New(Config{Directory: t.TempDir(), Trivy: TrivyConfig{Enabled: true, Source: "ghcr.io/aquasecurity/trivy-db:2"}, OCIPuller: puller, Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		if err := manager.UpdateTrivy(context.Background()); err == nil {
			t.Fatal("unsafe or invalid Trivy layer was accepted")
		}
		_ = manager.Close()
	}
}

func TestParseNextUpdateAndFreshnessStatuses(t *testing.T) {
	if _, err := parseNextUpdate(nil); err == nil {
		t.Fatal("missing NextUpdate was accepted")
	}
	if _, err := parseNextUpdate([]byte(`"tomorrow"`)); err == nil {
		t.Fatal("invalid NextUpdate was accepted")
	}
	now := time.Now().UTC()
	directory := t.TempDir()
	manager, err := New(Config{Directory: directory, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if check := manager.freshnessCheck("cve_nvd", filepath.Join(directory, "missing"), now); check.Status != "error" {
		t.Fatalf("missing database status = %+v", check)
	}
	if err := os.MkdirAll(filepath.Join(directory, "cve"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "cve", ".last_updated"), []byte(now.Add(-FreshnessWindow-time.Hour).Format(time.RFC3339)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "cve", "nvd.json"), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if check := manager.freshnessCheck("cve_nvd", filepath.Join(directory, "cve"), now); check.Status != "degraded" {
		t.Fatalf("stale database status = %+v", check)
	}
}
