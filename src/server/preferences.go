package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash"
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/logging"
	owners "github.com/apimgr/quotes/src/owner"
)

const csrfCookieName = "csrf_token"

type csrfSecretContextKey struct{}

func withCSRFCookieSecret(next http.Handler, secret []byte, stores ...interface {
	Secret(context.Context, string) ([]byte, error)
}) http.Handler {
	key := append([]byte(nil), secret...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestKey := key
		if len(stores) > 0 && stores[0] != nil {
			if current, err := stores[0].Secret(r.Context(), "csrf_token_secret"); err == nil && len(current) == 32 {
				requestKey = current
				defer clear(current)
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), csrfSecretContextKey{}, requestKey)))
	})
}

func csrfSecret(r *http.Request) []byte {
	secret, _ := r.Context().Value(csrfSecretContextKey{}).([]byte)
	return secret
}

func ownerCookieValue(r *http.Request) string {
	cookie, _ := r.Cookie(ownerCookieName)
	if cookie == nil {
		return ""
	}
	return cookie.Value
}

func csrfMAC(secret []byte, owner string, nonce []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("csrf-v1\x00"))
	writeLengthPrefixed(mac, []byte(owner))
	writeLengthPrefixed(mac, nonce)
	return mac.Sum(nil)
}

func writeLengthPrefixed(mac hash.Hash, value []byte) {
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(value)))
	_, _ = mac.Write(size[:])
	_, _ = mac.Write(value)
}

func newCSRFToken(secret []byte, owner string) (string, error) {
	if len(secret) == 0 {
		return "", errors.New("CSRF signing secret is unavailable")
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	token := make([]byte, 64)
	copy(token[:32], nonce[:])
	copy(token[32:], csrfMAC(secret, owner, nonce[:]))
	return base64.RawURLEncoding.EncodeToString(token), nil
}

func validCSRFToken(r *http.Request, cookieValue, provided string) bool {
	secret := csrfSecret(r)
	if len(secret) == 0 || len(cookieValue) != 86 || len(provided) != 86 || subtle.ConstantTimeCompare([]byte(cookieValue), []byte(provided)) != 1 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookieValue)
	if err != nil || len(raw) != 64 || base64.RawURLEncoding.EncodeToString(raw) != cookieValue {
		return false
	}
	expected := csrfMAC(secret, ownerCookieValue(r), raw[:32])
	return subtle.ConstantTimeCompare(expected, raw[32:]) == 1
}

func preferencesPage(w http.ResponseWriter, r *http.Request) {
	csrf := ensureCSRFCookie(w, r)
	theme := themeFor(r)
	lang := languageFor(r)
	selectedLanguage := "auto"
	if cookie, err := r.Cookie("lang"); preferencesConsentAllowed(r) && err == nil && config.LanguageEnabled(cookie.Value) {
		selectedLanguage = i18n.Normalize(cookie.Value)
	}
	consent, hasConsent := readCookieConsent(r)
	dataSold := config.Get().Server.Privacy.Data.Sold
	options := make([]i18n.Language, 0, len(config.AvailableLanguages()))
	for _, language := range i18n.Languages() {
		if config.LanguageEnabled(language.Code) {
			options = append(options, language)
		}
	}
	returnTo := preferenceRedirect(r, "/")
	writeHTML(w, r, preferencesTemplate, map[string]interface{}{
		"theme":              theme,
		"nextTheme":          nextTheme(theme),
		"csrf":               csrf,
		"returnTo":           returnTo,
		"lang":               lang,
		"selectedLang":       selectedLanguage,
		"dir":                i18n.Direction(lang),
		"languages":          options,
		"languageName":       languageName(lang),
		"assetStamp":         currentBuildStamp(r),
		"detectedLanguage":   languageName(config.ResolveLanguage("", "", r.Header.Get("Accept-Language"))),
		"gpcReceived":        privacyOptOut(r),
		"consentPreferences": hasConsent && consent.Preferences && !privacyOptOut(r),
		"consentAnalytics":   hasConsent && consent.Analytics && !privacyOptOut(r),
		"consentRequired":    r.URL.Query().Get("consent_required") == "1",
		"dataSold":           dataSold,
		"ccpaOptOut":         ccpaOptedOut(r) || gpcOptOut(r),
		"pages":              preferencePages,
		"title":              i18n.Translate(lang, "prefs.title"),
		"pageLead":           i18n.Translate(lang, "prefs.lead"),
		"containerClass":     "container-md",
		"showThemeToggle":    false,
		"currentPath":        r.URL.Path,
	})
}

func savePreferences(w http.ResponseWriter, r *http.Request, ownerService *owners.Service) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, withConsentRequired(preferenceRedirect(r, "/")), http.StatusSeeOther)
		return
	}
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || !validCSRFToken(r, cookie.Value, r.FormValue("csrf_token")) {
		renderLocalizedErrorPage(w, r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
		return
	}
	if r.FormValue("action") == "reset" {
		clearVisitorCookies(w, r)
		setClearSiteData(w, r, "consent_withdrawal")
		http.Redirect(w, r, preferenceRedirect(r, "/"), http.StatusSeeOther)
		return
	}
	requested := make(map[string]string)
	if value := r.FormValue("theme"); value == "dark" || value == "light" || value == "auto" {
		requested["theme"] = value
	}
	lang := strings.TrimSpace(r.FormValue("lang"))
	if lang == "auto" {
		requested["lang"] = "auto"
	} else if normalized := i18n.Normalize(lang); lang != "" && normalized != "" && config.LanguageEnabled(normalized) {
		requested["lang"] = normalized
	}
	consentForm := r.FormValue("consent_form") == "1"
	allowed := preferencesConsentAllowed(r)
	if consentForm {
		previous, hadPrevious := readCookieConsent(r)
		preferences := r.FormValue("consent_preferences") == "on"
		analytics := r.FormValue("consent_analytics") == "on"
		if privacyOptOut(r) {
			preferences, analytics = false, false
		}
		if (!preferences && !analytics) || (hadPrevious && (previous.Preferences && !preferences || previous.Analytics && !analytics)) {
			setClearSiteData(w, r, "consent_withdrawal")
		}
		auditConsentChange(r, ownerService, previous, hadPrevious, preferences, analytics)
		writeCookieConsent(w, r, preferences, analytics)
		if config.Get().Server.Privacy.Data.Sold {
			if r.FormValue("ccpa_opt_out") == "on" || gpcOptOut(r) {
				writeCCPAOptOut(w, r)
			} else {
				clearCookie(w, r, "ccpa_opt_out")
			}
		}
		allowed = preferences && !privacyOptOut(r)
		if !preferences {
			clearPreferenceCookies(w, r)
		}
	}
	blocked := false
	if len(requested) > 0 && !allowed {
		blocked = true
	} else if allowed {
		for name, value := range requested {
			if name == "lang" && value == "auto" {
				clearCookie(w, r, "lang")
				continue
			}
			http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: 31536000, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: requestScheme(r) == "https", HttpOnly: false, SameSite: http.SameSiteLaxMode})
		}
	}
	destination := preferenceRedirect(r, "/")
	if blocked {
		destination = withConsentRequired(destination)
	}
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func auditConsentChange(r *http.Request, ownerService *owners.Service, previous cookieConsent, hadPrevious, preferences, analytics bool) {
	actor := logging.Actor{Type: "anonymous", IP: anonymizedAuditIP(clientIP(r))}
	if strings.HasSuffix(strings.ToLower(r.Host), ".onion") {
		actor.IP = "tor"
	}
	if credential, err := ownerFromCookie(r, ownerService); err == nil && credential.Kind == "primary" {
		actor.Type = "owner"
		actor.ID = credential.OwnerID
	}
	policyVersion := config.Get().Server.Privacy.Consent.Policy.Version
	oldPreferences, oldAnalytics := false, false
	if hadPrevious {
		oldPreferences, oldAnalytics = previous.Preferences, previous.Analytics
	}
	if !hadPrevious || oldPreferences != preferences {
		auditRequest(r, logging.AuditRecord{Event: "compliance.consent_updated", Category: "compliance", Severity: "info", Actor: actor, Details: map[string]any{"consent_type": "preferences", "value": preferences, "policy_version": policyVersion}, Source: "web", Result: "success"})
	}
	if !hadPrevious || oldAnalytics != analytics {
		auditRequest(r, logging.AuditRecord{Event: "compliance.consent_updated", Category: "compliance", Severity: "info", Actor: actor, Details: map[string]any{"consent_type": "analytics", "value": analytics, "policy_version": policyVersion}, Source: "web", Result: "success"})
	}
}

func withConsentRequired(destination string) string {
	separator := "?"
	if strings.Contains(destination, "?") {
		separator = "&"
	}
	return destination + separator + "consent_required=1"
}

func clearCookie(w http.ResponseWriter, r *http.Request, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(1, 0), Secure: requestScheme(r) == "https", SameSite: http.SameSiteLaxMode})
}

func clearPreferenceCookies(w http.ResponseWriter, r *http.Request) {
	clearCookie(w, r, "theme")
	clearCookie(w, r, "lang")
}

func clearVisitorCookies(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{"theme", "lang", consentCookieName, "ccpa_opt_out", "quotes_build"} {
		clearCookie(w, r, name)
	}
}

func languageName(code string) string {
	for _, language := range i18n.Languages() {
		if language.Code == code {
			return language.NativeName
		}
	}
	return "English"
}

func ensureCSRFCookie(w http.ResponseWriter, r *http.Request) string {
	if !config.Get().Server.CSRF.Enabled {
		return ""
	}
	if cookie, err := r.Cookie(csrfCookieName); err == nil && validCSRFToken(r, cookie.Value, cookie.Value) {
		return cookie.Value
	}
	for _, cookie := range (&http.Response{Header: w.Header()}).Cookies() {
		if cookie.Name == csrfCookieName && validCSRFToken(r, cookie.Value, cookie.Value) {
			return cookie.Value
		}
	}
	return issueCSRFCookie(w, r)
}

func rotateCSRFCookie(w http.ResponseWriter, r *http.Request) {
	if config.Get().Server.CSRF.Enabled {
		issueCSRFCookie(w, r)
	}
}

func issueCSRFCookie(w http.ResponseWriter, r *http.Request) string {
	token, err := newCSRFToken(csrfSecret(r), ownerCookieValue(r))
	if err != nil {
		return ""
	}
	secure := requestScheme(r) == "https"
	switch strings.ToLower(strings.TrimSpace(config.Get().Server.CSRF.Secure)) {
	case "true":
		secure = true
	case "false":
		secure = false
	}
	http.SetCookie(w, &http.Cookie{
		Name: csrfCookieName, Value: token, Path: "/", MaxAge: 86400, HttpOnly: false,
		Expires: time.Now().Add(24 * time.Hour), Secure: secure,
		SameSite: http.SameSiteStrictMode,
	})
	return token
}

func nextTheme(current string) string {
	switch current {
	case "dark":
		return "light"
	case "light":
		return "auto"
	default:
		return "dark"
	}
}
