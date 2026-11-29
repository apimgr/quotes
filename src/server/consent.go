package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	owners "github.com/apimgr/quotes/src/owner"
)

const consentCookieName = "cookie_consent"

type cookieConsent struct {
	Essential   bool  `json:"essential"`
	Preferences bool  `json:"preferences"`
	Analytics   bool  `json:"analytics"`
	Timestamp   int64 `json:"timestamp"`
}

func readCookieConsent(r *http.Request) (cookieConsent, bool) {
	cookie, err := r.Cookie(consentCookieName)
	if err != nil {
		return cookieConsent{}, false
	}
	value, err := url.QueryUnescape(cookie.Value)
	if err != nil {
		value = cookie.Value
	}
	var consent cookieConsent
	if json.Unmarshal([]byte(value), &consent) != nil || !consent.Essential || consent.Timestamp <= 0 {
		return cookieConsent{}, false
	}
	return consent, true
}

func preferencesConsentAllowed(r *http.Request) bool {
	if privacyOptOut(r) {
		return false
	}
	consent, valid := readCookieConsent(r)
	return valid && consent.Preferences
}

func writeCookieConsent(w http.ResponseWriter, r *http.Request, preferences, analytics bool) {
	value, err := json.Marshal(cookieConsent{Essential: true, Preferences: preferences, Analytics: analytics, Timestamp: time.Now().Unix()})
	if err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: consentCookieName, Value: url.QueryEscape(strings.TrimSpace(string(value))), Path: "/", MaxAge: 31536000,
		Expires: time.Now().Add(365 * 24 * time.Hour), Secure: requestScheme(r) == "https",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func consentHandler(w http.ResponseWriter, r *http.Request, ownerService *owners.Service) {
	w.Header().Set("Cache-Control", "no-store")
	if !validCSRF(r) {
		renderLocalizedErrorPage(w, r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
		return
	}
	choice := r.FormValue("choice")
	previous, hadPrevious := readCookieConsent(r)
	switch choice {
	case "accept":
		accepted := !privacyOptOut(r)
		auditConsentChange(r, ownerService, previous, hadPrevious, accepted, accepted)
		writeCookieConsent(w, r, accepted, accepted)
		if !accepted {
			setClearSiteData(w, r, "consent_withdrawal")
		}
	case "decline":
		auditConsentChange(r, ownerService, previous, hadPrevious, false, false)
		writeCookieConsent(w, r, false, false)
		setClearSiteData(w, r, "consent_withdrawal")
	default:
		renderLocalizedErrorPage(w, r, http.StatusBadRequest, "errors.consent.invalid_choice_title", "errors.consent.invalid_choice")
		return
	}
	http.Redirect(w, r, preferenceRedirect(r, "/"), http.StatusSeeOther)
}
