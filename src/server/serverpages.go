package server

import (
	"bytes"
	"html/template"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/mode"
	"github.com/apimgr/quotes/src/overlay"
)

type registeredPage struct {
	Path     string
	TitleKey string
	DescKey  string
	Hub      string
	Order    int
	Enabled  func() bool
}

var csrfFormPattern = regexp.MustCompile(`(?is)(<form\b[^>]*>)(.*?)(</form\s*>)`)
var csrfPostMethodPattern = regexp.MustCompile(`(?i)\bmethod\s*=\s*["']?post\b`)
var csrfFieldPattern = regexp.MustCompile(`(?i)name\s*=\s*["']csrf_token["']`)

var pageRegistry = []registeredPage{
	{Path: "/", TitleKey: "page.title.home"},
	{Path: "/random", TitleKey: "page.title.random"},
	{Path: "/quotes/1", TitleKey: "page.title.quote"},
	{Path: "/server/about", TitleKey: "page.title.about"},
	{Path: "/server/privacy", TitleKey: "page.title.privacy"},
	{Path: "/server/terms", TitleKey: "page.title.terms"},
	{Path: "/server/dpo", TitleKey: "page.title.dpo"},
	{Path: "/server/security", TitleKey: "page.title.security"},
	{Path: "/server/security/policy", TitleKey: "page.title.security_policy"},
	{Path: "/server/security/thanks", TitleKey: "page.title.security_thanks"},
	{Path: "/server/help", TitleKey: "page.title.help"},
	{Path: "/server/help/mcp", TitleKey: "page.title.mcp", DescKey: "page.lead.mcp", Hub: "/server/help", Order: 10},
	{Path: "/server/preferences", TitleKey: "page.title.preferences"},
	{Path: "/server/preferences/tokens", TitleKey: "tokens.title", DescKey: "page.lead.owner_tokens", Hub: "/server/preferences", Order: 10},
	{Path: "/server/preferences/sync", TitleKey: "prefs.sync", DescKey: "page.lead.sync", Hub: "/server/preferences", Order: 20},
	{Path: "/server/healthz", TitleKey: "page.title.health"},
	{Path: "/server/docs/swagger", TitleKey: "page.title.swagger"},
	{Path: "/server/docs/graphql", TitleKey: "page.title.graphql"},
	{Path: "/server/contact", TitleKey: "page.title.contact", Enabled: contactPageEnabled},
	{Path: "/debug/components", TitleKey: "page.title.components", Enabled: mode.IsDebugEnabled},
}

func contactPageEnabled() bool {
	cfg := config.Get().Server
	if strings.TrimSpace(cfg.Contact.Security.Email) != "" || strings.TrimSpace(cfg.FQDN) != "" {
		return true
	}
	from := strings.TrimSpace(cfg.Notifications.Email.From.Email)
	if at := strings.LastIndex(from, "@"); at >= 0 && at+1 < len(from) {
		return true
	}
	hasMailer := strings.TrimSpace(cfg.Notifications.Email.SMTP.Host) != "" && from != ""
	return hasMailer && (strings.TrimSpace(cfg.Contact.Abuse.Email) != "" || strings.TrimSpace(cfg.Contact.General.Email) != "" || strings.TrimSpace(cfg.Contact.DPO.Email) != "")
}

func pagesForHub(hub string) []registeredPage {
	pages := make([]registeredPage, 0)
	for _, page := range pageRegistry {
		if page.Enabled != nil && !page.Enabled() {
			continue
		}
		if page.Hub == hub {
			pages = append(pages, page)
		}
	}
	sort.SliceStable(pages, func(i, j int) bool { return pages[i].Order < pages[j].Order })
	return pages
}

func registeredPagePaths() map[string]struct{} {
	paths := make(map[string]struct{}, len(pageRegistry))
	for _, page := range pageRegistry {
		if page.Enabled == nil || page.Enabled() {
			paths[page.Path] = struct{}{}
		}
	}
	return paths
}

func registeredHubPagePaths() map[string]struct{} {
	paths := make(map[string]struct{})
	for _, page := range pageRegistry {
		if page.Hub != "" && (page.Enabled == nil || page.Enabled()) {
			paths[page.Path] = struct{}{}
		}
	}
	return paths
}

var helpPages = pagesForHub("/server/help")
var preferencePages = pagesForHub("/server/preferences")

func helpHubPage(w http.ResponseWriter, r *http.Request, tor *overlay.TorManager, i2p *overlay.I2PManager) {
	lang := languageFor(r)
	content := localizedHelpContent(lang, config.Get().Server.Pages.Help.Content)
	data := map[string]interface{}{
		"lang": lang, "dir": i18n.Direction(lang), "theme": themeFor(r), "csrf": ensureCSRFCookie(w, r),
		"assetStamp": currentBuildStamp(r), "languageName": languageName(lang), "content": renderSafePageMarkdown(content, "server.pages.help.content"),
		"pages": pagesForHub("/server/help"), "tor": overlay.TorStatus{}, "i2p": overlay.I2PStatus{},
		"title": i18n.Translate(lang, "help.title"), "pageLead": i18n.Translate(lang, "help.lead"), "containerClass": "container-md", "returnTo": r.URL.RequestURI(), "showThemeToggle": true, "currentPath": r.URL.Path,
	}
	if tor != nil {
		data["tor"] = tor.Status()
	}
	if i2p != nil {
		data["i2p"] = i2p.Status()
	}
	writeHTML(w, r, helpHubTemplate, data)
}

func localizedHelpContent(lang, configured string) string {
	defaultContent := config.DefaultConfig().Server.Pages.Help.Content
	if strings.TrimSpace(configured) == "" || strings.TrimSpace(configured) == strings.TrimSpace(defaultContent) {
		return i18n.Translate(lang, "help.default_content")
	}
	return configured
}

func helpMCPPage(w http.ResponseWriter, r *http.Request) {
	lang := languageFor(r)
	project := localizedMCPProjectHelp(lang, config.Get().Server.Pages.Help.MCP)
	origin := requestOrigin(r)
	data := map[string]interface{}{
		"lang": lang, "dir": i18n.Direction(lang), "theme": themeFor(r), "csrf": ensureCSRFCookie(w, r),
		"assetStamp": currentBuildStamp(r), "languageName": languageName(lang), "origin": origin,
		"endpoint": origin + "/api/" + apiVersion + "/server/mcp",
		"aliasAPI": origin + "/api/mcp", "aliasMCP": origin + "/mcp",
		"title": i18n.Translate(lang, "mcp.title"), "pageLead": i18n.Translate(lang, "mcp.lead"), "containerClass": "container-lg", "returnTo": r.URL.RequestURI(), "showThemeToggle": true, "currentPath": r.URL.Path,
		"tools": mcpTools(lang), "project": renderSafePageMarkdown(project, "server.pages.help.mcp"),
	}
	writeHTML(w, r, helpMCPTemplate, data)
}

func componentGalleryPage(w http.ResponseWriter, r *http.Request) {
	data := publicTemplateData(w, r)
	data["title"] = i18n.Translate(languageFor(r), "components.gallery_title")
	data["pageLead"] = i18n.Translate(languageFor(r), "components.page_lead")
	data["containerClass"] = "container-md"
	data["returnTo"] = r.URL.RequestURI()
	data["galleryVariants"] = r.URL.Query().Get("variant") == ""
	switch r.URL.Query().Get("variant") {
	case "dark-ltr":
		data["theme"], data["dir"] = "dark", "ltr"
	case "light-ltr":
		data["theme"], data["dir"] = "light", "ltr"
	case "dark-rtl":
		data["theme"], data["dir"], data["lang"] = "dark", "rtl", "ar"
	case "light-rtl":
		data["theme"], data["dir"], data["lang"] = "light", "rtl", "ar"
	}
	writeHTML(w, r, componentGalleryTemplate, data)
}

func localizedMCPProjectHelp(lang, configured string) string {
	defaultContent := config.DefaultConfig().Server.Pages.Help.MCP
	if strings.TrimSpace(configured) == "" || strings.TrimSpace(configured) == strings.TrimSpace(defaultContent) {
		return i18n.Translate(lang, "mcp.project_default")
	}
	return configured
}

func mcpHelpData(r *http.Request) map[string]interface{} {
	origin := requestOrigin(r)
	lang := languageFor(r)
	project := localizedMCPProjectHelp(lang, config.Get().Server.Pages.Help.MCP)
	registeredTools := mcpTools(lang)
	tools := make([]map[string]string, 0, len(registeredTools))
	for _, tool := range registeredTools {
		name, _ := tool["name"].(string)
		description, _ := tool["description"].(string)
		tools = append(tools, map[string]string{"name": name, "description": description})
	}
	return map[string]interface{}{
		"enabled": true,
		"url":     origin + "/api/v1/server/mcp",
		"aliases": []string{origin + "/api/mcp", origin + "/mcp"},
		"auth":    map[string]string{"scheme": "Bearer"},
		"tools":   tools,
		"project": project,
	}
}

func publicTemplateData(w http.ResponseWriter, r *http.Request) map[string]interface{} {
	lang := languageFor(r)
	return map[string]interface{}{
		"lang": lang, "dir": i18n.Direction(lang), "theme": themeFor(r),
		"csrf": ensureCSRFCookie(w, r), "assetStamp": currentBuildStamp(r),
		"languageName": languageName(lang), "title": publicPageTitle(lang, r.URL.Path), "pageLead": pageLeadFor(lang, r.URL.Path), "containerClass": "container-" + pageContainerWidth(r.URL.Path), "showThemeToggle": true,
		"returnTo": r.URL.RequestURI(), "currentPath": r.URL.Path,
	}
}

func writeHTML(w http.ResponseWriter, r *http.Request, page *template.Template, data interface{}) {
	writeHTMLStatus(w, r, page, data, http.StatusOK)
}

func writeHTMLStatus(w http.ResponseWriter, r *http.Request, page *template.Template, data interface{}, status int) {
	var body bytes.Buffer
	if err := page.ExecuteTemplate(&body, "public.tmpl", data); err != nil {
		renderPageFailure(w, r, err)
		return
	}
	bodyBytes := injectCSRFTokenFields(body.Bytes(), ensureCSRFCookie(w, r))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(addCSPNonce(bodyBytes, cspNonceFromRequest(r)))
}

func injectCSRFTokenFields(body []byte, token string) []byte {
	if token == "" {
		return body
	}
	return csrfFormPattern.ReplaceAllFunc(body, func(form []byte) []byte {
		parts := csrfFormPattern.FindSubmatch(form)
		if len(parts) != 4 || !csrfPostMethodPattern.Match(parts[1]) || csrfFieldPattern.Match(parts[2]) {
			return form
		}
		field := `<input type="hidden" name="csrf_token" value="` + template.HTMLEscapeString(token) + `">`
		result := make([]byte, 0, len(form)+len(field))
		result = append(result, parts[1]...)
		result = append(result, field...)
		result = append(result, parts[2]...)
		result = append(result, parts[3]...)
		return result
	})
}
