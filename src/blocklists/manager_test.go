package blocklists

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseEntriesCanonicalizesAndSkipsInvalidInputs(t *testing.T) {
	entries, skipped, err := ParseEntries(IP, strings.NewReader("# comment\n192.0.2.9\n192.0.2.0/24\nnot-an-ip\n10.0.0.0/8\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 2 {
		t.Fatalf("skipped = %d, want 2", skipped)
	}
	if len(entries) != 2 || entries[0] != "192.0.2.0/24" || entries[1] != "192.0.2.9/32" {
		t.Fatalf("entries = %#v, want sorted canonical prefixes", entries)
	}
}

func TestUpdateSourceRetainsLastGoodEntriesAndLoadsPersistedState(t *testing.T) {
	response := http.StatusOK
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if response != http.StatusOK {
			http.Error(w, "unavailable", response)
			return
		}
		_, _ = fmt.Fprintln(w, "192.0.2.10\ninvalid-address")
	}))
	defer server.Close()
	directory := t.TempDir()
	manager, err := Open(directory, nil, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	source := Source{ID: "test_source", Type: IP, URL: server.URL, Enabled: true}
	result := manager.updateSource(context.Background(), source)
	if result.Err != nil || !result.Updated || result.Entries != 1 || result.Skipped != 1 {
		t.Fatalf("successful update = %+v", result)
	}
	if id, matched := manager.MatchIP(netip.MustParseAddr("192.0.2.10")); !matched || id != source.ID {
		t.Fatalf("loaded IP match = (%q,%t)", id, matched)
	}
	response = http.StatusServiceUnavailable
	failed := manager.updateSource(context.Background(), source)
	if failed.Err == nil || failed.Updated {
		t.Fatalf("failed update result = %+v", failed)
	}
	if _, matched := manager.MatchIP(netip.MustParseAddr("192.0.2.10")); !matched {
		t.Fatal("failed update discarded the last-good in-memory list")
	}
	cfg := Config{Enabled: true, ExtraSources: []Source{source}}
	reloaded, err := Open(directory, nil, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := reloaded.Load(cfg); err != nil {
		t.Fatal(err)
	}
	if _, matched := reloaded.MatchIP(netip.MustParseAddr("192.0.2.10")); !matched {
		t.Fatal("persisted list was not loaded")
	}
	checks := reloaded.HealthForSources(cfg, time.Now().UTC())
	if len(checks) != 2 || checks[0].Status != "degraded" || checks[1].Status != "ok" {
		t.Fatalf("source health checks = %+v", checks)
	}
	if _, err := configuredSources(Config{ExtraSources: []Source{{ID: "bad/id", Type: IP, URL: server.URL}}}); err == nil {
		t.Fatal("invalid source identifier was accepted")
	}
	credentialURL := (&url.URL{Scheme: "https", User: url.UserPassword("user", "pass"), Host: "example.test", Path: "/list"}).String()
	if _, err := configuredSources(Config{ExtraSources: []Source{{ID: "bad_url", Type: IP, URL: credentialURL}}}); err == nil {
		t.Fatal("credential-bearing source URL was accepted")
	}
	if info, err := os.Stat(filepath.Join(directory, source.ID+".txt")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("source file missing or not regular: info=%v error=%v", info, err)
	}
}

func TestMatchTargetsUsesOnlyExplicitAddressAndDomains(t *testing.T) {
	manager := &Manager{loaded: map[string]loadedSource{
		"test": {source: Source{ID: "test", Type: Domain}, domains: []domainEntry{{name: "blocked.example", wildcard: true}}},
	}}
	tests := []struct {
		name    string
		targets Targets
		want    bool
	}{
		{name: "IP", targets: Targets{ClientIP: netip.MustParseAddr("192.0.2.5")}, want: false},
		{name: "email", targets: Targets{Emails: []string{"user@api.blocked.example"}}, want: true},
		{name: "submitted URL", targets: Targets{URLs: []string{"https://api.blocked.example/report"}}, want: true},
		{name: "origin", targets: Targets{Origin: "https://api.blocked.example"}, want: true},
		{name: "host is not inspected", targets: Targets{}, want: false},
	}
	manager.loaded["test"] = loadedSource{source: Source{ID: "test", Type: Domain}, domains: []domainEntry{{name: "blocked.example", wildcard: true}}}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, matched := manager.MatchTargets(test.targets)
			if matched != test.want {
				t.Fatalf("matched = %v, want %v", matched, test.want)
			}
		})
	}
}

func TestBlocklistFreshness(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := Freshness(time.Time{}, now); got != "degraded" {
		t.Fatalf("missing update freshness = %q, want degraded", got)
	}
	if got := Freshness(now.Add(-time.Hour), now); got != "ok" {
		t.Fatalf("freshness = %q, want ok", got)
	}
	if got := Freshness(now.Add(-MaxAge-time.Second), now); got != "degraded" {
		t.Fatalf("stale freshness = %q, want degraded", got)
	}
}

func TestNilAndDisabledBlocklistManagerBoundaries(t *testing.T) {
	var manager *Manager
	if _, matched := manager.MatchIP(netip.Addr{}); matched {
		t.Fatal("nil manager matched an invalid IP")
	}
	if _, matched := manager.MatchDomain("blocked.example"); matched {
		t.Fatal("nil manager matched a domain")
	}
	if _, matched := manager.MatchTargets(Targets{}); matched {
		t.Fatal("nil manager matched request targets")
	}
	if manager.HealthChecks(time.Now()) != nil || manager.HealthForSources(Config{}, time.Now()) == nil {
		t.Fatal("nil manager health behavior is inconsistent")
	}
	if err := manager.Load(Config{}); err == nil {
		t.Fatal("nil manager accepted a load")
	}
	if _, err := manager.Update(context.Background(), Config{}); err == nil {
		t.Fatal("nil manager accepted an update")
	}
	opened, err := Open(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	results, err := opened.Update(context.Background(), Config{Enabled: false})
	if err != nil || len(results) != 0 {
		t.Fatalf("disabled update = (%+v, %v), want no-op", results, err)
	}
}
