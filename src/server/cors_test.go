package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apimgr/quotes/src/config"
)

func testCORSHandler(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", next)
	return cors(mux, mux, newOriginRegistry())
}

func TestCORSWildcardPreflightUsesMatchedRouteMethods(t *testing.T) {
	cfg := config.Get()
	previous := cfg.WebSecurity.CORS
	cfg.WebSecurity.CORS = "*"
	t.Cleanup(func() { cfg.WebSecurity.CORS = previous })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /items", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /items", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) })
	handler := cors(mux, mux, newOriginRegistry())
	request := httptest.NewRequest(http.MethodOptions, "/items", nil)
	request.Header.Set("Origin", "https://client.example")
	request.Header.Set("Access-Control-Request-Method", http.MethodPost)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d, want %d", response.Code, http.StatusNoContent)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("allow-origin = %q, want wildcard", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Methods"); got != "GET, HEAD, POST, OPTIONS" {
		t.Fatalf("allow-methods = %q", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Headers"); got != corsAllowedHeaders {
		t.Fatalf("allow-headers = %q", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("wildcard credentials = %q, want empty", got)
	}
	if got := response.Header().Get("Access-Control-Max-Age"); got != "86400" {
		t.Fatalf("max-age = %q", got)
	}
}

func TestCORSListAddsDomainAndLearnedOriginsWithCredentials(t *testing.T) {
	useDevelopmentMode(t)
	cfg := config.Get()
	previous := cfg.WebSecurity.CORS
	cfg.WebSecurity.CORS = "https://explicit.example, remote"
	t.Cleanup(func() { cfg.WebSecurity.CORS = previous })
	t.Setenv("DOMAIN", "quotes.example")

	registry := newOriginRegistry()
	registry.add("https://learned.example")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler := cors(mux, mux, registry)
	for _, origin := range []string{"https://explicit.example", "https://quotes.example", "https://learned.example"} {
		request := httptest.NewRequest(http.MethodGet, "/items", nil)
		request.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if got := response.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("origin %q allow-origin = %q", origin, got)
		}
		if got := response.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Errorf("origin %q credentials = %q", origin, got)
		}
	}

	request := httptest.NewRequest(http.MethodGet, "/items", nil)
	request.Header.Set("Origin", "https://other.example")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unlisted origin received allow-origin %q", got)
	}
}

func TestCORSDisabledAndUnknownRoutePreflight(t *testing.T) {
	cfg := config.Get()
	previous := cfg.WebSecurity.CORS
	cfg.WebSecurity.CORS = ""
	t.Cleanup(func() { cfg.WebSecurity.CORS = previous })

	mux := http.NewServeMux()
	mux.HandleFunc("GET /items", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	handler := cors(mux, mux, newOriginRegistry())
	request := httptest.NewRequest(http.MethodGet, "/items", nil)
	request.Header.Set("Origin", "https://client.example")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("disabled CORS allow-origin = %q", got)
	}

	cfg.WebSecurity.CORS = "*"
	request = httptest.NewRequest(http.MethodOptions, "/missing", nil)
	request.Header.Set("Origin", "https://client.example")
	request.Header.Set("Access-Control-Request-Method", http.MethodGet)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown-route preflight status = %d, want %d", response.Code, http.StatusNotFound)
	}
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unknown-route preflight received allow-origin %q", got)
	}
}
