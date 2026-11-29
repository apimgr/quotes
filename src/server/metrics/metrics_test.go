package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestRegistry(t *testing.T) *Registry {
	t.Helper()
	config := DefaultConfig("quotes")
	config.Version = "1.2.3"
	config.Commit = "abc123"
	config.BuildDate = "2026-11-23"
	config.Tokens = map[string]string{"prometheus": "prom-secret", "grafana": "graf-secret", "loki": "loki-secret"}
	registry, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(registry.Close)
	return registry
}

func TestMetricsAuthorizationIsPerServiceAndHeaderOnly(t *testing.T) {
	registry := newTestRegistry(t)
	for _, test := range []struct {
		name, service, header, query string
		want                         int
	}{
		{name: "missing", service: "prometheus", want: http.StatusUnauthorized},
		{name: "query token ignored", service: "prometheus", query: "?token=prom-secret", want: http.StatusUnauthorized},
		{name: "wrong service token", service: "grafana", header: "Bearer prom-secret", want: http.StatusUnauthorized},
		{name: "correct service token", service: "prometheus", header: "Bearer prom-secret", want: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/server/metrics/"+test.service+test.query, nil)
			if test.header != "" {
				req.Header.Set("Authorization", test.header)
			}
			response := httptest.NewRecorder()
			registry.Handler(test.service).ServeHTTP(response, req)
			if response.Code != test.want {
				t.Fatalf("status = %d, want %d", response.Code, test.want)
			}
		})
	}
}

func TestMetricsHandlerExposesRequiredMetricsAndFormats(t *testing.T) {
	registry := newTestRegistry(t)
	requestHandler := registry.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	requestHandler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	registry.RecordDB("select", "quotes", 2*time.Millisecond, nil)
	registry.RecordAuth("owner_token", "success")
	registry.SetOwnerTokens(1, 2)
	registry.SetBusinessCounts(5, 3)
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.Header.Set("Authorization", "Bearer prom-secret")
	response := httptest.NewRecorder()
	registry.Handler("prometheus").ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", response.Code)
	}
	for _, expected := range []string{
		"quotes_app_info", "quotes_app_uptime_seconds", "quotes_http_requests_total",
		"quotes_db_queries_total", "quotes_auth_attempts_total", "quotes_owner_tokens_active",
		"quotes_items_total", "quotes_go_goroutines",
	} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("metrics output missing %q", expected)
		}
	}
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Errorf("unexpected content type %q", response.Header().Get("Content-Type"))
	}
}

func TestHTTPMiddlewareNormalizesPathsAndCountsBodies(t *testing.T) {
	registry := newTestRegistry(t)
	handler := registry.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	request := httptest.NewRequest(http.MethodPost, "/api/v1/quotes/12345", strings.NewReader("payload"))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	metricsRequest := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsRequest.Header.Set("Authorization", "Bearer prom-secret")
	metricsResponse := httptest.NewRecorder()
	registry.Handler("prometheus").ServeHTTP(metricsResponse, metricsRequest)
	for _, expected := range []string{`path="/api/v1/quotes/:id"`, `status="200"`, "quotes_http_request_size_bytes_count", "quotes_http_response_size_bytes_count"} {
		if !strings.Contains(metricsResponse.Body.String(), expected) {
			t.Errorf("metrics output missing %q", expected)
		}
	}
}

func TestGrafanaAndLokiOutputsAreBoundedAndRedacted(t *testing.T) {
	registry := newTestRegistry(t)
	now := time.Now().UTC()
	registry.AddLog(LogEntry{Timestamp: now.Add(-2 * time.Hour), Level: "info", Component: "http", Message: "old"})
	registry.AddLog(LogEntry{Timestamp: now, Level: "error", Component: "auth", Message: "Authorization: Bearer supersecret password=hunter2"})
	request := httptest.NewRequest(http.MethodGet, "/server/metrics/grafana", nil)
	request.Header.Set("Authorization", "Bearer graf-secret")
	response := httptest.NewRecorder()
	registry.Handler("grafana").ServeHTTP(response, request)
	for _, expected := range []string{"HTTP request rate", "Database connections", "Scheduler failures", "System memory usage", "Quote records", "${datasource}"} {
		if !strings.Contains(response.Body.String(), expected) {
			t.Errorf("dashboard missing %q", expected)
		}
	}
	request = httptest.NewRequest(http.MethodGet, "/server/metrics/loki", nil)
	request.Header.Set("Authorization", "Bearer loki-secret")
	response = httptest.NewRecorder()
	registry.Handler("loki").ServeHTTP(response, request)
	if !strings.Contains(response.Body.String(), `"streams"`) {
		t.Fatal("Loki payload is missing its streams collection")
	}
	for _, secret := range []string{"supersecret", "hunter2"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Errorf("Loki payload unexpectedly contains %q", secret)
		}
	}
	if !strings.Contains(response.Body.String(), "[redacted]") {
		t.Error("Loki payload did not redact credential values")
	}
}

func TestNormalizePathBoundsCardinality(t *testing.T) {
	for input, want := range map[string]string{
		"/api/v1/quotes/42":                            "/api/v1/quotes/:id",
		"/server/security/report/sec_0123456789abcdef": "/server/security/report/:id",
		"/server/preferences/tokens/3/rotate":          "/server/preferences/tokens/:id/rotate",
	} {
		if got := normalizePath(input); got != want {
			t.Errorf("normalizePath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestGenerateToken(t *testing.T) {
	first, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	second, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || len(first) != 36 || !strings.HasPrefix(first, "mtr_") {
		t.Fatalf("metrics tokens must be unique mtr_ credentials with 32 characters: %q / %q", first, second)
	}
	for _, value := range first[4:] {
		if !strings.ContainsRune("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", value) {
			t.Fatalf("metrics token contains a non-base62 character: %q", first)
		}
	}
}
