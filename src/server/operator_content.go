package server

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/paths"
	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const operatorContentMaxBytes = 256 * 1024

var (
	operatorContentWarnings sync.Map
	operatorVariablePattern = regexp.MustCompile(`\{(current_year|project_name|project_org|project_version|build_datetime|onion_address|i2p_address)\}`)
)

type operatorRuntimeVariables struct {
	ProjectVersion string
	BuildDatetime  string
	OnionAddress   string
	I2PAddress     string
}

type operatorRuntimeVariablesContextKey struct{}

func withOperatorRuntimeVariables(r *http.Request, values operatorRuntimeVariables) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), operatorRuntimeVariablesContextKey{}, values))
}

// operatorHTML returns localized and sanitized operator content for a branding page.
func operatorHTML(r *http.Request, name string) template.HTML {
	entry, ok := operatorPageContent(config.Get(), name)
	if !ok {
		return ""
	}
	key := "server.branding.content." + name
	body, found := localizedOperatorBody(entry.Body, languageFor(r))
	if !found || strings.TrimSpace(body) == "" {
		return ""
	}
	if len([]byte(body)) > operatorContentMaxBytes {
		warnInvalidOperatorContent(key, "body exceeds 256 KiB")
		return ""
	}
	body = replaceOperatorVariables(body, operatorVariablesForRequest(r))
	format := strings.ToLower(strings.TrimSpace(entry.Format))
	if format == "" {
		format = "md"
	}
	if (name == "header" || name == "footer") && format != "html" {
		warnInvalidOperatorContent(key, "header and footer require html format")
		return ""
	}
	var rendered string
	switch format {
	case "md":
		var output bytes.Buffer
		if err := goldmark.Convert([]byte(body), &output); err != nil {
			warnInvalidOperatorContent(key, "markdown rendering failed")
			return ""
		}
		rendered = downgradeMarkdownH1(output.String())
	case "html":
		rendered = body
	case "txt":
		rendered = plainTextOperatorHTML(body)
	default:
		warnInvalidOperatorContent(key, "unknown format "+fmt.Sprintf("%q", format))
		return ""
	}
	policy := operatorContentPolicy(name)
	sanitized := policy.Sanitize(rendered)
	if sanitized != rendered {
		warnSanitizedOperatorContent(key)
	}
	sanitized = removeContactLinks(sanitized)
	sanitized = addUGCLinkRelations(sanitized)
	if sanitized != rendered {
		warnSanitizedOperatorContent(key)
	}
	if strings.TrimSpace(sanitized) == "" {
		return ""
	}
	return template.HTML(sanitized)
}

func operatorPageContent(cfg *config.Config, name string) (config.PageContentConfig, bool) {
	if cfg == nil {
		return config.PageContentConfig{}, false
	}
	var entry *config.PageContentConfig
	switch name {
	case "header":
		entry = cfg.Server.Branding.Content.Header
	case "about":
		entry = cfg.Server.Branding.Content.About
	case "privacy":
		entry = cfg.Server.Branding.Content.Privacy
	case "terms":
		entry = cfg.Server.Branding.Content.Terms
	case "footer":
		entry = cfg.Server.Branding.Content.Footer
	default:
		return config.PageContentConfig{}, false
	}
	if entry == nil {
		return config.PageContentConfig{}, false
	}
	return *entry, true
}

func operatorPageSource(r *http.Request, name string) (string, string, bool) {
	entry, ok := operatorPageContent(config.Get(), name)
	if !ok {
		return "", "", false
	}
	key := "server.branding.content." + name
	body, found := localizedOperatorBody(entry.Body, languageFor(r))
	if !found || strings.TrimSpace(body) == "" {
		return "", "", false
	}
	if len([]byte(body)) > operatorContentMaxBytes {
		warnInvalidOperatorContent(key, "body exceeds 256 KiB")
		return "", "", false
	}
	format := strings.ToLower(strings.TrimSpace(entry.Format))
	if format == "" {
		format = "md"
	}
	if (name == "header" || name == "footer") && format != "html" {
		warnInvalidOperatorContent(key, "header and footer require html format")
		return "", "", false
	}
	switch format {
	case "md":
		return replaceOperatorVariables(body, operatorVariablesForRequest(r)), "markdown", true
	case "html":
		return replaceOperatorVariables(body, operatorVariablesForRequest(r)), "html", true
	case "txt":
		return replaceOperatorVariables(body, operatorVariablesForRequest(r)), "text", true
	default:
		warnInvalidOperatorContent(key, "unknown format "+fmt.Sprintf("%q", format))
		return "", "", false
	}
}

func renderSafePageMarkdown(source, key string) template.HTML {
	if len([]byte(source)) > operatorContentMaxBytes {
		warnInvalidOperatorContent(key, "body exceeds 256 KiB")
		return ""
	}
	var output bytes.Buffer
	if err := goldmark.Convert([]byte(source), &output); err != nil {
		warnInvalidOperatorContent(key, "markdown rendering failed")
		return ""
	}
	markup := downgradeMarkdownH1(output.String())
	policy := operatorContentPolicy("about")
	sanitized := policy.Sanitize(markup)
	if sanitized != markup {
		warnSanitizedOperatorContent(key)
	}
	sanitized = removeContactLinks(sanitized)
	sanitized = addUGCLinkRelations(sanitized)
	return template.HTML(sanitized)
}

func localizedOperatorBody(body config.LocalizedTextConfig, language string) (string, bool) {
	if body.Languages == nil {
		return body.Text, true
	}
	if value, ok := body.Languages[language]; ok {
		return value, true
	}
	if value, ok := body.Languages["default"]; ok {
		return value, true
	}
	return "", false
}

func footerBrandingHTML(r *http.Request) template.HTML {
	entry, configured := operatorPageContent(config.Get(), "footer")
	if !configured {
		return defaultFooterBrandingHTML(r)
	}
	body, found := localizedOperatorBody(entry.Body, languageFor(r))
	if !found {
		return defaultFooterBrandingHTML(r)
	}
	if strings.TrimSpace(body) == "" {
		return ""
	}
	content := operatorHTML(r, "footer")
	if content == "" {
		return defaultFooterBrandingHTML(r)
	}
	return template.HTML(`<footer class="footer">` + string(content) + `</footer>`)
}

func defaultFooterBrandingHTML(r *http.Request) template.HTML {
	values := operatorVariablesForRequest(r)
	lang := languageFor(r)
	var content strings.Builder
	content.WriteString(`<footer class="footer">`)
	if address := values["onion_address"]; address != "" {
		escaped := template.HTMLEscapeString(address)
		content.WriteString(`<p class="footer-onion"><a href="/server/help#tor-access" aria-label="` + template.HTMLEscapeString(i18n.Translate(lang, "footer.tor_support")) + `">🧅</a> <code class="onion-address">` + escaped + `</code> <button type="button" class="copy-btn" data-copy="` + escaped + `" aria-live="polite" aria-label="` + template.HTMLEscapeString(i18n.Translate(lang, "footer.copy_onion_address")) + `">📋</button></p>`)
	}
	if address := values["i2p_address"]; address != "" {
		escaped := template.HTMLEscapeString(address)
		content.WriteString(`<p class="footer-i2p"><a href="/server/help#i2p-access" aria-label="` + template.HTMLEscapeString(i18n.Translate(lang, "footer.i2p_support")) + `">🔗</a> <code class="i2p-address">` + escaped + `</code> <button type="button" class="copy-btn" data-copy="` + escaped + `" aria-live="polite" aria-label="` + template.HTMLEscapeString(i18n.Translate(lang, "footer.copy_i2p_address")) + `">📋</button></p>`)
	}
	content.WriteString(`<p><a href="/server/about">` + template.HTMLEscapeString(i18n.Translate(lang, "nav.about")) + `</a> • <a href="/server/privacy">` + template.HTMLEscapeString(i18n.Translate(lang, "nav.privacy")) + `</a> • <a href="/server/help">` + template.HTMLEscapeString(i18n.Translate(lang, "nav.help")) + `</a> • <a href="/server/preferences">` + template.HTMLEscapeString(i18n.Translate(lang, "nav.preferences")) + `</a> • <a href="/server/preferences#language" lang="` + template.HTMLEscapeString(lang) + `">` + template.HTMLEscapeString(languageName(lang)) + `</a></p>`)
	content.WriteString(`<p><a href="https://github.com/apimgr/quotes" target="_blank" rel="noopener noreferrer">` + template.HTMLEscapeString(i18n.Translate(lang, "footer.made_with")) + `</a> ❤️ • <span>` + template.HTMLEscapeString(values["project_version"]) + `</span></p>`)
	lastUpdate := i18n.Format(lang, "footer.last_update", map[string]string{"datetime": values["build_datetime"]})
	content.WriteString(`<p><a href="/server/healthz">` + template.HTMLEscapeString(lastUpdate) + `</a></p></footer>`)
	return template.HTML(content.String())
}

func operatorContentPolicy(name string) *bluemonday.Policy {
	policy := bluemonday.NewPolicy()
	policy.AllowElements("p", "br", "span", "div", "strong", "b", "em", "i", "u", "s", "small")
	policy.AllowElements("h2", "h3", "h4", "h5", "h6", "ul", "ol", "li")
	policy.AllowElements("a", "img")
	policy.AllowAttrs("href", "title", "target", "rel").OnElements("a")
	policy.AllowAttrs("src", "alt", "title", "width", "height").OnElements("img")
	policy.AllowAttrs("class", "id").Globally()
	policy.AllowURLSchemes("https")
	policy.AllowRelativeURLs(true)
	policy.RequireNoReferrerOnLinks(true)
	policy.RequireNoFollowOnLinks(true)
	if name != "header" && name != "footer" {
		policy.AllowElements("table", "thead", "tbody", "tr", "th", "td", "pre", "code", "blockquote", "hr", "dl", "dt", "dd", "sup", "sub")
		policy.AllowAttrs("scope").OnElements("th")
		policy.AllowAttrs("start", "reversed").OnElements("ol")
	}
	return policy
}

func plainTextOperatorHTML(body string) string {
	paragraphs := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n\n")
	var output strings.Builder
	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" {
			continue
		}
		output.WriteString("<p>")
		output.WriteString(template.HTMLEscapeString(paragraph))
		output.WriteString("</p>")
	}
	return output.String()
}

func removeContactLinks(markup string) string {
	return transformOperatorFragment(markup, func(node *html.Node) {
		if node.Type != html.ElementNode || node.Data != "a" {
			return
		}
		for index := range node.Attr {
			if node.Attr[index].Key == "href" && isContactLink(node.Attr[index].Val) {
				node.Attr = append(node.Attr[:index], node.Attr[index+1:]...)
				break
			}
		}
	})
}

func addUGCLinkRelations(markup string) string {
	return transformOperatorFragment(markup, func(node *html.Node) {
		if node.Type != html.ElementNode || node.Data != "a" {
			return
		}
		absolute := false
		for _, attribute := range node.Attr {
			if attribute.Key != "href" {
				continue
			}
			parsed, err := url.Parse(attribute.Val)
			absolute = err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
			break
		}
		if !absolute {
			return
		}
		for index := range node.Attr {
			if node.Attr[index].Key == "rel" {
				node.Attr[index].Val = addRelationTokens(node.Attr[index].Val, "noopener", "noreferrer", "nofollow", "ugc")
				return
			}
		}
		node.Attr = append(node.Attr, html.Attribute{Key: "rel", Val: "noopener noreferrer nofollow ugc"})
	})
}

func addRelationTokens(value string, tokens ...string) string {
	seen := make(map[string]bool)
	result := make([]string, 0, len(tokens))
	for _, token := range append(strings.Fields(value), tokens...) {
		token = strings.ToLower(token)
		if !seen[token] {
			seen[token] = true
			result = append(result, token)
		}
	}
	return strings.Join(result, " ")
}

func downgradeMarkdownH1(markup string) string {
	return transformOperatorFragment(markup, func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "h1" {
			node.Data = "h2"
			node.DataAtom = atom.H2
		}
	})
}

func transformOperatorFragment(markup string, transform func(*html.Node)) string {
	root, err := html.Parse(strings.NewReader("<div>" + markup + "</div>"))
	if err != nil {
		return ""
	}
	var visit func(*html.Node)
	visit = func(node *html.Node) {
		transform(node)
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(root)
	var output bytes.Buffer
	for node := root.FirstChild; node != nil; node = node.NextSibling {
		if node.Type == html.ElementNode && node.Data == "html" {
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				if child.Type == html.ElementNode && child.Data == "body" {
					for content := child.FirstChild; content != nil; content = content.NextSibling {
						if content.Type == html.ElementNode && content.Data == "div" {
							for inner := content.FirstChild; inner != nil; inner = inner.NextSibling {
								_ = html.Render(&output, inner)
							}
						}
					}
				}
			}
		}
	}
	return output.String()
}

func isContactLink(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	path := strings.ToLower(parsed.Path)
	return path == "/server/contact" || strings.HasPrefix(path, "/server/contact/")
}

func operatorVariablesForRequest(r *http.Request) map[string]string {
	runtimeValues, _ := r.Context().Value(operatorRuntimeVariablesContextKey{}).(operatorRuntimeVariables)
	projectVersion := runtimeValues.ProjectVersion
	if projectVersion == "" {
		projectVersion = currentBuildStamp(r)
	}
	buildDatetime := formatOperatorBuildDatetime(r, runtimeValues.BuildDatetime)
	if buildDatetime == "" {
		buildDatetime = "N/A"
	}
	return map[string]string{
		"current_year":    fmt.Sprintf("%d", time.Now().UTC().Year()),
		"project_name":    paths.ProjectName,
		"project_org":     paths.OrgName,
		"project_version": projectVersion,
		"build_datetime":  buildDatetime,
		"onion_address":   runtimeValues.OnionAddress,
		"i2p_address":     runtimeValues.I2PAddress,
	}
}

func formatOperatorBuildDatetime(r *http.Request, value string) string {
	if strings.TrimSpace(value) == "" || strings.EqualFold(strings.TrimSpace(value), "n/a") {
		return ""
	}
	for _, layout := range []string{time.RFC3339, time.RFC3339Nano, "January 02, 2006 at 15:04:05 MST"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return i18n.FormatTime(r, parsed, languageFor(r))
		}
	}
	return ""
}

func replaceOperatorVariables(body string, values map[string]string) string {
	return operatorVariablePattern.ReplaceAllStringFunc(body, func(match string) string {
		name := match[1 : len(match)-1]
		return values[name]
	})
}

func warnInvalidOperatorContent(key, reason string) {
	warningKey := key + ":invalid"
	if _, loaded := operatorContentWarnings.LoadOrStore(warningKey, struct{}{}); !loaded {
		log.Printf("WARN invalid %s; using built-in page content: %s", key, reason)
	}
}

func warnSanitizedOperatorContent(key string) {
	warningKey := key + ":sanitized"
	if _, loaded := operatorContentWarnings.LoadOrStore(warningKey, struct{}{}); !loaded {
		log.Printf("WARN %s was sanitized; disallowed content was removed", key)
	}
}
