package server

import (
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/apimgr/quotes/src/config"
)

var googleTrackingID = regexp.MustCompile(`^(UA-\d+-\d+|G-[A-Z0-9]+)$`)

type tracker struct {
	tags string
	body string
}

func jsString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func trackerFor(cfg config.TrackingConfig) (tracker, bool) {
	id := html.EscapeString(strings.TrimSpace(cfg.ID))
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "google":
		if !googleTrackingID.MatchString(strings.TrimSpace(cfg.ID)) {
			return tracker{}, false
		}
		if strings.HasPrefix(cfg.ID, "G-") {
			return tracker{tags: `<script async src="https://www.googletagmanager.com/gtag/js?id=` + url.QueryEscape(cfg.ID) + `"></script>`, body: "window.dataLayer=window.dataLayer||[];function gtag(){dataLayer.push(arguments);}gtag('js',new Date());gtag('config'," + jsString(cfg.ID) + ");"}, true
		}
		return tracker{tags: `<script async src="https://www.google-analytics.com/analytics.js"></script>`, body: "window.ga=window.ga||function(){(ga.q=ga.q||[]).push(arguments)};ga.l=+new Date;ga('create'," + jsString(cfg.ID) + ",'auto');ga('send','pageview');"}, true
	case "matomo", "piwik":
		if !validTrackingURL(base) || id == "" {
			return tracker{}, false
		}
		return tracker{body: "var _paq=window._paq=window._paq||[];_paq.push(['trackPageView']);_paq.push(['enableLinkTracking']);_paq.push(['setTrackerUrl'," + jsString(base+"/matomo.php") + "]);_paq.push(['setSiteId'," + jsString(cfg.ID) + "]);var g=document.createElement('script');g.async=true;g.src=" + jsString(base+"/matomo.js") + ";document.head.appendChild(g);"}, true
	case "owa":
		if !validTrackingURL(base) || id == "" {
			return tracker{}, false
		}
		return tracker{body: "var owa_baseUrl=" + jsString(base+"/") + ";var owa_cmds=window.owa_cmds=window.owa_cmds||[];owa_cmds.push(['setSiteId'," + jsString(cfg.ID) + "]);owa_cmds.push(['trackPageView']);owa_cmds.push(['trackClicks']);var o=document.createElement('script');o.async=true;o.src=owa_baseUrl+'modules/base/js/owa.tracker-combined-min.js';document.head.appendChild(o);"}, true
	case "fathom":
		src := "https://cdn.usefathom.com/script.js"
		if base != "" {
			if !validTrackingURL(base) {
				return tracker{}, false
			}
			src = base + "/tracker.js"
		}
		if id == "" {
			return tracker{}, false
		}
		return tracker{tags: `<script src="` + html.EscapeString(src) + `" data-site="` + id + `" defer></script>`}, true
	case "plausible":
		src := "https://plausible.io/js/script.js"
		if base != "" {
			if !validTrackingURL(base) {
				return tracker{}, false
			}
			src = base + "/js/script.js"
		}
		if id == "" {
			return tracker{}, false
		}
		return tracker{tags: `<script defer data-domain="` + id + `" src="` + html.EscapeString(src) + `"></script>`}, true
	case "umami":
		if !validTrackingURL(base) || id == "" {
			return tracker{}, false
		}
		return tracker{tags: `<script defer src="` + html.EscapeString(base) + `/script.js" data-website-id="` + id + `"></script>`}, true
	case "simple":
		return tracker{tags: `<script async defer src="https://scripts.simpleanalyticscdn.com/latest.js"></script>`}, true
	case "cloudflare":
		if id == "" {
			return tracker{}, false
		}
		return tracker{tags: `<script defer src="https://static.cloudflareinsights.com/beacon.min.js" data-cf-beacon='{"token": "` + id + `"}'></script>`}, true
	case "", "none":
		return tracker{}, false
	default:
		return tracker{}, false
	}
}

func validTrackingURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && strings.EqualFold(parsed.Scheme, "https") && parsed.Host != "" && parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func trackingAllowed(r *http.Request) bool {
	host := strings.ToLower(r.Host)
	if strings.HasSuffix(host, ".onion") || strings.HasSuffix(host, ".i2p") {
		return false
	}
	consent, ok := readCookieConsent(r)
	if !ok || !consent.Analytics {
		return false
	}
	_, ok = trackerFor(config.Get().Server.Tracking)
	return ok
}

func trackingScript() string {
	tracker, ok := trackerFor(config.Get().Server.Tracking)
	if !ok {
		return ""
	}
	result := tracker.tags
	if tracker.body != "" {
		result += `<script async src="/server/tracking.js"></script>`
	}
	return result
}

func trackingNoscript() string {
	if strings.ToLower(strings.TrimSpace(config.Get().Server.Tracking.Type)) != "simple" {
		return ""
	}
	return `<noscript><img src="https://queue.simpleanalyticscdn.com/noscript.gif" alt="" referrerpolicy="no-referrer-when-downgrade"></noscript>`
}

func trackingScriptHandler(w http.ResponseWriter, r *http.Request) {
	if !trackingAllowed(r) {
		http.NotFound(w, r)
		return
	}
	tracker, ok := trackerFor(config.Get().Server.Tracking)
	if !ok || tracker.body == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	_, _ = w.Write([]byte(tracker.body))
}

func trackingCSPHosts(r *http.Request) []string {
	if !trackingAllowed(r) {
		return nil
	}
	cfg := config.Get().Server.Tracking
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	switch strings.ToLower(cfg.Type) {
	case "google":
		return []string{"https://www.googletagmanager.com", "https://www.google-analytics.com"}
	case "matomo", "piwik", "owa", "umami":
		if validTrackingURL(base) {
			return []string{base}
		}
	case "fathom":
		if base != "" && validTrackingURL(base) {
			return []string{base}
		}
		return []string{"https://cdn.usefathom.com"}
	case "plausible":
		if base != "" && validTrackingURL(base) {
			return []string{base}
		}
		return []string{"https://plausible.io"}
	case "simple":
		return []string{"https://scripts.simpleanalyticscdn.com", "https://queue.simpleanalyticscdn.com"}
	case "cloudflare":
		return []string{"https://static.cloudflareinsights.com"}
	}
	return nil
}

func trackingCSPImageHosts(r *http.Request) []string {
	if trackingAllowed(r) && strings.EqualFold(strings.TrimSpace(config.Get().Server.Tracking.Type), "simple") {
		return []string{"https://queue.simpleanalyticscdn.com"}
	}
	return nil
}

func trackingService(cfg config.TrackingConfig) map[string]string {
	if _, ok := trackerFor(cfg); !ok {
		return nil
	}
	name := map[string]string{
		"google": "Google Analytics", "matomo": "Matomo", "piwik": "Piwik",
		"owa": "Open Web Analytics", "fathom": "Fathom Analytics",
		"plausible": "Plausible Analytics", "umami": "Umami",
		"simple": "Simple Analytics", "cloudflare": "Cloudflare Web Analytics",
	}[strings.ToLower(strings.TrimSpace(cfg.Type))]
	policy := ""
	if host := trackingCSPHostsForConfig(cfg); len(host) > 0 {
		policy = host[0]
	}
	return map[string]string{"name": name, "purpose": "Analytics after consent", "data_sent": "Usage analytics", "policy_url": policy}
}

func trackingCSPHostsForConfig(cfg config.TrackingConfig) []string {
	base := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "google":
		return []string{"https://policies.google.com/privacy"}
	case "matomo", "piwik":
		return []string{"https://matomo.org/privacy-policy/"}
	case "owa":
		return []string{"https://www.openwebanalytics.com/"}
	case "umami":
		return []string{"https://umami.is/privacy"}
	case "fathom":
		if base != "" {
			return nil
		}
		return []string{"https://usefathom.com/privacy"}
	case "plausible":
		if base != "" {
			return nil
		}
		return []string{"https://plausible.io/privacy"}
	case "simple":
		return []string{"https://simpleanalytics.com/privacy"}
	case "cloudflare":
		return []string{"https://www.cloudflare.com/privacypolicy/"}
	}
	return nil
}

func hasConsentTrackingScript(r *http.Request) bool { return trackingAllowed(r) }
