package server

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"github.com/apimgr/quotes/src/common/i18n"
	owners "github.com/apimgr/quotes/src/owner"
)

const mcpProtocolVersion = "2026-07-28"

type mcpRequest struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      interface{}            `json:"id"`
	Method  string                 `json:"method"`
	Params  map[string]interface{} `json:"params"`
	Meta    map[string]interface{} `json:"_meta"`
}

func newMCPHandler(dispatch func() http.Handler, ownerService *owners.Service, operatorToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" && !sameOrigin(r) {
			mcpError(w, r, http.StatusForbidden, nil, -32003, "origin_not_allowed")
			return
		}
		var request mcpRequest
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&request); err != nil || request.JSONRPC != "2.0" || request.Method == "" {
			writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "A valid JSON-RPC request is required", nil)
			return
		}
		authorized := false
		if supplied := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); supplied != "" && operatorToken != "" {
			authorized = subtle.ConstantTimeCompare([]byte(supplied), []byte(operatorToken)) == 1
		}
		if ownerService != nil {
			credential, err := ownersCredentialFromAny(r, ownerService)
			authorized = authorized || (err == nil && (credential.Kind == "primary" || credential.Kind == "linked"))
		}
		if !authorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
			mcpError(w, r, http.StatusUnauthorized, request.ID, -32001, "unauthorized")
			return
		}
		if request.Method == "initialize" || r.Header.Get("MCP-Protocol-Version") != mcpProtocolVersion || protocolVersion(request.Meta) != mcpProtocolVersion {
			mcpError(w, r, http.StatusBadRequest, request.ID, -32002, "unsupported_protocol")
			return
		}
		if r.Header.Get("Mcp-Method") != request.Method {
			mcpError(w, r, http.StatusBadRequest, request.ID, -32020, "method_header_mismatch")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		switch request.Method {
		case "tools/list":
			mcpResult(w, request.ID, map[string]interface{}{"tools": mcpTools(languageFor(r))})
		case "tools/call":
			name, _ := request.Params["name"].(string)
			if r.Header.Get("Mcp-Name") != name {
				mcpError(w, r, http.StatusBadRequest, request.ID, -32020, "name_header_mismatch")
				return
			}
			arguments, _ := request.Params["arguments"].(map[string]interface{})
			result, err := dispatchMCPTool(dispatch(), r, name, arguments)
			if err != nil {
				mcpResult(w, request.ID, map[string]interface{}{"content": []map[string]string{{"type": "text", "text": err.Error()}}, "isError": true})
				return
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				mcpError(w, r, http.StatusInternalServerError, request.ID, -32603, "internal_error")
				return
			}
			mcpResult(w, request.ID, map[string]interface{}{"content": []map[string]string{{"type": "text", "text": string(encoded)}}, "isError": false})
		default:
			mcpError(w, r, http.StatusNotFound, request.ID, -32601, "method_not_found")
		}
	}
}

func protocolVersion(meta map[string]interface{}) string {
	if meta == nil {
		return ""
	}
	version, _ := meta["io.modelcontextprotocol/protocolVersion"].(string)
	return version
}

func sameOrigin(r *http.Request) bool {
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || origin.Host == "" {
		return false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return strings.EqualFold(origin.Host, r.Host) && strings.EqualFold(origin.Scheme, scheme)
}

func mcpTools(lang string) []map[string]interface{} {
	return []map[string]interface{}{
		{"name": "quotes_list", "description": i18n.Translate(lang, routeSummaryKey(http.MethodGet, "/api/"+apiVersion+"/quotes")), "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"category": map[string]string{"type": "string"}, "author": map[string]string{"type": "string"}, "page": map[string]string{"type": "integer"}, "limit": map[string]string{"type": "integer"}}}},
		{"name": "quotes_random", "description": i18n.Translate(lang, routeSummaryKey(http.MethodGet, "/api/"+apiVersion+"/quotes/random")), "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"category": map[string]string{"type": "string"}}}},
		{"name": "quote_get", "description": i18n.Translate(lang, routeSummaryKey(http.MethodGet, "/api/"+apiVersion+"/quotes/{id}")), "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"id": map[string]string{"type": "integer"}}, "required": []string{"id"}}},
		{"name": "categories_list", "description": i18n.Translate(lang, routeSummaryKey(http.MethodGet, "/api/"+apiVersion+"/categories")), "inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}},
	}
}

func dispatchMCPTool(dispatch http.Handler, original *http.Request, name string, args map[string]interface{}) (interface{}, error) {
	if dispatch == nil {
		return nil, fmt.Errorf("%s", i18n.Translate(languageFor(original), "errors.mcp.tool_unavailable"))
	}
	query := url.Values{}
	path := ""
	switch name {
	case "quotes_list":
		category, _ := args["category"].(string)
		author, _ := args["author"].(string)
		page := mcpInt(args["page"], 1)
		limit := mcpInt(args["limit"], defaultPageSize)
		if page < 1 || limit < 1 || limit > maximumPageSize {
			return nil, fmt.Errorf("%s", i18n.TranslateFormat(languageFor(original), "errors.mcp.invalid_page_limit", map[string]string{"limit": strconv.Itoa(maximumPageSize)}))
		}
		path = "/api/" + apiVersion + "/quotes"
		query.Set("category", category)
		query.Set("author", author)
		query.Set("page", strconv.Itoa(page))
		query.Set("limit", strconv.Itoa(limit))
	case "quotes_random":
		category, _ := args["category"].(string)
		path = "/api/" + apiVersion + "/quotes/random"
		query.Set("category", category)
	case "quote_get":
		id := mcpInt(args["id"], 0)
		if id < 1 {
			return nil, fmt.Errorf("%s", i18n.Translate(languageFor(original), "errors.mcp.invalid_id"))
		}
		path = "/api/" + apiVersion + "/quotes/" + strconv.Itoa(id)
	case "categories_list":
		path = "/api/" + apiVersion + "/categories"
	default:
		return nil, fmt.Errorf("%s", i18n.Translate(languageFor(original), "errors.api.not_found"))
	}
	target := path
	if encoded := query.Encode(); encoded != "" {
		target += "?" + encoded
	}
	request, err := http.NewRequestWithContext(original.Context(), http.MethodGet, target, nil)
	if err != nil {
		return nil, fmt.Errorf("%s", i18n.Translate(languageFor(original), "errors.mcp.response_unavailable"))
	}
	request.Host = original.Host
	request.RemoteAddr = original.RemoteAddr
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", original.Header.Get("Authorization"))
	if origin := original.Header.Get("Origin"); origin != "" {
		request.Header.Set("Origin", origin)
	}
	response := httptest.NewRecorder()
	dispatch.ServeHTTP(response, request)
	body := response.Body.Bytes()
	if response.Code < http.StatusOK || response.Code >= http.StatusMultipleChoices {
		var failure errorResponse
		if json.Unmarshal(body, &failure) == nil && failure.Message != "" {
			return nil, fmt.Errorf("%s", failure.Message)
		}
		return nil, fmt.Errorf("%s", i18n.Translate(languageFor(original), "errors.mcp.response_unavailable"))
	}
	var result interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("%s", i18n.Translate(languageFor(original), "errors.mcp.response_unavailable"))
	}
	return result, nil
}

func mcpInt(value interface{}, fallback int) int {
	if number, ok := value.(float64); ok && number == float64(int(number)) {
		return int(number)
	}
	return fallback
}

func mcpResult(w http.ResponseWriter, id, result interface{}) {
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result})
}

func mcpError(w http.ResponseWriter, r *http.Request, status int, id interface{}, code int, key string) {
	message := i18n.Translate(languageFor(r), "errors.mcp."+key)
	if key == "unsupported_protocol" {
		message = i18n.TranslateFormat(languageFor(r), "errors.mcp.unsupported_protocol", map[string]string{"version": mcpProtocolVersion})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": code, "message": message}})
}
