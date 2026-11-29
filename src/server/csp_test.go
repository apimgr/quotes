package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
)

func TestCSPPolicyDefaultsAndHTTPSUpgrade(t *testing.T) {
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

	cspReportLimiter.Lock()
	cspReportLimiter.entries = make(map[string]cspReportWindow)
	cspReportLimiter.Unlock()
	limits := config.ReportsConfig{RateLimitPerMinute: 1, RateLimitPerIPBurst: 2}
	firstAllowed := allowCSPReport("192.0.2.1", limits)
	secondAllowed := allowCSPReport("192.0.2.1", limits)
	thirdAllowed := allowCSPReport("192.0.2.1", limits)
	if !firstAllowed || !secondAllowed || thirdAllowed {
		t.Fatal("report burst limit was not shared per IP")
	}
	cspReportLimiter.Lock()
	window := cspReportLimiter.entries["192.0.2.1"]
	window.updated = time.Now().Add(-time.Minute)
	cspReportLimiter.entries["192.0.2.1"] = window
	cspReportLimiter.Unlock()
	if !allowCSPReport("192.0.2.1", limits) {
		t.Fatal("report rate limit did not refill")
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
	handler := cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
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
	t.Setenv("DOMAIN", "embed.example.test")
	cfg := config.Get()
	previousCSRF, previousHeaders := cfg.Server.CSRF, cfg.Web.Headers
	cfg.Server.CSRF = config.CSRFConfig{Enabled: true, Secure: "auto", ExemptPaths: []string{"/server/callback*"}}
	cfg.Web.Headers.SecFetchValidation = true
	t.Cleanup(func() { cfg.Server.CSRF, cfg.Web.Headers = previousCSRF, previousHeaders })
	handler := cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	request := httptest.NewRequest(http.MethodPost, "http://quotes.example.test/server/preferences", strings.NewReader(""))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), "CSRF_FAILED") {
		t.Fatalf("missing frontend CSRF token was accepted: status=%d body=%s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "http://quotes.example.test/server/preferences", strings.NewReader(""))
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "csrf-token-0123456789-abcdef0123456789"})
	request.Header.Set("X-CSRF-Token", "csrf-token-0123456789-abcdef0123456789")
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
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: "csrf-token-0123456789-abcdef0123456789"})
	request.Header.Set("X-CSRF-Token", "csrf-token-0123456789-abcdef0123456789")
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
	previous := cfg.Web.CSP
	cfg.Web.CSP.Enabled = true
	cfg.Web.CSP.ReportsEnabled = true
	cfg.Web.CSP.ReportsSampleRate = 1
	t.Cleanup(func() { cfg.Web.CSP = previous })
	cspReportLimiter.Lock()
	cspReportLimiter.entries = make(map[string]cspReportWindow)
	cspReportLimiter.Unlock()
	request := httptest.NewRequest("POST", "/api/v1/server/reports/csp", strings.NewReader(`{"csp-report":{"blocked-uri":"https://example.test"}}`))
	request.SetPathValue("name", "csp")
	request.Header.Set("Content-Type", "application/csp-report")
	response := httptest.NewRecorder()
	cspReportHandler().ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
		t.Fatalf("report handler returned %d %q; want an empty 204", response.Code, response.Body.String())
	}
}
