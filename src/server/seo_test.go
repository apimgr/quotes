package server

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/config"
)

func TestRobotsAndSitemapStayConsistent(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	previous := config.Get().WebRobots
	config.Get().WebRobots = config.WebRobotsConfig{Allow: []string{"/", "/api"}, Deny: []string{"/server/security/thanks"}}
	t.Cleanup(func() { config.Get().WebRobots = previous })

	robotsResponse := httptest.NewRecorder()
	robotsHandler(robotsResponse, httptest.NewRequest(http.MethodGet, "http://quotes.example/robots.txt", nil))
	robots := robotsResponse.Body.String()
	if robotsResponse.Code != http.StatusOK || !strings.Contains(robots, "Sitemap: http://quotes.example/sitemap.xml") {
		t.Fatalf("robots response: status=%d body=%q", robotsResponse.Code, robots)
	}
	if strings.Contains(robots, "Disallow: /server/contact") {
		t.Fatalf("robots advertises the contact form: %q", robots)
	}

	sitemapResponse := httptest.NewRecorder()
	sitemapHandler(nil)(sitemapResponse, httptest.NewRequest(http.MethodGet, "http://quotes.example/sitemap.xml", nil))
	if sitemapResponse.Code != http.StatusOK {
		t.Fatalf("sitemap status=%d body=%s", sitemapResponse.Code, sitemapResponse.Body.String())
	}
	var sitemap sitemapURLSet
	if err := xml.Unmarshal(sitemapResponse.Body.Bytes(), &sitemap); err != nil {
		t.Fatalf("decode sitemap: %v", err)
	}
	var contents strings.Builder
	for _, page := range sitemap.URLs {
		contents.WriteString(page.Location)
		contents.WriteByte('\n')
	}
	got := contents.String()
	if !strings.Contains(got, "http://quotes.example/") {
		t.Errorf("sitemap lacks absolute homepage URL: %q", got)
	}
	for _, excluded := range []string{"/api/", "/server/contact", "/server/security/thanks"} {
		if strings.Contains(got, excluded) {
			t.Errorf("sitemap includes excluded URL %q", excluded)
		}
	}
}

func TestRobotsRequiresTrustedOrigin(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://quotes.example/robots.txt", nil)
	request.Host = "invalid host"
	robotsHandler(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("robots status=%d, want %d", response.Code, http.StatusBadRequest)
	}
}

func TestSitemapUsesIndexForConfiguredChunkLimit(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	previous := config.Get().Web.Sitemap
	config.Get().Web.Sitemap = config.SitemapConfig{MaxURLs: 2}
	t.Cleanup(func() { config.Get().Web.Sitemap = previous })

	indexResponse := httptest.NewRecorder()
	indexRequest := httptest.NewRequest(http.MethodGet, "https://quotes.example/sitemap.xml", nil)
	sitemapHandler(nil)(indexResponse, indexRequest)
	var index sitemapIndex
	if err := xml.Unmarshal(indexResponse.Body.Bytes(), &index); err != nil {
		t.Fatalf("decode sitemap index: %v", err)
	}
	if len(index.Entries) < 2 || !strings.HasPrefix(index.Entries[0].Location, "https://quotes.example/sitemap-1.xml") {
		t.Fatalf("sitemap index did not reference chunk URLs: %#v", index.Entries)
	}

	chunkRequest := httptest.NewRequest(http.MethodGet, "https://quotes.example/sitemap-1.xml", nil)
	chunkRequest.SetPathValue("part", "1")
	chunkResponse := httptest.NewRecorder()
	sitemapHandler(nil)(chunkResponse, chunkRequest)
	var chunk sitemapURLSet
	if err := xml.Unmarshal(chunkResponse.Body.Bytes(), &chunk); err != nil {
		t.Fatalf("decode sitemap chunk: %v", err)
	}
	if len(chunk.URLs) != 2 || chunk.URLs[0].LastModified == "" || chunk.URLs[0].ChangeFreq == "" {
		t.Fatalf("sitemap chunk does not follow protocol limit/metadata: %#v", chunk.URLs)
	}
}
