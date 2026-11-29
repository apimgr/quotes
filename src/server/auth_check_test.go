package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/database"
	owners "github.com/apimgr/quotes/src/owner"
)

func TestAuthCheckHandler(t *testing.T) {
	db, err := database.OpenSQLite(filepath.Join(t.TempDir(), "auth-check.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ownerService, err := owners.New(db, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	issued, err := ownerService.IssuePrimary(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		token      string
		wantStatus int
		wantKind   string
	}{
		{name: "operator", token: "operator-secret", wantStatus: http.StatusOK, wantKind: "operator"},
		{name: "owner", token: issued.Token, wantStatus: http.StatusOK, wantKind: "owner"},
		{name: "invalid", token: "invalid", wantStatus: http.StatusUnauthorized},
		{name: "missing", wantStatus: http.StatusUnauthorized},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/server/auth/check", nil)
			if test.token != "" {
				request.Header.Set("Authorization", "Bearer "+test.token)
			}
			response := httptest.NewRecorder()
			authCheckHandler(ownerService, "operator-secret").ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d, want %d", response.Code, test.wantStatus)
			}
			if strings.Contains(response.Body.String(), issued.Token) || strings.Contains(response.Body.String(), "operator-secret") {
				t.Fatal("auth check response echoed a credential")
			}
			if test.wantKind != "" {
				var payload struct {
					Data struct {
						Kind string `json:"kind"`
					} `json:"data"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if payload.Data.Kind != test.wantKind {
					t.Fatalf("kind=%q, want %q", payload.Data.Kind, test.wantKind)
				}
			}
		})
	}
}
