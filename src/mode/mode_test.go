package mode

import (
	"errors"
	"os"
	"testing"
)

func TestModeBehavior(t *testing.T) {
	if err := Set("invalid"); err == nil {
		t.Fatal("Set accepted invalid mode")
	}
	if got, err := ParseMode(" DEV "); err != nil || got != Development {
		t.Fatalf("ParseMode(dev) = %q, %v", got, err)
	}
	if got, err := ParseMode("PRODUCTION"); err != nil || got != Production {
		t.Fatalf("ParseMode(production) = %q, %v", got, err)
	}
	if _, err := ParseMode("staging"); err == nil {
		t.Fatal("ParseMode accepted staging")
	}
	if err := Set("development"); err != nil {
		t.Fatal(err)
	}
	if !IsDevelopment() || IsProduction() || ShouldShowDebugEndpoints() || !ShouldEnableAutoReload() || ShouldEnableProfiling() || ShouldCacheTemplates() || ShouldCacheStaticFiles() {
		t.Fatal("development mode flags are inconsistent")
	}
	if GetLogLevel() != "debug" || GetErrorDetail(errors.New("specific")) != "specific" {
		t.Fatal("development details were hidden")
	}
	if err := Set("production"); err != nil {
		t.Fatal(err)
	}
	if IsDevelopment() || !IsProduction() || ShouldShowDebugEndpoints() || ShouldEnableAutoReload() || ShouldEnableProfiling() || !ShouldCacheTemplates() || !ShouldCacheStaticFiles() {
		t.Fatal("production mode flags are inconsistent")
	}
	if GetLogLevel() != "info" || GetErrorDetail(errors.New("specific")) == "specific" || GetErrorDetail(nil) != "" {
		t.Fatal("production error details are incorrect")
	}
}

func TestInitializeAndModeHelpers(t *testing.T) {
	previous := os.Getenv("MODE")
	t.Cleanup(func() { _ = os.Setenv("MODE", previous) })
	if err := os.Setenv("MODE", "dev"); err != nil {
		t.Fatal(err)
	}
	Initialize()
	if !IsDevelopment() {
		t.Fatal("Initialize ignored MODE")
	}
	if err := os.Setenv("MODE", "invalid"); err != nil {
		t.Fatal(err)
	}
	Initialize()
	if !IsDevelopment() {
		t.Fatal("invalid MODE changed current mode")
	}
	if err := os.Unsetenv("MODE"); err != nil {
		t.Fatal(err)
	}
	if got := GetCacheHeaders(); got["Cache-Control"] != "no-cache, no-store, must-revalidate" || got["Pragma"] != "no-cache" || got["Expires"] != "0" {
		t.Fatalf("development cache headers = %#v", got)
	}
	if Production.String() != "production" || Development.String() != "development" {
		t.Fatal("mode string conversion failed")
	}
	if err := Set("production"); err != nil {
		t.Fatal(err)
	}
	if got := GetCacheHeaders(); got["Cache-Control"] != "public, max-age=31536000, immutable" {
		t.Fatalf("production cache headers = %#v", got)
	}
	if err := Configure("debug", true, "production", false, false); err != nil {
		t.Fatal(err)
	}
	if !IsDevelopment() || IsProduction() || !IsDebugEnabled() || ShouldCacheTemplates() || ShouldCacheStaticFiles() {
		t.Fatal("debug mode did not inherit development behavior")
	}
	if got := GetAppModeString(); got != "debug [debugging]" {
		t.Fatalf("debug mode string = %q", got)
	}
	if err := Configure("debug", true, "production", false, true); err != nil {
		t.Fatal(err)
	}
	if GetAppModeString() != "debug" || IsDebugEnabled() {
		t.Fatal("explicit debug=false did not disable diagnostics in debug mode")
	}
}

func TestConfigureModeAndDebugPriority(t *testing.T) {
	previousMode, previousDebug := Get(), IsDebugEnabled()
	oldMode, hadMode := os.LookupEnv("MODE")
	oldDebug, hadDebug := os.LookupEnv("DEBUG")
	t.Cleanup(func() {
		modeMutex.Lock()
		currentMode, debugEnabled = previousMode, previousDebug
		modeMutex.Unlock()
		if hadMode {
			_ = os.Setenv("MODE", oldMode)
		} else {
			_ = os.Unsetenv("MODE")
		}
		if hadDebug {
			_ = os.Setenv("DEBUG", oldDebug)
		} else {
			_ = os.Unsetenv("DEBUG")
		}
	})
	_ = os.Setenv("MODE", "debug")
	_ = os.Unsetenv("DEBUG")
	if err := Configure("", false, "development", false, false); err != nil {
		t.Fatal(err)
	}
	if Get() != Debug || !IsDebugEnabled() {
		t.Fatalf("environment mode/debug = %q/%t", Get(), IsDebugEnabled())
	}
	_ = os.Setenv("DEBUG", "false")
	if err := Configure("production", true, "development", false, true); err != nil {
		t.Fatal(err)
	}
	if Get() != Production || IsDebugEnabled() {
		t.Fatalf("CLI mode/debug = %q/%t", Get(), IsDebugEnabled())
	}
	if err := os.Unsetenv("MODE"); err != nil {
		t.Fatal(err)
	}
	_ = os.Setenv("DEBUG", "invalid-value")
	if err := Configure("", false, "production", false, false); err != nil {
		t.Fatal(err)
	}
	if IsDebugEnabled() {
		t.Fatal("invalid DEBUG configuration did not use the default")
	}
	_ = os.Setenv("DEBUG", "oui")
	if err := Configure("", false, "production", false, false); err != nil {
		t.Fatal(err)
	}
	if !IsDebugEnabled() {
		t.Fatal("Configure did not recognize an accepted truthy value")
	}
	if err := os.Unsetenv("MODE"); err != nil {
		t.Fatal(err)
	}
	if err := Configure("", false, "invalid", false, false); err == nil {
		t.Fatal("Configure accepted an invalid mode")
	}
}
