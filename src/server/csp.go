package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/logging"
)

var cspReportLimiter = struct {
	sync.Mutex
	entries map[string]cspReportWindow
}{entries: make(map[string]cspReportWindow)}

type cspReportWindow struct {
	updated time.Time
	tokens  float64
}

// cspPolicy builds the browser policy from the documented defaults and the
// operator's per-directive append or replacement values.
func cspPolicy(r *http.Request, cfg config.CSPConfig) string {
	type directive struct{ name, value, extra, override string }
	learned := learnedCSPOrigins(r)
	directives := []directive{
		{"default-src", "'self'", cfg.DefaultSrcExtra, cfg.DefaultSrcOverride},
		{"script-src", strings.Join(append([]string{"'self'"}, trackingCSPHosts(r)...), " "), cfg.ScriptSrcExtra, cfg.ScriptSrcOverride},
		{"style-src", "'self' 'unsafe-inline'", cfg.StyleSrcExtra, cfg.StyleSrcOverride},
		{"img-src", strings.Join(append([]string{"'self'", "data:", "blob:", "https:"}, trackingCSPImageHosts(r)...), " "), cfg.ImgSrcExtra, cfg.ImgSrcOverride},
		{"font-src", "'self' data: https:", cfg.FontSrcExtra, cfg.FontSrcOverride},
		{"connect-src", strings.Join(append([]string{"'self'"}, learned...), " "), cfg.ConnectSrcExtra, cfg.ConnectSrcOverride},
		{"media-src", "'self' blob:", cfg.MediaSrcExtra, cfg.MediaSrcOverride},
		{"worker-src", "'self' blob:", cfg.WorkerSrcExtra, cfg.WorkerSrcOverride},
		{"manifest-src", "'self'", cfg.ManifestSrcExtra, cfg.ManifestSrcOverride},
		{"frame-src", "'self'", cfg.FrameSrcExtra, cfg.FrameSrcOverride},
		{"frame-ancestors", strings.Join(append([]string{"'self'"}, learned...), " "), cfg.FrameAncestorsExtra, cfg.FrameAncestorsOverride},
		{"base-uri", "'self'", cfg.BaseURIExtra, cfg.BaseURIOverride},
		{"form-action", strings.Join(append([]string{"'self'"}, learned...), " "), cfg.FormActionExtra, cfg.FormActionOverride},
		{"object-src", "'none'", cfg.ObjectSrcExtra, cfg.ObjectSrcOverride},
	}
	parts := make([]string, 0, len(directives)+3)
	for _, item := range directives {
		value := safeCSPSourceList(item.value)
		if item.override != "" {
			value = safeCSPSourceList(strings.ReplaceAll(item.override, "{request_nonce}", cspNonceFromRequest(r)))
		} else if extra := safeCSPSourceList(item.extra); extra != "" {
			value = strings.TrimSpace(value + " " + extra)
		}
		parts = append(parts, item.name+" "+value)
	}
	if requestScheme(r) == "https" && !optionsOnionOrI2PFromRequest(r) {
		parts = append(parts, "upgrade-insecure-requests")
	}
	if cfg.ReportsEnabled {
		parts = append(parts, "report-to default", "report-uri /api/"+apiVersion+"/server/reports/csp")
	}
	return strings.Join(parts, "; ")
}

type cspNonceContextKey struct{}

var cspTagPattern = regexp.MustCompile(`(?i)<(script|style)\b([^>]*)>`)
var cspNonceAttributePattern = regexp.MustCompile(`(?i)(?:^|\s)nonce\s*=`)

func cspNonceFromRequest(r *http.Request) string {
	nonce, _ := r.Context().Value(cspNonceContextKey{}).(string)
	return nonce
}

func newCSPNonce() (string, error) {
	value := make([]byte, 18)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(value), nil
}

func addCSPNonce(body []byte, nonce string) []byte {
	if nonce == "" {
		return body
	}
	return cspTagPattern.ReplaceAllFunc(body, func(tag []byte) []byte {
		matches := cspTagPattern.FindSubmatch(tag)
		if len(matches) != 3 || cspNonceAttributePattern.Match(matches[2]) {
			return tag
		}
		result := make([]byte, 0, len(tag)+len(nonce)+10)
		result = append(result, '<')
		result = append(result, matches[1]...)
		result = append(result, ` nonce="`...)
		result = append(result, nonce...)
		result = append(result, '"')
		result = append(result, matches[2]...)
		result = append(result, '>')
		return result
	})
}

func safeCSPSourceList(value string) string {
	fields := strings.Fields(value)
	valid := fields[:0]
	for _, field := range fields {
		if strings.ContainsAny(field, ";,\"\r\n\x00") || (strings.Contains(field, "'") && !validCSPKeyword(field)) {
			continue
		}
		valid = append(valid, field)
	}
	return strings.Join(valid, " ")
}

func validCSPKeyword(value string) bool {
	if len(value) < 2 || value[0] != '\'' || value[len(value)-1] != '\'' {
		return false
	}
	value = strings.ToLower(value[1 : len(value)-1])
	for _, keyword := range []string{"self", "none", "unsafe-inline", "unsafe-eval", "strict-dynamic", "wasm-unsafe-eval", "unsafe-hashes"} {
		if value == keyword {
			return true
		}
	}
	for _, prefix := range []string{"nonce-", "sha256-", "sha384-", "sha512-"} {
		if strings.HasPrefix(value, prefix) && len(value) > len(prefix) {
			return strings.Trim(value[len(prefix):], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+/_=-") == ""
		}
	}
	return false
}

func learnedCSPOrigins(r *http.Request) []string {
	seen := map[string]bool{"'self'": true}
	var origins []string
	add := func(origin string) {
		if origin == "" || isOverlayOrigin(origin) || seen[origin] {
			return
		}
		seen[origin] = true
		origins = append(origins, origin)
	}
	for _, domain := range domainList(os.Getenv("DOMAIN")) {
		add("https://" + domain)
	}
	trusted, _ := r.Context().Value(trustedProxyContextKey{}).(bool)
	if trusted {
		add(requestOrigin(r))
	}
	return origins
}

func cspReportHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := config.Get().Web.CSP
		name := r.PathValue("name")
		if name == "" {
			name = "csp"
		}
		if !validReportName(name) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if name == "csp" && (!cfg.Enabled || !cfg.ReportsEnabled) {
			http.NotFound(w, r)
			return
		}
		if name == "nel" && !config.Get().Web.Headers.NEL.Enabled {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !allowCSPReport(clientIP(r), config.Get().Web.Reports) || (name == "csp" && !sampleCSPReport(cfg.ReportsSampleRate)) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
		if mediaType != "application/csp-report" && mediaType != "application/reports+json" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var payload any
		if json.Unmarshal(body, &payload) != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if logger := requestLogger(r); logger != nil {
			event := "security." + name + "_report"
			if name == "csp" {
				event = "security.csp_violation"
			}
			if err := logger.Log(logging.KindSecurity, logging.Event{Level: "warn", Message: event, Fields: map[string]any{"event": event, "ip": clientIP(r), "report": payload}}); err != nil {
				log.Printf("CSP report security log write failed: %v", err)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func validReportName(name string) bool {
	switch name {
	case "csp", "default", "nel", "deprecation", "intervention", "crash":
		return true
	default:
		return false
	}
}

func setReportingHeaders(w http.ResponseWriter, r *http.Request, cfg *config.Config) {
	host := strings.TrimSpace(cfg.Server.FQDN)
	if host == "" {
		host = strings.TrimSpace(r.Host)
	}
	parsed, err := url.Parse("https://" + host)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return
	}
	base := parsed.String() + "/api/" + apiVersion + "/server/reports/"
	nel := cfg.Web.Headers.NEL
	endpoints := `default="` + base + `default"`
	groups := `{"group":"default","max_age":10886400,"endpoints":[{"url":"` + base + `default"}]}`
	if nel.Enabled {
		endpoints += `, nel="` + base + `nel"`
		groups += `, {"group":"nel","max_age":10886400,"endpoints":[{"url":"` + base + `nel"}]}`
	}
	w.Header().Set("Reporting-Endpoints", endpoints)
	w.Header().Set("Report-To", groups)
	if !nel.Enabled {
		return
	}
	rate := nel.SampleRate
	if math.IsNaN(rate) || rate < 0 {
		rate = 0
	}
	if rate > 1 {
		rate = 1
	}
	fields := []string{`"report_to":"nel"`, `"max_age":` + strconv.FormatInt(nel.MaxAgeSeconds, 10)}
	if nel.IncludeSubdomains {
		fields = append(fields, `"include_subdomains":true`)
	}
	sample := strconv.FormatFloat(rate, 'f', -1, 64)
	fields = append(fields, `"success_fraction":`+sample, `"failure_fraction":`+sample)
	w.Header().Set("NEL", "{"+strings.Join(fields, ",")+"}")
}

func sampleCSPReport(rate float64) bool {
	if math.IsNaN(rate) || rate <= 0 {
		return false
	}
	if rate >= 1 {
		return true
	}
	var bytes [8]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return false
	}
	value := uint64(0)
	for _, b := range bytes {
		value = value<<8 | uint64(b)
	}
	return float64(value)/float64(^uint64(0)) < rate
}

func allowCSPReport(ip string, cfg config.ReportsConfig) bool {
	now := time.Now()
	perMinute := cfg.RateLimitPerMinute
	burst := cfg.RateLimitPerIPBurst
	if perMinute < 1 {
		perMinute = 60
	}
	if burst < 1 {
		burst = 10
	}
	cspReportLimiter.Lock()
	defer cspReportLimiter.Unlock()
	window, ok := cspReportLimiter.entries[ip]
	if !ok {
		window = cspReportWindow{updated: now, tokens: float64(burst)}
	}
	if len(cspReportLimiter.entries) >= 4096 {
		for address, entry := range cspReportLimiter.entries {
			if now.Sub(entry.updated) >= time.Minute {
				delete(cspReportLimiter.entries, address)
			}
		}
		if _, exists := cspReportLimiter.entries[ip]; !exists && len(cspReportLimiter.entries) >= 4096 {
			return false
		}
	}
	window.tokens += now.Sub(window.updated).Seconds() * float64(perMinute) / 60
	if window.tokens > float64(burst) {
		window.tokens = float64(burst)
	}
	window.updated = now
	if window.tokens < 1 {
		cspReportLimiter.entries[ip] = window
		return false
	}
	window.tokens--
	cspReportLimiter.entries[ip] = window
	return true
}
