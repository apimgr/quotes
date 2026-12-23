package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/logging"
)

func TestCSPPolicyDefaultsAndHTTPSUpgrade(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example.test")
	cfg := config.DefaultConfig().Web.CSP
	httpRequest := httptest.NewRequest("GET", "http://quotes.example.test/", nil)
	plain := cspPolicy(httpRequest, cfg)
	for _, expected := range []string{"default-src 'self'", "style-src 'self' 'unsafe-inline'", "img-src 'self' data: blob: https:", "font-src 'self' data: https:", "connect-src 'self' https://quotes.example.test", "frame-ancestors 'self' https://quotes.example.test", "report-uri /api/v1/server/reports/csp"} {
		if !strings.Contains(plain, expected) {
			t.Errorf("plain HTTP policy missing %q: %s", expected, plain)
		}
	}
	if strings.Contains(plain, "upgrade-insecure-requests") {
		t.Fatalf("plain HTTP policy upgrades insecure requests: %s", plain)
	}
	httpsRequest := httptest.NewRequest("GET", "https://quotes.example.test/", nil)
	httpsRequest.TLS = &tls.ConnectionState{}
	if secure := cspPolicy(httpsRequest, cfg); !strings.Contains(secure, "upgrade-insecure-requests") {
		t.Fatalf("HTTPS policy omits upgrade-insecure-requests: %s", secure)
	}
}

func TestBrowserReportRouteErrorsAndSanitizedLogging(t *testing.T) {
	cfg := config.Get()
	previous := cfg.Web.Reports
	cfg.Web.Reports = config.ReportsConfig{RateLimitPerMinute: 60, RateLimitPerIPBurst: 10}
	t.Cleanup(func() { cfg.Web.Reports = previous })
	databaseStore, err := database.OpenSQLite(filepath.Join(t.TempDir(), "browser-reports.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = databaseStore.Close() })
	limiter := newRateLimiter(config.DefaultConfig().Server.RateLimit)
	limiter.database = databaseStore
	limiter.identitySecret, err = databaseStore.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	logsDir := t.TempDir()
	enabled := true
	logger, err := logging.Open(logging.Config{Directory: logsDir, Logs: map[string]logging.KindConfig{logging.KindSecurity: {Enabled: &enabled}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()

	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/reports/default", strings.NewReader(`[{"type":"deprecation","url":"https://private.invalid/path"},{"type":"intervention"}]`))
	request.RemoteAddr = "192.0.2.45:1234"
	request.SetPathValue("name", "default")
	request.Header.Set("Content-Type", "application/reports+json")
	request = request.WithContext(context.WithValue(request.Context(), requestLoggerContextKey{}, logger))
	response := httptest.NewRecorder()
	cspReportHandler(limiter).ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
		t.Fatalf("valid default report returned %d %q", response.Code, response.Body.String())
	}
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	securityLog, err := os.ReadFile(filepath.Join(logsDir, "security.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"security.browser_report", "route=default", "media_type=application/reports+json", "count=2", "client_ip=192.0.2.45"} {
		if !strings.Contains(string(securityLog), expected) {
			t.Errorf("security report log is missing %q: %s", expected, securityLog)
		}
	}
	if strings.Contains(string(securityLog), "private.invalid") || strings.Contains(string(securityLog), "/path") {
		t.Fatalf("security report log included report content: %s", securityLog)
	}

	for _, test := range []struct {
		name, contentType, body string
		status                  int
		errorCode               string
	}{
		{name: "unsupported media", contentType: "text/plain", body: "{}", status: http.StatusUnsupportedMediaType, errorCode: "UNSUPPORTED_MEDIA_TYPE"},
		{name: "unknown route", contentType: "application/reports+json", body: "[]", status: http.StatusNotFound, errorCode: "NOT_FOUND"},
	} {
		t.Run(test.name, func(t *testing.T) {
			pathName := "default"
			if test.name == "unknown route" {
				pathName = "unknown"
			}
			request := httptest.NewRequest(http.MethodPost, "/api/v1/server/reports/"+pathName, strings.NewReader(test.body))
			request.SetPathValue("name", pathName)
			request.Header.Set("Content-Type", test.contentType)
			response := httptest.NewRecorder()
			cspReportHandler(limiter).ServeHTTP(response, request)
			var payload map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
				t.Fatalf("response body is not JSON: %v", err)
			}
			if response.Code != test.status || payload["error"] != test.errorCode {
				t.Fatalf("response = %d %s, want status %d with %s error", response.Code, response.Body.String(), test.status, test.errorCode)
			}
		})
	}
	malformed := httptest.NewRequest(http.MethodPost, "/api/v1/server/reports/default", strings.NewReader("{"))
	malformed.SetPathValue("name", "default")
	malformed.Header.Set("Content-Type", "application/reports+json")
	discarded := httptest.NewRecorder()
	cspReportHandler(limiter).ServeHTTP(discarded, malformed)
	if discarded.Code != http.StatusNoContent || discarded.Body.Len() != 0 {
		t.Fatalf("malformed supported report returned %d %q", discarded.Code, discarded.Body.String())
	}
}

func TestCSPPolicyAppendOverrideAndReportDisable(t *testing.T) {
	cfg := config.DefaultConfig().Web.CSP
	cfg.ScriptSrcExtra = "https://cdn.example.test"
	cfg.ScriptSrcOverride = "'self' https://scripts.example.test"
	cfg.ReportsEnabled = false
	policy := cspPolicy(httptest.NewRequest("GET", "http://quotes.example.test/", nil), cfg)
	if !strings.Contains(policy, "script-src 'self' https://scripts.example.test") || strings.Contains(policy, "cdn.example.test") {
		t.Fatalf("override did not replace the appended directive: %s", policy)
	}
	if strings.Contains(policy, "report-to") || strings.Contains(policy, "report-uri") {
		t.Fatalf("disabled reports remain in policy: %s", policy)
	}
}

func TestNonceCSPSubstitutionAndMarkup(t *testing.T) {
	cfg := config.DefaultConfig().Web.CSP
	cfg.ScriptSrcOverride = "'self' 'nonce-{request_nonce}' 'strict-dynamic'"
	request := httptest.NewRequest("GET", "http://quotes.example.test/", nil)
	request = request.WithContext(context.WithValue(request.Context(), cspNonceContextKey{}, "nonce-value"))
	policy := cspPolicy(request, cfg)
	if !strings.Contains(policy, "'nonce-nonce-value'") || !strings.Contains(policy, "'strict-dynamic'") {
		t.Fatalf("nonce policy was not substituted safely: %s", policy)
	}
	got := string(addCSPNonce([]byte(`<script src="/app.js"></script><style>.x{}</style><script nonce="existing"></script>`), "nonce-value"))
	if strings.Count(got, `nonce="nonce-value"`) != 2 || !strings.Contains(got, `nonce="existing"`) {
		t.Fatalf("server-rendered script and style nonce mismatch: %s", got)
	}
}

func TestReportHeadersAndSharedRateLimit(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.FQDN = "quotes.example.test"
	recorder := httptest.NewRecorder()
	setReportingHeaders(recorder, httptest.NewRequest("GET", "http://quotes.example.test/", nil), cfg)
	if got := recorder.Header().Get("Reporting-Endpoints"); !strings.Contains(got, `default="https://quotes.example.test/api/v1/server/reports/default"`) || !strings.Contains(got, `nel="https://quotes.example.test/api/v1/server/reports/nel"`) {
		t.Fatalf("unexpected Reporting-Endpoints: %q", got)
	}
	if got := recorder.Header().Get("Report-To"); !strings.Contains(got, `"group":"default"`) || !strings.Contains(got, `"group":"nel"`) {
		t.Fatalf("unexpected Report-To: %q", got)
	}
	var nel map[string]any
	if err := json.Unmarshal([]byte(recorder.Header().Get("NEL")), &nel); err != nil || nel["report_to"] != "nel" || nel["failure_fraction"] != float64(1) {
		t.Fatalf("unexpected NEL header: %q (%v)", recorder.Header().Get("NEL"), err)
	}

}

func TestSecurityResponseHeadersFollowAIConfiguration(t *testing.T) {
	cfg := config.Get()
	oldHSTS, oldHeaders, oldCSP := cfg.Web.HSTS, cfg.Web.Headers, cfg.Web.CSP
	cfg.Web.HSTS = config.HSTSConfig{Enabled: true, MaxAgeSeconds: 63072000, IncludeSubdomains: true, Preload: true}
	cfg.Web.Headers.COOP = "same-origin"
	cfg.Web.Headers.COEP = "require-corp"
	cfg.Web.Headers.CORP = "same-site"
	cfg.Web.CSP = config.DefaultConfig().Web.CSP
	t.Cleanup(func() { cfg.Web.HSTS, cfg.Web.Headers, cfg.Web.CSP = oldHSTS, oldHeaders, oldCSP })
	handler := testCORSHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	plain := httptest.NewRecorder()
	handler.ServeHTTP(plain, httptest.NewRequest(http.MethodGet, "http://quotes.example.test/", nil))
	if plain.Header().Get("Strict-Transport-Security") != "" {
		t.Fatalf("plain HTTP response emitted HSTS: %q", plain.Header().Get("Strict-Transport-Security"))
	}
	secureRequest := httptest.NewRequest(http.MethodGet, "https://quotes.example.test/", nil)
	secureRequest.TLS = &tls.ConnectionState{}
	secure := httptest.NewRecorder()
	handler.ServeHTTP(secure, secureRequest)
	for name, want := range map[string]string{
		"Strict-Transport-Security": "max-age=63072000; includeSubDomains; preload",
		"X-Content-Type-Options":    "nosniff", "X-Frame-Options": "SAMEORIGIN",
		"X-XSS-Protection": "1; mode=block", "Referrer-Policy": "strict-origin-when-cross-origin",
		"X-Permitted-Cross-Domain-Policies": "none", "Origin-Agent-Cluster": "?1",
		"Cross-Origin-Opener-Policy": "same-origin", "Cross-Origin-Embedder-Policy": "require-corp",
		"Cross-Origin-Resource-Policy": "same-site",
	} {
		if got := secure.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestFrontendCSRFAndSecFetchScopes(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "embed.example.test")
	cfg := config.Get()
	previousCSRF, previousHeaders := cfg.Server.CSRF, cfg.Web.Headers
	cfg.Server.CSRF = config.CSRFConfig{Enabled: true, Secure: "auto", ExemptPaths: []string{"/server/callback*"}}
	cfg.Web.Headers.SecFetchValidation = true
	t.Cleanup(func() { cfg.Server.CSRF, cfg.Web.Headers = previousCSRF, previousHeaders })
	secret := []byte("test csrf signing secret with at least 32 bytes")
	csrf, err := newCSRFToken(secret, "")
	if err != nil {
		t.Fatal(err)
	}
	handler := testCORSHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	request := httptest.NewRequest(http.MethodPost, "http://quotes.example.test/server/preferences", strings.NewReader(""))
	request = request.WithContext(context.WithValue(request.Context(), csrfSecretContextKey{}, secret))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "CSRF_FAILED") {
		t.Fatalf("missing frontend CSRF token was accepted: status=%d body=%s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "http://quotes.example.test/server/preferences", strings.NewReader(""))
	request = request.WithContext(context.WithValue(request.Context(), csrfSecretContextKey{}, secret))
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	request.Header.Set("X-CSRF-Token", csrf)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("matching frontend CSRF token was rejected: status=%d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "http://quotes.example.test/api/v1/server/reports/csp", strings.NewReader("{}"))
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("backend report endpoint was subjected to CSRF: status=%d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "http://quotes.example.test/server/preferences", strings.NewReader(""))
	request = request.WithContext(context.WithValue(request.Context(), csrfSecretContextKey{}, secret))
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	request.Header.Set("X-CSRF-Token", csrf)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("cross-site state change was accepted: status=%d", response.Code)
	}

	request = httptest.NewRequest(http.MethodGet, "http://quotes.example.test/server/about", nil)
	request.Header.Set("Sec-Fetch-Dest", "iframe")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	request.Header.Set("Referer", "https://embed.example.test/embed")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("configured frame ancestor was rejected: status=%d", response.Code)
	}

	request.Header.Set("Referer", "https://unlisted.example.test/embed")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("unlisted frame ancestor was accepted: status=%d", response.Code)
	}
}

func TestCSPReportHandlerAcceptsBrowserReportAndReturnsNoContent(t *testing.T) {
	cfg := config.Get()
	previous, previousReports := cfg.Web.CSP, cfg.Web.Reports
	cfg.Web.CSP.Enabled = true
	cfg.Web.CSP.ReportsEnabled = true
	cfg.Web.CSP.ReportsSampleRate = 1
	cfg.Web.Reports = config.ReportsConfig{RateLimitPerMinute: 1, RateLimitPerIPBurst: 1}
	t.Cleanup(func() { cfg.Web.CSP, cfg.Web.Reports = previous, previousReports })
	databaseStore, err := database.OpenSQLite(filepath.Join(t.TempDir(), "reports.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = databaseStore.Close() })
	limiter := newRateLimiter(config.DefaultConfig().Server.RateLimit)
	limiter.database = databaseStore
	limiter.identitySecret, err = databaseStore.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "/api/v1/server/reports/csp", strings.NewReader(`{"csp-report":{"blocked-uri":"https://example.test"}}`))
	request.SetPathValue("name", "csp")
	request.Header.Set("Content-Type", "application/csp-report")
	response := httptest.NewRecorder()
	cspReportHandler(limiter).ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
		t.Fatalf("report handler returned %d %q; want an empty 204", response.Code, response.Body.String())
	}
	second := httptest.NewRequest("POST", "/api/v1/server/reports/csp", strings.NewReader(`{"csp-report":{"blocked-uri":"https://example.test"}}`))
	second.SetPathValue("name", "csp")
	second.Header.Set("Content-Type", "application/csp-report")
	limited := httptest.NewRecorder()
	cspReportHandler(limiter).ServeHTTP(limited, second)
	if limited.Code != http.StatusTooManyRequests || limited.Header().Get("Retry-After") == "" || limited.Body.Len() != 0 {
		t.Fatalf("limited report returned %d, Retry-After=%q, body=%q", limited.Code, limited.Header().Get("Retry-After"), limited.Body.String())
	}
	read, err := databaseStore.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var counters int
	if err := read.QueryRow(`SELECT COUNT(*) FROM rate_limits WHERE key LIKE 'hmac:%'`).Scan(&counters); err != nil {
		t.Fatal(err)
	}
	if counters != 2 {
		t.Fatalf("report attempt populated %d counters, want both windows", counters)
	}
}
