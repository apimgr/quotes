package config

import "testing"

func TestValidateTracking(t *testing.T) {
	tests := []struct {
		name    string
		cfg     TrackingConfig
		wantErr bool
	}{
		{name: "disabled"},
		{name: "google", cfg: TrackingConfig{Type: "google", ID: "G-ABCD1234"}},
		{name: "google invalid", cfg: TrackingConfig{Type: "google", ID: "G- bad"}, wantErr: true},
		{name: "matomo", cfg: TrackingConfig{Type: "matomo", ID: "1", URL: "https://analytics.example.org"}},
		{name: "matomo insecure", cfg: TrackingConfig{Type: "matomo", ID: "1", URL: "http://analytics.example.org"}, wantErr: true},
		{name: "plausible", cfg: TrackingConfig{Type: "plausible", ID: "example.org"}},
		{name: "plausible invalid", cfg: TrackingConfig{Type: "plausible", ID: "not a domain"}, wantErr: true},
		{name: "umami", cfg: TrackingConfig{Type: "umami", ID: "550e8400-e29b-41d4-a716-446655440000", URL: "https://analytics.example.org"}},
		{name: "unknown", cfg: TrackingConfig{Type: "unknown"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateTracking(test.cfg)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateTracking() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestValidateTrackingConfigDisablesInvalidProvider(t *testing.T) {
	cfg := &Config{Server: ServerConfig{Tracking: TrackingConfig{Type: "unknown", ID: "secret"}}}
	validateTrackingConfig(cfg)
	if cfg.Server.Tracking != (TrackingConfig{}) {
		t.Fatalf("invalid tracking config was not cleared: %#v", cfg.Server.Tracking)
	}
}
