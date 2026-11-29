package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
)

type recoveryResponseWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *recoveryResponseWriter) WriteHeader(status int) {
	if w.wrote {
		return
	}
	w.wrote = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *recoveryResponseWriter) Write(body []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *recoveryResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// RecoverMiddleware converts handler panics into a guaranteed error response.
func RecoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tracked := &recoveryResponseWriter{ResponseWriter: w}
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Printf("ERROR panic recovered: %v\n%s", recovered, debug.Stack())
				if !tracked.wrote {
					renderFallbackError(w, r, http.StatusInternalServerError)
				}
			}
		}()
		next.ServeHTTP(tracked, r)
	})
}

func renderPageFailure(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("WARN HTML template rendering failed: %v", err)
	renderLocalizedErrorPage(w, r, http.StatusInternalServerError, "errors.api.title.server_error", "errors.api.server_error")
}

// renderFallbackError is independent of templates and application state.
func renderFallbackError(w http.ResponseWriter, r *http.Request, status int) {
	message := http.StatusText(status)
	if message == "" {
		message = "Internal Server Error"
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") || strings.HasPrefix(r.URL.Path, "/api/") {
		body, _ := json.Marshal(map[string]interface{}{"ok": false, "error": "SERVER_ERROR", "message": message})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "%s\n", body)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>%d %s</title></head><body><main><h1>%d %s</h1><p><a href=\"/\">Home</a></p></main></body></html>", status, message, status, message)
}
