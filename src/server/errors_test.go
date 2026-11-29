package server

import (
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestWriteHTMLUsesLocalizedErrorPageOnTemplateFailure(t *testing.T) {
	page := template.Must(template.New("public.tmpl").Funcs(template.FuncMap{
		"fail": func() (string, error) { return "", errors.New("template execution failed") },
	}).Parse(`{{fail}}`))
	request := httptest.NewRequest(http.MethodGet, "/?lang=es", nil)
	response := httptest.NewRecorder()
	writeHTML(response, request, page, nil)
	body := response.Body.String()
	for _, expected := range []string{`<html lang="es"`, "El servidor no pudo completar la solicitud."} {
		if !strings.Contains(body, expected) {
			t.Errorf("localized rendering failure page missing %q: %s", expected, body)
		}
	}
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d, want %d", response.Code, http.StatusInternalServerError)
	}
}

func TestRecoverMiddlewareRendersNegotiatedFallback(t *testing.T) {
	handler := RecoverMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("test panic")
	}))
	request := httptest.NewRequest(http.MethodGet, "/api/v1/quotes", nil)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Header().Get("Content-Type"), "application/json") || !strings.Contains(response.Body.String(), `"error":"SERVER_ERROR"`) {
		t.Fatalf("panic fallback: status=%d content-type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
}

func TestRenderErrorPageUsesPublicThemeLayout(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/missing", nil)
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(&http.Cookie{Name: consentCookieName, Value: url.QueryEscape(`{"essential":true,"preferences":true,"timestamp":1}`)})
	response := httptest.NewRecorder()
	renderErrorPage(response, request, http.StatusNotFound, "Not found", "Choose another page.")
	body := response.Body.String()
	for _, expected := range []string{`class="theme-light"`, `id="navigation"`, `class="site-footer"`, "Choose another page."} {
		if !strings.Contains(body, expected) {
			t.Errorf("themed error page missing %q: %s", expected, body)
		}
	}
	if response.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want %d", response.Code, http.StatusNotFound)
	}
}
