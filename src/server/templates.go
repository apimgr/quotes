package server

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"net/url"
	"path"
	"strconv"
	"strings"

	commonformat "github.com/apimgr/quotes/src/common/format"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/common/theme"
	"github.com/apimgr/quotes/src/config"
)

//go:embed template
var pageTemplateFS embed.FS

func assetURL(path, stamp string) string {
	if !strings.HasPrefix(path, "/static/") || strings.ContainsAny(path, "?#") || stamp == "" {
		return ""
	}
	if path == "/static/css/runtime.css" {
		settings := config.Get().Server.Notifications.WebUI
		input := strings.Join([]string{settings.Position, strconv.Itoa(settings.Duration), strconv.Itoa(settings.WarningDuration)}, ":")
		hash := sha256.Sum256([]byte(input))
		stamp += "-" + hex.EncodeToString(hash[:8])
	}
	return path + "?v=" + url.QueryEscape(stamp)
}

func themeColor(value string) string {
	if value == "light" {
		return theme.ThemePaletteLight.Background
	}
	return theme.ThemePaletteDark.Background
}

func newPageTemplate(_ string, templatePath string, functions template.FuncMap) *template.Template {
	name := path.Base(templatePath)
	page := template.New(name).Funcs(template.FuncMap{
		"tf":            translateFormat,
		"tp":            i18n.TranslatePlural,
		"toastDuration": func() int { return max(0, config.Get().Server.Notifications.WebUI.Duration) },
		"toastWarningDuration": func() int {
			return max(0, config.Get().Server.Notifications.WebUI.WarningDuration)
		},
	}).Funcs(functions)
	page = template.Must(page.ParseFS(pageTemplateFS,
		"template/layout/public.tmpl",
		"template/partial/head.tmpl",
		"template/partial/scripts.tmpl",
		"template/partial/public/header.tmpl",
		"template/partial/public/nav.tmpl",
		"template/partial/public/footer.tmpl",
		"template/partial/content_page.tmpl",
		templatePath,
	))
	return template.Must(page.Parse(`{{template "public.tmpl" .}}`))
}

func translateFormat(lang, key string, pairs ...interface{}) string {
	values := make(map[string]string, len(pairs)/2)
	for index := 0; index+1 < len(pairs); index += 2 {
		values[fmt.Sprint(pairs[index])] = fmt.Sprint(pairs[index+1])
	}
	return i18n.TranslateFormat(lang, key, values)
}

func newFragmentTemplate(templatePath string, functions template.FuncMap) *template.Template {
	return template.Must(template.New(path.Base(templatePath)).Funcs(functions).ParseFS(pageTemplateFS, templatePath))
}

var homeTemplate = newPageTemplate("home", "template/page/home.tmpl", template.FuncMap{
	"inc":        func(value int) int { return value + 1 },
	"dec":        func(value int) int { return value - 1 },
	"urlquery":   func(value string) string { return template.URLQueryEscaper(value) },
	"nextTheme":  nextTheme,
	"t":          i18n.Translate,
	"asset":      assetURL,
	"themeColor": themeColor,
})

var pageTemplate = newPageTemplate("page", "template/page/content.tmpl", template.FuncMap{
	"theme": func(value interface{}) string {
		if text, ok := value.(string); ok && (text == "light" || text == "dark" || text == "auto") {
			return text
		}
		return "auto"
	},
	"nextTheme":  nextTheme,
	"t":          i18n.Translate,
	"asset":      assetURL,
	"themeColor": themeColor,
})

func newContentPageTemplate(templatePath string) *template.Template {
	return newPageTemplate("content-page", templatePath, template.FuncMap{
		"theme": func(value interface{}) string {
			if text, ok := value.(string); ok && (text == "light" || text == "dark" || text == "auto") {
				return text
			}
			return "auto"
		},
		"nextTheme": nextTheme, "t": i18n.Translate, "asset": assetURL, "themeColor": themeColor,
	})
}

var (
	aboutPageTemplate          = newContentPageTemplate("template/page/about.tmpl")
	privacyPageTemplate        = newContentPageTemplate("template/page/privacy.tmpl")
	termsPageTemplate          = newContentPageTemplate("template/page/terms.tmpl")
	dpoPageTemplate            = newContentPageTemplate("template/page/dpo.tmpl")
	securityPageTemplate       = newContentPageTemplate("template/page/security.tmpl")
	securityPolicyPageTemplate = newContentPageTemplate("template/page/security_policy.tmpl")
	securityThanksPageTemplate = newContentPageTemplate("template/page/security_thanks.tmpl")
	securityReportPageTemplate = newContentPageTemplate("template/page/security_report.tmpl")
)

func contentTemplateForRoute(route string) *template.Template {
	switch route {
	case "/server/about":
		return aboutPageTemplate
	case "/server/privacy":
		return privacyPageTemplate
	case "/server/terms":
		return termsPageTemplate
	case "/server/dpo":
		return dpoPageTemplate
	case "/server/security":
		return securityPageTemplate
	case "/server/security/policy":
		return securityPolicyPageTemplate
	case "/server/security/thanks":
		return securityThanksPageTemplate
	default:
		if strings.HasPrefix(route, "/server/security/report/") {
			return securityReportPageTemplate
		}
		return pageTemplate
	}
}

var preferencesTemplate = newPageTemplate("preferences", "template/page/preferences.tmpl", template.FuncMap{
	"t": i18n.Translate, "asset": assetURL, "themeColor": themeColor, "nextTheme": nextTheme,
})

var quoteTemplate = newPageTemplate("quote", "template/page/quote.tmpl", template.FuncMap{
	"urlquery":   func(value string) string { return template.URLQueryEscaper(value) },
	"nextTheme":  nextTheme,
	"t":          i18n.Translate,
	"asset":      assetURL,
	"themeColor": themeColor,
})

var healthTemplate = newPageTemplate("health", "template/page/healthz.tmpl", template.FuncMap{
	"nextTheme": nextTheme, "t": i18n.Translate, "healthClass": healthClass,
	"formatCount": commonformat.Count, "formatCountInt": func(lang string, value int) string { return commonformat.Count(int64(value), lang) },
	"formatBuildDate": func(value, lang string) string { return formatBuildDate(value, lang) }, "asset": assetURL, "themeColor": themeColor,
})

var swaggerTemplate = newPageTemplate("swagger", "template/page/swagger.tmpl", template.FuncMap{
	"t": i18n.Translate, "nextTheme": nextTheme, "asset": assetURL, "themeColor": themeColor,
})

var graphQLTemplate = newPageTemplate("graphql-docs", "template/page/graphql.tmpl", template.FuncMap{
	"t": i18n.Translate, "nextTheme": nextTheme, "asset": assetURL, "themeColor": themeColor,
})

var contactTemplate = newPageTemplate("contact", "template/page/contact.tmpl", template.FuncMap{
	"robots":    func() string { return "noindex,nofollow" },
	"nextTheme": nextTheme, "asset": assetURL, "themeColor": themeColor, "t": i18n.Translate,
})

var tokensTemplate = newPageTemplate("tokens", "template/page/tokens.tmpl", template.FuncMap{
	"nextTheme": nextTheme,
	"t":         func(lang, key string) string { return i18n.Translate(lang, key) },
	"asset":     assetURL, "themeColor": themeColor,
})

var syncTemplate = newPageTemplate("preference-sync", "template/page/preference_sync.tmpl", template.FuncMap{
	"nextTheme": nextTheme, "t": i18n.Translate, "asset": assetURL, "themeColor": themeColor,
})

var helpHubTemplate = newPageTemplate("help-hub", "template/page/help_hub.tmpl", template.FuncMap{
	"nextTheme": nextTheme, "t": i18n.Translate, "asset": assetURL, "themeColor": themeColor,
})

var helpMCPTemplate = newPageTemplate("help-mcp", "template/page/help_mcp.tmpl", template.FuncMap{
	"nextTheme": nextTheme, "t": i18n.Translate, "asset": assetURL, "themeColor": themeColor,
})

var componentGalleryTemplate = template.Must(template.New("components").Funcs(template.FuncMap{
	"t": i18n.Translate, "asset": assetURL, "themeColor": themeColor, "nextTheme": nextTheme,
	"tf": translateFormat, "tp": i18n.TranslatePlural,
	"toastDuration": func() int { return max(0, config.Get().Server.Notifications.WebUI.Duration) },
	"toastWarningDuration": func() int {
		return max(0, config.Get().Server.Notifications.WebUI.WarningDuration)
	},
}).ParseFS(pageTemplateFS,
	"template/layout/public.tmpl",
	"template/partial/head.tmpl",
	"template/partial/scripts.tmpl",
	"template/partial/public/header.tmpl",
	"template/partial/public/nav.tmpl",
	"template/partial/public/footer.tmpl",
	"template/page/components.tmpl",
))

var consentBannerTemplate = newFragmentTemplate("template/partial/consent_banner.tmpl", template.FuncMap{
	"t": i18n.Translate,
})

var consentRequiredTemplate = newFragmentTemplate("template/partial/consent_required.tmpl", template.FuncMap{
	"t": i18n.Translate,
})

var errorPageTemplate = template.Must(template.New("error.tmpl").Funcs(template.FuncMap{
	"t": i18n.Translate, "asset": assetURL, "themeColor": themeColor, "nextTheme": nextTheme,
	"tf": translateFormat, "tp": i18n.TranslatePlural,
	"toastDuration": func() int { return max(0, config.Get().Server.Notifications.WebUI.Duration) },
	"toastWarningDuration": func() int {
		return max(0, config.Get().Server.Notifications.WebUI.WarningDuration)
	},
}).ParseFS(pageTemplateFS,
	"template/layout/public.tmpl",
	"template/partial/head.tmpl",
	"template/partial/scripts.tmpl",
	"template/partial/public/header.tmpl",
	"template/partial/public/nav.tmpl",
	"template/partial/public/footer.tmpl",
	"template/page/error.tmpl",
))
