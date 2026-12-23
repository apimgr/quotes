package server

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/catalog"
)

func TestAtomAndRSSFeedsExposeSameRecentItems(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	store, err := catalog.New(map[string][]byte{
		catalog.CategoryQuotes:      []byte(`[{"id":1,"quote":"one & <two>","author":"A","category":"quotes","source":"original"}]`),
		catalog.CategoryAnime:       []byte(`[{"id":1,"quote":"three","author":"B","category":"anime","source":"original"}]`),
		catalog.CategoryChuckNorris: []byte(`[{"id":1,"quote":"four","author":"C","category":"chucknorris","source":"original"}]`),
		catalog.CategoryDadJokes:    []byte(`[{"id":1,"quote":"five","author":"D","category":"dadjokes","source":"original"}]`),
		catalog.CategoryProgramming: []byte(`[{"id":1,"quote":"six","author":"E","category":"programming","source":"original"}]`),
	})
	if err != nil {
		t.Fatal(err)
	}
	atomResponse := httptest.NewRecorder()
	feedHandler(store, "2026-11-24", false)(atomResponse, httptest.NewRequest(http.MethodGet, "https://quotes.example/feed.xml", nil))
	rssResponse := httptest.NewRecorder()
	feedHandler(store, "2026-11-24", true)(rssResponse, httptest.NewRequest(http.MethodGet, "https://quotes.example/rss.xml", nil))
	if atomResponse.Code != http.StatusOK || rssResponse.Code != http.StatusOK {
		t.Fatalf("feed statuses: Atom=%d RSS=%d", atomResponse.Code, rssResponse.Code)
	}
	var atom atomFeed
	if err := xml.Unmarshal(atomResponse.Body.Bytes(), &atom); err != nil {
		t.Fatalf("decode Atom feed: %v body=%s", err, atomResponse.Body.String())
	}
	var rss rssFeed
	if err := xml.Unmarshal(rssResponse.Body.Bytes(), &rss); err != nil {
		t.Fatalf("decode RSS feed: %v", err)
	}
	if len(atom.Entries) != 5 || len(rss.Channel.Items) != len(atom.Entries) {
		t.Fatalf("feed item counts differ: Atom=%d RSS=%d", len(atom.Entries), len(rss.Channel.Items))
	}
	if !strings.Contains(atomResponse.Body.String(), "one &amp; &lt;two&gt;") || atomResponse.Header().Get("Cache-Control") != "public, max-age=300" || atomResponse.Header().Get("Last-Modified") == "" {
		t.Fatalf("Atom XML escaping/cache headers incorrect: headers=%v body=%s", atomResponse.Header(), atomResponse.Body.String())
	}
	if rss.Channel.Items[0].GUID != atom.Entries[0].ID {
		t.Fatalf("feeds do not contain matching items: Atom=%q RSS=%q", atom.Entries[0].ID, rss.Channel.Items[0].GUID)
	}
	notModified := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://quotes.example/rss.xml", nil)
	request.Header.Set("If-None-Match", rssResponse.Header().Get("ETag"))
	feedHandler(store, "2026-11-24", true)(notModified, request)
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("conditional feed status=%d, want 304", notModified.Code)
	}
}

func TestEmptyFeedsAreValidAndRequireTrustedOrigin(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	response := httptest.NewRecorder()
	feedHandler(nil, "2026-11-24", false)(response, httptest.NewRequest(http.MethodGet, "https://quotes.example/feed.xml", nil))
	var feed atomFeed
	if response.Code != http.StatusOK || xml.Unmarshal(response.Body.Bytes(), &feed) != nil || len(feed.Entries) != 0 {
		t.Fatalf("empty feed response invalid: status=%d body=%s", response.Code, response.Body.String())
	}
	invalid := httptest.NewRecorder()
	t.Setenv("DOMAIN", "")
	request := httptest.NewRequest(http.MethodGet, "https://quotes.example/feed.xml", nil)
	request.Host = "invalid host"
	feedHandler(nil, "2026-11-24", true)(invalid, request)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid host status=%d, want %d", invalid.Code, http.StatusBadRequest)
	}
}
