package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const dismissedAnnouncementsCookie = "dismissed_announcements"

func announcementDismissHandler(w http.ResponseWriter, r *http.Request) {
	if !validCSRF(r) {
		renderLocalizedErrorPage(w, r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
		return
	}
	id := strings.TrimSpace(r.FormValue("id"))
	if !validAnnouncementID(id) {
		renderLocalizedErrorPage(w, r, http.StatusBadRequest, "errors.api.title.bad_request", "errors.form.rejected")
		return
	}
	ids := readDismissedAnnouncements(r)
	for _, current := range ids {
		if current == id {
			http.Redirect(w, r, safeAnnouncementReturnTo(r.FormValue("return_to")), http.StatusSeeOther)
			return
		}
	}
	ids = append(ids, id)
	value, err := json.Marshal(ids)
	if err != nil {
		renderLocalizedErrorPage(w, r, http.StatusInternalServerError, "errors.api.title.internal_error", "errors.api.internal_error")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: dismissedAnnouncementsCookie, Value: url.QueryEscape(string(value)), Path: "/",
		MaxAge: 31536000, Expires: time.Now().Add(365 * 24 * time.Hour),
		Secure: requestScheme(r) == "https", HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, safeAnnouncementReturnTo(r.FormValue("return_to")), http.StatusSeeOther)
}

func validAnnouncementID(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '-' && character != '_' {
			return false
		}
	}
	return true
}

func readDismissedAnnouncements(r *http.Request) []string {
	cookie, err := r.Cookie(dismissedAnnouncementsCookie)
	if err != nil {
		return nil
	}
	value, err := url.QueryUnescape(cookie.Value)
	if err != nil {
		return nil
	}
	var ids []string
	if json.Unmarshal([]byte(value), &ids) != nil || len(ids) > 100 {
		return nil
	}
	return ids
}

func safeAnnouncementReturnTo(value string) string {
	if value == "" || value[0] != '/' || strings.HasPrefix(value, "//") || strings.HasPrefix(value, "/\\") || strings.ContainsAny(value, "\r\n") {
		return "/"
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || parsed.Path == "" {
		return "/"
	}
	return value
}
