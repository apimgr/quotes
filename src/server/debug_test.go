package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/mode"
)

func TestDebugRoutesRequireDebugModeAndOperatorToken(t *testing.T) {
	oldMode, oldDebug := mode.Get(), mode.IsDebugEnabled()
	oldModeValue, hadMode := os.LookupEnv("MODE")
	oldDebugValue, hadDebug := os.LookupEnv("DEBUG")
	t.Cleanup(func() {
		if hadMode {
			_ = os.Setenv("MODE", oldModeValue)
		} else {
			_ = os.Unsetenv("MODE")
		}
		if hadDebug {
			_ = os.Setenv("DEBUG", oldDebugValue)
		} else {
			_ = os.Unsetenv("DEBUG")
		}
		_ = mode.Configure(oldMode.String(), true, oldMode.String(), oldDebug, true)
	})
	_ = os.Setenv("MODE", "production")
	_ = os.Setenv("DEBUG", "false")
	if err := mode.Configure("", false, "production", false, false); err != nil {
		t.Fatal(err)
	}
	mux := newRouteRegistry()
	registerDebugRoutes(mux, "operator-secret")
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/debug/memory", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("debug route while disabled returned %d", response.Code)
	}
	var dormant Route
	for _, route := range mux.Routes() {
		if route.Path == "/debug/memory" {
			dormant = route
			break
		}
	}
	if dormant.Path == "" || dormant.Mounted || !dormant.Internal || !dormant.DebugOnly || dormant.MountCondition != "debug.enabled" || dormant.Auth != "operator" {
		t.Fatalf("disabled debug route metadata = %#v", dormant)
	}
	_ = os.Setenv("DEBUG", "yes")
	if err := mode.Configure("", false, "production", false, false); err != nil {
		t.Fatal(err)
	}
	mux = newRouteRegistry()
	registerDebugRoutes(mux, "operator-secret")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/debug/memory", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated debug route returned %d", response.Code)
	}
	request := httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil)
	request.Header.Set("Authorization", "Bearer operator-secret")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != filepath.Base(os.Args[0])+"\n" {
		t.Fatalf("redacted cmdline response = %d %q", response.Code, response.Body.String())
	}
	request = httptest.NewRequest(http.MethodPost, "/debug/pprof/symbol", strings.NewReader("0x0\n"))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated pprof symbol lookup returned %d", response.Code)
	}
	request.Header.Set("Authorization", "Bearer operator-secret")
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("authenticated pprof symbol lookup returned %d", response.Code)
	}
}

func TestRedactDebugConfigMasksCredentialAndConnectionFields(t *testing.T) {
	databaseURL := "postgres://" + "user" + ":" + "pass" + "@" + "db"
	input := map[string]any{
		"server": map[string]any{
			"token": "operator-secret", "encryption_key": "private-key-bytes", "database_url": databaseURL,
			"branding": map[string]any{"title": "Quotes"},
		},
	}
	got := redactDebugConfig(input).(map[string]any)["server"].(map[string]any)
	for _, key := range []string{"token", "encryption_key", "database_url"} {
		if got[key] != "[redacted]" {
			t.Errorf("%s = %#v; want redacted", key, got[key])
		}
	}
	if branding := got["branding"].(map[string]any); branding["title"] != "Quotes" {
		t.Fatalf("public configuration was removed: %#v", branding)
	}
}

func TestDebugRouteListingUsesRegistryMetadata(t *testing.T) {
	registry := newRouteRegistry()
	registry.HandleFunc("GET /api/v1/quotes", func(http.ResponseWriter, *http.Request) {})
	response := httptest.NewRecorder()
	debugRoutes(response, registry)
	var payload struct {
		Count  int `json:"count"`
		Routes []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Count != 1 || len(payload.Routes) != 1 || payload.Routes[0].Method != http.MethodGet || payload.Routes[0].Path != "/api/v1/quotes" {
		t.Fatalf("route listing = %#v", payload)
	}
}

func TestDebugDiagnosticsReturnBoundedSafeSummaries(t *testing.T) {
	tests := []struct {
		name string
		run  func(*httptest.ResponseRecorder)
		want string
	}{
		{"vars", func(w *httptest.ResponseRecorder) { debugVars(w, httptest.NewRequest(http.MethodGet, "/", nil)) }, `"cmdline"`},
		{"config", func(w *httptest.ResponseRecorder) { debugConfig(w, httptest.NewRequest(http.MethodGet, "/", nil)) }, `"Server"`},
		{"cache", func(w *httptest.ResponseRecorder) { debugCache(w, httptest.NewRequest(http.MethodGet, "/", nil), nil) }, `"configured": false`},
		{"database", func(w *httptest.ResponseRecorder) {
			debugDatabase(w, httptest.NewRequest(http.MethodGet, "/", nil), nil)
		}, `"status": "unavailable"`},
		{"scheduler", func(w *httptest.ResponseRecorder) { debugScheduler(w, nil) }, `"tasks": []`},
		{"memory", func(w *httptest.ResponseRecorder) { debugMemory(w, httptest.NewRequest(http.MethodGet, "/", nil)) }, `"alloc_bytes"`},
		{"goroutines", func(w *httptest.ResponseRecorder) { debugGoroutines(w, httptest.NewRequest(http.MethodGet, "/", nil)) }, "goroutines:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			test.run(response)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
				t.Fatalf("diagnostic response = %d %q; want %q", response.Code, response.Body.String(), test.want)
			}
			if test.name == "goroutines" && strings.Contains(response.Body.String(), " [running]:") {
				t.Fatalf("goroutine response exposed raw stack data: %q", response.Body.String())
			}
		})
	}
}
