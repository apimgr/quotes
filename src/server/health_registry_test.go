package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/catalog"
)

func TestHealthRegistryCachesAndReturnsCopies(t *testing.T) {
	registry := newHealthRegistry()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	calls := 0
	registry.Register("data_quotes", true, func() string {
		calls++
		return "ok"
	})
	registry.Register("data_quotes", true, func() string { return "error" })
	registry.Register("", true, func() string { return "ok" })
	registry.Register("ignored", false, nil)

	checks := registry.Snapshot(now)
	checks[0].Status = "error"
	if got := registry.Snapshot(now.Add(30 * time.Second)); len(got) != 1 || got[0].Status != "ok" || calls != 1 {
		t.Fatalf("cached checks = %#v, calls=%d", got, calls)
	}
	if got := registry.Snapshot(now.Add(healthDatasetRefresh)); len(got) != 1 || calls != 2 {
		t.Fatalf("refreshed checks = %#v, calls=%d", got, calls)
	}
	registry.Invalidate()
	if got := registry.Snapshot(now.Add(healthDatasetRefresh + time.Second)); len(got) != 1 || calls != 3 {
		t.Fatalf("invalidated checks = %#v, calls=%d", got, calls)
	}
}

func TestRefreshHealthProbesRefreshesActiveRegistry(t *testing.T) {
	registry := newHealthRegistry()
	calls := 0
	registry.Register("data_quotes", true, func() string {
		calls++
		return "ok"
	})
	activeHealthRegistry.Store(registry)
	t.Cleanup(func() { activeHealthRegistry.Store(nil) })
	RefreshHealthProbes()
	if calls != 1 || len(registry.Snapshot(time.Now())) != 1 {
		t.Fatalf("health probe refresh calls=%d", calls)
	}
}

func TestApplicationHealthRegistryRegistersQuoteAndGeoIPDatasets(t *testing.T) {
	store, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	withoutGeoIP := buildApplicationHealthRegistry(store, nil, false).Snapshot(now)
	wantQuoteKeys := []string{"data_quotes", "data_anime", "data_chucknorris", "data_dadjokes", "data_programming", "cve_nvd"}
	if got := healthCheckKeys(withoutGeoIP); !reflect.DeepEqual(got, wantQuoteKeys) {
		t.Fatalf("GeoIP-disabled check keys = %#v, want %#v", got, wantQuoteKeys)
	}
	for _, check := range withoutGeoIP[:len(wantQuoteKeys)-1] {
		if check.Status != "ok" || !check.Critical {
			t.Errorf("quote dataset check = %#v, want critical ok", check)
		}
	}
	if check := withoutGeoIP[len(withoutGeoIP)-1]; check.Key != "cve_nvd" || check.Status != "error" || check.Critical {
		t.Errorf("missing vulnerability database check = %#v, want non-critical error", check)
	}

	withGeoIP := buildApplicationHealthRegistry(store, nil, true).Snapshot(now)
	wantKeys := append(append([]string(nil), wantQuoteKeys[:len(wantQuoteKeys)-1]...), "geoip_asn", "geoip_country", "geoip_city_ipv4", "geoip_city_ipv6", "cve_nvd")
	if got := healthCheckKeys(withGeoIP); !reflect.DeepEqual(got, wantKeys) {
		t.Fatalf("GeoIP-enabled check keys = %#v, want %#v", got, wantKeys)
	}
	for _, check := range withGeoIP[len(wantQuoteKeys)-1 : len(withGeoIP)-1] {
		if check.Status != "degraded" || check.Critical {
			t.Errorf("missing optional GeoIP check = %#v, want non-critical degraded", check)
		}
	}
}

func TestHealthChecksJSONPreservesRequiredOrdering(t *testing.T) {
	checks := healthChecks{
		Database: "ok", Cache: "ok", Disk: "ok", Scheduler: "ok", Tor: "ok", I2P: "ok",
		Datasets: []healthDatasetCheck{{Key: "geoip_country", Status: "degraded"}, {Key: "data_quotes", Status: "ok"}},
	}
	encoded, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"database":"ok","cache":"ok","disk":"ok","scheduler":"ok","tor":"ok","i2p":"ok","geoip_country":"degraded","data_quotes":"ok"}`
	if string(encoded) != want {
		t.Fatalf("checks JSON = %s, want %s", encoded, want)
	}
}

func TestHealthDatasetStatusAggregation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		checks        []healthDatasetCheck
		wantDegraded  bool
		wantUnhealthy bool
	}{
		{name: "healthy", checks: []healthDatasetCheck{{Key: "data_quotes", Status: "ok", Critical: true}}},
		{name: "optional missing", checks: []healthDatasetCheck{{Key: "geoip_country", Status: "degraded"}}, wantDegraded: true},
		{name: "optional error", checks: []healthDatasetCheck{{Key: "geoip_country", Status: "error"}}, wantDegraded: true},
		{name: "critical error", checks: []healthDatasetCheck{{Key: "data_quotes", Status: "error", Critical: true}}, wantUnhealthy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := newHealthRegistry()
			for _, check := range tc.checks {
				check := check
				registry.Register(check.Key, check.Critical, func() string { return check.Status })
			}
			_, degraded, unhealthy := healthDatasetStatus(registry, time.Now())
			if degraded != tc.wantDegraded || unhealthy != tc.wantUnhealthy {
				t.Fatalf("aggregation = degraded:%t unhealthy:%t, want degraded:%t unhealthy:%t", degraded, unhealthy, tc.wantDegraded, tc.wantUnhealthy)
			}
		})
	}
}

func TestHealthCheckNameUsesLocalizedSpecificAndGenericLabels(t *testing.T) {
	if got := healthCheckName("es", "data_quotes"); got != "Colección de citas" {
		t.Fatalf("specific label = %q", got)
	}
	if got := healthCheckName("es", "data_unknown"); !strings.Contains(got, "data_unknown") || got == "health.check.data_unknown" {
		t.Fatalf("fallback label = %q", got)
	}
}

func healthCheckKeys(checks []healthDatasetCheck) []string {
	keys := make([]string, len(checks))
	for index, check := range checks {
		keys[index] = check.Key
	}
	return keys
}
