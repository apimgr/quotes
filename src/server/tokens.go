package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	owners "github.com/apimgr/quotes/src/owner"
)

const ownerCookieName = "quotes_owner_token_qwhzkfta"
const ownerCookieLegacyName = ""
const tokenViewCookieName = "quotes_token_view"

func tokenPageHandler(service *owners.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		csrf := ensureCSRFCookie(w, r)
		data := map[string]interface{}{"csrf": csrf}
		credential, err := ownerFromCookie(r, service)
		if err == nil {
			cookie, _ := r.Cookie(ownerCookieName)
			setOwnerCookie(w, r, cookie.Value, service.CookieMaxAge())
			data["owner"] = true
			data["last4"] = credential.Last4
			items, listErr := service.List(r.Context(), credential)
			if listErr == nil {
				linkedTokens := make([]owners.TokenSummary, 0, len(items))
				linkedCount := 0
				for _, item := range items {
					if item.Kind == "primary" {
						data["masked"] = item.TokenMasked
					} else {
						linkedTokens = append(linkedTokens, item)
						linkedCount++
					}
				}
				data["tokens"] = linkedTokens
				data["linkedCount"], data["resourceCount"] = linkedCount, 0
			}
			if cookie, cookieErr := r.Cookie(tokenViewCookieName); cookieErr == nil {
				id, validView := service.VerifyTokenView(r.Context(), cookie.Value)
				if validView && id == "primary" {
					id = credential.ID
				}
				if validView && id != "" {
					if value, displayErr := service.TokenForDisplay(r.Context(), credential, id); displayErr == nil {
						if id == credential.ID {
							data["primary"] = value
						} else {
							data["revealedID"], data["revealedToken"] = id, value
						}
					}
				}
				http.SetCookie(w, expiredCookie(tokenViewCookieName, r))
			}
		} else if _, cookieErr := r.Cookie(ownerCookieName); cookieErr == nil {
			http.SetCookie(w, expiredCookie(ownerCookieName, r))
		}
		if _, cookieErr := r.Cookie(tokenViewCookieName); cookieErr == nil {
			http.SetCookie(w, expiredCookie(tokenViewCookieName, r))
		}
		if message := tokenWebMessage(languageFor(r), r.URL.Query().Get("message")); message != "" {
			data["message"] = message
		}
		lang := languageFor(r)
		data["lang"], data["dir"], data["theme"], data["assetStamp"] = lang, i18n.Direction(lang), themeFor(r), currentBuildStamp(r)
		data["title"], data["pageLead"], data["containerClass"], data["returnTo"], data["languageName"], data["showThemeToggle"], data["currentPath"], data["robots"] = i18n.Translate(lang, "tokens.title"), i18n.Translate(lang, "tokens.description"), "container-lg", r.URL.RequestURI(), languageName(lang), true, r.URL.Path, "noindex,nofollow"
		data["csrf"] = ensureCSRFCookie(w, r)
		w.Header().Set("Cache-Control", "no-store")
		writeHTML(w, r, tokensTemplate, data)
	}
}

func tokenWebMessage(lang, code string) string {
	if code == "" {
		return ""
	}
	key := "tokens.web_message." + code
	message := i18n.Translate(lang, key)
	if message == key {
		return ""
	}
	return message
}

func ownerFromCookie(r *http.Request, service *owners.Service) (owners.Credential, error) {
	if service == nil {
		return owners.Credential{}, errors.New("owner token service unavailable")
	}
	cookie, err := r.Cookie(ownerCookieName)
	if err != nil {
		return owners.Credential{}, err
	}
	return service.Authenticate(r.Context(), cookie.Value)
}

func ownerCookieRefresh(next http.Handler, service *owners.Service) http.Handler {
	return ownerCookieRefreshWithLegacy(next, service, ownerCookieLegacyName)
}

func ownerCookieRefreshWithLegacy(next http.Handler, service *owners.Service, legacyName string) http.Handler {
	var window owners.CookieMigrationWindow
	windowReady := legacyName == ""
	if legacyName != "" && service != nil {
		var err error
		window, err = service.EnsureCookieMigrationWindow(context.Background())
		if err != nil {
			log.Printf("owner cookie migration window unavailable: %v", err)
		} else {
			windowReady = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		_, err := r.Cookie(ownerCookieName)
		if err != nil && legacyName != "" {
			legacy, legacyErr := r.Cookie(legacyName)
			if legacyErr == nil {
				if windowReady && time.Now().UTC().Before(window.ExpiresAt) && service != nil {
					credential, authErr := service.Validate(r.Context(), legacy.Value)
					if authErr == nil && credential.Kind == "primary" {
						r = r.Clone(r.Context())
						r.AddCookie(&http.Cookie{Name: ownerCookieName, Value: legacy.Value})
						setOwnerCookie(w, r, legacy.Value, service.CookieMaxAge())
					}
				}
			}
		}
		cookie, err := r.Cookie(ownerCookieName)
		if err == nil {
			managementRequest := strings.HasPrefix(r.URL.Path, "/server/preferences/token") || strings.HasPrefix(r.URL.Path, "/server/preferences/tokens")
			if service == nil {
				http.SetCookie(w, expiredCookie(ownerCookieName, r))
			} else {
				var authErr error
				if managementRequest {
					_, authErr = service.Authenticate(r.Context(), cookie.Value)
				} else {
					_, authErr = service.Validate(r.Context(), cookie.Value)
				}
				if authErr != nil && legacyName != "" && windowReady && time.Now().UTC().Before(window.ExpiresAt) {
					legacy, legacyErr := r.Cookie(legacyName)
					if legacyErr == nil {
						credential, validationErr := service.Validate(r.Context(), legacy.Value)
						if validationErr == nil && credential.Kind == "primary" {
							r = replaceRequestCookie(r, ownerCookieName, legacy.Value)
							cookie, authErr = &http.Cookie{Name: ownerCookieName, Value: legacy.Value}, nil
							setOwnerCookie(w, r, legacy.Value, service.CookieMaxAge())
						}
					}
				}
				if authErr != nil {
					http.SetCookie(w, expiredCookie(ownerCookieName, r))
				} else if managementRequest {
					setOwnerCookie(w, r, cookie.Value, service.CookieMaxAge())
				}
			}
		}
		if legacyName != "" {
			if _, legacyErr := r.Cookie(legacyName); legacyErr == nil {
				http.SetCookie(w, expiredCookie(legacyName, r))
			}
		}
		next.ServeHTTP(w, r)
	})
}

func replaceRequestCookie(r *http.Request, name, value string) *http.Request {
	request := r.Clone(r.Context())
	var cookies []string
	for _, cookie := range r.Cookies() {
		if cookie.Name != name {
			cookies = append(cookies, cookie.Name+"="+cookie.Value)
		}
	}
	cookies = append(cookies, name+"="+value)
	request.Header.Set("Cookie", strings.Join(cookies, "; "))
	return request
}

func primaryBearer(r *http.Request, service *owners.Service) (owners.Credential, int) {
	credential, err := ownersCredentialFromAny(r, service)
	if err != nil {
		return owners.Credential{}, http.StatusUnauthorized
	}
	if credential.Kind != "primary" {
		return owners.Credential{}, http.StatusForbidden
	}
	return credential, 0
}

func tokenAction(service *owners.Service, action func(http.ResponseWriter, *http.Request, owners.Credential)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.unavailable"), http.StatusServiceUnavailable)
			return
		}
		if !validCSRF(r) {
			http.Error(w, i18n.Translate(languageFor(r), "errors.form.rejected"), http.StatusForbidden)
			return
		}
		credential, err := ownerFromCookie(r, service)
		if err != nil || credential.Kind != "primary" {
			http.Redirect(w, r, "/server/preferences/tokens", http.StatusSeeOther)
			return
		}
		action(w, r, credential)
	}
}

func issueOwnerToken(service *owners.Service, api bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeError(w, r, http.StatusServiceUnavailable, "UNAVAILABLE", "Owner token service unavailable", nil)
			return
		}
		if api {
			if _, err := ownersCredentialFromAny(r, service); err == nil {
				writeError(w, r, http.StatusConflict, "CONFLICT", "A valid owner token is already present", nil)
				return
			}
		} else {
			if _, err := ownerCredentialFromAny(r, service); err == nil {
				renderLocalizedErrorPage(w, r, http.StatusConflict, "errors.token.primary_exists_title", "errors.token.primary_exists")
				return
			}
			if !validCSRF(r) {
				http.Error(w, i18n.Translate(languageFor(r), "errors.form.rejected"), http.StatusForbidden)
				return
			}
		}
		issued, err := service.IssuePrimary(r.Context())
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not issue owner token", nil)
			return
		}
		if api {
			auditTokenRequest(r, "token.created", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "api", "owner")
			w.WriteHeader(http.StatusCreated)
			writeSuccess(w, map[string]string{"owner_token": issued.Token, "scope": issued.Scope})
			return
		}
		auditTokenRequest(r, "token.created", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "web", "owner")
		setOwnerCookie(w, r, issued.Token, service.CookieMaxAge())
		setTokenViewCookie(w, r, "primary", service)
		http.Redirect(w, r, "/server/preferences/tokens#primary", http.StatusSeeOther)
	}
}

func ownersCredentialFromAny(r *http.Request, service *owners.Service) (owners.Credential, error) {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(header), "bearer ") {
		return service.Validate(r.Context(), strings.TrimSpace(header[len("Bearer "):]))
	}
	return owners.Credential{}, errors.New("no bearer token")
}

func ownerCredentialFromAny(r *http.Request, service *owners.Service) (owners.Credential, error) {
	if credential, err := ownersCredentialFromAny(r, service); err == nil {
		return credential, nil
	}
	cookie, err := r.Cookie(ownerCookieName)
	if err != nil {
		return owners.Credential{}, err
	}
	return service.Validate(r.Context(), cookie.Value)
}

func setOwnerCookie(w http.ResponseWriter, r *http.Request, token string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: ownerCookieName, Value: token, Path: "/", MaxAge: int(maxAge.Seconds()), Expires: time.Now().Add(maxAge), Secure: requestScheme(r) == "https", HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func expiredCookie(name string, r *http.Request) *http.Cookie {
	path := "/server/preferences/tokens"
	if strings.Contains(name, "owner_token") {
		path = "/"
	}
	return &http.Cookie{Name: name, Value: "", Path: path, MaxAge: -1, Expires: time.Unix(1, 0), Secure: requestScheme(r) == "https", HttpOnly: true, SameSite: http.SameSiteStrictMode}
}

func linkedTokenAPI(service *owners.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeError(w, r, http.StatusServiceUnavailable, "UNAVAILABLE", "Owner token service unavailable", nil)
			return
		}
		credential, authStatus := primaryBearer(r, service)
		if authStatus != 0 {
			code, message := "UNAUTHORIZED", "Valid primary token required"
			if authStatus == http.StatusForbidden {
				code, message = "FORBIDDEN", "Primary token required"
			}
			writeError(w, r, authStatus, code, message, nil)
			return
		}
		ctx := r.Context()
		switch r.Method {
		case http.MethodGet:
			items, err := service.List(ctx, credential)
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not list tokens", nil)
				return
			}
			var primary interface{}
			linked := make([]owners.TokenSummary, 0, len(items))
			for _, item := range items {
				if item.Kind == "primary" {
					primary = item
				} else {
					linked = append(linked, item)
				}
			}
			writeSuccess(w, map[string]interface{}{"primary": primary, "linked": linked, "max_linked": service.MaxLinked()})
		case http.MethodPost:
			var input struct {
				Name      string  `json:"name"`
				Scope     string  `json:"scope"`
				Expires   *string `json:"expires"`
				ExpiresOn *string `json:"expires_on"`
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input) != nil {
				writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid request", nil)
				return
			}
			if input.Expires != nil && input.ExpiresOn != nil || input.Expires != nil && *input.Expires == "" || input.ExpiresOn != nil && *input.ExpiresOn == "" {
				writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "Provide either expires or expires_on, not both", map[string]interface{}{"field": "expires", "rule": "mutually_exclusive_with_expires_on"})
				return
			}
			expires, expiresOn := "", ""
			if input.Expires != nil {
				expires = *input.Expires
			}
			if input.ExpiresOn != nil {
				expiresOn = *input.ExpiresOn
			}
			issued, err := service.CreateLinked(ctx, credential, input.Name, input.Scope, expires, expiresOn)
			if err != nil {
				if errors.Is(err, owners.ErrTokenNameConflict) || errors.Is(err, owners.ErrTokenLimitReached) {
					writeError(w, r, http.StatusConflict, "CONFLICT", "Token operation conflicts with the current token state", nil)
					return
				}
				writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid token fields", tokenValidationDetails(err))
				return
			}
			auditTokenRequest(r, "token.created", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "api", "owner")
			summary, err := linkedTokenSummary(ctx, service, credential, issued.ID)
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not load created token", nil)
				return
			}
			w.WriteHeader(http.StatusCreated)
			writeSuccess(w, linkedTokenObject(issued, summary))
		default:
			writeError(w, r, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "Method not allowed", nil)
		}
	}
}

func linkedTokenObject(issued owners.IssuedToken, summary *owners.TokenSummary) map[string]interface{} {
	object := map[string]interface{}{"id": issued.ID, "name": issued.Name, "kind": issued.Kind, "scope": issued.Scope}
	if summary != nil {
		object["token_masked"] = summary.TokenMasked
		object["created_at"] = summary.CreatedAt
		object["last_used_at"] = summary.LastUsedAt
		object["expires_at"] = summary.ExpiresAt
		object["status"] = summary.Status
	} else {
		object["token_masked"] = "own_••••••••••••••••••••••••" + issued.Token[len(issued.Token)-4:]
		object["created_at"] = time.Now().UTC()
		object["last_used_at"] = nil
		object["expires_at"] = nil
		object["status"] = "active"
	}
	object["linked_token"] = issued.Token
	return object
}

func linkedTokenSummary(ctx context.Context, service *owners.Service, owner owners.Credential, id string) (*owners.TokenSummary, error) {
	items, err := service.List(ctx, owner)
	if err != nil {
		return nil, err
	}
	for index := range items {
		if items[index].ID == id {
			return &items[index], nil
		}
	}
	return nil, errors.New("token not found")
}

func tokenID(r *http.Request) (string, error) {
	id := r.PathValue("token_id")
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' || id[14] != '7' || (id[19] != '8' && id[19] != '9' && id[19] != 'a' && id[19] != 'b' && id[19] != 'A' && id[19] != 'B') {
		return "", errors.New("invalid token id")
	}
	for index, value := range id {
		if index == 8 || index == 13 || index == 18 || index == 23 {
			continue
		}
		if !strings.ContainsRune("0123456789abcdefABCDEF", value) {
			return "", errors.New("invalid token id")
		}
	}
	return id, nil
}

func ownerTokenOpenAPIPaths(lang string) map[string]map[string]interface{} {
	text := func(key string) string { return i18n.Translate(lang, "swagger.token."+key) }
	summary := func(method, path string) string {
		return i18n.Translate(lang, routeSummaryKey(method, "/api/"+apiVersion+path))
	}
	security := []map[string][]string{{"bearerAuth": {}}}
	pathID := []map[string]interface{}{{"name": "token_id", "in": "path", "required": true, "schema": map[string]string{"type": "string", "format": "uuid"}}}
	jsonBody := func(properties map[string]interface{}, required []string) map[string]interface{} {
		schema := map[string]interface{}{"type": "object", "properties": properties}
		if len(required) > 0 {
			schema["required"] = required
		}
		return map[string]interface{}{"required": true, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": schema}}}
	}
	response := func(description string, schema interface{}) map[string]interface{} {
		return map[string]interface{}{"200": map[string]interface{}{"description": description, "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": []string{"ok", "data"}, "properties": map[string]interface{}{"ok": map[string]string{"type": "boolean"}, "data": schema}}}}}, "400": map[string]string{"description": text("error.validation_failed")}, "401": map[string]string{"description": text("error.primary_bearer_required")}, "403": map[string]string{"description": text("error.primary_token_required")}, "404": map[string]string{"description": text("error.token_not_found")}, "409": map[string]string{"description": text("error.token_name_conflict")}}
	}
	ref := func(name string) map[string]string { return map[string]string{"$ref": "#/components/schemas/" + name} }
	name := map[string]interface{}{"type": "string", "minLength": 1, "maxLength": 64}
	expires := map[string]interface{}{"type": "string", "enum": []string{"never", "7d", "30d", "90d", "1y"}}
	expiresOn := map[string]interface{}{"type": "string", "format": "date", "pattern": `^\d{4}-\d{2}-\d{2}$`}
	return map[string]map[string]interface{}{
		"/server/preferences/tokens": map[string]interface{}{
			"get":  map[string]interface{}{"summary": summary(http.MethodGet, "/server/preferences/tokens"), "operationId": "owner_tokens_list", "security": security, "responses": response(text("response.masked_token_list"), ref("OwnerTokenList"))},
			"post": map[string]interface{}{"summary": summary(http.MethodPost, "/server/preferences/tokens"), "operationId": "owner_tokens_create", "security": security, "requestBody": jsonBody(map[string]interface{}{"name": name, "scope": map[string]interface{}{"type": "string", "enum": []string{"read", "read-write"}, "default": "read-write"}, "expires": expires, "expires_on": expiresOn}, []string{"name"}), "responses": map[string]interface{}{"201": map[string]interface{}{"description": text("response.created_linked_token"), "content": map[string]interface{}{"application/json": map[string]interface{}{"schema": map[string]interface{}{"type": "object", "required": []string{"ok", "data"}, "properties": map[string]interface{}{"ok": map[string]string{"type": "boolean"}, "data": ref("OwnerTokenWithCredential")}}}}}, "400": map[string]string{"description": text("error.invalid_linked_token_fields")}, "401": map[string]string{"description": text("error.primary_bearer_required")}, "403": map[string]string{"description": text("error.primary_token_required")}}},
		},
		"/server/preferences/tokens/primary": map[string]interface{}{
			"post":   map[string]interface{}{"summary": summary(http.MethodPost, "/server/preferences/tokens/primary"), "operationId": "owner_token_issue", "responses": map[string]map[string]string{"201": {"description": text("response.created_primary_token")}, "409": {"description": text("error.primary_token_exists")}}},
			"delete": map[string]interface{}{"summary": summary(http.MethodDelete, "/server/preferences/tokens/primary"), "operationId": "owner_token_revoke", "security": security, "requestBody": jsonBody(map[string]interface{}{"confirm": map[string]interface{}{"type": "string", "minLength": 4, "maxLength": 4}}, []string{"confirm"}), "responses": map[string]map[string]string{"200": {"description": text("response.revoked_primary_token")}, "400": {"description": text("error.confirmation_mismatch")}, "401": {"description": text("error.primary_bearer_required")}, "403": {"description": text("error.primary_token_required")}}},
		},
		"/server/preferences/tokens/primary/reveal":    map[string]interface{}{"post": map[string]interface{}{"summary": summary(http.MethodPost, "/server/preferences/tokens/primary/reveal"), "operationId": "owner_token_reveal", "security": security, "responses": response(text("response.primary_token_value"), ref("OwnerTokenPrimaryCredential"))}},
		"/server/preferences/tokens/primary/rotate":    map[string]interface{}{"post": map[string]interface{}{"summary": summary(http.MethodPost, "/server/preferences/tokens/primary/rotate"), "operationId": "owner_token_rotate", "security": security, "responses": response(text("response.rotated_primary_token"), ref("OwnerTokenPrimaryCredential"))}},
		"/server/preferences/tokens/{token_id}/reveal": map[string]interface{}{"parameters": pathID, "post": map[string]interface{}{"summary": summary(http.MethodPost, "/server/preferences/tokens/{token_id}/reveal"), "operationId": "linked_token_reveal", "security": security, "responses": response(text("response.linked_token_value"), ref("OwnerTokenWithCredential"))}},
		"/server/preferences/tokens/{token_id}/rotate": map[string]interface{}{"parameters": pathID, "post": map[string]interface{}{"summary": summary(http.MethodPost, "/server/preferences/tokens/{token_id}/rotate"), "operationId": "linked_token_rotate", "security": security, "responses": response(text("response.rotated_linked_token"), ref("OwnerTokenWithCredential"))}},
		"/server/preferences/tokens/{token_id}": map[string]interface{}{
			"parameters": pathID,
			"patch":      map[string]interface{}{"summary": summary(http.MethodPatch, "/server/preferences/tokens/{token_id}"), "operationId": "linked_token_update", "security": security, "requestBody": jsonBody(map[string]interface{}{"name": name, "expires": expires, "expires_on": expiresOn}, nil), "responses": response(text("response.masked_token"), ref("OwnerToken"))},
			"delete":     map[string]interface{}{"summary": summary(http.MethodDelete, "/server/preferences/tokens/{token_id}"), "operationId": "linked_token_revoke", "security": security, "responses": response(text("response.revoked_linked_token"), ref("OwnerTokenRevoked"))},
		},
	}
}

func ownerTokenOpenAPISchemas() map[string]interface{} {
	token := map[string]interface{}{
		"type": "object", "additionalProperties": false,
		"required": []string{"id", "name", "kind", "scope", "token_masked", "created_at", "last_used_at", "expires_at", "status"},
		"properties": map[string]interface{}{
			"id":   map[string]interface{}{"type": "string", "format": "uuid", "pattern": `^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`},
			"name": map[string]interface{}{"type": "string"}, "kind": map[string]interface{}{"type": "string", "enum": []string{"primary", "linked"}},
			"scope": map[string]interface{}{"type": "string", "enum": []string{"read", "read-write", "global"}}, "token_masked": map[string]interface{}{"type": "string"},
			"created_at": map[string]interface{}{"type": "string", "format": "date-time"}, "last_used_at": map[string]interface{}{"type": []string{"string", "null"}, "format": "date-time"},
			"expires_at": map[string]interface{}{"type": []string{"string", "null"}, "format": "date-time"}, "status": map[string]interface{}{"type": "string", "enum": []string{"active", "expired", "revoked"}},
		},
	}
	withCredential := map[string]interface{}{"type": "object", "additionalProperties": false, "required": append(append([]string{}, token["required"].([]string)...), "linked_token"), "properties": map[string]interface{}{}}
	for key, value := range token["properties"].(map[string]interface{}) {
		withCredential["properties"].(map[string]interface{})[key] = value
	}
	withCredential["properties"].(map[string]interface{})["linked_token"] = map[string]string{"type": "string", "pattern": `^own_[0-9A-Za-z]{32}$`}
	return map[string]interface{}{
		"OwnerToken":                  token,
		"OwnerTokenWithCredential":    withCredential,
		"OwnerTokenPrimaryCredential": map[string]interface{}{"type": "object", "required": []string{"owner_token", "scope"}, "properties": map[string]interface{}{"owner_token": map[string]interface{}{"type": "string", "pattern": `^own_[0-9A-Za-z]{32}$`}, "scope": map[string]interface{}{"type": "string", "const": "global"}}},
		"OwnerTokenList":              map[string]interface{}{"type": "object", "required": []string{"primary", "linked", "max_linked"}, "properties": map[string]interface{}{"primary": map[string]string{"$ref": "#/components/schemas/OwnerToken"}, "linked": map[string]interface{}{"type": "array", "items": map[string]string{"$ref": "#/components/schemas/OwnerToken"}}, "max_linked": map[string]interface{}{"type": "integer", "minimum": 1}}},
		"OwnerTokenRevoked":           map[string]interface{}{"type": "object", "required": []string{"id", "status"}, "properties": map[string]interface{}{"id": map[string]string{"type": "string", "format": "uuid"}, "status": map[string]interface{}{"type": "string", "const": "revoked"}}},
	}
}

func registerTokenRoutes(mux *RouteRegistry, service *owners.Service) {
	mux.HandleFunc("GET /server/preferences/tokens", tokenPageHandler(service))
	mux.HandleFunc("POST /server/preferences/token/create", issueOwnerToken(service, false))
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences/tokens/primary", issueOwnerToken(service, true))
	mux.HandleFunc("POST /server/preferences/token/restore", func(w http.ResponseWriter, r *http.Request) {
		if !validCSRF(r) {
			http.Error(w, i18n.Translate(languageFor(r), "errors.form.rejected"), http.StatusForbidden)
			return
		}
		if service == nil {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.unavailable"), http.StatusServiceUnavailable)
			return
		}
		credential, err := service.Restore(r.Context(), strings.TrimSpace(r.FormValue("token")))
		if err != nil {
			http.Redirect(w, r, "/server/preferences/tokens?message=invalid_primary", http.StatusSeeOther)
			return
		}
		token := strings.TrimSpace(r.FormValue("token"))
		auditTokenRequest(r, "token.restored", credential.OwnerID, credential.ID, tokenPrefix(token), "web", "owner")
		setOwnerCookie(w, r, token, service.CookieMaxAge())
		http.Redirect(w, r, "/server/preferences/tokens?message=identity_restored", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /server/preferences/token/forget", func(w http.ResponseWriter, r *http.Request) {
		if !validCSRF(r) {
			http.Error(w, i18n.Translate(languageFor(r), "errors.form.rejected"), http.StatusForbidden)
			return
		}
		http.SetCookie(w, expiredCookie(ownerCookieName, r))
		setClearSiteData(w, r, "token_revocation")
		http.Redirect(w, r, "/server/preferences/tokens", http.StatusSeeOther)
	})
	mux.HandleFunc("POST /server/preferences/token/reveal", tokenAction(service, func(w http.ResponseWriter, r *http.Request, credential owners.Credential) {
		token, err := service.Reveal(r.Context(), credential, credential.ID)
		if err != nil {
			http.Redirect(w, r, "/server/preferences/tokens?message=reveal_failed", http.StatusSeeOther)
			return
		}
		auditTokenRequest(r, "token.revealed", credential.OwnerID, credential.ID, tokenPrefix(token), "web", "owner")
		setTokenViewCookie(w, r, "primary", service)
		http.Redirect(w, r, "/server/preferences/tokens#primary", http.StatusSeeOther)
	}))
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences/tokens/primary/reveal", primaryTokenAPI(service, "reveal"))
	mux.HandleFunc("POST /server/preferences/token/rotate", tokenAction(service, func(w http.ResponseWriter, r *http.Request, credential owners.Credential) {
		issued, err := service.Rotate(r.Context(), credential, credential.ID)
		if err != nil {
			http.Error(w, i18n.Translate(languageFor(r), "errors.token.rotate_failed"), http.StatusInternalServerError)
			return
		}
		auditTokenRequest(r, "token.rotated", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "web", "owner")
		setOwnerCookie(w, r, issued.Token, service.CookieMaxAge())
		setTokenViewCookie(w, r, "primary", service)
		http.Redirect(w, r, "/server/preferences/tokens#primary", http.StatusSeeOther)
	}))
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences/tokens/primary/rotate", primaryTokenAPI(service, "rotate"))
	mux.HandleFunc("POST /server/preferences/token/revoke", tokenAction(service, func(w http.ResponseWriter, r *http.Request, credential owners.Credential) {
		items, _ := service.List(r.Context(), credential)
		if err := service.RevokePrimary(r.Context(), credential, r.FormValue("confirm")); err != nil {
			http.Redirect(w, r, "/server/preferences/tokens?message=confirmation_failed", http.StatusSeeOther)
			return
		}
		prefix := ""
		for _, item := range items {
			if item.ID == credential.ID {
				prefix = item.Prefix
				break
			}
		}
		auditOwnerRevocation(r, credential.OwnerID, credential.ID, prefix, "web", len(items), 0)
		http.SetCookie(w, expiredCookie(ownerCookieName, r))
		setClearSiteData(w, r, "token_revocation")
		http.Redirect(w, r, "/server/preferences/tokens?message=owner_revoked", http.StatusSeeOther)
	}))
	mux.HandleFunc("DELETE /api/"+apiVersion+"/server/preferences/tokens/primary", primaryTokenAPI(service, "revoke"))
	mux.HandleFunc("POST /server/preferences/tokens", tokenAction(service, func(w http.ResponseWriter, r *http.Request, credential owners.Credential) {
		issued, err := service.CreateLinked(r.Context(), credential, r.FormValue("name"), r.FormValue("scope"), r.FormValue("expires"), r.FormValue("expires_on"))
		if err != nil {
			http.Redirect(w, r, "/server/preferences/tokens?message=create_failed", http.StatusSeeOther)
			return
		}
		auditTokenRequest(r, "token.created", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "web", "owner")
		setTokenViewCookie(w, r, issued.ID, service)
		http.Redirect(w, r, "/server/preferences/tokens#token-"+issued.ID, http.StatusSeeOther)
	}))
	mux.HandleFunc("GET /api/"+apiVersion+"/server/preferences/tokens", linkedTokenAPI(service))
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences/tokens", linkedTokenAPI(service))
	mux.HandleFunc("POST /server/preferences/tokens/{token_id}/reveal", tokenAction(service, linkedWebAction(service, "reveal")))
	mux.HandleFunc("POST /server/preferences/tokens/{token_id}/rotate", tokenAction(service, linkedWebAction(service, "rotate")))
	mux.HandleFunc("POST /server/preferences/tokens/{token_id}/revoke", tokenAction(service, linkedWebAction(service, "revoke")))
	mux.HandleFunc("POST /server/preferences/tokens/{token_id}/update", tokenAction(service, linkedWebAction(service, "update")))
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences/tokens/{token_id}/reveal", linkedTokenAPIAction(service, "reveal"))
	mux.HandleFunc("POST /api/"+apiVersion+"/server/preferences/tokens/{token_id}/rotate", linkedTokenAPIAction(service, "rotate"))
	mux.HandleFunc("PATCH /api/"+apiVersion+"/server/preferences/tokens/{token_id}", linkedTokenAPIAction(service, "update"))
	mux.HandleFunc("DELETE /api/"+apiVersion+"/server/preferences/tokens/{token_id}", linkedTokenAPIAction(service, "revoke"))
}

func setTokenViewCookie(w http.ResponseWriter, r *http.Request, value string, service *owners.Service) {
	signed, err := service.SignTokenView(r.Context(), value)
	if err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: tokenViewCookieName, Value: signed, Path: "/server/preferences/tokens", MaxAge: 60, Expires: time.Now().Add(time.Minute), Secure: requestScheme(r) == "https", HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func tokenValidationDetails(err error) map[string]interface{} {
	if err == nil {
		return nil
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "expires_on"):
		return map[string]interface{}{"field": "expires_on", "rule": "date_or_future_date"}
	case strings.Contains(message, "expires") || strings.Contains(message, "expiry"):
		return map[string]interface{}{"field": "expires", "rule": "supported_expiry"}
	case strings.Contains(message, "scope"):
		return map[string]interface{}{"field": "scope", "rule": "read_or_read_write"}
	case strings.Contains(message, "name"):
		return map[string]interface{}{"field": "name", "rule": "length_1_to_64"}
	case strings.Contains(message, "confirmation"):
		return map[string]interface{}{"field": "confirmation", "rule": "must_match"}
	default:
		return nil
	}
}

func primaryTokenAPI(service *owners.Service, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeError(w, r, http.StatusServiceUnavailable, "UNAVAILABLE", "Owner token service unavailable", nil)
			return
		}
		owner, authStatus := primaryBearer(r, service)
		if authStatus != 0 {
			code, message := "UNAUTHORIZED", "Valid primary token required"
			if authStatus == http.StatusForbidden {
				code, message = "FORBIDDEN", "Primary token required"
			}
			writeError(w, r, authStatus, code, message, nil)
			return
		}
		switch action {
		case "reveal":
			token, err := service.Reveal(r.Context(), owner, owner.ID)
			if err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			auditTokenRequest(r, "token.revealed", owner.OwnerID, owner.ID, tokenPrefix(token), "api", "owner")
			writeSuccess(w, map[string]string{"owner_token": token})
		case "rotate":
			issued, err := service.Rotate(r.Context(), owner, owner.ID)
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Token could not be rotated", nil)
				return
			}
			auditTokenRequest(r, "token.rotated", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "api", "owner")
			writeSuccess(w, map[string]string{"owner_token": issued.Token, "scope": issued.Scope})
		case "revoke":
			var body struct {
				Confirm string `json:"confirm"`
			}
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body)
			items, _ := service.List(r.Context(), owner)
			if err := service.RevokePrimaryFrom(r.Context(), owner, body.Confirm, "api"); err != nil {
				writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", i18n.Translate(languageFor(r), "tokens.web_message.confirmation_failed"), map[string]interface{}{"field": "confirmation", "rule": "must_match"})
				return
			}
			prefix := ""
			for _, item := range items {
				if item.ID == owner.ID {
					prefix = item.Prefix
					break
				}
			}
			auditOwnerRevocation(r, owner.OwnerID, owner.ID, prefix, "api", len(items), 0)
			setClearSiteData(w, r, "token_revocation")
			writeSuccess(w, map[string]int{"tokens": len(items), "resources": 0})
		}
	}
}

func linkedWebAction(service *owners.Service, action string) func(http.ResponseWriter, *http.Request, owners.Credential) {
	return func(w http.ResponseWriter, r *http.Request, owner owners.Credential) {
		id, err := tokenID(r)
		if err != nil {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.not_found"), http.StatusNotFound)
			return
		}
		if id == owner.ID {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.not_found"), http.StatusNotFound)
			return
		}
		switch action {
		case "reveal":
			token, err := service.Reveal(r.Context(), owner, id)
			if err != nil {
				http.Error(w, i18n.Translate(languageFor(r), "errors.api.not_found"), http.StatusNotFound)
				return
			}
			auditTokenRequest(r, "token.revealed", owner.OwnerID, id, tokenPrefix(token), "web", "owner")
			setTokenViewCookie(w, r, id, service)
		case "rotate":
			issued, err := service.Rotate(r.Context(), owner, id)
			if err != nil {
				http.Error(w, i18n.Translate(languageFor(r), "errors.token.rotate_failed"), http.StatusBadRequest)
				return
			}
			auditTokenRequest(r, "token.rotated", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "web", "owner")
			setTokenViewCookie(w, r, issued.ID, service)
		case "revoke":
			if err := service.RevokeLinked(r.Context(), owner, id); err != nil {
				http.Error(w, i18n.Translate(languageFor(r), "errors.token.revoke_failed"), http.StatusNotFound)
				return
			}
			auditTokenRequest(r, "token.revoked", owner.OwnerID, id, "", "web", "owner")
			setClearSiteData(w, r, "token_revocation")
		case "update":
			if err := service.UpdateLinked(r.Context(), owner, id, r.FormValue("name"), r.FormValue("expires"), r.FormValue("expires_on")); err != nil {
				http.Error(w, i18n.Translate(languageFor(r), "errors.token.update_failed"), http.StatusBadRequest)
				return
			}
		}
		http.Redirect(w, r, "/server/preferences/tokens#token-"+id, http.StatusSeeOther)
	}
}

func linkedTokenAPIAction(service *owners.Service, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil {
			writeError(w, r, http.StatusServiceUnavailable, "UNAVAILABLE", "Owner token service unavailable", nil)
			return
		}
		owner, authStatus := primaryBearer(r, service)
		if authStatus != 0 {
			code, message := "UNAUTHORIZED", "Valid primary token required"
			if authStatus == http.StatusForbidden {
				code, message = "FORBIDDEN", "Primary token required"
			}
			writeError(w, r, authStatus, code, message, nil)
			return
		}
		id, err := tokenID(r)
		if err != nil {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
			return
		}
		if id == owner.ID {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
			return
		}
		switch action {
		case "reveal":
			token, err := service.Reveal(r.Context(), owner, id)
			if err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			auditTokenRequest(r, "token.revealed", owner.OwnerID, id, tokenPrefix(token), "api", "owner")
			summary, err := linkedTokenSummary(r.Context(), service, owner, id)
			if err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			issued := owners.IssuedToken{ID: summary.ID, OwnerID: owner.OwnerID, Kind: summary.Kind, Name: summary.Name, Scope: summary.Scope, Token: token}
			writeSuccess(w, linkedTokenObject(issued, summary))
		case "rotate":
			issued, err := service.Rotate(r.Context(), owner, id)
			if err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			auditTokenRequest(r, "token.rotated", issued.OwnerID, issued.ID, tokenPrefix(issued.Token), "api", "owner")
			summary, err := linkedTokenSummary(r.Context(), service, owner, id)
			if err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			writeSuccess(w, linkedTokenObject(issued, summary))
		case "revoke":
			if err := service.RevokeLinked(r.Context(), owner, id); err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			auditTokenRequest(r, "token.revoked", owner.OwnerID, id, "", "api", "owner")
			setClearSiteData(w, r, "token_revocation")
			writeSuccess(w, map[string]string{"id": id, "status": "revoked"})
		case "update":
			var body struct {
				Name      *string `json:"name"`
				Expires   *string `json:"expires"`
				ExpiresOn *string `json:"expires_on"`
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil {
				writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid request", nil)
				return
			}
			if body.Name != nil && strings.TrimSpace(*body.Name) == "" || body.Expires != nil && body.ExpiresOn != nil || body.Expires != nil && *body.Expires == "" || body.ExpiresOn != nil && *body.ExpiresOn == "" {
				writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "Provide a non-empty name and either expires or expires_on, not both", map[string]interface{}{"field": "name", "rule": "required"})
				return
			}
			name, expires, expiresOn := "", "", ""
			if body.Name != nil {
				name = *body.Name
			}
			if body.Expires != nil {
				expires = *body.Expires
			}
			if body.ExpiresOn != nil {
				expiresOn = *body.ExpiresOn
			}
			if err := service.UpdateLinked(r.Context(), owner, id, name, expires, expiresOn); err != nil {
				if errors.Is(err, owners.ErrTokenNameConflict) {
					writeError(w, r, http.StatusConflict, "CONFLICT", "Token operation conflicts with the current token state", nil)
					return
				}
				if errors.Is(err, owners.ErrTokenNotFound) {
					writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
					return
				}
				writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid token fields", tokenValidationDetails(err))
				return
			}
			summary, err := linkedTokenSummary(r.Context(), service, owner, id)
			if err != nil {
				writeError(w, r, http.StatusNotFound, "NOT_FOUND", i18n.Translate(languageFor(r), "errors.api.not_found"), nil)
				return
			}
			writeSuccess(w, summary)
		}
	}
}
