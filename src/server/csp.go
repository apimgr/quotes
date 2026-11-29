package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/logging"
)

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

func cspReportHandler(limiter *rateLimiter) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := config.Get().Web.CSP
		name := r.PathValue("name")
		if !validReportName(name) {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "Report route not found", nil)
			return
		}
		if name == "csp" && (!cfg.Enabled || !cfg.ReportsEnabled) {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "CSP reports are disabled", nil)
			return
		}
		allowed, retryAfter := allowSecurityReport(r.Context(), limiter, clientIP(r), config.Get().Web.Reports)
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
		if (name == "csp" && mediaType != "application/csp-report") || (name != "csp" && mediaType != "application/reports+json") {
			writeError(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Unsupported report media type", nil)
			return
		}
		if name == "csp" && !sampleCSPReport(cfg.ReportsSampleRate) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !validReportPayload(name, body) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if logger := requestLogger(r); logger != nil {
			event := "security.browser_report"
			if name == "csp" {
				event = "security.csp_violation"
			}
			count := 1
			if name != "csp" {
				var reports []json.RawMessage
				_ = json.Unmarshal(body, &reports)
				count = len(reports)
			}
			if err := logger.Log(logging.KindSecurity, logging.Event{Level: "warn", Message: event, Fields: map[string]any{"event": event, "route": name, "media_type": mediaType, "count": count, "client_ip": clientIP(r)}}); err != nil {
				log.Printf("Security report audit write failed: %v", err)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func validReportPayload(name string, body []byte) bool {
	if name == "csp" {
		var payload map[string]json.RawMessage
		var report map[string]json.RawMessage
		if json.Unmarshal(body, &payload) != nil || len(payload) != 1 {
			return false
		}
		raw, ok := payload["csp-report"]
		return ok && json.Unmarshal(raw, &report) == nil && report != nil
	}
	var reports []json.RawMessage
	if json.Unmarshal(body, &reports) != nil || len(reports) == 0 {
		return false
	}
	for _, raw := range reports {
		var report map[string]json.RawMessage
		if json.Unmarshal(raw, &report) != nil || report == nil {
			return false
		}
	}
	return true
}

func validReportName(name string) bool {
	switch name {
	case "csp", "default", "nel":
		return true
	default:
		return false
	}
}

func allowSecurityReport(ctx context.Context, limiter *rateLimiter, ip string, cfg config.ReportsConfig) (bool, time.Duration) {
	if cfg.RateLimitPerMinute < 1 {
		cfg.RateLimitPerMinute = 60
	}
	if cfg.RateLimitPerIPBurst < 1 {
		cfg.RateLimitPerIPBurst = 10
	}
	if limiter == nil {
		return false, time.Minute
	}
	secret := limiter.currentIdentitySecret()
	if len(secret) == 0 {
		return false, time.Minute
	}
	defer clear(secret)
	makeKey := func(class string) string {
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(class + "\x00" + ip))
		return "hmac:" + hex.EncodeToString(mac.Sum(nil))
	}
	now := time.Now().UTC()
	retention := time.Hour
	checks := []struct {
		class  string
		limit  int
		window time.Duration
	}{
		{"reports_minute", cfg.RateLimitPerMinute, time.Minute},
		{"reports_burst", cfg.RateLimitPerIPBurst, 10 * time.Second},
	}
	allowed := true
	var retry time.Duration
	for _, check := range checks {
		var ok bool
		var wait time.Duration
		ok, wait, _ = limiter.allowRequest(ctx, makeKey(check.class), config.RateLimitBucketConfig{Requests: check.limit, Window: int(check.window.Seconds())}, retention, now)
		if !ok {
			allowed = false
			if wait > retry {
				retry = wait
			}
		}
	}
	return allowed, retry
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
