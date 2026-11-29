package server

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
)

type preferenceState struct {
	Theme           string            `json:"theme"`
	Lang            string            `json:"lang"`
	Prefs           map[string]string `json:"prefs"`
	URL             string            `json:"url,omitempty"`
	Code            string            `json:"code,omitempty"`
	Applied         []string          `json:"applied,omitempty"`
	Ignored         []string          `json:"ignored,omitempty"`
	ConsentRequired bool              `json:"consent_required,omitempty"`
}

func preferenceSnapshot(r *http.Request) preferenceState {
	return preferenceState{Theme: themeFor(r), Lang: languageFor(r), Prefs: map[string]string{}}
}

func canonicalPreferences(state preferenceState) string {
	values := url.Values{"lang": {state.Lang}, "theme": {state.Theme}}
	return values.Encode()
}

func preferenceSyncData(r *http.Request) preferenceState {
	state := preferenceSnapshot(r)
	query := canonicalPreferences(state)
	origin := requestOrigin(r)
	if origin != "" {
		state.URL = origin + "/server/preferences/sync/import?" + query
	}
	state.Code = base64.RawURLEncoding.EncodeToString([]byte(query))
	return state
}

func preferenceSyncPage(w http.ResponseWriter, r *http.Request) {
	data := preferenceSyncData(r)
	accept, _, _ := mime.ParseMediaType(r.Header.Get("Accept"))
	switch accept {
	case "text/plain":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("URL: " + data.URL + "\nCode: " + data.Code + "\n"))
	case "application/json":
		writeSuccess(w, data)
	default:
		lang := languageFor(r)
		dataMap := map[string]interface{}{
			"theme": themeFor(r), "lang": lang, "dir": i18n.Direction(lang),
			"csrf": ensureCSRFCookie(w, r), "url": data.URL, "code": data.Code,
			"assetStamp": currentBuildStamp(r), "languageName": languageName(lang),
			"title": i18n.Translate(lang, "prefs.sync"), "pageLead": i18n.Translate(lang, "sync.lead"), "containerClass": "container-sm", "returnTo": r.URL.RequestURI(), "showThemeToggle": true, "currentPath": r.URL.Path,
		}
		writeHTML(w, r, syncTemplate, dataMap)
	}
}

func preferenceSyncSubmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, withConsentRequired(preferenceRedirect(r, "/server/preferences/sync")), http.StatusSeeOther)
		return
	}
	if !validCSRF(r) {
		renderLocalizedErrorPage(w, r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
		return
	}
	values, _ := preferenceInputs(r.Form)
	_, blocked := applyPreferenceCookies(w, r, values)
	destination := preferenceRedirect(r, "/server/preferences/sync")
	if blocked && len(values) > 0 {
		destination = withConsentRequired(destination)
	}
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func preferenceSyncImport(w http.ResponseWriter, r *http.Request) {
	values, _ := preferenceInputs(r.URL.Query())
	w.Header().Set("Cache-Control", "no-store")
	appliedKeys, blocked := applyPreferenceCookies(w, r, values)
	applied := make(map[string]string, len(appliedKeys))
	for _, key := range appliedKeys {
		applied[key] = values[key]
	}
	if r.URL.Path == "/api/v1/server/preferences/sync/import" {
		state := preferenceSnapshot(r)
		if theme, ok := applied["theme"]; ok {
			state.Theme = theme
		}
		if lang, ok := applied["lang"]; ok {
			state.Lang = lang
		}
		state.Applied = appliedKeys
		state.Ignored = ignoredPreferenceInputs(r.URL.Query(), applied)
		state.ConsentRequired = blocked && len(values) > 0
		writeSuccess(w, state)
		return
	}
	destination := preferenceRedirect(r, "/")
	if blocked && len(values) > 0 {
		destination = withConsentRequired(destination)
	}
	http.Redirect(w, r, destination, http.StatusSeeOther)
}

func preferenceInputs(query url.Values) (map[string]string, []string) {
	input := make(url.Values)
	if raw := strings.TrimSpace(query.Get("code")); len(raw) <= 2048 && raw != "" {
		if index := strings.Index(raw, "?"); index >= 0 {
			raw = raw[index+1:]
		}
		trimmed := strings.TrimRight(raw, "=")
		if strings.Contains(trimmed, "=") {
			input, _ = url.ParseQuery(raw)
		} else if decoded, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
			input, _ = url.ParseQuery(string(decoded))
		} else if decoded, err := base64.URLEncoding.DecodeString(raw); err == nil {
			input, _ = url.ParseQuery(string(decoded))
		}
	}
	keys := make([]string, 0, len(query))
	for key := range query {
		if key != "code" && key != "redirect" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		input[key] = query[key]
	}
	if len(input) > 32 {
		keys = keys[:0]
		for key := range input {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys[32:] {
			delete(input, key)
		}
	}
	valid := make(map[string]string)
	ignored := make([]string, 0)
	for key, items := range input {
		if len(items) == 0 || len(items[0]) > 64 {
			ignored = append(ignored, key)
			continue
		}
		value := items[0]
		switch key {
		case "theme":
			if value == "dark" || value == "light" || value == "auto" {
				valid[key] = value
			} else {
				ignored = append(ignored, key)
			}
		case "lang":
			if normalized := i18n.Normalize(value); normalized != "" && config.LanguageEnabled(normalized) {
				valid[key] = normalized
			} else {
				ignored = append(ignored, key)
			}
		default:
			ignored = append(ignored, key)
		}
	}
	sort.Strings(ignored)
	return valid, ignored
}

func ignoredPreferenceInputs(input url.Values, applied map[string]string) []string {
	ignored := make([]string, 0)
	for key := range input {
		if key != "code" && key != "redirect" {
			if _, ok := applied[key]; !ok {
				ignored = append(ignored, key)
			}
		}
	}
	sort.Strings(ignored)
	return ignored
}

func applyPreferenceCookies(w http.ResponseWriter, r *http.Request, values map[string]string) ([]string, bool) {
	if !preferencesConsentAllowed(r) {
		return []string{}, len(values) > 0
	}
	keys := sortedKeys(values)
	for _, key := range keys {
		http.SetCookie(w, &http.Cookie{Name: key, Value: values[key], Path: "/", MaxAge: 31536000, Expires: time.Now().Add(365 * 24 * time.Hour), Secure: requestScheme(r) == "https", HttpOnly: false, SameSite: http.SameSiteLaxMode})
	}
	return keys, false
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func preferenceRedirect(r *http.Request, fallback string) string {
	redirect := r.URL.Query().Get("redirect")
	if r.Method == http.MethodPost {
		redirect = r.FormValue("redirect")
	}
	for _, candidate := range []string{redirect, refererPath(r)} {
		if candidate == "" || candidate[0] != '/' || strings.HasPrefix(candidate, "//") || strings.HasPrefix(candidate, "/\\") || strings.ContainsAny(candidate, "\r\n") || strings.HasPrefix(candidate, "/server/preferences/sync/import") || candidate == "/server/preferences" || candidate == "/server/preferences/sync" {
			continue
		}
		return candidate
	}
	return fallback
}

func refererPath(r *http.Request) string {
	ref, err := url.Parse(r.Referer())
	if err != nil || ref.Host == "" || !strings.EqualFold(ref.Host, r.Host) {
		return ""
	}
	return ref.RequestURI()
}

func validCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(csrfCookieName)
	return err == nil && cookie.Value != "" && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(r.FormValue("csrf_token"))) == 1
}

func apiPreferenceApply(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var values url.Values
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "application/json" {
		var raw map[string]interface{}
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&raw); err != nil {
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid preference JSON", nil)
			return
		}
		values = make(url.Values)
		for key, value := range raw {
			if str, ok := value.(string); ok {
				values.Set(key, str)
			}
		}
	} else {
		if err := r.ParseForm(); err != nil {
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid preference form", nil)
			return
		}
		values = r.Form
	}
	values.Del("code")
	valid, ignored := preferenceInputs(values)
	if len(valid) == 0 {
		writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "No valid preference values were supplied", map[string]interface{}{"ignored": ignored})
		return
	}
	validKeys, blocked := applyPreferenceCookies(w, r, valid)
	actual := make(map[string]string, len(validKeys))
	for _, key := range validKeys {
		actual[key] = valid[key]
	}
	state := preferenceSnapshot(r)
	if value, ok := actual["theme"]; ok {
		state.Theme = value
	}
	if value, ok := actual["lang"]; ok {
		state.Lang = value
	}
	state.Applied = validKeys
	state.Ignored = append(ignored, ignoredPreferenceInputs(values, actual)...)
	state.Ignored = sortedUnique(state.Ignored)
	state.ConsentRequired = blocked
	writeSuccess(w, state)
}

func sortedUnique(values []string) []string {
	sort.Strings(values)
	if len(values) < 2 {
		return values
	}
	unique := values[:1]
	for _, value := range values[1:] {
		if value != unique[len(unique)-1] {
			unique = append(unique, value)
		}
	}
	return unique
}
