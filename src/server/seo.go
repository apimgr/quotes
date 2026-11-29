package server

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
)

type sitemapURLSet struct {
	XMLName xml.Name      `xml:"urlset"`
	XMLNS   string        `xml:"xmlns,attr"`
	URLs    []sitemapPage `xml:"url"`
}

type sitemapPage struct {
	Location     string  `xml:"loc"`
	LastModified string  `xml:"lastmod"`
	ChangeFreq   string  `xml:"changefreq"`
	Priority     float64 `xml:"priority,omitempty"`
}

type sitemapIndex struct {
	XMLName xml.Name           `xml:"sitemapindex"`
	XMLNS   string             `xml:"xmlns,attr"`
	Entries []sitemapIndexItem `xml:"sitemap"`
}

type sitemapIndexItem struct {
	Location     string `xml:"loc"`
	LastModified string `xml:"lastmod"`
}

func robotsHandler(w http.ResponseWriter, r *http.Request) {
	origin := requestOrigin(r)
	if origin == "" {
		http.Error(w, i18n.Translate(languageFor(r), "errors.api.bad_request"), http.StatusBadRequest)
		return
	}
	robots := config.Get().WebRobots
	allow := robots.Allow
	if len(allow) == 0 {
		allow = []string{"/", "/api"}
	}
	var content strings.Builder
	content.WriteString("User-agent: *\n")
	for _, path := range allow {
		if strings.HasPrefix(path, "/") {
			content.WriteString("Allow: " + path + "\n")
		}
	}
	for _, path := range robots.Deny {
		if strings.HasPrefix(path, "/") {
			content.WriteString("Disallow: " + path + "\n")
		}
	}
	content.WriteString("Sitemap: " + origin + "/sitemap.xml\n")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(content.String()))
}

func sitemapHandler(store *catalog.Catalog) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := requestOrigin(r)
		if origin == "" {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.bad_request"), http.StatusBadRequest)
			return
		}
		paths := []string{
			"/", "/random", "/server/about", "/server/help", "/server/help/mcp",
			"/server/dpo", "/server/security", "/server/security/policy", "/server/security/thanks",
			"/server/privacy", "/server/terms", "/server/docs/swagger", "/server/docs/graphql",
		}
		if store != nil {
			page := 1
			for {
				quotes, total, err := store.List("", "", page, 1000)
				if err != nil {
					writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to build sitemap", nil)
					return
				}
				for _, quote := range quotes {
					paths = append(paths, fmt.Sprintf("/quotes/%d", quote.ID))
				}
				if len(quotes) == 0 || page*1000 >= total {
					break
				}
				page++
			}
		}
		pages := make([]sitemapPage, 0, len(paths))
		seen := make(map[string]struct{}, len(paths))
		registeredPages := registeredHubPagePaths()
		lastModified := time.Now().UTC().Format("2006-01-02")
		for _, path := range paths {
			if _, registered := registeredPages[path]; registered {
				continue
			}
			if !robotsAllows(path) {
				continue
			}
			location := origin + path
			if _, exists := seen[location]; exists {
				continue
			}
			seen[location] = struct{}{}
			priority := 0.8
			changeFreq := "weekly"
			if path == "/" {
				priority = 1.0
			} else if path == "/server/docs/swagger" || path == "/server/docs/graphql" {
				priority = 0.7
			} else if strings.HasPrefix(path, "/quotes/") {
				priority = 0.6
				changeFreq = "monthly"
			} else if path == "/random" {
				changeFreq = "daily"
			}
			pages = append(pages, sitemapPage{Location: location, LastModified: lastModified, ChangeFreq: changeFreq, Priority: priority})
		}
		maxURLs := config.Get().Web.Sitemap.MaxURLs
		if maxURLs <= 0 || maxURLs > 50000 {
			maxURLs = 50000
		}
		part := 0
		if r.PathValue("part") != "" {
			part, _ = strconv.Atoi(r.PathValue("part"))
			if part < 1 || (part-1)*maxURLs >= len(pages) {
				http.Error(w, i18n.Translate(languageFor(r), "errors.api.not_found"), http.StatusNotFound)
				return
			}
		}
		if part == 0 && len(pages) > maxURLs {
			entries := make([]sitemapIndexItem, 0, (len(pages)+maxURLs-1)/maxURLs)
			for start := 0; start < len(pages); start += maxURLs {
				pageNumber := start/maxURLs + 1
				entries = append(entries, sitemapIndexItem{Location: fmt.Sprintf("%s/sitemap-%d.xml", origin, pageNumber), LastModified: lastModified})
			}
			writeSitemapXML(w, r, sitemapIndex{XMLNS: "http://www.sitemaps.org/schemas/sitemap/0.9", Entries: entries})
			return
		}
		if part > 0 {
			start := (part - 1) * maxURLs
			end := min(start+maxURLs, len(pages))
			pages = pages[start:end]
		}
		writeSitemapXML(w, r, sitemapURLSet{XMLNS: "http://www.sitemaps.org/schemas/sitemap/0.9", URLs: pages})
	}
}

func writeSitemapXML(w http.ResponseWriter, r *http.Request, document interface{}) {
	encoded, err := xml.Marshal(document)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to build sitemap", nil)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append([]byte(xml.Header), encoded...))
}

func robotsAllows(path string) bool {
	robots := config.Get().WebRobots
	allowed := false
	allow := robots.Allow
	if len(allow) == 0 {
		allow = []string{"/", "/api"}
	}
	for _, rule := range allow {
		if robotsPathMatches(path, rule) {
			allowed = true
			break
		}
	}
	if !allowed {
		return false
	}
	for _, rule := range robots.Deny {
		if robotsPathMatches(path, rule) {
			return false
		}
	}
	return true
}

func robotsPathMatches(path, rule string) bool {
	rule = strings.TrimSpace(rule)
	if rule == "" || !strings.HasPrefix(rule, "/") {
		return false
	}
	return rule == "/" || path == rule || strings.HasPrefix(path, strings.TrimSuffix(rule, "/")+"/")
}
