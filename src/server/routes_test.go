package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/geoip"
)

func TestRouteRegistryFeedsOpenAPIAndDiscovery(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	previous := config.Get().Web.LLMS
	config.Get().Web.LLMS.IncludeEndpoints = true
	t.Cleanup(func() { config.Get().Web.LLMS = previous })
	registry := newRouteRegistry()
	registry.HandleFunc("GET /api/v1/quotes/{id}", func(w http.ResponseWriter, _ *http.Request) {
		writeSuccess(w, map[string]string{"quote": "An original line"})
	})
	registry.HandleFunc("GET /api/v1/server/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	registry.HandleFunc("GET /server/tor/status", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	routes := registry.Routes()
	if len(routes) != 3 || routes[0].OperationID == "" || routes[0].Summary == "" || routes[0].Auth != "none" || routes[0].Primary != "quote" {
		t.Fatalf("route metadata not captured: %#v", routes)
	}
	if !routes[0].Listed || !routes[1].Internal || routes[1].Listed || !routes[2].Internal || routes[2].Listed {
		t.Fatalf("route visibility metadata is incorrect: %#v", routes)
	}

	response := httptest.NewRecorder()
	openAPISpec(registry)(response, httptest.NewRequest(http.MethodGet, "/api/v1/server/swagger", nil))
	var document struct {
		Paths map[string]map[string]interface{} `json:"paths"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if document.Paths["/quotes/{id}"]["get"] == nil {
		t.Fatalf("registered API operation absent from OpenAPI: %#v", document.Paths)
	}
	quoteOperation := document.Paths["/quotes/{id}"]["get"].(map[string]interface{})
	parameters, ok := quoteOperation["parameters"].([]interface{})
	if !ok || len(parameters) != 1 {
		t.Fatalf("path parameter metadata missing from OpenAPI: %#v", quoteOperation["parameters"])
	}
	parameter, ok := parameters[0].(map[string]interface{})
	if !ok || parameter["name"] != "id" || parameter["in"] != "path" {
		t.Fatalf("path parameter metadata missing from OpenAPI: %#v", quoteOperation["parameters"])
	}
	if _, present := document.Paths["/server/metrics"]; present {
		t.Fatal("internal route leaked into OpenAPI")
	}
	if _, present := document.Paths["/server/tor/status"]; present {
		t.Fatal("internal Tor control route leaked into OpenAPI")
	}

	llms := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://quotes.example/.well-known/llms.txt", nil)
	llmsHandler(nil, "v1", registry)(llms, request)
	if !strings.Contains(llms.Body.String(), "GET /api/{version}/quotes/{id}") || strings.Contains(llms.Body.String(), "/server/metrics") || strings.Contains(llms.Body.String(), "/server/tor/") {
		t.Fatalf("discovery output did not follow registry visibility: %s", llms.Body.String())
	}
}

func TestRouteRegistryPreservesExplicitMetadataAndUniqueOperations(t *testing.T) {
	registry := newRouteRegistry()
	registry.Add(Route{
		Method: http.MethodGet, Path: "/api/v1/example", OperationID: "getExampleAlias",
		Summary: "Explicit alias summary", Auth: "none", Listed: true, Primary: "quote",
		Message: "Read an example", Response: catalog.Quote{}, Handler: http.NotFoundHandler().ServeHTTP,
	})
	registry.Add(Route{
		Method: http.MethodGet, Path: "/api/example", OperationID: "getExample",
		Summary: "Explicit canonical summary", Auth: "token", Listed: false, Internal: true,
		DebugOnly: true, MountCondition: "debug.enabled", Mounted: false,
		Handler: http.NotFoundHandler().ServeHTTP,
	})
	routes := registry.Routes()
	if routes[0].Summary != "Explicit alias summary" || routes[0].Auth != "none" || routes[0].Primary != "quote" || !routes[0].Mounted {
		t.Fatalf("Add replaced explicit route metadata: %#v", routes[0])
	}
	if routes[1].Summary != "Explicit canonical summary" || routes[1].Auth != "token" || !routes[1].Internal || !routes[1].DebugOnly || routes[1].Mounted {
		t.Fatalf("dormant route metadata was not preserved: %#v", routes[1])
	}
	if _, pattern := registry.Handler(httptest.NewRequest(http.MethodGet, "/api/example", nil)); pattern != "" {
		t.Fatalf("dormant route was unexpectedly mounted with pattern %q", pattern)
	}
	seen := map[string]string{}
	for _, route := range routes {
		if previous, exists := seen[route.OperationID]; exists {
			t.Fatalf("operation ID %q is shared by %s and %s", route.OperationID, previous, route.Path)
		}
		seen[route.OperationID] = route.Path
	}
}

func TestOperationIDsRemainUniqueForPathAliasesAndSeparators(t *testing.T) {
	paths := []string{
		"/api/v1/quotes", "/api/quotes", "/api/v1/quotes.txt",
		"/api/v1/server/quotes", "/api/v1/server/{id}", "/api/v1/server/id",
		"/api/v1/a-b", "/api/v1/a/b", "/api/v1/a.b", "/api/v1/a_b",
	}
	seen := make(map[string]string, len(paths))
	for _, path := range paths {
		id := operationID(http.MethodGet, path)
		if id == "" || id[0] < 'a' || id[0] > 'z' {
			t.Errorf("operation ID %q is not lower camelCase", id)
		}
		if previous, exists := seen[id]; exists {
			t.Errorf("operation ID collision %q for %s and %s", id, previous, path)
		}
		seen[id] = path
	}
}

func TestMountedRoutesCoverAIDefaultEndpointInventory(t *testing.T) {
	store, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	_, registry := newHandlerWithRegistry(store, "test", "test", config.DefaultConfig().Server.RateLimit, "", nil, nil, "", config.TrustedProxiesConfig{}, nil, geoip.Policy{})
	contents, err := os.ReadFile(filepath.Join("..", "..", "AI.md"))
	if err != nil {
		t.Fatal(err)
	}
	expected, prefixes, err := parseAITemplateRouteInventory(string(contents))
	if err != nil {
		t.Fatal(err)
	}
	actual := map[string]bool{}
	actualRoutes := registry.Routes()
	for _, route := range actualRoutes {
		path := strings.ReplaceAll(route.Path, "/api/"+apiVersion, "/api/{api_version}")
		actual[route.Method+" "+path] = true
	}
	for key := range expected {
		method, path, _ := strings.Cut(key, " ")
		if !routeInventoryContains(actual, method, path) {
			t.Errorf("AI.md template route %s is not represented by the route registry", key)
		}
	}
	for _, prefix := range prefixes {
		found := false
		for key := range actual {
			_, path, _ := strings.Cut(key, " ")
			if strings.HasPrefix(path, prefix) {
				found = true
				if strings.Contains(path, "/server/reports/{name}") && strings.Contains(string(contents), "/api/{api_version}/server/reports/{name}") {
					continue
				}
				path = strings.TrimSuffix(path, ".txt")
				if !routeInventoryContains(expected, strings.SplitN(key, " ", 2)[0], path) {
					t.Errorf("registered route %s under AI.md prefix %s has no explicit inventory row", key, prefix)
				}
			}
		}
		if !found {
			t.Errorf("AI.md route prefix %s has no registered routes", prefix)
		}
	}

	response := httptest.NewRecorder()
	openAPISpec(registry)(response, httptest.NewRequest(http.MethodGet, "/api/v1/server/swagger", nil))
	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	apiDocumentPaths := make(map[string]bool)
	for key := range expected {
		_, path, _ := strings.Cut(key, " ")
		if (strings.HasPrefix(path, "/api/") || path == "/mcp") && !isMetricsPath(path) && !isDebugPath(path) && !isTorControlPath(path) {
			apiDocumentPaths[openAPIDocumentPath(path)] = true
		}
	}
	for key := range expected {
		method, path, _ := strings.Cut(key, " ")
		apiRoute := strings.HasPrefix(path, "/api/") || path == "/mcp"
		if !apiRoute {
			if document.Paths[path] != nil && !apiDocumentPaths[path] {
				t.Errorf("AI.md page route %s unexpectedly appears in OpenAPI", key)
			}
			continue
		}
		if isMetricsPath(path) || isDebugPath(path) || isTorControlPath(path) {
			if document.Paths[openAPIDocumentPath(path)] != nil {
				t.Errorf("AI.md internal route %s unexpectedly appears in OpenAPI", key)
			}
			continue
		}
		documentPath := openAPIDocumentPath(path)
		if len(document.Paths[documentPath][strings.ToLower(method)]) == 0 {
			t.Errorf("AI.md API route %s is absent from OpenAPI", key)
		}
	}
}

func openAPIDocumentPath(path string) string {
	versionedPrefix := "/api/{api_version}"
	if path == versionedPrefix {
		return "/"
	}
	if strings.HasPrefix(path, versionedPrefix+"/") {
		return strings.TrimPrefix(path, versionedPrefix)
	}
	return path
}

func parseAITemplateRouteInventory(content string) (map[string]bool, []string, error) {
	methodsAllowed := map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}
	pathPattern := regexp.MustCompile("^`(/[^`]+)`$")
	methodIndex, pathIndex := -1, -1
	fenced := false
	var heading string
	routes := make(map[string]bool)
	prefixes := make(map[string]bool)
	for lineNumber, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			methodIndex, pathIndex = -1, -1
			continue
		}
		if fenced {
			continue
		}
		if strings.HasPrefix(line, "#") {
			heading = line
		}
		if !strings.HasPrefix(line, "|") {
			methodIndex, pathIndex = -1, -1
			continue
		}
		columns := strings.Split(strings.Trim(line, "|"), "|")
		if methodIndex < 0 || pathIndex < 0 {
			methodIndex, pathIndex = -1, -1
			for index, column := range columns {
				switch strings.ToLower(strings.TrimSpace(column)) {
				case "method", "methods":
					methodIndex = index
				case "endpoint", "path", "route":
					pathIndex = index
				}
			}
			continue
		}
		if methodIndex >= len(columns) || pathIndex >= len(columns) {
			continue
		}
		methodCell, pathCell := strings.TrimSpace(columns[methodIndex]), strings.TrimSpace(columns[pathIndex])
		if strings.HasPrefix(methodCell, "-") || strings.HasPrefix(pathCell, "-") {
			continue
		}
		match := pathPattern.FindStringSubmatch(pathCell)
		if match == nil {
			continue
		}
		path := match[1]
		if strings.Contains(heading, "illustrative example") || strings.Contains(heading, "Illustrative Example") {
			continue
		}
		path = strings.ReplaceAll(path, "{api_version}", "{api_version}")
		path = strings.ReplaceAll(path, "{project_name}", "quotes")
		if strings.HasPrefix(path, "{base}") {
			path = strings.Replace(path, "{base}", "/api/{api_version}", 1)
		}
		methods := regexp.MustCompile(`\s*[,/]\s*`).Split(strings.Trim(methodCell, "`"), -1)
		if len(methods) > 1 && strings.Contains(strings.ToUpper(methodCell), "ALL") {
			return nil, nil, fmt.Errorf("AI.md line %d uses ALL alongside another method", lineNumber+1)
		}
		for _, rawMethod := range methods {
			method := strings.ToUpper(strings.TrimSpace(rawMethod))
			if method == "ALL" {
				if !strings.HasSuffix(path, "/*") {
					return nil, nil, fmt.Errorf("AI.md line %d uses ALL without a prefix path", lineNumber+1)
				}
				prefixes[strings.TrimSuffix(path, "*")] = true
				continue
			}
			if !methodsAllowed[method] {
				return nil, nil, fmt.Errorf("AI.md line %d has unsupported or implicit route method %q", lineNumber+1, method)
			}
			paths := []string{path}
			if strings.Contains(path, "[/{service}]") {
				paths = []string{strings.Replace(path, "[/{service}]", "", 1), strings.Replace(path, "[/{service}]", "/{service}", 1)}
			}
			for _, routePath := range paths {
				if routePath == "/" {
					routePath = "/{$}"
				}
				routePath = strings.TrimSuffix(routePath, ".txt")
				routes[method+" "+routePath] = true
			}
		}
	}
	if fenced {
		return nil, nil, fmt.Errorf("AI.md has an unclosed fenced code block while reading route inventories")
	}
	if len(routes) == 0 {
		return nil, nil, fmt.Errorf("AI.md contains no methoded template route inventories")
	}
	resultPrefixes := make([]string, 0, len(prefixes))
	for prefix := range prefixes {
		resultPrefixes = append(resultPrefixes, prefix)
	}
	return routes, resultPrefixes, nil
}

func TestMountedRoutesCoverIDEAEndpointInventory(t *testing.T) {
	store, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	_, registry := newHandlerWithRegistry(store, "test", "test", config.DefaultConfig().Server.RateLimit, "", nil, nil, "", config.TrustedProxiesConfig{}, nil, geoip.Policy{})
	contents, err := os.ReadFile(filepath.Join("..", "..", "IDEA.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(contents)
	start := strings.Index(text, "### API routes")
	if start < 0 {
		t.Fatal("IDEA.md API routes inventory was not found")
	}
	section := text[start:]
	if end := strings.Index(section, "\n### "); end >= 0 {
		section = section[:end]
	}
	entries := make(map[string]bool)
	inventory := make(map[string]bool)
	for _, route := range registry.Routes() {
		path := strings.ReplaceAll(route.Path, "/api/"+apiVersion, "/api/{api_version}")
		entries[route.Method+" "+path] = true
	}
	backtick := regexp.MustCompile("`([^`]+)`")
	for _, line := range strings.Split(section, "\n") {
		columns := strings.Split(line, "|")
		if len(columns) < 5 || !strings.HasPrefix(line, "|") {
			continue
		}
		methodCell := strings.TrimSpace(columns[1])
		pathCell := strings.TrimSpace(columns[2])
		if strings.Contains(methodCell, "Method") || strings.HasPrefix(methodCell, "-") {
			continue
		}
		methods := strings.Split(strings.ReplaceAll(methodCell, "`", ""), ",")
		for _, match := range backtick.FindAllStringSubmatch(pathCell, -1) {
			path := strings.ReplaceAll(match[1], "/api/v1", "/api/{api_version}")
			if strings.Contains(path, "{os}") || strings.Contains(path, "*") {
				continue
			}
			paths := expandRouteInventoryPath(path)
			for _, method := range methods {
				method = strings.ToUpper(strings.TrimSpace(method))
				if method == "" {
					continue
				}
				for _, expected := range paths {
					inventory[method+" "+expected] = true
					if !routeInventoryContains(entries, method, expected) {
						t.Errorf("IDEA.md endpoint inventory entry %s %s is not represented by the route registry", method, expected)
					}
				}
			}
		}
	}
	for _, route := range registry.Routes() {
		if !route.Listed || !route.Mounted {
			continue
		}
		path := strings.ReplaceAll(route.Path, "/api/"+apiVersion, "/api/{api_version}")
		if !routeInventoryContains(inventory, route.Method, path) {
			t.Errorf("registered API route %s %s is absent from IDEA.md API routes inventory", route.Method, path)
		}
	}
}

func expandRouteInventoryPath(path string) []string {
	group := regexp.MustCompile(`\{([^{}]+,[^{}]+)\}`)
	match := group.FindStringSubmatch(path)
	if match == nil {
		return []string{path}
	}
	var expanded []string
	for _, choice := range strings.Split(match[1], ",") {
		candidate := strings.Replace(path, match[0], choice, 1)
		expanded = append(expanded, expandRouteInventoryPath(candidate)...)
	}
	return expanded
}

func routeInventoryContains(entries map[string]bool, method, expected string) bool {
	for entry := range entries {
		entryMethod, pattern, found := strings.Cut(entry, " ")
		if !found || entryMethod != method {
			continue
		}
		patternParts := strings.Split(strings.Trim(pattern, "/"), "/")
		expectedParts := strings.Split(strings.Trim(expected, "/"), "/")
		matched := true
		for index, part := range patternParts {
			if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "...}") {
				break
			}
			if index >= len(expectedParts) || strings.Contains(part, "{") && strings.Contains(part, "}") || index < len(expectedParts) && strings.Contains(expectedParts[index], "{") && strings.Contains(expectedParts[index], "}") {
				if index >= len(expectedParts) {
					matched = false
				}
				continue
			}
			if part != expectedParts[index] {
				matched = false
				break
			}
		}
		if matched && (len(patternParts) == len(expectedParts) || strings.HasSuffix(patternParts[len(patternParts)-1], "...}")) {
			return true
		}
	}
	return false
}

func TestMountedAPIRoutesHaveOpenAPIOperations(t *testing.T) {
	store, err := catalog.LoadEmbedded()
	if err != nil {
		t.Fatal(err)
	}
	_, registry := newHandlerWithRegistry(store, "test", "test", config.DefaultConfig().Server.RateLimit, "", nil, nil, "", config.TrustedProxiesConfig{}, nil, geoip.Policy{})
	response := httptest.NewRecorder()
	openAPISpec(registry)(response, httptest.NewRequest(http.MethodGet, "/api/v1/server/swagger?lang=es", nil))
	var document struct {
		Paths map[string]map[string]interface{} `json:"paths"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	for _, route := range registry.Routes() {
		if route.Internal || !route.Listed || route.Method == "" || (!strings.HasPrefix(route.Path, "/api/") && !strings.HasPrefix(route.Path, "/cli/binaries/") && route.Path != "/mcp") {
			continue
		}
		if route.Summary == "" || route.Auth == "" || route.Response == nil {
			t.Errorf("listed route %s %s is missing explicit operation/response metadata", route.Method, route.Path)
		}
		path := route.Path
		prefix := "/api/" + apiVersion
		if strings.HasPrefix(path, prefix) && (len(path) == len(prefix) || path[len(prefix)] == '/') {
			path = strings.TrimPrefix(path, prefix)
			if path == "" {
				path = "/"
			}
		}
		if document.Paths[path][strings.ToLower(route.Method)] == nil {
			t.Errorf("registered route %s %s is absent from OpenAPI", route.Method, route.Path)
			continue
		}
		operation := document.Paths[path][strings.ToLower(route.Method)].(map[string]interface{})
		for _, field := range []string{"summary", "description", "x-description"} {
			if value, ok := operation[field].(string); !ok || strings.TrimSpace(value) == "" {
				t.Errorf("%s %s has no localized OpenAPI %s", route.Method, route.Path, field)
			}
		}
		if got, _ := operation["summary"].(string); got != i18n.Translate("es", routeSummaryKey(route.Method, route.Path)) {
			t.Errorf("%s %s summary = %q, want Spanish translation", route.Method, route.Path, got)
		}
		responses, _ := operation["responses"].(map[string]interface{})
		badRequest, _ := responses["400"].(map[string]interface{})
		content, _ := badRequest["content"].(map[string]interface{})
		jsonContent, _ := content["application/json"].(map[string]interface{})
		examples, _ := jsonContent["examples"].(map[string]interface{})
		errorExample, _ := examples["error"].(map[string]interface{})
		errorValue, _ := errorExample["value"].(map[string]interface{})
		if errorValue["message"] != i18n.Translate("es", "errors.api.bad_request") {
			t.Errorf("%s %s has no translated OpenAPI error example", route.Method, route.Path)
		}
		if route.Request != nil && operation["requestBody"] == nil {
			t.Errorf("request model for %s %s was not serialized into OpenAPI", route.Method, route.Path)
		}
		if isReportsPath(route.Path) {
			requestBody, _ := operation["requestBody"].(map[string]interface{})
			content, _ := requestBody["content"].(map[string]interface{})
			if content["application/csp-report"] == nil || content["application/reports+json"] == nil {
				t.Errorf("report endpoint %s %s omits its public Reporting API media types", route.Method, route.Path)
			}
			if responses["204"] == nil || responses["200"] != nil {
				t.Errorf("report endpoint %s %s must document its empty 204 response", route.Method, route.Path)
			}
		} else if route.Response != nil {
			responses, _ := operation["responses"].(map[string]interface{})
			response, _ := responses["200"].(map[string]interface{})
			content, _ := response["content"].(map[string]interface{})
			jsonContent, _ := content["application/json"].(map[string]interface{})
			if route.Binary == "" && jsonContent["schema"] == nil {
				t.Errorf("response model for %s %s was not serialized into OpenAPI", route.Method, route.Path)
			}
		}
	}
	quotesResponse := document.Paths["/quotes"]["get"].(map[string]interface{})["responses"].(map[string]interface{})["200"].(map[string]interface{})
	quotesContent := quotesResponse["content"].(map[string]interface{})["application/json"].(map[string]interface{})
	quotesSchema := quotesContent["schema"].(map[string]interface{})
	dataSchema := quotesSchema["properties"].(map[string]interface{})["data"].(map[string]interface{})
	items := dataSchema["items"].(map[string]interface{})
	quoteProperty := items["properties"].(map[string]interface{})["quote"].(map[string]interface{})
	if description, _ := quoteProperty["description"].(string); description != i18n.TranslateFormat("es", "swagger.schema.field", map[string]string{"field": "quote"}) {
		t.Fatalf("OpenAPI quote field schema description = %q, want Spanish translation", description)
	}
}

func TestTextSerializerUsesRouteContract(t *testing.T) {
	object := []byte(`{"ok":true,"data":{"name":"Quotes","stats":{"requests_24h":45678}}}`)
	got := string(formatAPIText(object, Route{Method: http.MethodGet, Message: "Fetched"}))
	want := "OK: Fetched\nname: Quotes\nstats.requests_24h: 45678\n"
	if got != want {
		t.Fatalf("object text = %q, want %q", got, want)
	}

	got = string(formatAPIText([]byte(`{"ok":true,"data":["alpha","beta"]}`), Route{Method: http.MethodGet}))
	want = "OK: 2 items found\nalpha\nbeta\n"
	if got != want {
		t.Fatalf("scalar list text = %q, want %q", got, want)
	}

	got = string(formatAPIText([]byte(`{"ok":false,"error":"NOT_FOUND","message":"Quote not found"}`), Route{}))
	want = "ERROR: NOT_FOUND: Quote not found\n"
	if got != want {
		t.Fatalf("error text = %q, want %q", got, want)
	}

	got = string(formatAPIText([]byte(`{"ok":true,"data":{"id":1,"quote":"Original text","author":"A. Writer"}}`), Route{Primary: "quote"}))
	if got != "Original text\n" {
		t.Fatalf("primary value text = %q", got)
	}

	type orderedResponse struct {
		Second string `json:"second"`
		First  string `json:"first"`
	}
	got = string(formatAPIText([]byte(`{"ok":true,"data":{"first":"1","second":"2"}}`), Route{Method: http.MethodGet, Response: orderedResponse{}}))
	want = "OK: Retrieved successfully\nsecond: 2\nfirst: 1\n"
	if got != want {
		t.Fatalf("response-model text field order = %q, want %q", got, want)
	}
}
