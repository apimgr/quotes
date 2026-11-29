package server

import (
	"strings"

	"github.com/apimgr/quotes/src/common/i18n"
)

func pageContainerWidth(path string) string {
	switch path {
	case "/server/contact", "/server/preferences/sync":
		return "sm"
	case "/server/preferences/tokens", "/server/help/mcp", "/server/security/thanks", "/server/docs/swagger", "/server/docs/graphql":
		return "lg"
	default:
		return "md"
	}
}

func pageLeadFor(lang, path string) string {
	if strings.HasPrefix(path, "/server/security/report/") {
		return ""
	}
	key := "page.lead.default"
	switch path {
	case "/":
		key = "page.lead.home"
	case "/random":
		key = "page.lead.random"
	case "/quotes/1":
		key = "page.lead.quote"
	case "/server/help":
		key = "page.lead.help"
	case "/server/help/mcp":
		key = "page.lead.mcp"
	case "/server/preferences":
		key = "page.lead.preferences"
	case "/server/preferences/tokens":
		key = "page.lead.owner_tokens"
	case "/server/preferences/sync":
		key = "page.lead.sync"
	case "/server/contact":
		key = "page.lead.contact"
	case "/server/healthz":
		key = "page.lead.health"
	case "/server/about":
		key = "page.lead.about"
	case "/server/privacy":
		key = "page.lead.privacy"
	case "/server/terms":
		key = "page.lead.terms"
	case "/server/dpo":
		key = "page.lead.dpo"
	case "/server/security":
		key = "page.lead.security"
	case "/server/security/policy":
		key = "page.lead.security_policy"
	case "/server/security/thanks":
		key = "page.lead.security_thanks"
	case "/server/docs/swagger":
		key = "page.lead.swagger"
	case "/server/docs/graphql":
		key = "page.lead.graphql"
	}
	return i18n.Translate(lang, key)
}

func publicPageTitle(lang, path string) string {
	if strings.HasPrefix(path, "/server/security/report/") {
		return i18n.Translate(lang, "security_page.status_page_title")
	}
	key := "page.title.default"
	switch path {
	case "/":
		key = "page.title.home"
	case "/random":
		key = "page.title.random"
	case "/quotes/1":
		key = "page.title.quote"
	case "/server/about":
		key = "page.title.about"
	case "/server/privacy":
		key = "page.title.privacy"
	case "/server/terms":
		key = "page.title.terms"
	case "/server/dpo":
		key = "page.title.dpo"
	case "/server/security":
		key = "page.title.security"
	case "/server/security/policy":
		key = "page.title.security_policy"
	case "/server/security/thanks":
		key = "page.title.security_thanks"
	case "/server/help":
		key = "page.title.help"
	case "/server/help/mcp":
		key = "page.title.mcp"
	case "/server/preferences":
		key = "page.title.preferences"
	case "/server/preferences/tokens":
		key = "page.title.owner_tokens"
	case "/server/preferences/sync":
		key = "page.title.sync"
	case "/server/healthz":
		key = "page.title.health"
	case "/server/docs/swagger":
		key = "page.title.swagger"
	case "/server/docs/graphql":
		key = "page.title.graphql"
	case "/server/contact":
		key = "page.title.contact"
	case "/debug/components":
		key = "page.title.components"
	}
	return i18n.Translate(lang, key)
}
