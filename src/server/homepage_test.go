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
			LeadComponent interface{}               `json:"lead_component"`
			Actions       []homepageActionRouteData `json:"actions"`
			Stats         []homepageStatRouteData   `json:"stats"`
			Sections      []interface{}             `json:"sections"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || !body.OK || body.Data.Title != "quotes" || body.Data.Description == "" || body.Data.Badge != nil || body.Data.LeadComponent != nil || len(body.Data.Actions) != 0 || len(body.Data.Stats) != 0 || len(body.Data.Sections) != 0 {
		t.Fatalf("homepage response = %#v, status %d", body, response.Code)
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
