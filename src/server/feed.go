package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/catalog"
	"github.com/apimgr/quotes/src/common/i18n"
)

const feedItemLimit = 20

type atomFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	Title   string      `xml:"title"`
	ID      string      `xml:"id"`
	Updated string      `xml:"updated"`
	Link    []atomLink  `xml:"link"`
	Entries []atomEntry `xml:"entry"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
}

type atomEntry struct {
	Title   string     `xml:"title"`
	ID      string     `xml:"id"`
	Updated string     `xml:"updated"`
	Link    atomLink   `xml:"link"`
	Content string     `xml:"content"`
	Author  atomAuthor `xml:"author"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type rssFeed struct {
	XMLName xml.Name   `xml:"rss"`
	Version string     `xml:"version,attr"`
	Channel rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title       string    `xml:"title"`
	Link        string    `xml:"link"`
	Description string    `xml:"description"`
	LastBuild   string    `xml:"lastBuildDate"`
	Items       []rssItem `xml:"item"`
}

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	GUID        string `xml:"guid"`
	Description string `xml:"description"`
	Author      string `xml:"author,omitempty"`
	PubDate     string `xml:"pubDate"`
}

func feedHandler(store *catalog.Catalog, buildDate string, rss bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		origin := requestOrigin(r)
		if origin == "" {
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.bad_request"), http.StatusBadRequest)
			return
		}
		updated := parseFeedBuildDate(buildDate)
		quotes := make([]catalog.Quote, 0, feedItemLimit)
		if store != nil {
			all, _, err := store.List("", "", 1, int(^uint(0)>>1))
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to build feed", nil)
				return
			}
			sort.Slice(all, func(i, j int) bool { return all[i].ID > all[j].ID })
			if len(all) > feedItemLimit {
				all = all[:feedItemLimit]
			}
			quotes = all
		}
		var document []byte
		contentType := "application/atom+xml; charset=utf-8"
		if rss {
			channel := rssChannel{Title: i18n.Translate(languageFor(r), "feed.title"), Link: origin + "/", Description: i18n.Translate(languageFor(r), "feed.rss_description"), LastBuild: updated.Format(time.RFC1123Z)}
			for _, quote := range quotes {
				location := fmt.Sprintf("%s/quotes/%d", origin, quote.ID)
				channel.Items = append(channel.Items, rssItem{Title: clipFeedText(quote.Quote), Link: location, GUID: location, Description: quote.Quote, Author: quote.Author, PubDate: updated.Format(time.RFC1123Z)})
			}
			var err error
			document, err = xml.Marshal(rssFeed{Version: "2.0", Channel: channel})
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to build feed", nil)
				return
			}
			contentType = "application/rss+xml; charset=utf-8"
		} else {
			feed := atomFeed{Title: i18n.Translate(languageFor(r), "feed.title"), ID: origin + "/", Updated: updated.Format(time.RFC3339), Link: []atomLink{{Href: origin + "/feed.xml", Rel: "self"}, {Href: origin + "/"}}}
			for _, quote := range quotes {
				location := fmt.Sprintf("%s/quotes/%d", origin, quote.ID)
				feed.Entries = append(feed.Entries, atomEntry{Title: clipFeedText(quote.Quote), ID: location, Updated: updated.Format(time.RFC3339), Link: atomLink{Href: location}, Content: quote.Quote, Author: atomAuthor{Name: quote.Author}})
			}
			var err error
			document, err = xml.Marshal(feed)
			if err != nil {
				writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Unable to build feed", nil)
				return
			}
		}
		body := append([]byte(xml.Header), document...)
		digest := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(digest[:]) + `"`
		lastModified := updated.UTC().Truncate(time.Second).Format(http.TimeFormat)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", lastModified)
		if strings.TrimSpace(r.Header.Get("If-None-Match")) == etag || (r.Header.Get("If-None-Match") == "" && r.Header.Get("If-Modified-Since") != "" && notModifiedSince(r.Header.Get("If-Modified-Since"), updated)) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

func parseFeedBuildDate(value string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, strings.TrimSpace(value)); err == nil {
			return parsed.UTC()
		}
	}
	return time.Now().UTC().Truncate(time.Second)
}

func notModifiedSince(value string, modified time.Time) bool {
	parsed, err := time.Parse(http.TimeFormat, value)
	return err == nil && !modified.Truncate(time.Second).After(parsed)
}

func clipFeedText(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > 120 {
		return string(runes[:117]) + "..."
	}
	return value
}
