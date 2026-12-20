package server

import (
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/contact"
	owners "github.com/apimgr/quotes/src/owner"
)

// Route describes one mounted HTTP operation and the metadata shared by the
// router, API documentation, discovery output, and plain-text responses.
type Route struct {
	Method         string
	Path           string
	OperationID    string
	Summary        string
	Auth           string
	Listed         bool
	Internal       bool
	DebugOnly      bool
	Request        any
	Response       any
	Parameters     []RouteParameter
	Primary        string
	Message        string
	Binary         string
	MountCondition string
	Mounted        bool
	Handler        http.HandlerFunc

	pattern string
}

// RouteParameter describes one path or query parameter in the public API.
type RouteParameter struct {
	Name        string
	In          string
	Description string
	Required    bool
	Type        string
}

// RouteRegistry is the only project-level entry point for mounting handlers.
type RouteRegistry struct {
	mux    *http.ServeMux
	routes []Route
}

func newRouteRegistry() *RouteRegistry {
	return &RouteRegistry{mux: http.NewServeMux()}
}

// Add records a route and mounts it on the underlying ServeMux.
func (registry *RouteRegistry) Add(route Route) {
	if route.Handler == nil {
		panic("route handler is nil")
	}
	if route.Method == "" || route.Path == "" || route.OperationID == "" || route.Summary == "" || route.Auth == "" {
		panic("route is missing required metadata")
	}
	if route.pattern == "" {
		route.pattern = strings.TrimSpace(route.Method + " " + route.Path)
	}
	for _, registered := range registry.routes {
		if registered.OperationID == route.OperationID {
			panic("duplicate route operation ID: " + route.OperationID)
		}
		if registered.Method == route.Method && registered.Path == route.Path {
			panic("duplicate route method and path: " + route.Method + " " + route.Path)
		}
	}
	if route.MountCondition == "" {
		route.Mounted = true
	}
	if route.Mounted {
		registry.mux.Handle(route.pattern, route.Handler)
	}
	registry.routes = append(registry.routes, route)
}

// Handle registers a handler through Add while preserving ServeMux pattern syntax.
func (registry *RouteRegistry) Handle(pattern string, handler http.Handler) {
	method, path := splitRoutePattern(pattern)
	route := routeDefinition(method, path)
	route.Handler = handler.ServeHTTP
	route.pattern = pattern
	route.Mounted = true
	registry.Add(route)
}

// HandleFunc registers a handler function through Add.
func (registry *RouteRegistry) HandleFunc(pattern string, handler http.HandlerFunc) {
	registry.Handle(pattern, handler)
}

// Handler returns the standard-library router for middleware inspection.
func (registry *RouteRegistry) Handler(request *http.Request) (http.Handler, string) {
	return registry.mux.Handler(request)
}

// ServeHTTP makes the registry usable anywhere an http.Handler is expected.
func (registry *RouteRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	registry.mux.ServeHTTP(w, r)
}

func (registry *RouteRegistry) routeFor(request *http.Request) (Route, bool) {
	_, pattern := registry.mux.Handler(request)
	for _, route := range registry.routes {
		if route.pattern == pattern {
			return route, true
		}
	}
	return Route{}, false
}

// Routes returns a stable snapshot of the registered route metadata.
func (registry *RouteRegistry) Routes() []Route {
	routes := append([]Route(nil), registry.routes...)
	for index := range routes {
		routes[index].Parameters = append([]RouteParameter(nil), routes[index].Parameters...)
	}
	return routes
}

func splitRoutePattern(pattern string) (string, string) {
	method, path, found := strings.Cut(strings.TrimSpace(pattern), " ")
	if !found {
		return "", method
	}
	return method, strings.TrimSpace(path)
}

func operationID(method, path string) string {
	var result strings.Builder
	result.WriteString(strings.ToLower(method))
	path = strings.Trim(path, "/")
	if path == "" || path == "{$}" {
		result.WriteString("Root")
		return result.String()
	}
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			name := strings.TrimSuffix(strings.TrimPrefix(segment, "{"), "}")
			result.WriteString("By")
			appendOperationIdentifierText(&result, name, true)
			continue
		}
		result.WriteString("Segment")
		appendOperationIdentifierText(&result, segment, true)
	}
	return result.String()
}

func appendOperationIdentifierText(result *strings.Builder, value string, uppercaseFirst bool) {
	for index, character := range value {
		if index == 0 && uppercaseFirst {
			result.WriteRune(unicode.ToUpper(character))
			continue
		}
		switch character {
		case '-':
			result.WriteString("Dash")
		case '.':
			result.WriteString("Dot")
		case '_':
			result.WriteString("Under")
		default:
			if unicode.IsLetter(character) || unicode.IsDigit(character) {
				if unicode.IsUpper(character) {
					result.WriteString("Upper")
					character = unicode.ToLower(character)
				}
				result.WriteRune(character)
			} else {
				result.WriteString("X")
				result.WriteString(strconv.FormatInt(int64(character), 16))
			}
		}
	}
}

func routeAuth(method, path string) string {
	switch {
	case strings.Contains(path, "/metrics") || strings.HasPrefix(path, "/metrics"):
		return "service"
	case strings.EqualFold(method, http.MethodPost) && strings.HasSuffix(path, "/preferences/tokens/primary"):
		return "none"
	case strings.HasSuffix(path, "/server/auth/check"):
		return "token"
	case strings.Contains(path, "/preferences/tokens") || strings.Contains(path, "/preferences/token/"):
		return "owner"
	case isDebugPath(path):
		return "operator"
	case path == "/mcp" || path == "/api/mcp" || strings.HasSuffix(path, "/server/mcp"):
		return "token"
	case strings.HasPrefix(path, "/cli/binaries/"):
		return "token"
	default:
		return "none"
	}
}

type pageRouteResponse struct {
	HTML string `json:"html,omitempty"`
}

type redirectRouteResponse struct {
	Location string `json:"location"`
}

type reportRouteResponse struct{}

type formRouteRequest struct {
	Values map[string]string `json:"values,omitempty"`
}

type preferenceRouteRequest struct {
	Theme string `json:"theme,omitempty"`
	Lang  string `json:"lang,omitempty"`
}

type linkedTokenCreateRequest struct {
	Name      string `json:"name"`
	Scope     string `json:"scope,omitempty"`
	Expires   string `json:"expires,omitempty"`
	ExpiresOn string `json:"expires_on,omitempty"`
}

type linkedTokenUpdateRequest struct {
	Name      *string `json:"name,omitempty"`
	Expires   *string `json:"expires,omitempty"`
	ExpiresOn *string `json:"expires_on,omitempty"`
}

type tokenRevokeRequest struct {
	Confirm string `json:"confirm"`
}

type graphQLRouteRequest struct {
	Query         string                 `json:"query"`
	Variables     map[string]interface{} `json:"variables,omitempty"`
	OperationName string                 `json:"operationName,omitempty"`
}

type apiRootResponse struct {
	Name       string         `json:"name"`
	Version    string         `json:"version"`
	Categories map[string]int `json:"categories"`
}

type discoveryAPIResponse struct {
	CurrentVersion string `json:"current_version"`
}

type discoveryResponse struct {
	Name          string                `json:"name"`
	Version       string                `json:"version"`
	API           discoveryAPIResponse  `json:"api"`
	URLs          []string              `json:"urls"`
	Onion         string                `json:"onion,omitempty"`
	I2P           string                `json:"i2p,omitempty"`
	CLIVersions   map[string]cliVersion `json:"cli_versions"`
	CLIMinVersion string                `json:"cli_min_version"`
}

type contentRouteResponse struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Format  string `json:"format"`
}

type helpPageRouteData struct {
	Title string `json:"title"`
	Path  string `json:"path"`
}

type helpRouteResponse struct {
	Title   string              `json:"title"`
	Content string              `json:"content"`
	Format  string              `json:"format"`
	Pages   []helpPageRouteData `json:"pages"`
}

type mcpHelpToolRouteData struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type mcpHelpAuthRouteData struct {
	Scheme string `json:"scheme"`
}

type mcpHelpRouteResponse struct {
	Enabled bool                   `json:"enabled"`
	URL     string                 `json:"url"`
	Aliases []string               `json:"aliases"`
	Auth    mcpHelpAuthRouteData   `json:"auth"`
	Tools   []mcpHelpToolRouteData `json:"tools"`
	Project string                 `json:"project"`
}

type authCheckRouteResponse struct {
	Kind string `json:"kind"`
}

type dpoRouteResponse struct {
	Name       string `json:"name"`
	Email      string `json:"email"`
	PrivacyURL string `json:"privacy_url"`
}

type homepageActionRouteData struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	URL     string `json:"url"`
	Primary bool   `json:"primary"`
}

type homepageStatRouteData struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Value string `json:"value"`
}

type homepageRouteResponse struct {
	Title         string                    `json:"title"`
	Description   string                    `json:"description"`
	Badge         map[string]string         `json:"badge"`
	LeadComponent *string                   `json:"lead_component"`
	Actions       []homepageActionRouteData `json:"actions"`
	Stats         []homepageStatRouteData   `json:"stats"`
	Sections      []map[string]interface{}  `json:"sections"`
}

type securityContactRouteData struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

type publicPGPRouteData struct {
	Available   bool    `json:"available"`
	URL         *string `json:"url"`
	Fingerprint *string `json:"fingerprint"`
}

type securityOverviewRouteResponse struct {
	Contacts  []securityContactRouteData `json:"contacts"`
	Expires   string                     `json:"expires"`
	PGP       publicPGPRouteData         `json:"pgp"`
	PolicyURL string                     `json:"policy_url"`
	ThanksURL string                     `json:"thanks_url"`
	ReportURL string                     `json:"report_url,omitempty"`
}

type securityPolicyRouteResponse struct {
	Policy string `json:"policy"`
}

type securityThanksRouteResponse struct {
	Entries []contact.ThanksEntry `json:"entries"`
}

type privacyCookieRouteData struct {
	Enabled     bool   `json:"enabled"`
	Description string `json:"description"`
}

type privacySharingRouteData struct {
	Condition string `json:"condition"`
	When      string `json:"when"`
	Data      string `json:"data"`
}

type privacyThirdPartyRouteData struct {
	Name      string `json:"name"`
	Purpose   string `json:"purpose"`
	DataSent  string `json:"data_sent"`
	PolicyURL string `json:"policy_url"`
}

type privacyRouteResponse struct {
	Summary struct {
		DataStoredOnServer bool `json:"data_stored_on_server"`
		DataSold           bool `json:"data_sold"`
		UserControl        bool `json:"user_control"`
	} `json:"summary"`
	Cookies struct {
		Essential   privacyCookieRouteData `json:"essential"`
		Preferences privacyCookieRouteData `json:"preferences"`
		Analytics   privacyCookieRouteData `json:"analytics"`
	} `json:"cookies"`
	Data struct {
		Sold           bool                      `json:"sold"`
		StoredOnServer bool                      `json:"stored_on_server"`
		Sharing        []privacySharingRouteData `json:"sharing"`
	} `json:"data"`
	Tracking struct {
		Enabled  bool   `json:"enabled"`
		Type     string `json:"type"`
		TypeName string `json:"type_name"`
	} `json:"tracking"`
	Retention struct {
		Period            string `json:"period"`
		ExportAvailable   bool   `json:"export_available"`
		DeletionAvailable bool   `json:"deletion_available"`
	} `json:"retention"`
	ThirdParty struct {
		Services []privacyThirdPartyRouteData `json:"services"`
	} `json:"third_party"`
	CCPA struct {
		Applicable   bool   `json:"applicable"`
		OptOutURL    string `json:"opt_out_url"`
		UserOptedOut bool   `json:"user_opted_out"`
	} `json:"ccpa"`
	Content struct {
		ConsentMessage string `json:"consent_message"`
		DataUsage      string `json:"data_usage"`
	} `json:"content"`
}

type contactFieldRouteData struct {
	Name          string      `json:"name"`
	Type          string      `json:"type"`
	Required      bool        `json:"required"`
	MaxLength     interface{} `json:"max_length"`
	Options       []string    `json:"options,omitempty"`
	RequiredWhen  interface{} `json:"required_when"`
	MaxLengthWhen interface{} `json:"max_length_when"`
}

type contactCaptchaRouteData struct {
	Provider  string                 `json:"provider"`
	CaptchaID string                 `json:"captcha_id,omitempty"`
	Question  string                 `json:"question,omitempty"`
	SiteKey   string                 `json:"site_key,omitempty"`
	Fallback  map[string]interface{} `json:"fallback,omitempty"`
}

type contactFormRouteResponse struct {
	Fields      []contactFieldRouteData `json:"fields"`
	Captcha     contactCaptchaRouteData `json:"captcha"`
	FormToken   string                  `json:"form_token"`
	Types       []string                `json:"types"`
	SecurityURL string                  `json:"security_url"`
	AbuseEmail  string                  `json:"abuse_email"`
}

type contactSubmitRouteRequest struct {
	Step             string `json:"step,omitempty"`
	Name             string `json:"name,omitempty"`
	Email            string `json:"email,omitempty"`
	Type             string `json:"type,omitempty"`
	Subject          string `json:"subject,omitempty"`
	Message          string `json:"message,omitempty"`
	Captcha          string `json:"captcha,omitempty"`
	CaptchaResponse  string `json:"captcha_response,omitempty"`
	Website          string `json:"website,omitempty"`
	FormToken        string `json:"form_token,omitempty"`
	ReviewToken      string `json:"review_token,omitempty"`
	Confirmed        string `json:"confirmed,omitempty"`
	SecurityID       string `json:"security_id,omitempty"`
	ReportedURL      string `json:"reported_url,omitempty"`
	Reason           string `json:"reason,omitempty"`
	CopyrightedWork  string `json:"copyrighted_work,omitempty"`
	GoodFaith        bool   `json:"good_faith,omitempty"`
	Accuracy         bool   `json:"accuracy,omitempty"`
	Signature        string `json:"signature,omitempty"`
	RequestKind      string `json:"request_kind,omitempty"`
	ResearcherGPG    string `json:"researcher_gpg,omitempty"`
	Component        string `json:"component,omitempty"`
	Endpoint         string `json:"endpoint,omitempty"`
	Severity         string `json:"severity,omitempty"`
	Summary          string `json:"summary,omitempty"`
	Steps            string `json:"steps,omitempty"`
	Impact           string `json:"impact,omitempty"`
	SuggestedFix     string `json:"suggested_fix,omitempty"`
	CVERequested     bool   `json:"cve_requested,omitempty"`
	DisclosureDays   int    `json:"disclosure_days,omitempty"`
	CreditPreference string `json:"credit_preference,omitempty"`
	CreditHandle     string `json:"credit_handle,omitempty"`
	Agreement        bool   `json:"agreement,omitempty"`
}

type contactSubmitRouteResponse struct {
	TrackingID string `json:"tracking_id,omitempty"`
	Message    string `json:"message,omitempty"`
}

type linkedTokenListRouteResponse struct {
	Primary   *owners.TokenSummary  `json:"primary"`
	Linked    []owners.TokenSummary `json:"linked"`
	MaxLinked int                   `json:"max_linked"`
}

type tokenCredentialRouteResponse struct {
	OwnerToken string `json:"owner_token"`
	Scope      string `json:"scope,omitempty"`
}

type linkedTokenRouteResponse struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Kind        string  `json:"kind"`
	Scope       string  `json:"scope"`
	TokenMasked string  `json:"token_masked"`
	CreatedAt   string  `json:"created_at"`
	LastUsedAt  *string `json:"last_used_at"`
	ExpiresAt   *string `json:"expires_at"`
	Status      string  `json:"status"`
	LinkedToken string  `json:"linked_token,omitempty"`
}

type tokenRevokedRouteResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type tokenRevokeRouteResponse struct {
	Tokens    int `json:"tokens"`
	Resources int `json:"resources"`
}

type graphQLErrorRouteResponse struct {
	Message string `json:"message"`
}

type graphQLRouteResponse struct {
	Data   map[string]interface{}      `json:"data"`
	Errors []graphQLErrorRouteResponse `json:"errors,omitempty"`
}

type mcpRouteResponse struct {
	JSONRPC string                 `json:"jsonrpc"`
	ID      interface{}            `json:"id,omitempty"`
	Result  map[string]interface{} `json:"result,omitempty"`
	Error   map[string]interface{} `json:"error,omitempty"`
}

type openAPIRouteResponse struct {
	OpenAPI    string                 `json:"openapi"`
	Info       map[string]interface{} `json:"info"`
	Servers    []map[string]string    `json:"servers,omitempty"`
	Components map[string]interface{} `json:"components,omitempty"`
	Paths      map[string]interface{} `json:"paths"`
}

func routeDefinition(method, path string) Route {
	actualPath := path
	path = canonicalRoutePath(path)
	condition := ""
	if path == "/healthz" {
		condition = "server.healthz.root.enabled"
	}
	if strings.HasPrefix(path, "/server/contact") || strings.HasPrefix(path, "/api/{api_version}/server/contact") || strings.HasPrefix(path, "/server/security/report/") {
		condition = "contact.enabled"
	}
	if isDebugPath(path) {
		condition = "debug.enabled"
	}
	if isMetricsPath(path) {
		condition = "metrics.enabled"
		if strings.HasPrefix(path, "/metrics") {
			condition = "metrics.root.enabled"
		}
	}
	internal := isMetricsPath(path) || isDebugPath(path) || isTorControlPath(path)
	listed := !internal && !strings.HasSuffix(path, ".txt") && (strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/cli/binaries/") || path == "/mcp" || path == "/api/mcp")
	route := Route{
		Method: method, Path: actualPath, OperationID: operationID(method, actualPath),
		Summary: routeSummary(method, path), Auth: routeAuth(method, path), Listed: listed,
		Internal: internal, DebugOnly: isDebugPath(path),
		Request: routeRequestModel(method, path), Response: routeResponseModel(method, path),
		Parameters: routeParameters(method, path),
		Primary:    routePrimary(path), Binary: routeBinary(actualPath), MountCondition: condition,
		Mounted: condition == "",
	}
	return route
}

func routeWithHandler(method, path string, handler http.Handler) Route {
	route := routeDefinition(method, path)
	route.Handler = handler.ServeHTTP
	return route
}

func canonicalRoutePath(path string) string {
	return strings.Replace(path, "/api/"+apiVersion, "/api/{api_version}", 1)
}

func isMetricsPath(path string) bool {
	return strings.HasPrefix(path, "/metrics") || strings.HasPrefix(path, "/server/metrics") || path == "/api/metrics" || strings.HasPrefix(path, "/api/metrics/") || strings.HasPrefix(path, "/api/{api_version}/server/metrics")
}

func isDebugPath(path string) bool {
	return strings.HasPrefix(path, "/debug") || strings.HasPrefix(path, "/pprof") || path == "/vars" || path == "/config" || path == "/routes" || path == "/cache" || path == "/db" || path == "/scheduler" || path == "/memory" || path == "/goroutines" || path == "/components" || path == "/error500"
}

func isTorControlPath(path string) bool {
	return strings.HasPrefix(path, "/server/tor/")
}

func isReportsPath(path string) bool {
	return strings.HasPrefix(path, "/api/{api_version}/server/reports/")
}

func routePrimary(path string) string {
	if strings.HasSuffix(path, "/quotes/random") || strings.HasSuffix(path, "/quotes/{id}") || strings.HasSuffix(path, "/quotes/random.txt") {
		return "quote"
	}
	return ""
}

func routeBinary(path string) string {
	if strings.HasPrefix(path, "/cli/binaries/") {
		return "application/octet-stream"
	}
	return ""
}

func routeRequestModel(method, path string) any {
	if method != http.MethodPost && method != http.MethodPut && method != http.MethodPatch && method != http.MethodDelete {
		return nil
	}
	switch {
	case method == http.MethodPost && (strings.HasSuffix(path, "/server/graphql") || path == "/api/graphql"):
		return graphQLRouteRequest{}
	case path == "/mcp" || path == "/api/mcp" || strings.HasSuffix(path, "/server/mcp"):
		return mcpRequest{}
	case strings.HasSuffix(path, "/server/preferences/tokens/primary") && method == http.MethodPost:
		return nil
	case isReportsPath(path):
		return nil
	case strings.HasSuffix(path, "/server/preferences/tokens") && method == http.MethodPost:
		if strings.HasPrefix(path, "/api/") {
			return linkedTokenCreateRequest{}
		}
		return formRouteRequest{}
	case strings.Contains(path, "/server/preferences/tokens") && strings.HasPrefix(path, "/api/"):
		return nil
	case strings.HasSuffix(path, "/server/preferences/tokens/{token_id}") && method == http.MethodPatch:
		return linkedTokenUpdateRequest{}
	case strings.HasSuffix(path, "/server/preferences/tokens/primary") && method == http.MethodDelete:
		return tokenRevokeRequest{}
	case strings.HasSuffix(path, "/server/contact") && method == http.MethodPost:
		return contactSubmitRouteRequest{}
	case strings.HasSuffix(path, "/server/preferences") && strings.HasPrefix(path, "/api/"):
		return preferenceRouteRequest{}
	case strings.HasPrefix(path, "/api/"):
		panic("route metadata has no request model for " + method + " " + path)
	default:
		return formRouteRequest{}
	}
}

func routeResponseModel(method, path string) any {
	if method == http.MethodPost && !strings.HasPrefix(path, "/api/") && path != "/mcp" {
		return nil
	}
	switch {
	case path == "/api/{api_version}/homepage":
		return homepageRouteResponse{}
	case isReportsPath(path):
		return reportRouteResponse{}
	case path == "/api/{api_version}":
		return apiRootResponse{}
	case path == "/api/autodiscover":
		return discoveryResponse{}
	case strings.HasSuffix(path, "/server/auth/check"):
		return authCheckRouteResponse{}
	case path == "/api/{api_version}/server/about":
		return contentRouteResponse{}
	case path == "/api/{api_version}/server/terms":
		return contentRouteResponse{}
	case path == "/api/{api_version}/server/help":
		return helpRouteResponse{}
	case path == "/api/{api_version}/server/help/mcp":
		return mcpHelpRouteResponse{}
	case strings.HasPrefix(path, "/api/") && (strings.HasSuffix(path, "/server/preferences") || strings.HasSuffix(path, "/server/preferences/sync") || strings.HasSuffix(path, "/server/preferences/sync/import")):
		return preferenceState{}
	case path == "/server/preferences/sync":
		return preferenceState{}
	case path == "/api/{api_version}/server/dpo":
		return dpoRouteResponse{}
	case path == "/api/{api_version}/server/security":
		return securityOverviewRouteResponse{}
	case path == "/api/{api_version}/server/security/policy":
		return securityPolicyRouteResponse{}
	case path == "/api/{api_version}/server/security/thanks":
		return securityThanksRouteResponse{}
	case strings.HasSuffix(path, "/server/security/report/{tracking_id}"):
		return contact.SecurityStatus{}
	case strings.HasSuffix(path, "/server/contact") && strings.HasPrefix(path, "/api/") && method == http.MethodGet:
		return contactFormRouteResponse{}
	case strings.HasSuffix(path, "/server/contact") && strings.HasPrefix(path, "/api/") && method == http.MethodPost:
		return contactSubmitRouteResponse{}
	case strings.Contains(path, "/preferences/tokens"):
		return tokenResponseModel(method, path)
	case strings.HasSuffix(path, "/server/privacy"):
		return privacyRouteResponse{}
	case strings.HasSuffix(path, "/server/graphql") || path == "/api/graphql":
		return graphQLRouteResponse{}
	case path == "/mcp" || path == "/api/mcp" || strings.HasSuffix(path, "/server/mcp"):
		return mcpRouteResponse{}
	case path == "/api/healthz":
		return healthResponse{}
	case strings.HasSuffix(path, "/quotes") || strings.HasSuffix(path, "/quotes.txt") || strings.HasSuffix(path, "/categories/{category}/quotes"):
		return []catalog.Quote{}
	case strings.HasSuffix(path, "/quotes/{id}") || strings.HasSuffix(path, "/quotes/random") || strings.HasSuffix(path, "/quotes/random.txt"):
		return catalog.Quote{}
	case strings.HasSuffix(path, "/categories"):
		return map[string]int{}
	case strings.HasSuffix(path, "/server/healthz") || strings.HasSuffix(path, "/server/healthz.txt"):
		return healthResponse{}
	case path == "/api/swagger" || strings.HasSuffix(path, "/server/swagger"):
		return openAPIRouteResponse{}
	case path == "/server":
		return redirectRouteResponse{}
	case strings.HasPrefix(path, "/cli/binaries/") || isMetricsPath(path) || strings.HasPrefix(path, "/static/") || strings.HasPrefix(path, "/locales/") || path == "/sw.js" || path == "/robots.txt" || path == "/sitemap.xml" || path == "/feed.xml" || path == "/rss.xml" || path == "/manifest.json" || path == "/manifest.webmanifest" || strings.HasSuffix(path, ".txt") || strings.HasSuffix(path, ".asc") || strings.HasSuffix(path, "/tracking.js"):
		return []byte{}
	case strings.HasPrefix(path, "/server") || strings.HasPrefix(path, "/"):
		return pageRouteResponse{}
	case strings.HasPrefix(path, "/api/"):
		panic("route metadata has no response model for " + method + " " + path)
	default:
		return nil
	}
}

func tokenResponseModel(method, path string) any {
	switch {
	case strings.HasSuffix(path, "/preferences/tokens") && strings.HasPrefix(path, "/api/"):
		if method == http.MethodGet {
			return linkedTokenListRouteResponse{}
		}
		return linkedTokenRouteResponse{}
	case strings.HasSuffix(path, "/preferences/tokens/primary") && strings.HasPrefix(path, "/api/"):
		if method == http.MethodDelete {
			return tokenRevokeRouteResponse{}
		}
		return tokenCredentialRouteResponse{}
	case strings.Contains(path, "/preferences/tokens/primary/"):
		return tokenCredentialRouteResponse{}
	case strings.HasSuffix(path, "/preferences/tokens/{token_id}/reveal") || strings.HasSuffix(path, "/preferences/tokens/{token_id}/rotate"):
		return linkedTokenRouteResponse{}
	case strings.HasSuffix(path, "/preferences/tokens/{token_id}") && strings.HasPrefix(path, "/api/"):
		if method == http.MethodDelete {
			return tokenRevokedRouteResponse{}
		}
		return linkedTokenRouteResponse{}
	case strings.Contains(path, "/preferences/tokens/{token_id}/"):
		if strings.HasSuffix(path, "/revoke") {
			return tokenRevokedRouteResponse{}
		}
		return linkedTokenRouteResponse{}
	default:
		return pageRouteResponse{}
	}
}

func routeParameters(method, path string) []RouteParameter {
	parameters := make([]RouteParameter, 0, 4)
	for _, part := range strings.Split(path, "/") {
		if !strings.HasPrefix(part, "{") || !strings.HasSuffix(part, "}") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")
		if name == "" || name == "api_version" || strings.HasSuffix(name, "...") {
			continue
		}
		parameters = append(parameters, RouteParameter{Name: name, In: "path", Required: true, Type: "string", Description: strings.ReplaceAll(name, "_", " ") + " path segment"})
	}
	if method == http.MethodGet {
		switch {
		case strings.HasSuffix(path, "/quotes") && !strings.Contains(path, "/categories/{category}/"):
			parameters = append(parameters,
				RouteParameter{Name: "category", In: "query", Type: "string", Description: "Filter quotes by collection"},
				RouteParameter{Name: "author", In: "query", Type: "string", Description: "Filter quotes by author"},
				RouteParameter{Name: "page", In: "query", Type: "integer", Description: "One-based result page"},
				RouteParameter{Name: "limit", In: "query", Type: "integer", Description: "Maximum records per page"},
			)
		case strings.HasSuffix(path, "/categories/{category}/quotes"):
			parameters = append(parameters,
				RouteParameter{Name: "author", In: "query", Type: "string", Description: "Filter quotes by author"},
				RouteParameter{Name: "page", In: "query", Type: "integer", Description: "One-based result page"},
				RouteParameter{Name: "limit", In: "query", Type: "integer", Description: "Maximum records per page"},
			)
		case strings.HasSuffix(path, "/quotes/random"):
			parameters = append(parameters, RouteParameter{Name: "category", In: "query", Type: "string", Description: "Select a quote from this collection"})
		case strings.HasSuffix(path, "/server/graphql") || path == "/api/graphql":
			parameters = append(parameters,
				RouteParameter{Name: "query", In: "query", Required: true, Type: "string", Description: "Read-only GraphQL query"},
				RouteParameter{Name: "variables", In: "query", Type: "string", Description: "JSON-encoded GraphQL variables"},
				RouteParameter{Name: "operationName", In: "query", Type: "string", Description: "GraphQL operation name"},
			)
		case strings.HasSuffix(path, "/server/security/report/{tracking_id}"):
			parameters = append(parameters, RouteParameter{Name: "token", In: "query", Required: true, Type: "string", Description: "One-time report status access token"})
		case strings.HasSuffix(path, "/server/contact"):
			parameters = append(parameters, RouteParameter{Name: "security_id", In: "query", Type: "string", Description: "Security report invitation identifier"})
		case strings.HasSuffix(path, "/server/preferences/sync/import"):
			parameters = append(parameters,
				RouteParameter{Name: "code", In: "query", Type: "string", Description: "Encoded preferences to import"},
				RouteParameter{Name: "theme", In: "query", Type: "string", Description: "Theme preference to import"},
				RouteParameter{Name: "lang", In: "query", Type: "string", Description: "Language preference to import"},
			)
		}
	}
	return parameters
}

func routeSummaryKey(method, path string) string {
	canonical := canonicalRoutePath(path)
	var key strings.Builder
	key.WriteString("swagger.summary.")
	lastUnderscore := false
	for _, character := range strings.ToLower(method + " " + canonical) {
		if unicode.IsLetter(character) || unicode.IsDigit(character) {
			key.WriteRune(character)
			lastUnderscore = false
			continue
		}
		if !lastUnderscore {
			key.WriteByte('_')
			lastUnderscore = true
		}
	}
	return strings.TrimSuffix(key.String(), "_")
}

func routeParameterDescription(lang string, parameter RouteParameter) string {
	if strings.HasSuffix(parameter.Description, " path segment") {
		field := strings.TrimSuffix(parameter.Description, " path segment")
		return i18n.TranslateFormat(lang, "swagger.parameter.path_segment", map[string]string{"field": field})
	}
	key := map[string]string{
		"Filter quotes by collection":           "filter_quotes_by_collection",
		"Filter quotes by author":               "filter_quotes_by_author",
		"One-based result page":                 "one_based_result_page",
		"Maximum records per page":              "maximum_records_per_page",
		"Select a quote from this collection":   "select_quote_from_collection",
		"Read-only GraphQL query":               "read_only_graphql_query",
		"JSON-encoded GraphQL variables":        "json_encoded_graphql_variables",
		"GraphQL operation name":                "graphql_operation_name",
		"One-time report status access token":   "one_time_report_status_access_token",
		"Security report invitation identifier": "security_report_invitation_identifier",
		"Encoded preferences to import":         "encoded_preferences_to_import",
		"Theme preference to import":            "theme_preference_to_import",
		"Language preference to import":         "language_preference_to_import",
	}[parameter.Description]
	if key == "" {
		return parameter.Description
	}
	return i18n.Translate(lang, "swagger.parameter."+key)
}

func routeSummary(method, path string) string {
	key := routeSummaryKey(method, path)
	if summary := i18n.Translate("en", key); summary != key {
		return summary
	}
	if strings.HasPrefix(path, "/locales/") {
		return i18n.Translate("en", "swagger.summary.language_catalog")
	}
	if strings.HasPrefix(path, "/static/") {
		return i18n.Translate("en", "swagger.summary.embedded_static_asset")
	}
	if isDebugPath(path) || isMetricsPath(path) || isTorControlPath(path) {
		return i18n.TranslateFormat("en", "swagger.summary.internal_route", map[string]string{"method": method, "path": path})
	}
	panic("route metadata has no translated summary for " + method + " " + path)
}
