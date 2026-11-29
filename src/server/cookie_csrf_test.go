package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/database"
	owners "github.com/apimgr/quotes/src/owner"
)

func TestCSRFCookieBindsOwnerAndRequiresCanonicalSignedToken(t *testing.T) {
	secret := []byte("test csrf signing secret with at least 32 bytes")
	ownerToken := "own_0123456789abcdefghijklmnopqrstuv"
	token, err := newCSRFToken(secret, ownerToken)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", nil)
	request = withTestCSRFCookieSecret(request, secret)
	request.AddCookie(&http.Cookie{Name: ownerCookieName, Value: ownerToken})
	if !validCSRFToken(request, token, token) {
		t.Fatal("valid owner-bound CSRF token was rejected")
	}
	otherOwner := httptest.NewRequest(http.MethodPost, "/server/preferences", nil)
	otherOwner = withTestCSRFCookieSecret(otherOwner, secret)
	otherOwner.AddCookie(&http.Cookie{Name: ownerCookieName, Value: "own_1123456789abcdefghijklmnopqrstuv"})
	if validCSRFToken(otherOwner, token, token) {
		t.Fatal("CSRF token was accepted under a different owner cookie")
	}
	if validCSRFToken(request, token+"=", token+"=") {
		t.Fatal("padded non-canonical CSRF token was accepted")
	}
	if validCSRFToken(request, token[:len(token)-1], token[:len(token)-1]) {
		t.Fatal("short CSRF token was accepted")
	}
}

func withTestCSRFCookieSecret(r *http.Request, secret []byte) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), csrfSecretContextKey{}, secret))
}

func TestOwnerCookieLegacyMigrationWindowIsPersistentAndExpiresLegacyName(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "owner-cookie.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service, err := owners.NewWithPolicy(store, []byte("0123456789abcdef0123456789abcdef"), owners.Policy{MaxLinked: 5, CookieMaxAge: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := service.IssuePrimary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const legacyName = "quotes_owner_token_old"
	var migrated bool
	handler := ownerCookieRefreshWithLegacy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(ownerCookieName)
		migrated = err == nil && cookie.Value == issued.Token
		w.WriteHeader(http.StatusNoContent)
	}), service, legacyName)
	request := httptest.NewRequest(http.MethodGet, "/server/preferences/tokens", nil)
	request.AddCookie(&http.Cookie{Name: legacyName, Value: issued.Token})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if !migrated {
		t.Fatal("valid legacy owner cookie was not exposed under the current cookie name for this request")
	}
	var currentCookie, expiredLegacy bool
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == ownerCookieName && cookie.Value == issued.Token {
			currentCookie = true
		}
		if cookie.Name == legacyName && cookie.MaxAge < 0 {
			expiredLegacy = true
		}
	}
	if !currentCookie || !expiredLegacy {
		t.Fatalf("migration cookies = %#v", response.Result().Cookies())
	}

	window, err := service.EnsureCookieMigrationWindow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stored, err := json.Marshal(owners.CookieMigrationWindow{StartedAt: window.StartedAt, ExpiresAt: time.Now().UTC().Add(-time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE server_state SET value=? WHERE key='owner_cookie_legacy_window'`, string(stored))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	migrated = false
	response = httptest.NewRecorder()
	expiredHandler := ownerCookieRefreshWithLegacy(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := r.Cookie(ownerCookieName)
		migrated = err == nil
		w.WriteHeader(http.StatusNoContent)
	}), service, legacyName)
	expiredHandler.ServeHTTP(response, request)
	if migrated {
		t.Fatal("expired legacy owner cookie was accepted")
	}
	expiredLegacy = false
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == legacyName && cookie.MaxAge < 0 {
			expiredLegacy = true
		}
	}
	if !expiredLegacy {
		t.Fatal("expired legacy cookie was not cleared")
	}
}

func TestOwnerCookieWithoutLegacyNameCreatesNoMigrationWindow(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "owner-cookie-no-legacy.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service, err := owners.New(store, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	handler := ownerCookieRefreshWithLegacy(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), service, "")
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := read.QueryRow(`SELECT COUNT(*) FROM server_state WHERE key='owner_cookie_legacy_window'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("legacy migration state count = %d", count)
	}
	if strings.TrimSpace(ownerCookieLegacyName) != "" {
		t.Fatal("project legacy cookie name unexpectedly configured")
	}
}
