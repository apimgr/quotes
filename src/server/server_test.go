package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/contact"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/geoip"
	"github.com/apimgr/quotes/src/logging"
	"github.com/apimgr/quotes/src/mode"
	"github.com/apimgr/quotes/src/overlay"
	owners "github.com/apimgr/quotes/src/owner"
	"github.com/apimgr/quotes/src/scheduler"
)

func browserRequest(method, target string, body io.Reader) *http.Request {
	request := httptest.NewRequest(method, target, body)
	request.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/130.0")
	return request
}

func useDevelopmentMode(t *testing.T) {
	t.Helper()
	previous := mode.Get()
	if err := mode.Set("development"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mode.Set(string(previous)); err != nil {
			t.Errorf("restore application mode: %v", err)
		}
	})
}

func TestSubmittedBlocklistTargetsPreservesRequestBody(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
		wantEmail   string
		wantURL     string
	}{
		{name: "json report", contentType: "application/json", body: `{"email":"person@blocked.example","reported_url":"https://blocked.example/path"}`, wantEmail: "person@blocked.example", wantURL: "https://blocked.example/path"},
		{name: "form report", contentType: "application/x-www-form-urlencoded", body: "email=person%40blocked.example&website=https%3A%2F%2Fblocked.example%2Fpath", wantEmail: "person@blocked.example", wantURL: "https://blocked.example/path"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/api/v1/server/contact", strings.NewReader(test.body))
			request.Header.Set("Content-Type", test.contentType)
			emails, urls := submittedBlocklistTargets(request)
			if len(emails) != 1 || emails[0] != test.wantEmail || len(urls) != 1 || urls[0] != test.wantURL {
				t.Fatalf("extracted targets = emails %v, URLs %v", emails, urls)
			}
			preserved, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(preserved) != test.body {
				t.Fatalf("request body after inspection = %q, want %q", preserved, test.body)
			}
		})
	}
}

func TestAccessLogMiddlewareRecordsRequestsAndSuppressesHealthyProbes(t *testing.T) {
	logDir := t.TempDir()
	logger, err := logging.Open(logging.Config{Directory: logDir, Logs: map[string]logging.KindConfig{
		logging.KindAccess: {},
	}})
	if err != nil {
		t.Fatal(err)
	}
	accessPath := filepath.Join(logDir, "access.log")
	defer func() {
		if err := logger.Close(); err != nil {
			t.Errorf("close logger: %v", err)
		}
	}()

	handler := accessLogMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Request-ID") == "" {
			t.Error("request ID was not attached before dispatch")
		}
		if strings.Contains(r.URL.Path, "healthz") {
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "created")
	}), logger, nil)
	request := httptest.NewRequest(http.MethodPost, "http://quotes.example/quotes?token=must-not-log", nil)
	request.RemoteAddr = "192.0.2.9:4321"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated || response.Body.String() != "created" {
		t.Fatalf("response = %d %q", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Request-ID") == "" {
		t.Fatal("response did not receive a request ID")
	}

	health := httptest.NewRecorder()
	handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "http://quotes.example/api/v1/server/healthz", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("health status = %d", health.Code)
	}
	data, err := os.ReadFile(accessPath)
	if err != nil {
		t.Fatal(err)
	}
	line := string(data)
	if !strings.Contains(line, "192.0.2.9") || !strings.Contains(line, "POST /quotes HTTP/1.1\" 201 7") {
		t.Fatalf("access record is missing request details: %s", line)
	}
	if strings.Contains(line, "healthz") || strings.Contains(line, "must-not-log") {
		t.Fatalf("access log contains suppressed or sensitive request data: %s", line)
	}
}

func testPreferencesConsent(t *testing.T) *http.Cookie {
	t.Helper()
	response := httptest.NewRecorder()
	writeCookieConsent(response, httptest.NewRequest(http.MethodPost, "/", nil), true, false)
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == consentCookieName {
			return cookie
		}
	}
	t.Fatal("consent cookie was not generated")
	return nil
}

func testHandler(t *testing.T) http.Handler {
	t.Helper()
	store, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	schedulerRunner := scheduler.New()
	schedulerRunner.Start()
	t.Cleanup(schedulerRunner.Stop)
	return NewHandlerWithDependencies(store, "test", "test", config.DefaultConfig().Server.RateLimit, "", db, nil, "", config.TrustedProxiesConfig{ClientIPHeader: "auto"}, nil, geoip.Policy{}, HandlerDependencies{Scheduler: schedulerRunner, EncryptionKey: make([]byte, 32), BuildCommit: "1234567", BuildDate: "2026-01-02T03:04:05Z"})
}

func testCSRFToken(t *testing.T, handler http.Handler) string {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, browserRequest(http.MethodGet, "/server/preferences", nil))
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			return cookie.Value
		}
	}
	t.Fatal("preferences page did not set a CSRF cookie")
	return ""
}

func TestSchemaMigrationMaintenanceHealthAndWriteGate(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "maintenance.db")
	legacy, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = legacy.Exec(`CREATE TABLE security_reports (tracking_id VARCHAR(32) PRIMARY KEY, severity VARCHAR(16) NOT NULL DEFAULT 'low', component VARCHAR(255) NOT NULL DEFAULT '', status VARCHAR(16) NOT NULL DEFAULT 'received', body_enc BLOB NOT NULL DEFAULT X'', body_alg VARCHAR(16) NOT NULL DEFAULT 'AES-256-GCM', contact_enc BLOB, credit_pref VARCHAR(8) NOT NULL DEFAULT 'no', credit_name VARCHAR(100), researcher_comment TEXT NOT NULL DEFAULT '', disclosure_date DATE, cve_requested BOOLEAN NOT NULL DEFAULT FALSE, token_hash VARCHAR(64) NOT NULL DEFAULT '', token_last_used DATE, created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, closed_at TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`INSERT INTO security_reports(tracking_id,created_at) VALUES(?,?)`, "sec_bad_time", "not-a-timestamp"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	quotes, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithDependencies(quotes, "test", "test", config.DefaultConfig().Server.RateLimit, "", db, nil, "", config.TrustedProxiesConfig{ClientIPHeader: "auto"}, nil, geoip.Policy{}, HandlerDependencies{EncryptionKey: make([]byte, 32)})
	health := httptest.NewRecorder()
	healthRequest := httptest.NewRequest(http.MethodGet, "/api/v1/server/healthz", nil)
	healthRequest.Header.Set("Accept", "application/json")
	handler.ServeHTTP(health, healthRequest)
	if health.Code != http.StatusServiceUnavailable || !strings.Contains(health.Body.String(), `"status": "maintenance"`) || !strings.Contains(health.Body.String(), `"reason": "database_migration"`) {
		t.Fatalf("maintenance health response = %d %s", health.Code, health.Body.String())
	}
	write := httptest.NewRecorder()
	handler.ServeHTTP(write, httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{}`)))
	if write.Code != http.StatusServiceUnavailable || write.Header().Get("X-Maintenance-Mode") != "true" || !strings.Contains(write.Body.String(), `"error": "MAINTENANCE"`) {
		t.Fatalf("maintenance write response = %d headers=%v body=%s", write.Code, write.Header(), write.Body.String())
	}
}

func TestPublicNavigationKeepsHelpAndAPIDocsInFooter(t *testing.T) {
	handler := testHandler(t)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept", "text/html")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("home page status = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	for _, id := range []string{"navigation", "mobile-navigation"} {
		start := strings.Index(body, `id="`+id+`"`)
		if start < 0 {
			t.Fatalf("page omitted %s", id)
		}
		start = strings.LastIndex(body[:start], "<nav")
		if start < 0 {
			t.Fatalf("could not locate %s element", id)
		}
		end := strings.Index(body[start:], "</nav>")
		if end < 0 {
			t.Fatalf("could not close %s element", id)
		}
		navigation := body[start : start+end]
		for _, path := range []string{"/server/help", "/server/docs/swagger"} {
			if strings.Contains(navigation, `href="`+path+`"`) {
				t.Errorf("%s contains footer-only link %s", id, path)
			}
		}
	}
	footerStart := strings.Index(body, `<footer`)
	if footerStart < 0 {
		t.Fatal("home page omitted its footer")
	}
	footer := body[footerStart:]
	for _, path := range []string{"/server/help", "/server/docs/swagger"} {
		if !strings.Contains(footer, `href="`+path+`"`) {
			t.Errorf("footer omitted %s", path)
		}
	}
}

func TestTrackingDisclosure(t *testing.T) {
	if got := trackingDisclosure(""); !strings.Contains(got, "No analytics provider") {
		t.Fatalf("disabled tracking disclosure = %q", got)
	}
	if got := trackingDisclosure("matomo"); got != "Analytics tracking is configured with Matomo. It is loaded only after you consent to analytics cookies." {
		t.Fatalf("configured tracking disclosure = %q", got)
	}
	if got := trackingDisclosure("unknown"); !strings.Contains(got, "No analytics provider") {
		t.Fatalf("unknown tracking disclosure = %q", got)
	}
}

func TestPublicRoutes(t *testing.T) {
	handler := testHandler(t)
	cases := []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{"/", http.StatusOK, "Quotes"},
		{"/?category=programming", http.StatusOK, "value=\"programming\""},
		{"/random?category=programming", http.StatusOK, "Programming"},
		{"/random?category=unknown", http.StatusNotFound, "Not found"},
		{"/quotes/1", http.StatusOK, "A good beginning is a promise kept to your future self."},
		{"/quotes/999999", http.StatusNotFound, "Not found"},
		{"/server/about", http.StatusOK, "public domain under CC0"},
		{"/server/terms", http.StatusOK, "dedicated to the public domain under CC0 1.0 Universal"},
		{"/security.txt", http.StatusNotFound, "Not found"},
		{"/server/help", http.StatusOK, "Help"},
		{"/server/help/mcp", http.StatusOK, "MCP"},
		{"/server/dpo", http.StatusOK, "Data protection contact"},
		{"/server/security", http.StatusOK, "Security"},
		{"/server/preferences", http.StatusOK, "Preferences"},
		{"/server/preferences/sync", http.StatusOK, "Sync preferences"},
		{"/server/privacy", http.StatusOK, "Privacy"},
		{"/server/terms", http.StatusOK, "Terms"},
		{"/server/healthz", http.StatusOK, "Server Statistics"},
		{"/api/healthz", http.StatusOK, `"status": "degraded"`},
		{"/api/v1/server/healthz", http.StatusOK, `"version": "test"`},
		{"/api/v1/server/healthz.txt", http.StatusOK, "checks.database: ok"},
		{"/api/v1/categories", http.StatusOK, `"programming"`},
		{"/api/v1/quotes", http.StatusOK, `"pagination"`},
		{"/api/v1/quotes?category=anime&limit=2", http.StatusOK, `"limit": 2`},
		{"/api/v1/quotes?author=Mira%20Vale", http.StatusOK, `"total": 1`},
		{"/api/v1/categories/anime/quotes", http.StatusOK, `"category": "anime"`},
		{"/api/v1/quotes/random?category=programming", http.StatusOK, `"category": "programming"`},
		{"/api/v1/quotes/1", http.StatusOK, `"id": 1`},
		{"/api/v1/quotes/invalid", http.StatusBadRequest, `"error": "BAD_REQUEST"`},
		{"/api/v1/quotes/999999", http.StatusNotFound, `"error": "NOT_FOUND"`},
		{"/api/v1/quotes?limit=1001", http.StatusBadRequest, `"error": "BAD_REQUEST"`},
		{"/api/v1/categories/unknown/quotes", http.StatusNotFound, `"error": "NOT_FOUND"`},
		{"/api/v1/server/swagger", http.StatusOK, `"openapi": "3.1.0"`},
		{"/api/swagger", http.StatusOK, `"openapi": "3.1.0"`},
		{"/server/docs/swagger", http.StatusOK, "OpenAPI JSON specification"},
		{"/server/docs/graphql", http.StatusOK, "GraphQL explorer"},
		{"/manifest.webmanifest", http.StatusOK, `"name":"Quotes API"`},
		{"/manifest.json", http.StatusOK, `"purpose":"any maskable"`},
		{"/static/icon-192.svg?v=test", http.StatusOK, "<svg"},
		{"/static/icon-512.svg?v=test", http.StatusOK, "<svg"},
		{"/sw.js", http.StatusOK, "addEventListener"},
		{"/.well-known/security.txt", http.StatusOK, "security/advisories"},
		{"/missing", http.StatusNotFound, "The requested page does not exist"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			request := browserRequest(http.MethodGet, tc.path, nil)
			if tc.path == "/server/healthz" {
				request.Header.Set("Accept", "text/html")
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, body = %s, want %d", response.Code, response.Body.String(), tc.wantStatus)
			}
			if !strings.Contains(response.Body.String(), tc.wantBody) {
				t.Fatalf("body does not contain %q: %s", tc.wantBody, response.Body.String())
			}
			if response.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Fatal("public CORS policy is missing")
			}
		})
	}
}

func TestAboutAPIIncludesPublicPageAttributionAndBuildData(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/about", nil)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("about API status = %d, body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Data struct {
			OriginalContent string              `json:"original_content"`
			Version         string              `json:"version"`
			BuildDate       string              `json:"build_date"`
			Attribution     []map[string]string `json:"attribution"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Data.OriginalContent, "AI assistance") || payload.Data.Version == "" || payload.Data.BuildDate == "" {
		t.Fatalf("about API omitted attribution or build data: %#v", payload.Data)
	}
	if len(payload.Data.Attribution) != 1 || payload.Data.Attribution[0]["url"] != "https://db-ip.com/" {
		t.Fatalf("about API attribution = %#v", payload.Data.Attribution)
	}
}

func TestPrivacyAPIReportsGPCOptOutAndPageDisclosure(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/privacy", nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Sec-GPC", "1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("privacy API status = %d, body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Data struct {
			CCPA struct {
				UserOptedOut bool `json:"user_opted_out"`
				GPCSignal    bool `json:"gpc_signal"`
			} `json:"ccpa"`
			Content struct {
				TLSDisclosure string `json:"tls_disclosure"`
				Reporting     string `json:"reporting"`
			} `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Data.CCPA.UserOptedOut || !payload.Data.CCPA.GPCSignal {
		t.Fatalf("privacy API did not honor GPC: %#v", payload.Data.CCPA)
	}
	if payload.Data.Content.TLSDisclosure == "" || payload.Data.Content.Reporting == "" {
		t.Fatalf("privacy API omitted page disclosures: %#v", payload.Data.Content)
	}
}

func TestHelpAPIIncludesOverlayRuntimeState(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/help", nil)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var payload struct {
		Data struct {
			Runtime map[string]json.RawMessage `json:"runtime"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Data.Runtime) != 2 || len(payload.Data.Runtime["tor"]) == 0 || len(payload.Data.Runtime["i2p"]) == 0 {
		t.Fatalf("help API runtime data = %#v", payload.Data.Runtime)
	}
}

func TestHealthTextIncludesOverlayAddresses(t *testing.T) {
	response := httptest.NewRecorder()
	writeFrontendHealthText(response, httptest.NewRequest(http.MethodGet, "http://quotes.example/server/healthz", nil), healthResponse{
		Project:         healthProject{Name: "Quotes", Tagline: "Tagline"},
		Status:          "healthy",
		DegradedReasons: []string{"config_migration_failed"},
		Features: healthFeatures{
			Tor: healthOverlay{Enabled: true, Running: true, State: "healthy", Status: "connected", Hostname: "abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrstuvwxyz234567.onion"},
			I2P: healthOverlay{Enabled: true, Running: true, State: "healthy", Status: "healthy", Hostname: "abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrstuvwxyz234567.b32.i2p", Provider: "i2pd"},
		},
	}, "en")
	for _, expected := range []string{
		"Tor Hidden Service: Connected",
		"http://abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrstuvwxyz234567.onion",
		"I2P Eepsite: Running (i2pd)",
		"http://abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrstuvwxyz234567.b32.i2p",
		"Degraded reasons",
		"A legacy configuration value could not be migrated",
	} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("health text missing %q", expected)
		}
	}
}

func TestI2PHealthStatusNormalization(t *testing.T) {
	cases := []struct {
		state   string
		enabled bool
		status  string
	}{
		{"disabled", false, "disabled"},
		{"no_provider", false, "disabled"},
		{"starting", true, "starting"},
		{"building", true, "starting"},
		{"running", true, "healthy"},
		{"error", true, "unavailable"},
	}
	for _, test := range cases {
		t.Run(test.state, func(t *testing.T) {
			got := i2pHealthOverlay(overlay.I2PStatus{Enabled: test.state != "disabled" && test.state != "no_provider", State: test.state})
			if got.Enabled != test.enabled || got.Status != test.status {
				t.Fatalf("state %q normalized to enabled=%t status=%q", test.state, got.Enabled, got.Status)
			}
		})
	}
}

func TestContentNegotiationFormatsFrontendAndAPIRoutes(t *testing.T) {
	handler := testHandler(t)
	for _, test := range []struct {
		path, accept, wantType, contains string
	}{
		{"/server/about", "text/plain", "text/plain", "About Quotes"},
		{"/server/about", "application/json", "application/json", "Quotes"},
		{"/api/v1/server/about", "text/plain", "text/plain", "Quotes"},
		{"/api/v1/server/help/mcp", "text/plain", "text/plain", "MCP"},
		{"/api/v1/categories", "text/plain", "text/plain", "programming"},
	} {
		t.Run(test.path+" "+test.accept, func(t *testing.T) {
			request := browserRequest(http.MethodGet, test.path, nil)
			request.Header.Set("Accept", test.accept)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, test.wantType) {
				t.Fatalf("content type = %q, want prefix %q; body: %s", got, test.wantType, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), test.contains) {
				t.Fatalf("response does not contain %q: %s", test.contains, response.Body.String())
			}
		})
	}
	request := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("Accept", "*/*")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("HTTP tool response content type = %q", response.Header().Get("Content-Type"))
	}
}

func TestTextBrowserReceivesNoScriptHTML(t *testing.T) {
	handler := testHandler(t)
	request := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("User-Agent", "Lynx/2.9.0")
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("text browser response: status=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
	}
	if strings.Contains(response.Body.String(), "<script") || strings.Contains(response.Body.String(), "<noscript") {
		t.Fatalf("text browser response contains script markup: %s", response.Body.String())
	}
}

func TestHealthContentNegotiationAndPageSections(t *testing.T) {
	handler := testHandler(t)
	tests := []struct{ path, accept, contains, excludes string }{
		{"/server/healthz", "text/html", "Server Statistics", "project.name:"},
		{"/server/healthz", "text/plain", "Quotes - A thought", "project.name:"},
		{"/api/v1/server/healthz", "text/plain", "project.name: Quotes", "<html"},
		{"/api/v1/server/healthz", "application/json", `"project"`, `"ok":`},
	}
	for _, test := range tests {
		t.Run(test.path+" "+test.accept, func(t *testing.T) {
			request := browserRequest(http.MethodGet, test.path, nil)
			request.Header.Set("Accept", test.accept)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if !strings.Contains(body, test.contains) {
				t.Errorf("body lacks %q: %s", test.contains, body)
			}
			if strings.Contains(body, test.excludes) {
				t.Errorf("body unexpectedly contains %q", test.excludes)
			}
		})
	}
}

func TestHealthHTMLUsesCanonicalTitleFieldsAndStatusBanner(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/server/healthz", nil)
	request.Header.Set("Accept", "text/html")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	body := response.Body.String()
	for _, expected := range []string{
		"<title>Quotes - Health Status</title>",
		"📦 Quotes",
		"Server Statistics",
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("health page is missing %q", expected)
		}
	}
	jsonRequest := browserRequest(http.MethodGet, "/server/healthz", nil)
	jsonRequest.Header.Set("Accept", "application/json")
	jsonResponse := httptest.NewRecorder()
	handler.ServeHTTP(jsonResponse, jsonRequest)
	var health struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(jsonResponse.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	banners := map[string]string{
		"healthy": "All Systems Operational", "degraded": "Degraded Performance", "unhealthy": "Systems Unhealthy",
		"restart_required": "Restart Required", "maintenance": "Maintenance in Progress", "shutting_down": "Shutting Down",
	}
	banner, exists := banners[health.Status]
	if !exists || !strings.Contains(body, banner) {
		t.Errorf("health page banner does not match status %q", health.Status)
	}
	statusIndex := strings.Index(body, "status-banner")
	versionIndex := strings.Index(body, "health-version")
	if statusIndex < 0 || versionIndex <= statusIndex {
		t.Error("health status banner does not appear between project identification and version details")
	}
	ordered := []string{"📦 Quotes", "Version", "Go version", "Build commit", "Uptime", "Mode", "Features", "Component Status", "Server Statistics"}
	last := -1
	for _, label := range ordered {
		index := strings.Index(body, label)
		if index < 0 || index <= last {
			t.Errorf("health page field %q is missing or out of canonical order", label)
		}
		last = index
	}
}

func TestCompactHealthUptime(t *testing.T) {
	for _, test := range []struct {
		duration time.Duration
		want     string
	}{{45 * time.Second, "45s"}, {24 * time.Minute, "24m"}, {2*time.Hour + 16*time.Minute, "2h 16m"}, {24*time.Hour + time.Hour + 4*time.Minute, "1d 1h"}} {
		if got := compactUptime(test.duration); got != test.want {
			t.Errorf("compactUptime(%s) = %q, want %q", test.duration, got, test.want)
		}
	}
}

func TestServiceWorkerWaitsForApprovalAndHasOfflineFallback(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/sw.js", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	body := response.Body.String()
	for _, fragment := range []string{"NAV_TIMEOUT_MS=8000", "SKIP_WAITING", "quotes-cache-test", "offlineResponse(request)", "status:503", "status:504", "url.pathname.startsWith('/api/')", "ignoreSearch:true"} {
		if !strings.Contains(body, fragment) {
			t.Errorf("service worker is missing %q", fragment)
		}
	}
	if !strings.Contains(body, "runtime|swagger-theme|graphql-theme") {
		t.Fatal("service worker does not network-first fetch generated stylesheets")
	}
	precache := strings.SplitN(strings.SplitN(body, "const ASSETS=", 2)[1], ";", 2)[0]
	for _, generated := range []string{"runtime.css", "swagger-theme.css", "graphql-theme.css"} {
		if strings.Contains(precache, generated) {
			t.Errorf("service worker precaches generated stylesheet %q", generated)
		}
	}
	if strings.Contains(body, "then(()=>self.skipWaiting())") {
		t.Fatal("service worker activates updates before the user accepts")
	}
	if response.Header().Get("Cache-Control") != "no-cache" || response.Header().Get("ETag") == "" {
		t.Fatalf("service worker cache headers: %v", response.Header())
	}
}

func TestGeneratedStylesheetsAreLayeredAndCacheValidated(t *testing.T) {
	handler := testHandler(t)
	for _, test := range []struct {
		path      string
		fragments []string
	}{
		{path: "/static/css/runtime.css", fragments: []string{"@layer tokens", "--toast-duration: 3s", "--toast-duration-warning: 5s", "--toast-inline-end: calc(var(--space-4) + env(safe-area-inset-right))"}},
		{path: "/static/css/swagger-theme.css", fragments: []string{"@import url(\"/static/vendor/swagger-ui/swagger-ui.css\") layer(reset)", "@layer pages", `[id="swagger-ui"]`}},
		{path: "/static/css/graphql-theme.css", fragments: []string{"@import url(\"/static/vendor/graphiql/graphiql.min.css\") layer(reset)", "@layer pages", `[id="graphiql"]`}},
	} {
		request := browserRequest(http.MethodGet, test.path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Header().Get("ETag") == "" {
			t.Fatalf("GET %s: status=%d headers=%v", test.path, response.Code, response.Header())
		}
		if response.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("GET %s cache policy = %q", test.path, response.Header().Get("Cache-Control"))
		}
		for _, fragment := range test.fragments {
			if !strings.Contains(response.Body.String(), fragment) {
				t.Errorf("GET %s stylesheet is missing %q", test.path, fragment)
			}
		}
		request = browserRequest(http.MethodGet, test.path, nil)
		request.Header.Set("If-None-Match", response.Header().Get("ETag"))
		cached := httptest.NewRecorder()
		handler.ServeHTTP(cached, request)
		if cached.Code != http.StatusNotModified {
			t.Errorf("GET %s with matching ETag: status=%d", test.path, cached.Code)
		}
	}
}

func TestRuntimeStylesheetAssetStampIncludesConfiguration(t *testing.T) {
	settings := &config.Get().Server.Notifications.WebUI
	original := *settings
	t.Cleanup(func() { *settings = original })
	first := assetURL("/static/css/runtime.css", "build")
	settings.Duration++
	second := assetURL("/static/css/runtime.css", "build")
	if first == second || !strings.HasPrefix(first, "/static/css/runtime.css?v=build-") {
		t.Fatalf("runtime stylesheet stamps did not track configuration: %q, %q", first, second)
	}
}

func TestRuntimeStylesheetReflectsConfiguredToastValues(t *testing.T) {
	handler := testHandler(t)
	settings := &config.Get().Server.Notifications.WebUI
	original := *settings
	t.Cleanup(func() { *settings = original })
	settings.Position = "bottom-left"
	settings.Duration = 0
	settings.WarningDuration = 9
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, browserRequest(http.MethodGet, "/static/css/runtime.css", nil))
	for _, fragment := range []string{"--toast-duration: 0s", "--toast-duration-warning: 9s", "--toast-block-end: calc(var(--space-4) + env(safe-area-inset-bottom))", "--toast-inline-start: calc(var(--space-4) + env(safe-area-inset-left))"} {
		if !strings.Contains(response.Body.String(), fragment) {
			t.Errorf("configured runtime CSS is missing %q", fragment)
		}
	}
}

func TestNotFoundPageUsesSharedThemedLayout(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/missing", nil)
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(testPreferencesConsent(t))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("not-found response: status=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
	}
	for _, fragment := range []string{`class="theme-light"`, `id="navigation"`, `class="site-footer"`, `href="/"`} {
		if !strings.Contains(response.Body.String(), fragment) {
			t.Errorf("not-found page missing %q", fragment)
		}
	}
}

func TestServerRenderedPageConformance(t *testing.T) {
	handler := testHandler(t)
	paths := []string{
		"/", "/random", "/quotes/1", "/server/about", "/server/help",
		"/server/help/mcp", "/server/dpo", "/server/security",
		"/server/security/policy", "/server/security/thanks", "/server/privacy",
		"/server/terms", "/server/preferences", "/server/preferences/tokens", "/server/preferences/sync",
		"/server/healthz", "/server/docs/swagger", "/server/docs/graphql",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			request := browserRequest(http.MethodGet, path, nil)
			request.Header.Set("Accept", "text/html")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
				t.Fatalf("page response: status=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
			}
			for _, fragment := range []string{`<html lang="en"`, `<meta charset="utf-8">`, `<meta name="viewport"`, `<link rel="manifest" href="/manifest.json">`, `src="/static/js/app.js?v=test"`, `<title>`, `id="main-content"`, `id="navigation"`, `class="skip-link"`, `class="site-footer"`} {
				if !strings.Contains(body, fragment) {
					t.Errorf("page %s missing %q: %s", path, fragment, body)
				}
			}
		})
	}
	request := browserRequest(http.MethodGet, "/server/about?lang=ar", nil)
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(testPreferencesConsent(t))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !strings.Contains(response.Body.String(), `<html lang="ar" dir="rtl" class="theme-light">`) {
		t.Fatalf("localized theme metadata missing: %s", response.Body.String())
	}
}

func TestInvalidBrowserPaginationUsesThemedErrorPage(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/?page=not-a-number", nil)
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(testPreferencesConsent(t))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("invalid page response: status=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
	}
	if !strings.Contains(response.Body.String(), `class="theme-light"`) || !strings.Contains(response.Body.String(), "Page must be a positive integer") {
		t.Fatalf("invalid page did not render a themed error page: %s", response.Body.String())
	}
}

func TestGraphQL(t *testing.T) {
	handler := testHandler(t)
	for _, tc := range []struct {
		path  string
		query string
		want  string
	}{
		{"/api/graphql", `{ randomQuote(category: "anime") { id category } }`, `"category": "anime"`},
		{"/api/v1/server/graphql", `{ quote(id: 1) { id quote author category } }`, `"id": 1`},
		{"/api/graphql", `{ categories { name count } }`, `"name": "quotes"`},
		{"/api/graphql", `{ quotes(category: "programming", page: 1, limit: 1) { id quote category } }`, `"category": "programming"`},
	} {
		t.Run(tc.path+tc.query, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"query": tc.query})
			if err != nil {
				t.Fatal(err)
			}
			request := browserRequest(http.MethodPost, tc.path, bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), tc.want) {
				t.Fatalf("status=%d body=%s; want %q", response.Code, response.Body.String(), tc.want)
			}
		})
	}
	missingQuery := httptest.NewRecorder()
	handler.ServeHTTP(missingQuery, browserRequest(http.MethodGet, "/api/graphql?lang=es", nil))
	if missingQuery.Code != http.StatusBadRequest || !strings.Contains(missingQuery.Body.String(), `"error": "BAD_REQUEST"`) || !strings.Contains(missingQuery.Body.String(), i18n.Translate("es", "graphql.errors.query_required")) {
		t.Fatalf("missing GraphQL query was not translated: %s", missingQuery.Body.String())
	}
	invalidQueryBody, err := json.Marshal(map[string]string{"query": `{ unknownField }`})
	if err != nil {
		t.Fatal(err)
	}
	invalidQuery := httptest.NewRecorder()
	request := browserRequest(http.MethodPost, "/api/graphql?lang=es", bytes.NewReader(invalidQueryBody))
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(invalidQuery, request)
	if !strings.Contains(invalidQuery.Body.String(), i18n.Translate("es", "graphql.errors.query_failed")) {
		t.Fatalf("invalid GraphQL query error was not translated: %s", invalidQuery.Body.String())
	}
}

func TestTrustedProxyClientIPResolution(t *testing.T) {
	tests := []struct {
		name, remote, header, value string
		trusted                     []string
		want                        string
	}{
		{name: "untrusted peer ignores headers", remote: "198.51.100.10:80", header: "X-Forwarded-For", value: "203.0.113.4", want: "198.51.100.10"},
		{name: "walks trusted chain from right", remote: "10.0.0.1:80", header: "X-Forwarded-For", value: "198.51.100.4, 10.0.0.2", trusted: []string{"10.0.0.0/8"}, want: "198.51.100.4"},
		{name: "normalizes mapped peer", remote: "[::ffff:192.0.2.1]:80", want: "192.0.2.1"},
		{name: "normalizes bracketed IPv6", remote: "[2001:DB8::1]:443", want: "2001:db8::1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := browserRequest(http.MethodGet, "/", nil)
			request.RemoteAddr = test.remote
			if test.header != "" {
				request.Header.Set(test.header, test.value)
			}
			var got string
			handler := resolveClientIP(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) { got = clientIP(request) }), config.TrustedProxiesConfig{Additional: test.trusted, ClientIPHeader: "auto"})
			handler.ServeHTTP(httptest.NewRecorder(), request)
			if got != test.want {
				t.Fatalf("resolved client IP = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRequestSchemeUsesOnlyTrustedProxyHeaders(t *testing.T) {
	for _, test := range []struct {
		name    string
		target  string
		trusted []string
		header  string
		value   string
		torHost string
		want    string
	}{
		{name: "TLS connection", target: "https://quotes.test/", want: "https"},
		{name: "untrusted proxy header ignored", target: "http://quotes.test/", header: "X-Forwarded-Proto", value: "https", want: "http"},
		{name: "trusted forwarded proto", target: "http://quotes.test/", trusted: []string{"192.0.2.1/32"}, header: "X-Forwarded-Proto", value: "https", want: "https"},
		{name: "trusted forwarded proto list skips unknown first value", target: "http://quotes.test/", trusted: []string{"192.0.2.1/32"}, header: "X-Forwarded-Proto", value: "unknown, https", want: "https"},
		{name: "trusted forwarded ssl fallback", target: "http://quotes.test/", trusted: []string{"192.0.2.1/32"}, header: "X-Forwarded-Ssl", value: "on", want: "https"},
		{name: "trusted url scheme fallback", target: "http://quotes.test/", trusted: []string{"192.0.2.1/32"}, header: "X-Url-Scheme", value: "https", want: "https"},
		{name: "unconfigured onion host is not treated as Tor", target: "https://service.onion/", want: "https"},
		{name: "configured Tor host bypasses proxy scheme", target: "https://service.onion/", trusted: []string{"192.0.2.1/32"}, header: "X-Forwarded-Proto", value: "https", torHost: "service.onion", want: "http"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.target, nil)
			request.RemoteAddr = "192.0.2.1:1234"
			if test.header != "" {
				request.Header.Set(test.header, test.value)
			}
			if test.torHost != "" {
				request = request.WithContext(context.WithValue(request.Context(), torHostnameContextKey{}, test.torHost))
			}
			var got string
			resolveClientIP(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = requestScheme(r)
			}), config.TrustedProxiesConfig{Additional: test.trusted}).ServeHTTP(httptest.NewRecorder(), request)
			if got != test.want {
				t.Fatalf("requestScheme() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRequestOriginUsesOnlyTheConfiguredTorAddress(t *testing.T) {
	t.Setenv("DOMAIN", "")
	request := httptest.NewRequest(http.MethodGet, "https://service.onion/", nil)
	request.RemoteAddr = "192.0.2.1:1234"
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Host", "clearnet.example.test")
	request = request.WithContext(context.WithValue(request.Context(), torHostnameContextKey{}, "service.onion"))
	if got := requestOrigin(request); got != "http://service.onion" {
		t.Fatalf("configured Tor request origin = %q", got)
	}
	request = request.WithContext(context.Background())
	if got := requestOrigin(request); got == "http://service.onion" {
		t.Fatal("unconfigured .onion host was treated as the Tor service")
	}
}

func TestRequestOriginResolvesAndValidatesHosts(t *testing.T) {
	useDevelopmentMode(t)
	for _, test := range []struct {
		name      string
		target    string
		domain    string
		trusted   bool
		forwarded string
		port      string
		want      string
	}{
		{name: "request host without domain restriction", target: "https://quotes.test/", domain: "quotes.test", want: "https://quotes.test"},
		{name: "untrusted forwarded host ignored", target: "https://quotes.test/", domain: "quotes.test", forwarded: "evil.test", want: "https://quotes.test"},
		{name: "trusted forwarded host accepted", target: "https://quotes.test/", domain: "quotes.test", trusted: true, forwarded: "www.quotes.test", want: "https://www.quotes.test"},
		{name: "trusted forwarded port accepted", target: "https://quotes.test/", domain: "quotes.test", trusted: true, forwarded: "quotes.test", port: "8443", want: "https://quotes.test:8443"},
		{name: "invalid forwarded port ignored", target: "https://quotes.test/", domain: "quotes.test", trusted: true, forwarded: "quotes.test", port: "65536", want: "https://quotes.test"},
		{name: "domain mismatch falls back to configured host", target: "https://evil.test/", domain: "quotes.test,api.quotes.test", want: "https://quotes.test"},
		{name: "trusted host must match configured domain", target: "https://quotes.test/", domain: "quotes.test", trusted: true, forwarded: "evil.test", want: "https://quotes.test"},
		{name: "invalid request host uses configured host", target: "http://bad..test/", domain: "quotes.test", want: "http://quotes.test"},
		{name: "invalid host without configured domain is rejected", target: "http://bad..test/", want: ""},
		{name: "IP request host uses configured host", target: "http://192.0.2.10/", domain: "quotes.test", want: "http://quotes.test"},
		{name: "non-own request host uses configured host", target: "http://evil.test/", domain: "quotes.test", want: "http://quotes.test"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DOMAIN", test.domain)
			request := httptest.NewRequest(http.MethodGet, test.target, nil)
			request.RemoteAddr = "192.0.2.1:1234"
			if test.forwarded != "" {
				request.Header.Set("X-Forwarded-Host", test.forwarded)
			}
			if test.port != "" {
				request.Header.Set("X-Forwarded-Port", test.port)
			}
			var got string
			trusted := []string(nil)
			if test.trusted {
				trusted = []string{"192.0.2.1/32"}
			}
			resolveClientIP(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = requestOrigin(r)
			}), config.TrustedProxiesConfig{Additional: trusted}).ServeHTTP(httptest.NewRecorder(), request)
			if got != test.want {
				t.Fatalf("requestOrigin() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestValidRequestHostUsesModeSpecificRules(t *testing.T) {
	previous := mode.Get()
	if err := mode.Set("production"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := mode.Set(string(previous)); err != nil {
			t.Errorf("restore application mode: %v", err)
		}
	})
	for _, host := range []string{"api.example.com", "my.server.domain.co.uk"} {
		if !validRequestHost(host) {
			t.Errorf("production rejected valid host %q", host)
		}
	}
	for _, host := range []string{"localhost", "dev.local", "quotes.example.test", "singlelabel", "192.0.2.1"} {
		if validRequestHost(host) {
			t.Errorf("production accepted invalid host %q", host)
		}
	}
	if err := mode.Set("development"); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"localhost", "quotes.example.test"} {
		if !validRequestHost(host) {
			t.Errorf("development rejected valid host %q", host)
		}
	}
	if validRequestHost("singlelabel") || validRequestHost("192.0.2.1") {
		t.Fatal("development accepted a single-label or IP host")
	}
}

func TestMCPAuthenticationProtocolAndTools(t *testing.T) {
	store, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithToken(store, "test", config.DefaultConfig().Server.RateLimit, "operator-secret")
	requestMCP := func(method string, params map[string]interface{}, token string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]interface{}{
			"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
			"_meta": map[string]string{"io.modelcontextprotocol/protocolVersion": mcpProtocolVersion},
		})
		if err != nil {
			t.Fatal(err)
		}
		request := browserRequest(http.MethodPost, "/api/v1/server/mcp", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
		request.Header.Set("Mcp-Method", method)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		if name, ok := params["name"].(string); ok {
			request.Header.Set("Mcp-Name", name)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	if response := requestMCP("tools/list", nil, ""); response.Code != http.StatusUnauthorized || !strings.Contains(response.Body.String(), "Authentication is required") {
		t.Fatalf("missing token response: status=%d body=%s", response.Code, response.Body.String())
	}
	if response := requestMCP("tools/list", nil, "wrong-token"); response.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token status = %d, body=%s", response.Code, response.Body.String())
	}
	response := requestMCP("tools/list", nil, "operator-secret")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "quotes_list") || !strings.Contains(response.Body.String(), "categories_list") {
		t.Fatalf("tool list response: status=%d body=%s", response.Code, response.Body.String())
	}
	response = requestMCP("tools/call", map[string]interface{}{"name": "quotes_random", "arguments": map[string]interface{}{"category": "programming"}}, "operator-secret")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "programming") {
		t.Fatalf("tool call response: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestErrorAndTextResponses(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/api/v1/quotes/random?category=anime", nil)
	request.Header.Set("Accept", "text/plain")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.HasSuffix(response.Body.String(), "\n") || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("plain response: status=%d headers=%v body=%q", response.Code, response.Header(), response.Body.String())
	}
	request = browserRequest(http.MethodGet, "/api/v1/quotes/random?category=invalid", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var problem errorResponse
	if err := json.Unmarshal(response.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusBadRequest || problem.OK || problem.Error != "BAD_REQUEST" || problem.Message == "" {
		t.Fatalf("error response = status %d, %#v", response.Code, problem)
	}
}

func TestPreferenceThemeCookieAndSync(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/server/preferences", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	csrf := response.Result().Cookies()
	var csrfValue string
	for _, cookie := range csrf {
		if cookie.Name == csrfCookieName {
			csrfValue = cookie.Value
		}
	}
	if csrfValue == "" || !strings.Contains(response.Body.String(), "name=\"csrf_token\"") || !strings.Contains(response.Body.String(), `name="csrf_token" value="`+csrfValue+`"`) {
		t.Fatalf("preferences page did not provide a CSRF token: headers=%v", response.Header())
	}
	for _, cookie := range csrf {
		if cookie.Name == csrfCookieName && (cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode) {
			t.Fatalf("CSRF cookie posture = HttpOnly:%t SameSite:%v", cookie.HttpOnly, cookie.SameSite)
		}
	}
	consentCookie := testPreferencesConsent(t)
	request = browserRequest(http.MethodPost, "/server/preferences", strings.NewReader("csrf_token="+csrfValue+"&theme=light&redirect=%2Fserver%2Fpreferences"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrfValue})
	request.AddCookie(consentCookie)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("preference save status = %d, body=%s", response.Code, response.Body.String())
	}
	var theme *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" {
			theme = cookie
		}
	}
	if theme == nil || theme.Name != "theme" || theme.Value != "light" || theme.Path != "/" || theme.MaxAge <= 0 {
		t.Fatalf("theme cookie = %#v", theme)
	}

	request = browserRequest(http.MethodGet, "/server/preferences/sync", nil)
	request.AddCookie(theme)
	request.AddCookie(consentCookie)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Sync preferences") || !strings.Contains(response.Body.String(), "theme=light") {
		t.Fatalf("sync page does not export current preference: status=%d body=%s", response.Code, response.Body.String())
	}

	request = browserRequest(http.MethodGet, "/server/preferences/sync/import?code=dGhlbWU9YXV0bw", nil)
	request.AddCookie(consentCookie)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("sync import status = %d, body=%s", response.Code, response.Body.String())
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" && cookie.Value == "auto" {
			return
		}
	}
	t.Fatalf("sync import did not apply theme cookie: %v", response.Result().Cookies())
}

func TestPreferenceSyncSubmitRequiresConsentAndValidCSRF(t *testing.T) {
	handler := testHandler(t)
	page := httptest.NewRecorder()
	handler.ServeHTTP(page, browserRequest(http.MethodGet, "/server/preferences/sync", nil))
	var csrf string
	for _, cookie := range page.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			csrf = cookie.Value
		}
	}
	if csrf == "" {
		t.Fatal("preference sync page omitted the CSRF cookie")
	}
	post := func(consent bool, token string) *httptest.ResponseRecorder {
		form := url.Values{"csrf_token": {token}, "theme": {"dark"}, "lang": {"es"}}
		request := browserRequest(http.MethodPost, "/server/preferences/sync", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
		if consent {
			request.AddCookie(testPreferencesConsent(t))
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	blocked := post(false, csrf)
	if blocked.Code != http.StatusSeeOther || !strings.Contains(blocked.Header().Get("Location"), "consent_required") {
		t.Fatalf("no-consent sync submit = %d redirect %q", blocked.Code, blocked.Header().Get("Location"))
	}
	for _, cookie := range blocked.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			t.Fatalf("preferences were persisted without consent: %#v", cookie)
		}
	}
	accepted := post(true, csrf)
	if accepted.Code != http.StatusSeeOther || strings.Contains(accepted.Header().Get("Location"), "consent_required") {
		t.Fatalf("consented sync submit = %d redirect %q", accepted.Code, accepted.Header().Get("Location"))
	}
	foundTheme, foundLanguage := false, false
	for _, cookie := range accepted.Result().Cookies() {
		foundTheme = foundTheme || cookie.Name == "theme" && cookie.Value == "dark"
		foundLanguage = foundLanguage || cookie.Name == "lang" && cookie.Value == "es"
	}
	if !foundTheme || !foundLanguage {
		t.Fatalf("consented sync cookies missing: %#v", accepted.Result().Cookies())
	}
	invalid := post(true, "invalid-csrf-token")
	if invalid.Code != http.StatusForbidden {
		t.Fatalf("invalid CSRF sync submit status = %d, want 403", invalid.Code)
	}
}

func TestPreferenceCookiesRequireConsent(t *testing.T) {
	handler := testHandler(t)
	csrf := testCSRFToken(t, handler)
	request := browserRequest(http.MethodPost, "/server/preferences", strings.NewReader("csrf_token="+url.QueryEscape(csrf)+"&theme=light&redirect=%2Fserver%2Fpreferences"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || !strings.Contains(response.Header().Get("Location"), "consent_required=1") {
		t.Fatalf("unconsented preference save: status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" {
			t.Fatalf("preference cookie was written without consent: %#v", cookie)
		}
	}
}

func TestAPIShadowPreferencesEnforceConsent(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{"theme":"light","lang":"fr"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var blocked struct {
		Data preferenceState `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &blocked); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || !blocked.Data.ConsentRequired || len(blocked.Data.Applied) != 0 || len(blocked.Data.Ignored) != 2 {
		t.Fatalf("API write without consent: status=%d state=%#v body=%s", response.Code, blocked, response.Body.String())
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			t.Fatalf("API wrote preferences without consent: %#v", cookie)
		}
	}
	request = browserRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{"theme":"light","lang":"fr"}`))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(testPreferencesConsent(t))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var applied struct {
		Data preferenceState `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &applied); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || applied.Data.ConsentRequired || len(applied.Data.Applied) != 2 {
		t.Fatalf("API write after consent: status=%d state=%#v body=%s", response.Code, applied, response.Body.String())
	}
}

func TestConsentBannerAndChoiceHandler(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/server/about", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `id="cookie-consent" class="site-banner cookie-banner"`) || strings.Contains(response.Body.String(), "cookie-banner--top") {
		t.Fatalf("consent banner missing: status=%d body=%s", response.Code, response.Body.String())
	}
	var csrf string
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			csrf = cookie.Value
		}
	}
	if csrf == "" {
		t.Fatal("consent banner response did not set the CSRF cookie")
	}
	request = browserRequest(http.MethodPost, "/server/consent", strings.NewReader("csrf_token="+url.QueryEscape(csrf)+"&choice=accept&redirect=%2Fserver%2Fabout"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/server/about" {
		t.Fatalf("consent choice response: status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == consentCookieName {
			consentRequest := httptest.NewRequest(http.MethodGet, "/", nil)
			consentRequest.AddCookie(cookie)
			consent, valid := readCookieConsent(consentRequest)
			if !valid || !consent.Preferences {
				t.Fatalf("accepted consent cookie invalid: %#v", cookie)
			}
			return
		}
	}
	t.Fatal("accepted consent cookie was not written")
}

func TestSecurityPolicyAndExternalPolicyURLs(t *testing.T) {
	policy := securityPolicyMarkdown("en")
	if !strings.Contains(policy, "90 days") || !strings.Contains(policy, "Safe harbor") {
		t.Fatalf("security policy is missing required disclosure terms: %q", policy)
	}
	for _, test := range []struct {
		value string
		want  bool
	}{
		{"https://privacy.example.test/policy", true},
		{"http://privacy.example.test/policy", true},
		{"javascript:alert(1)", false},
		{"//privacy.example.test/policy", false},
		{"https://" + "user" + ":" + "password" + "@" + "privacy.example.test/policy", false},
		{"", false},
	} {
		if got := safeExternalURL(test.value); got != test.want {
			t.Errorf("safeExternalURL(%q) = %t, want %t", test.value, got, test.want)
		}
	}
}

func TestGlobalPrivacyControlBlocksConsentAcceptance(t *testing.T) {
	handler := testHandler(t)
	csrf := testCSRFToken(t, handler)
	request := browserRequest(http.MethodPost, "/server/consent", strings.NewReader("csrf_token="+url.QueryEscape(csrf)+"&choice=accept"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Sec-GPC", "1")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("GPC consent response status = %d", response.Code)
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == consentCookieName {
			consentRequest := httptest.NewRequest(http.MethodGet, "/", nil)
			consentRequest.AddCookie(cookie)
			consent, valid := readCookieConsent(consentRequest)
			if !valid || consent.Preferences || consent.Analytics {
				t.Fatalf("GPC accept enabled optional cookies: %#v", consent)
			}
			return
		}
	}
	t.Fatal("GPC consent response did not record the essential choice")
}

func TestCCPAOptOutIsConfigurableAndPersisted(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  privacy:\n    data:\n      sold: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(configPath); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		resetPath := filepath.Join(t.TempDir(), "server.yml")
		if err := os.WriteFile(resetPath, []byte("server: {}\n"), 0600); err != nil {
			t.Error(err)
			return
		}
		if _, err := config.Load(resetPath); err != nil {
			t.Error(err)
		}
	})
	handler := testHandler(t)
	request := browserRequest(http.MethodGet, "/server/preferences", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !strings.Contains(response.Body.String(), `name="ccpa_opt_out"`) {
		t.Fatal("preferences page omitted the enabled CCPA opt-out control")
	}
	csrf := ""
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == csrfCookieName {
			csrf = cookie.Value
		}
	}
	if csrf == "" {
		t.Fatal("preferences page omitted the CSRF cookie")
	}
	request = browserRequest(http.MethodPost, "/server/ccpa", strings.NewReader("csrf_token="+url.QueryEscape(csrf)+"&ccpa_opt_out=on&redirect=%2Fserver%2Fprivacy%23ccpa-opt-out"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/server/privacy#ccpa-opt-out" {
		t.Fatalf("CCPA opt-out response: status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	found := false
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "ccpa_opt_out" && cookie.Value == "true" && cookie.MaxAge > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("CCPA opt-out cookie missing: %v", response.Result().Cookies())
	}
	request = browserRequest(http.MethodGet, "/server/privacy", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !strings.Contains(response.Body.String(), `action="/server/ccpa"`) || !strings.Contains(response.Body.String(), `id="ccpa-opt-out"`) {
		t.Fatal("privacy page omitted the configured opt-out form")
	}
}

func TestGlobalPrivacyControlBlocksPreferenceCookies(t *testing.T) {
	handler := testHandler(t)
	csrf := testCSRFToken(t, handler)
	request := browserRequest(http.MethodPost, "/server/preferences", strings.NewReader("csrf_token="+url.QueryEscape(csrf)+"&theme=light&lang=fr"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Sec-GPC", "1")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("GPC preference submit status = %d, body=%s", response.Code, response.Body.String())
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			t.Fatalf("GPC request set a non-essential preference cookie: %#v", cookie)
		}
	}
	request = browserRequest(http.MethodGet, "/server/preferences", nil)
	request.Header.Set("Sec-GPC", "1")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !strings.Contains(response.Body.String(), "privacy opt-out signal") {
		t.Fatalf("preferences page omitted the GPC notice: %s", response.Body.String())
	}
}

func TestSecurityMiddleware(t *testing.T) {
	handler := testHandler(t)
	request := browserRequest(http.MethodPut, "/api/v1/quotes", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusMethodNotAllowed || response.Header().Get("Allow") == "" || !strings.Contains(response.Body.String(), "METHOD_NOT_ALLOWED") {
		t.Fatalf("method guard response: %d %s", response.Code, response.Body.String())
	}
	large := strings.NewReader(strings.Repeat("x", maxRequestBytes+1))
	request = browserRequest(http.MethodPost, "/api/graphql", large)
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge || !strings.Contains(response.Body.String(), "REQUEST_TOO_LARGE") {
		t.Fatalf("request limit response: %d %s", response.Code, response.Body.String())
	}
	request = browserRequest(http.MethodOptions, "/api/v1/quotes", nil)
	request.Header.Set("Access-Control-Request-Method", http.MethodGet)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("preflight response status = %d", response.Code)
	}
}

func TestRateLimit(t *testing.T) {
	handler := testHandler(t)
	var response *httptest.ResponseRecorder
	for i := 0; i < 121; i++ {
		request := browserRequest(http.MethodGet, "/api/v1/categories", nil)
		request.RemoteAddr = "192.0.2.1:12345"
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, request)
	}
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" || !strings.Contains(response.Body.String(), "RATE_LIMITED") {
		t.Fatalf("rate limit response: %d %s", response.Code, response.Body.String())
	}
}

func TestRateLimitUsesTokenIdentityAndRequestClasses(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	ownerService, err := owners.New(db, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	issued, err := ownerService.IssuePrimary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	limiter := newRateLimiter(config.DefaultConfig().Server.RateLimit)
	limiter.owners = ownerService
	request := httptest.NewRequest(http.MethodGet, "/api/v1/quotes", nil)
	request.RemoteAddr = "192.0.2.1:12345"
	request.Header.Set("Authorization", "Bearer "+issued.Token)
	identity, ownerIdentity, valid := limiter.keyForRequest(request)
	if !valid || identity != "key:"+issued.ID || ownerIdentity != "owner:"+issued.OwnerID {
		t.Fatalf("rate-limit token identity = (%q,%q,%t)", identity, ownerIdentity, valid)
	}

	classes := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodGet, "/api/v1/quotes", "read"},
		{http.MethodPost, "/api/v1/server/graphql", "read"},
		{http.MethodPost, "/api/v1/server/mcp", "read"},
		{http.MethodGet, "/api/v1/server/healthz", "health"},
		{http.MethodPost, "/api/v1/server/reports/contact", "write"},
	}
	for _, test := range classes {
		t.Run(test.method+test.path, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, nil)
			if got := requestRateClass(request); got != test.want {
				t.Fatalf("requestRateClass(%s %s) = %q, want %q", test.method, test.path, got, test.want)
			}
			wantLimit := map[string]int{"read": config.DefaultConfig().Server.RateLimit.Read.Requests, "write": config.DefaultConfig().Server.RateLimit.Write.Requests, "health": config.DefaultConfig().Server.RateLimit.Health.Requests}[test.want]
			if got := limiter.requestBucket(request, limiter.limits).Requests; got != wantLimit {
				t.Fatalf("requestBucket(%s %s).Requests = %d, want %d for %s", test.method, test.path, got, wantLimit, test.want)
			}
		})
	}
	if !isStrictRateLimitRequest(httptest.NewRequest(http.MethodPost, "/server/preferences/token/rotate", nil)) {
		t.Fatal("token rotation did not use the strict rate-limit bucket")
	}
	if isStrictRateLimitRequest(httptest.NewRequest(http.MethodGet, "/server/preferences/tokens", nil)) {
		t.Fatal("token listing incorrectly used the strict rate-limit bucket")
	}
}

func TestTokenAbuseThrottleIsTokenScoped(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ownerService, err := owners.New(db, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	first, err := ownerService.IssuePrimary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ownerCredential, err := ownerService.Validate(context.Background(), first.Token)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ownerService.CreateLinked(context.Background(), ownerCredential, "shared-ip-test", "read", "never")
	if err != nil {
		t.Fatal(err)
	}
	limits := config.DefaultConfig().Server.RateLimit
	limits.Read = config.RateLimitBucketConfig{Requests: 1, Window: 60}
	limiter := newRateLimiter(limits)
	limiter.owners = ownerService
	request := httptest.NewRequest(http.MethodGet, "/api/v1/quotes", nil)
	request.RemoteAddr = "192.0.2.1:12345"
	request.Header.Set("Authorization", "Bearer "+first.Token)
	abuse := config.AbuseDetectionConfig{RequestFlood: config.RequestFloodConfig{Multiplier: 10}}
	for range 10 {
		if err := limiter.checkTokenAbuse(context.Background(), request, limits, abuse); err != nil {
			t.Fatalf("token throttled before exceeding 10x threshold: %v", err)
		}
	}
	if err := limiter.checkTokenAbuse(context.Background(), request, limits, abuse); !errors.Is(err, errTokenAbuseLimited) {
		t.Fatalf("11th request error = %v, want token-scoped throttle", err)
	}
	request.Header.Set("Authorization", "Bearer "+second.Token)
	if err := limiter.checkTokenAbuse(context.Background(), request, limits, abuse); err != nil {
		t.Fatalf("second token sharing the same IP was throttled: %v", err)
	}
}

func TestRateLimitFailsClosedWhenDatabaseIsUnavailable(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	limiter := newRateLimiter(config.DefaultConfig().Server.RateLimit)
	limiter.database = db
	handler := limitRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), limiter)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/quotes", nil)
	request.RemoteAddr = "192.0.2.8:12345"
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "SECURITY_CHECK_UNAVAILABLE") {
		t.Fatalf("unavailable limiter response = %d %s", response.Code, response.Body.String())
	}
}

func TestRateLimitRetentionWindowCoversBothWeightedWindows(t *testing.T) {
	limits := config.RateLimitConfig{
		Read:         config.RateLimitBucketConfig{Requests: 10, Window: 7200},
		Write:        config.RateLimitBucketConfig{Requests: 10, Window: 60},
		Health:       config.RateLimitBucketConfig{Requests: 10, Window: 60},
		Strict:       config.RateLimitBucketConfig{Requests: 10, Window: 900},
		AuthFailures: config.RateLimitBucketConfig{Requests: 10, Window: 900},
	}
	if got, want := rateLimitRetentionWindow(limits), 4*time.Hour; got != want {
		t.Fatalf("rate-limit retention = %s, want %s", got, want)
	}
}

func TestRateLimitStorageKeysAreHMACsOfIdentityAndClass(t *testing.T) {
	limiter := newRateLimiter(config.DefaultConfig().Server.RateLimit)
	first := limiter.rateLimitKey("ip:192.0.2.10", "read")
	if strings.Contains(first, "192.0.2.10") || !strings.HasPrefix(first, "hmac:") {
		t.Fatalf("rate-limit storage key exposed its identity: %q", first)
	}
	if got := limiter.rateLimitKey("ip:192.0.2.10", "read"); got != first {
		t.Fatal("same identity and endpoint class produced different keys")
	}
	if got := limiter.rateLimitKey("ip:192.0.2.10", "write"); got == first {
		t.Fatal("endpoint classes shared the same storage key")
	}
}

func TestRateLimitCacheFallbackLoadsAndFlushesDatabaseSnapshot(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	limiter := newRateLimiter(config.DefaultConfig().Server.RateLimit)
	limiter.database = db
	key := limiter.rateLimitKey("ip:192.0.2.33", "read")
	now := time.Now().UTC()
	if _, _, err := db.AllowRateLimit(context.Background(), key, 10, time.Minute, 48*time.Hour, now); err != nil {
		t.Fatal(err)
	}
	if err := limiter.activateMemoryFallback(context.Background(), fmt.Errorf("cache unavailable")); err != nil {
		t.Fatal(err)
	}
	if !limiter.memoryRateLimitExceeded(key, 1, time.Minute, now.Add(time.Second)) {
		t.Fatal("memory fallback did not load the persisted rate-limit counter")
	}
	if allowed, _ := limiter.allow(key, 2, time.Minute, 48*time.Hour, now.Add(time.Second)); !allowed {
		t.Fatal("memory fallback unexpectedly rejected a request below the limit")
	}
	if err := limiter.Close(); err != nil {
		t.Fatalf("flush rate-limit fallback on close: %v", err)
	}
	if exceeded, err := db.RateLimitExceeded(context.Background(), key, 2, time.Minute, now.Add(2*time.Second)); err != nil || !exceeded {
		t.Fatalf("database did not receive the in-memory counter flush: exceeded=%t err=%v", exceeded, err)
	}
}

func TestMemoryRateLimitCleanupPreservesWeightedPreviousWindow(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{})
	start := time.Unix(1_800_000_000, 0).UTC()
	window, retention := 2*time.Hour, 4*time.Hour
	limiter.requests["long-window"] = rateCounter{start: start, count: 1, window: window}
	for i := 0; i < 9999; i++ {
		limiter.requests[fmt.Sprintf("short-%d", i)] = rateCounter{start: start, count: 1, window: time.Minute}
	}
	now := start.Add(window + time.Minute)
	if allowed, _ := limiter.allow("new-key", 10, time.Minute, retention, now); allowed {
		t.Fatal("rate limiter accepted a new key after reaching its bounded counter capacity")
	}
	if allowed, _ := limiter.allow("long-window", 1, window, retention, now); allowed {
		t.Fatal("memory cleanup removed a counter before its weighted previous-window contribution expired")
	}
}

func TestFailedAuthenticationLockoutAppliesToLaterValidRequests(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	ownerService, err := owners.New(db, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	issued, err := ownerService.IssuePrimary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	limits := config.DefaultConfig().Server.RateLimit
	limits.Read = config.RateLimitBucketConfig{Requests: 1000, Window: 60}
	limits.Write = config.RateLimitBucketConfig{Requests: 1000, Window: 60}
	limits.Strict = config.RateLimitBucketConfig{Requests: 1000, Window: 900}
	limits.AuthFailures = config.RateLimitBucketConfig{Requests: 5, Window: 900}
	limits.GlobalBurst = 1000
	limiter := newRateLimiter(limits)
	limiter.database = db
	limiter.owners = ownerService
	handler := limitRequests(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), limiter)
	for range 5 {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences/tokens", nil)
		request.RemoteAddr = "192.0.2.9:12345"
		request.Header.Set("Authorization", "Bearer invalid-token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Fatalf("failed-authentication request was blocked early: %d", response.Code)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/quotes", nil)
	request.RemoteAddr = "192.0.2.9:12345"
	request.Header.Set("Authorization", "Bearer "+issued.Token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" {
		t.Fatalf("valid request after failed-authentication limit = %d, Retry-After=%q", response.Code, response.Header().Get("Retry-After"))
	}
}

func TestContactBrowserAndAPISurfaces(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	options := contact.DefaultOptions()
	options.EncryptionKey = make([]byte, 32)
	options.Enabled = true
	options.SecurityRecipient = "security@example.test"
	service, err := contact.New(context.Background(), db, options)
	if err != nil {
		t.Fatal(err)
	}
	spamReasons := []string{}
	invalidSecurityIDs := 0
	pageOptions := ContactHTTPOptions{
		Enabled: true, Types: []string{"abuse", "dmca", "privacy"}, AbuseEmail: "abuse@example.test", AbuseEmailSet: true,
		LogSpam: func(reason, _ string) { spamReasons = append(spamReasons, reason) },
		LogInvalidSecurityID: func(_, _, digest string) {
			invalidSecurityIDs++
			if digest == "invalid" || len(digest) != 8 {
				t.Errorf("invalid security ID callback received unsafe digest %q", digest)
			}
		},
	}
	browser := ContactHandler(service, pageOptions)
	request := browserRequest(http.MethodGet, "/server/contact", nil)
	response := httptest.NewRecorder()
	browser.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Choose a report type") || !strings.Contains(response.Body.String(), "abuse@example.test") {
		t.Fatalf("contact chooser: status=%d body=%s", response.Code, response.Body.String())
	}
	request = browserRequest(http.MethodGet, "/server/contact?type=abuse", nil)
	response = httptest.NewRecorder()
	browser.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `name="reported_url"`) || !strings.Contains(response.Header().Get("X-Robots-Tag"), "noindex") {
		t.Fatalf("abuse report page: status=%d headers=%v body=%s", response.Code, response.Header(), response.Body.String())
	}
	request = browserRequest(http.MethodPost, "/server/contact", strings.NewReader("type=abuse&name=Reporter"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://attacker.example")
	response = httptest.NewRecorder()
	browser.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(strings.ToLower(response.Body.String()), "submit the form from this site") || len(spamReasons) != 1 || spamReasons[0] != "origin" {
		t.Fatalf("cross-origin contact submission: status=%d body=%s spam=%v", response.Code, response.Body.String(), spamReasons)
	}
	request = browserRequest(http.MethodPost, "/server/contact", strings.NewReader("type=abuse&name=Reporter"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "http://example.com")
	response = httptest.NewRecorder()
	browser.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "Please wait a moment and submit again") {
		t.Fatalf("invalid contact form submission: status=%d body=%s", response.Code, response.Body.String())
	}
	api := ContactAPIHandler(service, pageOptions)
	request = browserRequest(http.MethodGet, "/api/v1/server/contact?security_id=invalid", nil)
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "form_token") || !strings.Contains(response.Body.String(), "abuse_email") {
		t.Fatalf("contact API descriptor: status=%d body=%s", response.Code, response.Body.String())
	}
	if invalidSecurityIDs != 1 {
		t.Fatalf("invalid security ID log callback count = %d, want 1", invalidSecurityIDs)
	}
	request = browserRequest(http.MethodPost, "/api/v1/server/contact", strings.NewReader(`{"type":"abuse"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "VALIDATION_FAILED") {
		t.Fatalf("invalid contact API submission: status=%d body=%s", response.Code, response.Body.String())
	}
	request = browserRequest(http.MethodPost, "/api/v1/server/contact", strings.NewReader("{"))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "BAD_REQUEST") {
		t.Fatalf("malformed contact API submission: status=%d body=%s", response.Code, response.Body.String())
	}
	request = browserRequest(http.MethodPost, "/api/v1/server/contact", strings.NewReader(`{"website":"bot"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	var honeypotError struct {
		Error   string                 `json:"error"`
		Details map[string]interface{} `json:"details"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &honeypotError); err != nil {
		t.Fatalf("decode honeypot API response: %v", err)
	}
	if response.Code != http.StatusBadRequest || honeypotError.Error != "VALIDATION_FAILED" || honeypotError.Details["field"] != "website" {
		t.Fatalf("honeypot API submission: status=%d body=%s", response.Code, response.Body.String())
	}
	request = browserRequest(http.MethodPost, "/api/v1/server/contact", strings.NewReader(`{"type":"abuse","step":"confirm","email":"reporter@example.test","subject":"Example"}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "review_token") {
		t.Fatalf("fresh API review response: status=%d body=%s", response.Code, response.Body.String())
	}
	for _, kind := range []string{"abuse", "dmca", "privacy", "unknown"} {
		_ = contactTitle("en", kind, false)
	}
	if !validContactType("security", true) || validContactType("abuse", true) || optionsOnionOrI2PFromRequest(browserRequest(http.MethodGet, "http://example.onion/", nil)) != true {
		t.Fatal("contact type or overlay request helpers returned unexpected values")
	}
	_ = securityReportFromFields(map[string]string{"disclosure_days": "90", "severity": "HIGH", "cve_requested": "true", "agreement": "true"}, request, pageOptions)
	response = httptest.NewRecorder()
	renderContactSuccess(response, request, "Report received")
	if !strings.Contains(response.Body.String(), "Report received") {
		t.Fatalf("contact success page omitted message: %s", response.Body.String())
	}
	request = browserRequest(http.MethodGet, "/server/security/report/missing", nil)
	response = httptest.NewRecorder()
	SecurityStatusHandler(service, pageOptions).ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown security report status code = %d", response.Code)
	}
}

func TestOwnerTokenWebAndAPIRoutes(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close database: %v", err)
		}
	})
	ownerService, err := owners.New(db, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	mux := newRouteRegistry()
	registerTokenRoutes(mux, ownerService)
	request := func(method, target, body, bearer string) *httptest.ResponseRecorder {
		req := browserRequest(method, target, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		return response
	}
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	decode := func(response *httptest.ResponseRecorder) map[string]json.RawMessage {
		t.Helper()
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode API response %q: %v", response.Body.String(), err)
		}
		return envelope.Data
	}
	if got := request(http.MethodGet, "/server/preferences/tokens", "", ""); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "Use an existing token") {
		t.Fatalf("anonymous token page: status=%d body=%s", got.Code, got.Body.String())
	}
	issuedResponse := request(http.MethodPost, "/api/v1/server/preferences/tokens/primary", "", "")
	if issuedResponse.Code != http.StatusCreated {
		t.Fatalf("issue primary token: status=%d body=%s", issuedResponse.Code, issuedResponse.Body.String())
	}
	primaryData := decode(issuedResponse)
	var primary string
	if err := json.Unmarshal(primaryData["owner_token"], &primary); err != nil || primary == "" {
		t.Fatalf("issued primary token = %q, %v", primary, err)
	}
	var primaryScope string
	if err := json.Unmarshal(primaryData["scope"], &primaryScope); err != nil || primaryScope != "global" {
		t.Fatalf("issued primary scope = %q, %v", primaryScope, err)
	}
	if got := request(http.MethodPost, "/api/v1/server/preferences/tokens/primary", "", primary); got.Code != http.StatusConflict {
		t.Fatalf("duplicate primary issue status=%d body=%s", got.Code, got.Body.String())
	}
	owner, err := ownerService.Authenticate(context.Background(), primary)
	if err != nil {
		t.Fatal(err)
	}
	viewCookie, err := ownerService.SignTokenView(context.Background(), "primary")
	if err != nil {
		t.Fatal(err)
	}
	page := browserRequest(http.MethodGet, "/server/preferences/tokens?message=Ready", nil)
	page.AddCookie(&http.Cookie{Name: ownerCookieName, Value: primary})
	page.AddCookie(&http.Cookie{Name: tokenViewCookieName, Value: viewCookie})
	pageResponse := httptest.NewRecorder()
	mux.ServeHTTP(pageResponse, page)
	if pageResponse.Code != http.StatusOK || !strings.Contains(pageResponse.Body.String(), primary) || !strings.Contains(pageResponse.Body.String(), "Ready") || pageResponse.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("authenticated token page: status=%d headers=%v body=%s", pageResponse.Code, pageResponse.Header(), pageResponse.Body.String())
	}
	linkedResponse := request(http.MethodPost, "/api/v1/server/preferences/tokens", `{"name":"MCP client","scope":"read","expires":"30d"}`, primary)
	if linkedResponse.Code != http.StatusCreated {
		t.Fatalf("create linked token: status=%d body=%s", linkedResponse.Code, linkedResponse.Body.String())
	}
	linkedData := decode(linkedResponse)
	var linkedToken string
	if err := json.Unmarshal(linkedData["linked_token"], &linkedToken); err != nil || linkedToken == "" {
		t.Fatalf("created linked token = %q, %v", linkedToken, err)
	}
	var linkedID string
	if err := json.Unmarshal(linkedData["id"], &linkedID); err != nil || len(linkedID) != 36 || linkedData["token_masked"] == nil || linkedData["kind"] == nil || linkedData["created_at"] == nil || linkedData["status"] == nil {
		t.Fatalf("created linked token has an invalid object: %s (%v)", linkedResponse.Body.String(), err)
	}
	if got := request(http.MethodGet, "/api/v1/server/preferences/tokens", "", primary); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "MCP client") || strings.Contains(got.Body.String(), linkedToken) {
		t.Fatalf("linked token list exposed an invalid view: status=%d body=%s", got.Code, got.Body.String())
	}
	if got := request(http.MethodGet, "/api/v1/server/preferences/tokens", "", linkedToken); got.Code != http.StatusForbidden {
		t.Fatalf("linked bearer list status=%d body=%s", got.Code, got.Body.String())
	}
	if got := request(http.MethodPost, "/api/v1/server/preferences/tokens/"+linkedID+"/reveal", "", primary); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), linkedToken) || !strings.Contains(got.Body.String(), `"linked_token"`) {
		t.Fatalf("reveal linked token: status=%d body=%s", got.Code, got.Body.String())
	}
	updated := request(http.MethodPatch, "/api/v1/server/preferences/tokens/"+linkedID, `{"name":"Desktop","expires":"never"}`, primary)
	if updated.Code != http.StatusOK {
		t.Fatalf("update linked token: status=%d body=%s", updated.Code, updated.Body.String())
	}
	rotated := request(http.MethodPost, "/api/v1/server/preferences/tokens/"+linkedID+"/rotate", "", primary)
	if rotated.Code != http.StatusOK || strings.Contains(rotated.Body.String(), linkedToken) {
		t.Fatalf("rotate linked token: status=%d body=%s", rotated.Code, rotated.Body.String())
	}
	var rotatedToken string
	if err := json.Unmarshal(decode(rotated)["linked_token"], &rotatedToken); err != nil || rotatedToken == "" {
		t.Fatalf("rotated linked token = %q, %v", rotatedToken, err)
	}
	if credential, status := primaryBearer(browserRequest(http.MethodGet, "/", nil), ownerService); status != http.StatusUnauthorized || credential.OwnerID != "" {
		t.Fatalf("missing bearer result = (%+v, %d)", credential, status)
	}
	linkedRequest := browserRequest(http.MethodGet, "/", nil)
	linkedRequest.Header.Set("Authorization", "Bearer "+rotatedToken)
	if credential, status := primaryBearer(linkedRequest, ownerService); status != http.StatusForbidden || credential.OwnerID != "" {
		t.Fatalf("linked bearer result = (%+v, %d)", credential, status)
	}
	if credential, status := primaryBearer(func() *http.Request {
		r := browserRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+primary)
		return r
	}(), ownerService); status != 0 || credential.OwnerID != owner.OwnerID {
		t.Fatalf("primary bearer result = (%+v, %d)", credential, status)
	}
	if got := request(http.MethodDelete, "/api/v1/server/preferences/tokens/"+linkedID, "", primary); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"revoked"`) {
		t.Fatalf("revoke linked token: status=%d body=%s", got.Code, got.Body.String())
	}
	csrfSecret := []byte("test csrf signing secret with at least 32 bytes")
	csrf, err := newCSRFToken(csrfSecret, "")
	if err != nil {
		t.Fatal(err)
	}
	forget := browserRequest(http.MethodPost, "/server/preferences/token/forget", strings.NewReader("csrf_token="+url.QueryEscape(csrf)))
	forget.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	forget.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	forgetResponse := httptest.NewRecorder()
	withCSRFCookieSecret(mux, csrfSecret).ServeHTTP(forgetResponse, forget)
	if forgetResponse.Code != http.StatusSeeOther || forgetResponse.Header().Get("Clear-Site-Data") != `"cache", "storage"` {
		t.Fatalf("forget token response: status=%d headers=%v", forgetResponse.Code, forgetResponse.Header())
	}
}
