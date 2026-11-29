package server

import (
	"bytes"
	"net/http"
	"strings"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
)

type htmlCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *htmlCapture) Header() http.Header { return w.header }

func (w *htmlCapture) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *htmlCapture) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

func injectSSRAssets(next http.Handler, buildStamp string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		capture := &htmlCapture{header: make(http.Header)}
		next.ServeHTTP(capture, r)
		body := capture.body.String()
		if !strings.Contains(strings.ToLower(capture.header.Get("Content-Type")), "text/html") {
			copyHeaders(w.Header(), capture.header)
			if capture.status != 0 {
				w.WriteHeader(capture.status)
			}
			_, _ = w.Write(capture.body.Bytes())
			return
		}
		ensureCSRFCookie(capture, r)
		if !strings.Contains(body, `rel="manifest"`) {
			body = strings.Replace(body, "<head>", `<head><link rel="manifest" href="/manifest.json">`, 1)
		}
		body = injectOperatorBranding(body, r)
		if hasConsentTrackingScript(r) {
			w.Header().Set("Cache-Control", "private, no-store")
			if pixel := trackingNoscript(); pixel != "" {
				if bodyStart := strings.Index(body, "<body"); bodyStart >= 0 {
					if bodyEnd := strings.Index(body[bodyStart:], ">"); bodyEnd >= 0 {
						index := bodyStart + bodyEnd + 1
						body = body[:index] + pixel + body[index:]
					}
				}
			}
			tracking := trackingScript()
			if tracking != "" {
				body = strings.Replace(body, "</head>", tracking+"</head>", 1)
			}
		}
		lang := languageFor(r)
		privacy := config.Get().Server.Privacy
		if privacy.Consent.ShowUntilAcknowledged && r.URL.Path != "/server/preferences" {
			if _, ok := readCookieConsent(r); !ok {
				csrf := ensureCSRFCookie(capture, r)
				var banner bytes.Buffer
				message := localizedConfigValue(privacy.Consent.Message, "Essential cookies keep Quotes working. With your consent, preference cookies remember this browser's display choices. Your data is stored on this server and is never sold.", lang, "consent.message")
				if privacy.Data.Sold {
					message = localizedConfigValue(privacy.Consent.MessageIfSold, "Essential cookies keep Quotes working. With your consent, preference cookies remember this browser's display choices. Data may be shared or sold as described in the Privacy Policy.", lang, "consent.message_if_sold")
				}
				policyText := localizedConfigValue(privacy.Consent.Policy.Text, "Privacy Policy", lang, "consent.policy")
				decline := localizedConfigValue(privacy.Consent.Buttons.Decline, "Decline", lang, "consent.decline")
				accept := localizedConfigValue(privacy.Consent.Buttons.Accept, "Allow preferences", lang, "consent.accept")
				if err := consentBannerTemplate.ExecuteTemplate(&banner, "consent.banner", map[string]interface{}{"csrf": csrf, "redirect": r.URL.RequestURI(), "message": message, "policyURL": privacy.Consent.Policy.URL, "policyText": policyText, "decline": decline, "accept": accept, "showPreferences": privacy.Consent.ShowPreferences, "lang": lang}); err == nil {
					body = insertAfterSkipLinks(body, banner.String())
				}
			}
		}
		if r.URL.Query().Get("consent_required") == "1" {
			var notice bytes.Buffer
			if err := consentRequiredTemplate.Execute(&notice, map[string]string{"lang": lang}); err == nil {
				body = insertAfterSkipLinks(body, notice.String())
			}
		}
		if !strings.Contains(body, "/static/js/app.js") {
			script := `<script src="` + assetURL("/static/js/app.js", buildStamp) + `" defer></script>`
			body = strings.Replace(body, "</body>", script+"</body>", 1)
		}
		copyHeaders(w.Header(), capture.header)
		w.Header().Del("Content-Length")
		if capture.status != 0 {
			w.WriteHeader(capture.status)
		}
		_, _ = w.Write([]byte(body))
	})
}

func injectOperatorBranding(body string, r *http.Request) string {
	if header := operatorHTML(r, "header"); header != "" {
		body = strings.Replace(body, `</div></header>`, `</div>`+string(header)+`</header>`, 1)
	}
	footer := string(footerBrandingHTML(r))
	if footer != "" {
		const applicationFooter = `<footer class="site-footer">`
		if strings.Contains(body, applicationFooter) {
			body = strings.Replace(body, applicationFooter, footer+applicationFooter, 1)
		} else {
			body = strings.Replace(body, "</body>", footer+"</body>", 1)
		}
	}
	return body
}

func localizedConfigValue(value, defaultValue, lang, messageKey string) string {
	if value == "" || value == defaultValue {
		return i18n.Translate(lang, messageKey)
	}
	return value
}

func insertAfterSkipLinks(body, content string) string {
	position := 0
	for range 2 {
		start := strings.Index(body[position:], `class="skip-link"`)
		if start < 0 {
			return body
		}
		end := strings.Index(body[position+start:], "</a>")
		if end < 0 {
			return body
		}
		position += start + end + len("</a>")
	}
	return body[:position] + content + body[position:]
}

func copyHeaders(destination, source http.Header) {
	for name := range destination {
		destination.Del(name)
	}
	for name, values := range source {
		for _, value := range values {
			destination.Add(name, value)
		}
	}
}
