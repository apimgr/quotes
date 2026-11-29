package vulndb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateNVDInstallsValidatedRecords(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("resultsPerPage") == "" {
			t.Errorf("unexpected NVD request: %s %s", r.Method, r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resultsPerPage":2000,"startIndex":0,"totalResults":1,"vulnerabilities":[{"cve":{"id":"CVE-2026-12345","descriptions":[]}}]}`))
	}))
	defer server.Close()
	manager, err := New(Config{Directory: t.TempDir(), NVDSource: server.URL, HTTPClient: server.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if err := manager.UpdateNVD(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(manager.nvdDirectory(), "nvd.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ID != "CVE-2026-12345" {
		t.Fatalf("installed records = %#v", records)
	}
	checks := manager.Health(now)
	if len(checks) != 1 || checks[0].Name != "cve_nvd" || checks[0].Status != "ok" {
		t.Fatalf("health = %#v, want fresh NVD database", checks)
	}
}

func TestNewRejectsInsecureNVDSource(t *testing.T) {
	if _, err := New(Config{Directory: t.TempDir(), NVDSource: "http://example.test/nvd"}); err == nil {
		t.Fatal("New accepted an insecure NVD source")
	}
}

func TestUpdateNVDMergesIncrementalRecords(t *testing.T) {
	since := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	now := since.Add(time.Hour)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("lastModStartDate") == "" || r.URL.Query().Get("lastModEndDate") == "" {
			t.Errorf("incremental date range was not requested: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resultsPerPage":2000,"startIndex":0,"totalResults":1,"vulnerabilities":[{"cve":{"id":"CVE-2026-54321"}}]}`))
	}))
	defer server.Close()
	directory := t.TempDir()
	manager, err := New(Config{Directory: directory, NVDSource: server.URL, HTTPClient: server.Client(), Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if err := os.MkdirAll(manager.nvdDirectory(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.nvdFile(), []byte(`[{"id":"CVE-2026-12345"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manager.nvdTimestamp(), []byte(since.Format(time.RFC3339)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := manager.UpdateNVD(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(manager.nvdFile())
	if err != nil {
		t.Fatal(err)
	}
	var records []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].ID != "CVE-2026-12345" || records[1].ID != "CVE-2026-54321" {
		t.Fatalf("merged records = %+v", records)
	}
}

func TestUpdateNVDDefersRateLimitedResponses(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	defer server.Close()
	manager, err := New(Config{Directory: t.TempDir(), NVDSource: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if err := manager.UpdateNVD(context.Background()); !errors.Is(err, ErrDeferred) {
		t.Fatalf("rate-limited update error = %v, want ErrDeferred", err)
	}
	if _, err := os.Stat(manager.nvdFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rate-limited response installed data: %v", err)
	}
}
