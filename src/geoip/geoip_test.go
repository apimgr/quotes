package geoip

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oschwald/maxminddb-golang"
)

func TestNormalizeCountryAndSets(t *testing.T) {
	if got := normalizeCountry(" us "); got != "US" {
		t.Fatalf("normalizeCountry() = %q", got)
	}
	if normalizeCountry("USA") != "" || normalizeCountry("1U") != "" {
		t.Fatal("invalid country code accepted")
	}
	set := countrySet([]string{"us", "bad", "CA"})
	if !set["US"] || !set["CA"] || len(set) != 2 {
		t.Fatalf("unexpected country set: %#v", set)
	}
}

func TestInternalAddressClassification(t *testing.T) {
	for _, value := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.9", "169.254.0.1", "::1", "fc00::1", "fe80::1", "::ffff:127.0.0.1"} {
		if !isInternal(netip.MustParseAddr(value)) {
			t.Errorf("%s should be internal", value)
		}
	}
	for _, value := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		if isInternal(netip.MustParseAddr(value)) {
			t.Errorf("%s should be globally routable", value)
		}
	}
}

func TestEvaluateFailsOpenWithoutDatabases(t *testing.T) {
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	ip := netip.MustParseAddr("8.8.8.8")
	decision := manager.Evaluate(ip, Policy{Enabled: true, DenyCountries: []string{"US"}}, false)
	if decision.Blocked || decision.Known {
		t.Fatalf("missing database must fail open: %#v", decision)
	}
	if got := manager.Evaluate(ip, Policy{Enabled: true, AllowCountries: []string{"CA"}}, false); got.Blocked {
		t.Fatalf("unknown country must fail open: %#v", got)
	}
	if got := manager.Evaluate(ip, Policy{Enabled: true, DenyCountries: []string{"US"}}, true); got.Blocked {
		t.Fatalf("allowlisted IP must bypass: %#v", got)
	}
}

func TestEvaluatePrivateBypass(t *testing.T) {
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	got := manager.Evaluate(netip.MustParseAddr("192.168.1.1"), Policy{Enabled: true, AllowCountries: []string{"CA"}}, false)
	if got.Blocked || got.Known {
		t.Fatalf("private IP must bypass country policy: %#v", got)
	}
}

func TestUpdateRejectsUnsupportedDatabase(t *testing.T) {
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	if err := manager.updateOne(context.Background(), "untrusted.mmdb"); err == nil {
		t.Fatal("unsupported database accepted")
	}
}

func TestUpdateRejectsInvalidMMDBAndDoesNotWriteLastUpdated(t *testing.T) {
	originalDataURL := databaseBaseURL
	t.Cleanup(func() { databaseBaseURL = originalDataURL })
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	const payload = "not a MaxMind database"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			t.Errorf("unexpected checksum request: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(payload))
	}))
	t.Cleanup(server.Close)
	databaseBaseURL = server.URL + "/latest/"
	manager.client = server.Client()
	if err := manager.Update(context.Background()); err == nil || !strings.Contains(err.Error(), "validate downloaded database") {
		t.Fatalf("invalid MMDB payload was not rejected: %v", err)
	}
	if requests != len(databaseNames) {
		t.Fatalf("database requests = %d, want %d", requests, len(databaseNames))
	}
	if _, err := os.Stat(filepath.Join(manager.dir, ".last_updated")); !os.IsNotExist(err) {
		t.Fatalf("failed update timestamp stat error = %v, want not-exist", err)
	}
	entries, err := os.ReadDir(manager.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unverified database artifacts were published: %v", entries)
	}
}

func TestValidateMetadata(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, database := range []string{ASNDatabase, CountryDatabase, CityIPv4Database, CityIPv6Database} {
		t.Run(database, func(t *testing.T) {
			metadata := maxminddb.Metadata{
				DatabaseType: databaseMetadata[database],
				BuildEpoch:   uint(now.Add(-time.Hour).Unix()),
				NodeCount:    100,
				RecordSize:   24,
			}
			if err := validateMetadata(database, metadata, now); err != nil {
				t.Fatalf("valid metadata rejected: %v", err)
			}
		})
	}
	for _, test := range []struct {
		name     string
		filename string
		mutate   func(*maxminddb.Metadata)
	}{
		{name: "wrong database type", filename: ASNDatabase, mutate: func(metadata *maxminddb.Metadata) { metadata.DatabaseType = "country ipvAll" }},
		{name: "missing build epoch", filename: ASNDatabase, mutate: func(metadata *maxminddb.Metadata) { metadata.BuildEpoch = 0 }},
		{name: "future build epoch", filename: ASNDatabase, mutate: func(metadata *maxminddb.Metadata) { metadata.BuildEpoch = uint(now.Add(25 * time.Hour).Unix()) }},
		{name: "missing node count", filename: ASNDatabase, mutate: func(metadata *maxminddb.Metadata) { metadata.NodeCount = 0 }},
		{name: "node count outside record size", filename: ASNDatabase, mutate: func(metadata *maxminddb.Metadata) { metadata.NodeCount = 1 << 25 }},
		{name: "invalid record size", filename: ASNDatabase, mutate: func(metadata *maxminddb.Metadata) { metadata.RecordSize = 25 }},
		{name: "unsupported database", filename: "untrusted.mmdb"},
	} {
		t.Run(test.name, func(t *testing.T) {
			metadata := maxminddb.Metadata{DatabaseType: databaseMetadata[test.filename], BuildEpoch: uint(now.Unix()), NodeCount: 100, RecordSize: 24}
			if test.mutate != nil {
				test.mutate(&metadata)
			}
			if err := validateMetadata(test.filename, metadata, now); err == nil {
				t.Fatal("invalid metadata was accepted")
			}
		})
	}
}

func TestCountryCodePrefersNestedISOCodeAndFallsBackToLegacyField(t *testing.T) {
	nested := countryFields{CountryCode: "US"}
	nested.Country.ISOCode = "ca"
	if got := nested.normalizedCountryCode(); got != "CA" {
		t.Fatalf("nested country code = %q, want CA", got)
	}
	legacy := countryFields{CountryCode: "us"}
	if got := legacy.normalizedCountryCode(); got != "US" {
		t.Fatalf("legacy fallback country code = %q, want US", got)
	}
}

func TestValidationAddressByDatabaseFamily(t *testing.T) {
	if got := validationAddress(CityIPv6Database).String(); got != "2001:4860:4860::8888" {
		t.Fatalf("IPv6 validation address = %q", got)
	}
	for _, filename := range []string{ASNDatabase, CountryDatabase, CityIPv4Database} {
		if got := validationAddress(filename).String(); got != "8.8.8.8" {
			t.Errorf("%s validation address = %q", filename, got)
		}
	}
}

func TestLastUpdatedTimestampAtomicAndFreshness(t *testing.T) {
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	if err := manager.writeLastUpdated(now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(manager.dir, ".last_updated")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("timestamp permissions = %04o, want 0600", info.Mode().Perm())
	}
	if updated, err := readLastUpdated(path); err != nil || !updated.Equal(now) {
		t.Fatalf("read timestamp = %s, %v, want %s", updated, err, now)
	}
	for _, test := range []struct {
		name string
		at   time.Time
		want bool
	}{
		{name: "fresh", at: now.Add(20 * 24 * time.Hour), want: true},
		{name: "expired", at: now.Add(22 * 24 * time.Hour)},
		{name: "future", at: now.Add(-time.Hour)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := lastUpdatedIsFresh(path, test.at, 21*24*time.Hour); got != test.want {
				t.Fatalf("freshness = %t, want %t", got, test.want)
			}
		})
	}
}

func TestGetBoundedChecksHTTPStatusAndResponseBody(t *testing.T) {
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   string
		bad    bool
	}{
		{name: "valid response", status: http.StatusOK, body: "database-bytes", want: "database-bytes"},
		{name: "empty response", status: http.StatusOK, bad: true},
		{name: "unexpected status", status: http.StatusNotFound, body: "missing", bad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			t.Cleanup(server.Close)
			manager.client = server.Client()
			got, err := manager.getBounded(context.Background(), server.URL)
			if (err != nil) != test.bad {
				t.Fatalf("getBounded() error = %v, want error %t", err, test.bad)
			}
			if err == nil && string(got) != test.want {
				t.Fatalf("getBounded() = %q, want %q", got, test.want)
			}
		})
	}
	if _, err := manager.getBounded(context.Background(), "://bad-url"); err == nil {
		t.Fatal("invalid endpoint URL was accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	manager.client = server.Client()
	if _, err := manager.getBounded(ctx, server.URL); err == nil {
		t.Fatal("canceled download was accepted")
	}
}

func TestManagerLifecycleAndLookupErrors(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("empty GeoIP directory accepted")
	}
	if err := (*Manager)(nil).Update(context.Background()); err == nil {
		t.Fatal("nil manager accepted for update")
	}
	if err := (*Manager)(nil).Close(); err != nil {
		t.Fatalf("closing nil manager: %v", err)
	}
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Lookup(netip.Addr{}); err == nil {
		t.Fatal("invalid address lookup accepted")
	}
	if manager.Available("unknown.mmdb") || manager.BuildEpoch("unknown.mmdb") != 0 {
		t.Fatal("unknown database reported available")
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if manager.Available(CountryDatabase) || manager.BuildEpoch(CountryDatabase) != 0 {
		t.Fatal("closed manager reported a database available")
	}
	if _, err := manager.Lookup(netip.MustParseAddr("8.8.8.8")); err == nil {
		t.Fatal("closed manager lookup succeeded")
	}
}

func TestHealthStatusDegradesWhenDatabaseIsMissingOrManagerIsClosed(t *testing.T) {
	manager, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if got := manager.HealthStatus(CountryDatabase, now, 21*24*time.Hour); got != "degraded" {
		t.Fatalf("missing database health = %q, want degraded", got)
	}
	if got := manager.HealthStatus("unknown.mmdb", now, 21*24*time.Hour); got != "degraded" {
		t.Fatalf("unknown database health = %q, want degraded", got)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if got := manager.HealthStatus(CountryDatabase, now, 21*24*time.Hour); got != "degraded" {
		t.Fatalf("closed manager health = %q, want degraded", got)
	}
}
