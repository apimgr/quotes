package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func TestHomepageAPIUsesLocalizedFallbackContract(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/homepage", nil)
	request.Header.Set("Accept-Language", "es")
	response := httptest.NewRecorder()
	homepageAPIHandler(response, request)
	var body struct {
		OK   bool `json:"ok"`
		Data struct {
			Title         string                    `json:"title"`
			Description   string                    `json:"description"`
			Badge         interface{}               `json:"badge"`
			LeadComponent *string                   `json:"lead_component"`
			Actions       []homepageActionRouteData `json:"actions"`
			Stats         []homepageStatRouteData   `json:"stats"`
			Sections      []interface{}             `json:"sections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || !body.OK || body.Data.Title != "Buscar una cita" || body.Data.Description == "" || body.Data.Badge != nil || body.Data.LeadComponent == nil || *body.Data.LeadComponent != "quote-browser" || len(body.Data.Actions) != 0 || len(body.Data.Stats) != 0 || len(body.Data.Sections) != 0 {
		t.Fatalf("homepage response = %#v, status %d", body, response.Code)
	}
}

func TestLinkedTokenOpenAPIUsesTemplatePathParameter(t *testing.T) {
	paths := ownerTokenOpenAPIPaths("en")
	for _, path := range []string{
		"/server/preferences/tokens/{token_id}",
		"/server/preferences/tokens/{token_id}/rotate",
		"/server/preferences/tokens/{token_id}/reveal",
	} {
		if _, ok := paths[path]; !ok {
			t.Errorf("OpenAPI path %q is missing", path)
		}
	}
	if _, ok := paths["/server/preferences/tokens/{id}"]; ok {
		t.Fatal("OpenAPI exposes a project placeholder that conflicts with AI.md")
	}
	parameter := paths["/server/preferences/tokens/{token_id}"]["parameters"].([]map[string]interface{})
	if len(parameter) != 1 || parameter[0]["name"] != "token_id" {
		t.Fatalf("OpenAPI path parameter = %#v", parameter)
	}
}

func TestAnnouncementDismissAppendsCookieAndUsesSafeReturnPath(t *testing.T) {
	secret := []byte("test-csrf-secret")
	token, err := newCSRFToken(secret, "")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/server/announcements/dismiss", strings.NewReader(url.Values{
		"id": {"service-update"}, "return_to": {"/server/about"}, "csrf_token": {token},
	}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: token})
	request = request.WithContext(context.WithValue(request.Context(), csrfSecretContextKey{}, secret))
	response := httptest.NewRecorder()
	announcementDismissHandler(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/server/about" {
		t.Fatalf("announcement dismissal = %d %q", response.Code, response.Header().Get("Location"))
	}
	var dismissed []string
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name != dismissedAnnouncementsCookie {
			continue
		}
		value, err := url.QueryUnescape(cookie.Value)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(value), &dismissed); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(dismissed, []string{"service-update"}) {
		t.Fatalf("dismissed IDs = %#v", dismissed)
	}
}

func TestAnnouncementDismissRejectsExternalReturnPath(t *testing.T) {
	if got := safeAnnouncementReturnTo("https://example.test/"); got != "/" {
		t.Fatalf("external redirect target = %q", got)
	}
}
