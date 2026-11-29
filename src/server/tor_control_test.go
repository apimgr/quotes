package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTorControlGateHidesRemoteAndMethodMismatchRequests(t *testing.T) {
	called := false
	gate := torControlGate(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, test := range []struct {
		name       string
		method     string
		remoteAddr string
	}{
		{name: "remote peer", method: http.MethodGet, remoteAddr: "192.0.2.10:4444"},
		{name: "wrong method", method: http.MethodPost, remoteAddr: "127.0.0.1:4444"},
		{name: "unparseable peer", method: http.MethodGet, remoteAddr: "not-an-address"},
	} {
		t.Run(test.name, func(t *testing.T) {
			called = false
			request := httptest.NewRequest(test.method, "/server/tor/status", nil)
			request.RemoteAddr = test.remoteAddr
			response := httptest.NewRecorder()
			gate.ServeHTTP(response, request)
			if response.Code != http.StatusNotFound || called {
				t.Fatalf("status=%d called=%v; want hidden 404", response.Code, called)
			}
		})
	}
	request := httptest.NewRequest(http.MethodGet, "/server/tor/status", nil)
	request.RemoteAddr = "[::1]:4444"
	response := httptest.NewRecorder()
	gate.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || !called {
		t.Fatalf("loopback request status=%d called=%v", response.Code, called)
	}
}

func TestTorControlRoutesUseEnvelopeAndRejectUnknownFields(t *testing.T) {
	routes := newRouteRegistry()
	registerTorControlRoutes(routes, nil)
	handler := torControlGate(routes)

	statusRequest := httptest.NewRequest(http.MethodGet, "/server/tor/status", nil)
	statusRequest.RemoteAddr = "127.0.0.1:4444"
	statusResponse := httptest.NewRecorder()
	handler.ServeHTTP(statusResponse, statusRequest)
	if statusResponse.Code != http.StatusOK {
		t.Fatalf("status endpoint returned %d: %s", statusResponse.Code, statusResponse.Body.String())
	}
	var envelope struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(statusResponse.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.OK || envelope.Data["vanity"] == nil || envelope.Data["version"] == nil {
		t.Fatalf("status response is not the required envelope: %s", statusResponse.Body.String())
	}

	badRequest := httptest.NewRequest(http.MethodPost, "/server/tor/regenerate", strings.NewReader(`{"confirm":true,"secret":"no"}`))
	badRequest.RemoteAddr = "127.0.0.1:4444"
	badRequest.Header.Set("Content-Type", "application/json")
	badResponse := httptest.NewRecorder()
	handler.ServeHTTP(badResponse, badRequest)
	var errorEnvelope struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(badResponse.Body.Bytes(), &errorEnvelope); err != nil {
		t.Fatal(err)
	}
	if badResponse.Code != http.StatusBadRequest || errorEnvelope.OK || errorEnvelope.Error != "BAD_REQUEST" {
		t.Fatalf("unknown field response = %d %s", badResponse.Code, badResponse.Body.String())
	}
}
