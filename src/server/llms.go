package server

import (
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/paths"
)

const maxLLMSOverrideBytes = 64 << 10

// llmsHandler serves the required AI discovery document, allowing an operator
// override only at the documented data directory path for this same entry.
func llmsHandler(store *catalog.Catalog, apiVersion string, registries ...*RouteRegistry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if override, ok := readLLMSOverride(); ok {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write(override)
			return
		}
		origin := requestOrigin(r)
		if origin == "" {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.bad_request"), http.StatusBadRequest)
			return
		}
		if apiVersion == "" {
			apiVersion = "v1"
		}
		cfg := config.Get()
		projectName := strings.TrimSpace(cfg.Server.Branding.Title)
		if projectName == "" {
			projectName = i18n.Translate(languageFor(r), "llms.project_name")
		}
		description := strings.TrimSpace(cfg.Server.Branding.Description)
		if description == "" {
			description = i18n.Translate(languageFor(r), "llms.project_description")
		}
		var body strings.Builder
		fmt.Fprintf(&body, "# %s\n> %s\n\n", plainTextLine(projectName), plainTextLine(description))
		body.WriteString("## " + i18n.Translate(languageFor(r), "llms.section.api") + "\n")
		fmt.Fprintf(&body, "%s\n", i18n.Format(languageFor(r), "llms.base_url", map[string]string{"url": origin + "/api/" + apiVersion}))
		body.WriteString(i18n.Format(languageFor(r), "llms.authentication", map[string]string{"token_url": origin + "/api/" + apiVersion + "/server/preferences/tokens/primary", "preferences_url": origin + "/server/preferences/tokens"}) + "\n")
		requestsPerMinute := cfg.Server.RateLimit.Read.Requests
		windowSeconds := cfg.Server.RateLimit.Read.Window
		if requestsPerMinute <= 0 {
			requestsPerMinute = 120
		}
		if windowSeconds > 0 && windowSeconds != 60 {
			requestsPerMinute = (requestsPerMinute*60 + windowSeconds - 1) / windowSeconds
		}
		fmt.Fprintf(&body, "%s\n", i18n.Format(languageFor(r), "llms.rate_limit", map[string]string{"count": fmt.Sprint(requestsPerMinute)}))
		fmt.Fprintf(&body, "%s\n\n", i18n.Format(languageFor(r), "llms.mcp_endpoint", map[string]string{"url": origin + "/mcp"}))
		body.WriteString("## " + i18n.Translate(languageFor(r), "llms.section.endpoints") + "\n")
		if cfg.Web.LLMS.IncludeEndpoints && len(registries) > 0 && registries[0] != nil {
			for _, route := range registries[0].Routes() {
				if !route.Mounted || !route.Listed || route.Internal || route.Method == "" {
					continue
				}
				path := strings.ReplaceAll(route.Path, "/api/"+apiVersion, "/api/{version}")
				fmt.Fprintf(&body, "- %s %s - %s\n", route.Method, path, plainTextLine(i18n.Translate(languageFor(r), routeSummaryKey(route.Method, route.Path))))
			}
		}
		body.WriteString("\n## " + i18n.Translate(languageFor(r), "llms.section.capabilities") + "\n")
		fmt.Fprintf(&body, "- %s\n", i18n.Translate(languageFor(r), "llms.capability.read_only"))
		fmt.Fprintf(&body, "- %s\n", i18n.Translate(languageFor(r), "llms.capability.protocols"))
		fmt.Fprintf(&body, "- %s\n", i18n.Translate(languageFor(r), "llms.capability.mcp"))
		if store != nil {
			categories := store.Categories()
			for _, category := range catalog.Names() {
				if categories[category] > 0 {
					fmt.Fprintf(&body, "- %s\n", i18n.Format(languageFor(r), "llms.capability.category", map[string]string{"category": i18n.Translate(languageFor(r), "category."+category)}))
				}
			}
		}
		body.WriteString("\n## " + i18n.Translate(languageFor(r), "llms.section.contact") + "\n")
		if email := strings.TrimSpace(cfg.Server.Contact.General.Email); email != "" {
			fmt.Fprintf(&body, "%s\n", i18n.Format(languageFor(r), "llms.contact.api", map[string]string{"url": "mailto:" + plainTextLine(email)}))
		} else {
			body.WriteString(i18n.Translate(languageFor(r), "llms.contact.api_unconfigured") + "\n")
		}
		if email := strings.TrimSpace(cfg.Server.Contact.Security.Email); email != "" {
			fmt.Fprintf(&body, "%s\n", i18n.Format(languageFor(r), "llms.contact.security", map[string]string{"url": "mailto:" + plainTextLine(email)}))
		} else {
			fmt.Fprintf(&body, "%s\n", i18n.Format(languageFor(r), "llms.contact.security", map[string]string{"url": origin + "/server/security"}))
		}
		if cfg.Web.LLMS.IncludeSchemas {
			body.WriteString("\n## " + i18n.Translate(languageFor(r), "llms.section.schemas") + "\n")
			for _, key := range []string{"quote", "category", "paginated_quotes", "error"} {
				fmt.Fprintf(&body, "- %s\n", i18n.Translate(languageFor(r), "llms.schema."+key))
			}
		}
		for index, section := range cfg.Web.LLMS.CustomSections {
			if index >= 10 {
				log.Printf("WARN ignored web.llms.custom_sections entries beyond the 10-section limit")
				break
			}
			title := strings.TrimSpace(section.Title)
			if utf8.RuneCountInString(title) < 1 || utf8.RuneCountInString(title) > 80 || len(section.Content) > 4096 {
				log.Printf("WARN skipped invalid web.llms.custom_sections entry")
				continue
			}
			fmt.Fprintf(&body, "\n## %s\n%s\n", plainTextLine(title), safeLLMSMarkdown(section.Content))
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(body.String()))
	}
}

var llmsLinkPattern = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]+)\)`)

func safeLLMSMarkdown(content string) string {
	content = strings.ReplaceAll(content, "<", "&lt;")
	content = strings.ReplaceAll(content, ">", "&gt;")
	return llmsLinkPattern.ReplaceAllStringFunc(content, func(link string) string {
		parts := llmsLinkPattern.FindStringSubmatch(link)
		if len(parts) != 3 {
			return ""
		}
		target := strings.TrimSpace(parts[2])
		parsed, err := url.Parse(target)
		allowed := false
		if err == nil {
			if parsed.IsAbs() {
				allowed = strings.EqualFold(parsed.Scheme, "https")
			} else {
				allowed = target != "" && !strings.HasPrefix(target, "//") && !strings.Contains(target, `\`)
			}
		}
		if !allowed {
			return parts[1]
		}
		return link
	})
}

func readLLMSOverride() ([]byte, bool) {
	path := filepath.Join(paths.GetDirectories().Data, "web", ".well-known", "llms.txt")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > maxLLMSOverrideBytes {
		return nil, false
	}
	content, err := os.ReadFile(path)
	if err != nil || len(content) > maxLLMSOverrideBytes {
		return nil, false
	}
	return content, true
}

func plainTextLine(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.TrimSpace(value)
}
