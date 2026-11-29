package server

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/overlay"
	"github.com/apimgr/quotes/src/paths"
)

var torControlMethods = map[string]string{
	"/server/tor/status":       http.MethodGet,
	"/server/tor/validate":     http.MethodPost,
	"/server/tor/restart":      http.MethodPost,
	"/server/tor/regenerate":   http.MethodPost,
	"/server/tor/vanity/start": http.MethodPost,
	"/server/tor/vanity/stop":  http.MethodPost,
	"/server/tor/vanity/apply": http.MethodPost,
	"/server/tor/import-keys":  http.MethodPost,
}

func registerTorControlRoutes(mux *RouteRegistry, manager *overlay.TorManager) {
	mux.HandleFunc("GET /server/tor/status", func(w http.ResponseWriter, r *http.Request) {
		status := overlay.TorStatus{State: "unavailable", Status: "Tor manager is unavailable"}
		vanity := overlay.VanityProgress{State: "idle"}
		if manager != nil {
			status = manager.Status()
			vanity = manager.VanityStatus()
		} else if hostname, err := os.ReadFile(filepath.Join(paths.GetDirectories().Data, "tor", "site", "hostname")); err == nil {
			status.Hostname = strings.TrimSpace(string(hostname))
		}
		data := map[string]any{
			"running": status.Running, "version": status.Version,
			"bootstrap_percent":   boolPercent(status.Running),
			"circuit_established": status.CircuitEstablished,
			"vanity":              vanity,
		}
		if status.PID > 0 {
			data["pid"] = status.PID
		}
		if status.Hostname != "" {
			data["onion_address"] = status.Hostname
		}
		writeSuccess(w, data)
	})
	mux.HandleFunc("POST /server/tor/validate", func(w http.ResponseWriter, r *http.Request) {
		if !decodeTorControlBody(w, r, &struct{}{}) {
			return
		}
		dirs := paths.GetDirectories()
		errorsFound := overlay.ValidateTorConfig(config.Get().Server.Tor.Binary, filepath.Join(dirs.Config, "tor", "torrc"))
		writeSuccess(w, map[string]any{"valid": len(errorsFound) == 0, "errors": errorsFound})
	})
	mux.HandleFunc("POST /server/tor/restart", func(w http.ResponseWriter, r *http.Request) {
		if !decodeTorControlBody(w, r, &struct{}{}) {
			return
		}
		if manager == nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Tor manager is unavailable", nil)
			return
		}
		previous := manager.Status()
		if err := manager.RestartAndWait(); err != nil {
			message := err.Error() + "; previous Tor state: " + previous.State
			if previous.Hostname != "" {
				message += ", onion address: " + previous.Hostname
			}
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", message, nil)
			return
		}
		writeSuccess(w, map[string]any{"restarted": true, "onion_address": manager.OnionAddress()})
	})
	mux.HandleFunc("POST /server/tor/regenerate", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Confirm bool `json:"confirm"`
		}
		if !decodeTorControlBody(w, r, &body) {
			return
		}
		if !body.Confirm {
			writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "confirm must be true", map[string]any{"field": "confirm"})
			return
		}
		if manager == nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Tor manager is unavailable", nil)
			return
		}
		previous := manager.OnionAddress()
		address, err := manager.RegenerateAddress()
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", err.Error(), nil)
			return
		}
		writeSuccess(w, map[string]any{"onion_address": address, "previous_address": previous})
	})
	mux.HandleFunc("POST /server/tor/vanity/start", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Prefix  string `json:"prefix"`
			Workers int    `json:"workers,omitempty"`
		}
		if !decodeTorControlBody(w, r, &body) {
			return
		}
		if manager == nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Tor manager is unavailable", nil)
			return
		}
		progress, err := manager.StartVanity(body.Prefix, body.Workers)
		if err != nil {
			if strings.Contains(err.Error(), "already running") {
				writeError(w, r, http.StatusConflict, "CONFLICT", err.Error(), map[string]any{"prefix": progress.Prefix})
				return
			}
			writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", err.Error(), nil)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		writeSuccess(w, progress)
	})
	mux.HandleFunc("POST /server/tor/vanity/stop", func(w http.ResponseWriter, r *http.Request) {
		if !decodeTorControlBody(w, r, &struct{}{}) {
			return
		}
		if manager == nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Tor manager is unavailable", nil)
			return
		}
		stopped, candidates := manager.StopVanity()
		writeSuccess(w, map[string]any{"stopped": stopped, "candidates": candidates})
	})
	mux.HandleFunc("POST /server/tor/vanity/apply", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Address string `json:"address,omitempty"`
			Confirm bool   `json:"confirm"`
		}
		if !decodeTorControlBody(w, r, &body) {
			return
		}
		if !body.Confirm {
			writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "confirm must be true", map[string]any{"field": "confirm"})
			return
		}
		if manager == nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Tor manager is unavailable", nil)
			return
		}
		address, err := manager.ApplyVanity(body.Address)
		if err != nil {
			switch {
			case errors.Is(err, os.ErrNotExist):
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", "No matching vanity candidate", nil)
			case strings.Contains(err.Error(), "ambiguous"):
				matches := []string{}
				prefix := strings.TrimSuffix(body.Address, ".onion")
				for _, candidate := range manager.VanityCandidates() {
					if prefix == "" || strings.HasPrefix(strings.TrimSuffix(candidate, ".onion"), prefix) {
						matches = append(matches, candidate)
					}
				}
				writeError(w, r, http.StatusConflict, "CONFLICT", err.Error(), map[string]any{"candidates": matches})
			default:
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", err.Error(), nil)
			}
			return
		}
		writeSuccess(w, map[string]any{"onion_address": address})
	})
	mux.HandleFunc("POST /server/tor/import-keys", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Path    string `json:"path"`
			Confirm bool   `json:"confirm"`
		}
		if !decodeTorControlBody(w, r, &body) {
			return
		}
		if !body.Confirm || !filepath.IsAbs(body.Path) {
			writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "confirm must be true and path must be absolute", nil)
			return
		}
		if manager == nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Tor manager is unavailable", nil)
			return
		}
		address, err := manager.ImportKeys(body.Path)
		if err != nil {
			var applyErr *overlay.KeyApplyError
			if errors.As(err, &applyErr) {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", err.Error(), nil)
				return
			}
			writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", err.Error(), nil)
			return
		}
		writeSuccess(w, map[string]any{"onion_address": address})
	})
}

func torControlGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, known := torControlMethods[r.URL.Path]
		if !known {
			next.ServeHTTP(w, r)
			return
		}
		if method != r.Method || !requestPeerIsLoopback(r) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func requestPeerIsLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	address, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && address.Unmap().IsLoopback()
}

func decodeTorControlBody(w http.ResponseWriter, r *http.Request, target any) bool {
	if r.Body == nil || r.ContentLength == 0 {
		return true
	}
	if !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Content-Type must be application/json", nil)
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid JSON request body", nil)
		return false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Request body must contain one JSON value", nil)
		return false
	}
	return true
}

func boolPercent(value bool) int {
	if value {
		return 100
	}
	return 0
}
