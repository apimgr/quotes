package httputil

import (
	"strings"
	"testing"
)

func TestHTML2TextConverterRendersPageAndSkipsInteractiveElements(t *testing.T) {
	got := HTML2TextConverter(`<html><body><h1>Quotes</h1><p>Read <a href="/server/help">help</a>.</p><form><label>Secret</label><input value="x"><button>Submit</button></form><script>alert(1)</script></body></html>`, 80)
	for _, want := range []string{"QUOTES", "Read help [/server/help]."} {
		if !strings.Contains(got, want) {
			t.Fatalf("converted output %q does not contain %q", got, want)
		}
	}
	for _, unwanted := range []string{"Secret", "Submit", "alert(1)"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("converted output includes skipped content %q: %s", unwanted, got)
		}
	}
}

func TestHTML2TextConverterHandlesSmallWidthAndInvalidMarkup(t *testing.T) {
	if got := HTML2TextConverter(`<p>plain &amp; escaped</p>`, 1); got != "plain & escaped\n" {
		t.Fatalf("converted output = %q", got)
	}
	if got := HTML2TextConverter(`broken < markup`, 80); !strings.Contains(got, "broken") {
		t.Fatalf("fallback output = %q", got)
	}
}

func TestHTML2TextConverterPreservesStructure(t *testing.T) {
	got := HTML2TextConverter(`<h2>Details</h2><ol><li>First</li><li>Second</li></ol><table><tr><th>Name</th><th>Value</th></tr><tr><td>status</td><td>healthy</td></tr></table><pre>line one\nline two</pre>`, 40)
	for _, want := range []string{"─── Details ───", "1. First", "2. Second", "┼", "status", "    line one"} {
		if !strings.Contains(got, want) {
			t.Fatalf("converted output %q does not contain %q", got, want)
		}
	}
}

func TestWithoutScriptsRemovesExecutableNodesOnly(t *testing.T) {
	got := WithoutScripts(`<main><h1>Readable</h1><script>alert(1)</script><p>Content</p></main>`)
	if strings.Contains(got, "<script") || strings.Contains(got, "alert(1)") {
		t.Fatalf("script remains in output: %s", got)
	}
	if !strings.Contains(got, "Readable") || !strings.Contains(got, "Content") {
		t.Fatalf("non-script content was lost: %s", got)
	}
}
