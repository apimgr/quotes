package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func validReportValues(kind string) map[string]string {
	return map[string]string{
		"type": kind, "name": "Example Reporter", "email": "reporter@example.test",
		"form_token": "form-token", "subject": "A report", "message": "A clear report",
	}
}

func TestValidateContactFieldsReportKindsAndAntiAbuse(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "https://quotes.test/server/contact", nil)
	options := ContactHTTPOptions{MaxLinks: 2, RouteExists: func(path string) bool { return path == "/quotes/1" }}

	privacy := validReportValues("privacy")
	privacy["request_kind"] = "export"
	if err := validateContactFields(privacy, false, options, request); err != nil {
		t.Fatalf("valid privacy request rejected: %v", err)
	}

	for name, update := range map[string]func(map[string]string){
		"unknown input":        func(values map[string]string) { values["unexpected"] = "value" },
		"invalid email":        func(values map[string]string) { values["email"] = "Reporter <reporter@example.test>" },
		"bidi control":         func(values map[string]string) { values["message"] += "\u202e" },
		"blocked email domain": func(values map[string]string) { values["email"] = "reporter@blocked.test" },
		"blocked word":         func(values map[string]string) { values["message"] = "contains prohibited phrase" },
		"invalid privacy kind": func(values map[string]string) { values["request_kind"] = "erase-everything" },
	} {
		t.Run(name, func(t *testing.T) {
			values := validReportValues("privacy")
			values["request_kind"] = "access"
			update(values)
			testOptions := options
			if name == "blocked email domain" {
				testOptions.BlockedEmailDomains = []string{"blocked.test"}
			}
			if name == "blocked word" {
				testOptions.BlockedWords = []string{"prohibited phrase"}
			}
			if err := validateContactFields(values, false, testOptions, request); err == nil {
				t.Fatal("invalid report was accepted")
			}
		})
	}

	abuse := validReportValues("abuse")
	abuse["reported_url"] = "https://quotes.test/quotes/1"
	abuse["reason"] = "terms_violation"
	if err := validateContactFields(abuse, false, options, request); err != nil {
		t.Fatalf("valid abuse report rejected: %v", err)
	}
	abuse["reason"] = "not-a-reason"
	if err := validateContactFields(abuse, false, options, request); err == nil {
		t.Fatal("abuse report with an unknown reason was accepted")
	}

	dmca := validReportValues("dmca")
	dmca["reported_url"] = "https://quotes.test/quotes/1"
	dmca["copyrighted_work"] = "A work"
	dmca["good_faith"] = "true"
	dmca["accuracy"] = "true"
	dmca["signature"] = "Reporter"
	if err := validateContactFields(dmca, false, options, request); err != nil {
		t.Fatalf("valid DMCA report rejected: %v", err)
	}
	dmca["accuracy"] = "false"
	if err := validateContactFields(dmca, false, options, request); err == nil {
		t.Fatal("DMCA report without required statements was accepted")
	}
}

func TestValidateSecurityContactFieldsAndReportedURLs(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "https://quotes.test/server/contact", nil)
	options := ContactHTTPOptions{RouteExists: func(path string) bool { return path == "/quotes/1" }}
	values := map[string]string{
		"type": "security", "name": "Researcher", "email": "researcher@example.test", "form_token": "form",
		"component": "quotes API", "severity": "high", "summary": "Information disclosure",
		"steps": "Request the affected route", "impact": "Private data could be exposed",
		"credit_preference": "handle", "credit_handle": "researcher", "agreement": "true",
		"disclosure_days": "90", "endpoint": "https://quotes.test/quotes/1",
	}
	if err := validateContactFields(values, true, options, request); err != nil {
		t.Fatalf("valid security report rejected: %v", err)
	}
	values["severity"] = "urgent"
	if err := validateContactFields(values, true, options, request); err == nil {
		t.Fatal("security report with invalid severity was accepted")
	}

	for _, target := range []string{
		"/", "https://elsewhere.test/quotes/1", "https://quotes.test/api/v1/quotes/1",
		"https://quotes.test/server/contact", "https://quotes.test/missing",
	} {
		t.Run(target, func(t *testing.T) {
			if err := validReportedURL(target, request, options); err == nil {
				t.Fatalf("invalid reported URL %q was accepted", target)
			}
		})
	}
	if err := validReportedURL("https://quotes.test/quotes/1", request, options); err != nil {
		t.Fatalf("valid reported URL rejected: %v", err)
	}
}

func TestContactMarkupLinksOriginAndFormValueHandling(t *testing.T) {
	if !hasMarkup("&lt;script&gt;") || hasMarkup("plain text") {
		t.Fatal("markup detection did not distinguish encoded markup from plain text")
	}
	request := httptest.NewRequest(http.MethodPost, "https://quotes.test/server/contact", nil)
	if hasExternalOrManyLinks("Read https://quotes.test/quotes/1", request, ContactHTTPOptions{MaxLinks: 1, Domains: []string{"quotes.test"}}) {
		t.Fatal("same-site link was treated as external")
	}
	portRequest := httptest.NewRequest(http.MethodPost, "http://quotes.test:8443/server/contact", nil)
	if hasExternalOrManyLinks("Read https://quotes.test:8443/quotes/1", portRequest, ContactHTTPOptions{MaxLinks: 1}) {
		t.Fatal("same-site link with an explicit port was treated as external")
	}
	if !hasExternalOrManyLinks("See https://outside.test/", request, ContactHTTPOptions{MaxLinks: 1}) {
		t.Fatal("external link was accepted")
	}
	if !hasExternalOrManyLinks("https://one.test https://two.test", request, ContactHTTPOptions{MaxLinks: 1}) {
		t.Fatal("too many links were accepted")
	}

	for _, test := range []struct {
		name   string
		origin string
		fetch  string
		want   bool
	}{
		{name: "same origin", origin: "https://quotes.test", fetch: "same-origin", want: true},
		{name: "cross origin", origin: "https://outside.test", fetch: "same-origin"},
		{name: "cross site fetch metadata", origin: "https://quotes.test", fetch: "cross-site"},
		{name: "missing origin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := httptest.NewRequest(http.MethodPost, "https://quotes.test/server/contact", nil)
			if test.origin != "" {
				candidate.Header.Set("Origin", test.origin)
			}
			if test.fetch != "" {
				candidate.Header.Set("Sec-Fetch-Site", test.fetch)
			}
			if got := validContactOrigin(candidate); got != test.want {
				t.Fatalf("validContactOrigin() = %t, want %t", got, test.want)
			}
		})
	}

	form := httptest.NewRequest(http.MethodPost, "https://quotes.test/server/contact", strings.NewReader("name=Reporter&g-recaptcha-response=one&h-captcha-response=two"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := form.ParseForm(); err != nil {
		t.Fatal(err)
	}
	values := formValues(form)
	if values["name"] != "Reporter" || values["captcha_response"] != "multiple" {
		t.Fatalf("formValues() = %#v", values)
	}
}
