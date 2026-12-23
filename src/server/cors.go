package server

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/apimgr/quotes/src/config"
)

const corsAllowedHeaders = "Content-Type, Accept, X-Requested-With, Authorization, X-CSRF-Token, X-XSRF-Token, MCP-Protocol-Version, Mcp-Method, Mcp-Name"

type routeHandler interface {
	Handler(*http.Request) (http.Handler, string)
}

func applyCORS(w http.ResponseWriter, r *http.Request, mux routeHandler, registry *originRegistry) (bool, int) {
	policy := strings.TrimSpace(config.GetCORS())
	preflight := r.Method == http.MethodOptions && strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")) != ""
	if preflight {
		methods, routeExists := routeMethods(mux, r)
		if !routeExists {
			return true, http.StatusNotFound
		}
		allowOrigin, credentials := corsAllowedOrigin(r, policy, registry)
		if allowOrigin == "" {
			return true, http.StatusForbidden
		}
		requestedMethod := strings.ToUpper(strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")))
		if !containsMethod(methods, requestedMethod) {
			return true, http.StatusForbidden
		}
		setCORSHeaders(w.Header(), allowOrigin, credentials, methods, true)
		return true, http.StatusNoContent
	}

	if policy == "" {
		return false, 0
	}
	methods, routeExists := routeMethods(mux, r)
	if !routeExists {
		if policy == "*" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		return false, 0
	}
	allowOrigin, credentials := corsAllowedOrigin(r, policy, registry)
	if allowOrigin != "" {
		setCORSHeaders(w.Header(), allowOrigin, credentials, methods, false)
	}
	return false, 0
}

func corsAllowedOrigin(r *http.Request, policy string, registry *originRegistry) (string, bool) {
	if policy == "" {
		return "", false
	}
	if policy == "*" {
		return "*", false
	}
	requested := normalizeCORSOrigin(r.Header.Get("Origin"))
	if requested == "" {
		return "", false
	}
	allowed := make(map[string]struct{})
	add := func(value string) {
		if normalized := normalizeCORSOrigin(value); normalized != "" {
			allowed[normalized] = struct{}{}
		}
	}
	for _, item := range strings.Split(policy, ",") {
		item = strings.TrimSpace(item)
		switch strings.ToLower(item) {
		case "fqdn":
			add(requestOrigin(r))
		case "remote":
			for _, origin := range registry.list() {
				add(origin)
			}
		default:
			add(item)
		}
	}
	for _, domain := range domainList(os.Getenv("DOMAIN")) {
		add("https://" + domain)
	}
	for _, origin := range registry.list() {
		add(origin)
	}
	if _, ok := allowed[requested]; ok {
		return requested, true
	}
	return "", false
}

func normalizeCORSOrigin(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "null") {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return ""
		}
		if (parsed.Scheme == "http" && portNumber == 80) || (parsed.Scheme == "https" && portNumber == 443) {
			port = ""
		} else {
			port = strconv.Itoa(portNumber)
		}
	}
	if net.ParseIP(host) != nil {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	} else if len(host) > 253 || strings.HasSuffix(host, ".") {
		return ""
	}
	if port != "" {
		host = net.JoinHostPort(strings.Trim(host, "[]"), port)
	}
	return strings.ToLower(parsed.Scheme) + "://" + host
}

func routeMethods(mux routeHandler, r *http.Request) ([]string, bool) {
	if mux == nil || r == nil || r.URL == nil {
		return nil, false
	}
	methods := make(map[string]struct{})
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		probe := r.Clone(context.Background())
		probe.Method = method
		_, pattern := mux.Handler(probe)
		if pattern == "" || pattern == "GET /{path...}" {
			continue
		}
		methods[method] = struct{}{}
	}
	if _, hasGet := methods[http.MethodGet]; hasGet {
		methods[http.MethodHead] = struct{}{}
	}
	if len(methods) == 0 {
		return nil, false
	}
	methods[http.MethodOptions] = struct{}{}
	ordered := make([]string, 0, len(methods))
	for method := range methods {
		ordered = append(ordered, method)
	}
	order := map[string]int{http.MethodGet: 0, http.MethodHead: 1, http.MethodPost: 2, http.MethodPut: 3, http.MethodPatch: 4, http.MethodDelete: 5, http.MethodOptions: 6}
	sort.Slice(ordered, func(i, j int) bool { return order[ordered[i]] < order[ordered[j]] })
	return ordered, true
}

func containsMethod(methods []string, requested string) bool {
	for _, method := range methods {
		if method == requested {
			return true
		}
	}
	return false
}

func setCORSHeaders(headers http.Header, allowOrigin string, credentials bool, methods []string, preflight bool) {
	headers.Set("Access-Control-Allow-Origin", allowOrigin)
	headers.Set("Access-Control-Allow-Methods", strings.Join(methods, ", "))
	headers.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
	headers.Set("Access-Control-Max-Age", "86400")
	if credentials {
		headers.Set("Access-Control-Allow-Credentials", "true")
	} else {
		headers.Del("Access-Control-Allow-Credentials")
	}
	addVary(headers, "Origin")
	if preflight {
		addVary(headers, "Access-Control-Request-Method")
		addVary(headers, "Access-Control-Request-Headers")
	}
}

func addVary(headers http.Header, value string) {
	for _, current := range headers.Values("Vary") {
		for _, item := range strings.Split(current, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return
			}
		}
	}
	headers.Add("Vary", value)
}
