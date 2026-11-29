package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/config"
)

func TestTrackerForKeepsConfigOutOfExecutableSyntax(t *testing.T) {
	got, ok := trackerFor(config.TrackingConfig{Type: "google", ID: `G-AB12" onload="alert(1)`})
	if ok || got.tags != "" || got.body != "" {
		t.Fatalf("invalid Google ID enabled tracking: %#v, %v", got, ok)
	}
	got, ok = trackerFor(config.TrackingConfig{Type: "google", ID: "G-AB12CD34"})
	if !ok || !strings.Contains(got.tags, "www.googletagmanager.com") || !strings.Contains(got.body, `"G-AB12CD34"`) {
		t.Fatalf("valid GA4 tracking not generated: %#v, %v", got, ok)
	}
	got, ok = trackerFor(config.TrackingConfig{Type: "matomo", ID: "1", URL: "javascript:alert(1)"})
	if ok || got.tags != "" || got.body != "" {
		t.Fatalf("unsafe provider URL enabled tracking: %#v, %v", got, ok)
	}
}

func TestTrackingIsNeverAllowedOnOverlayHosts(t *testing.T) {
	for _, host := range []string{"example.onion", "example.i2p"} {
		request := httptest.NewRequest("GET", "https://"+host+"/", nil)
		if trackingAllowed(request) {
			t.Errorf("tracking allowed on overlay host %q", host)
		}
		if hosts := trackingCSPHosts(request); len(hosts) != 0 {
			t.Errorf("tracking CSP hosts on overlay host %q: %v", host, hosts)
		}
	}
}

func TestTrackerProvidersAndPolicyDisclosure(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.TrackingConfig
	}{
		{"google", config.TrackingConfig{Type: "google", ID: "G-ABCD1234"}},
		{"matomo", config.TrackingConfig{Type: "matomo", ID: "1", URL: "https://stats.example.org"}},
		{"piwik", config.TrackingConfig{Type: "piwik", ID: "1", URL: "https://stats.example.org"}},
		{"owa", config.TrackingConfig{Type: "owa", ID: "site", URL: "https://stats.example.org"}},
		{"fathom", config.TrackingConfig{Type: "fathom", ID: "ABC12345"}},
		{"fathom-hosted", config.TrackingConfig{Type: "fathom", ID: "ABC12345", URL: "https://stats.example.org"}},
		{"plausible", config.TrackingConfig{Type: "plausible", ID: "example.org"}},
		{"plausible-hosted", config.TrackingConfig{Type: "plausible", ID: "example.org", URL: "https://stats.example.org"}},
		{"umami", config.TrackingConfig{Type: "umami", ID: "550e8400-e29b-41d4-a716-446655440000", URL: "https://stats.example.org"}},
		{"simple", config.TrackingConfig{Type: "simple"}},
		{"cloudflare", config.TrackingConfig{Type: "cloudflare", ID: "beacon-token"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			generated, ok := trackerFor(test.cfg)
			if !ok || generated.tags == "" && generated.body == "" {
				t.Fatalf("trackerFor() = %#v, %v", generated, ok)
			}
			if trackingService(test.cfg) == nil {
				t.Fatal("configured provider missing from privacy disclosure")
			}
			_ = trackingCSPHostsForConfig(test.cfg)
		})
	}
	if _, ok := trackerFor(config.TrackingConfig{}); ok {
		t.Fatal("empty provider should be disabled")
	}
	if trackingService(config.TrackingConfig{Type: "invalid"}) != nil {
		t.Fatal("invalid provider should not be disclosed")
	}
}
