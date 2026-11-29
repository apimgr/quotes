//go:build e2e

package e2e

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

var (
	baseURL        string
	browserBaseURL string
	cdpURL         string
	artifactDir    string
	debugToken     string
	smtpMessages   <-chan string
	client         = &http.Client{Timeout: 10 * time.Second}
)

const ownerCookieName = "quotes_owner_token_qwhzkfta"

func TestMain(m *testing.M) {
	binary := os.Getenv("E2E_BINARY")
	if binary == "" {
		fmt.Fprintln(os.Stderr, "E2E_BINARY must name the compiled Quotes server")
		os.Exit(2)
	}
	baseURL = strings.TrimRight(os.Getenv("E2E_BASE_URL"), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1"
	}
	browserBaseURL = strings.TrimRight(os.Getenv("E2E_BROWSER_BASE_URL"), "/")
	if browserBaseURL == "" {
		browserBaseURL = baseURL
	}
	cdpURL = os.Getenv("E2E_CDP")
	if cdpURL == "" {
		fmt.Fprintln(os.Stderr, "E2E_CDP must name the headless Chromium CDP endpoint")
		os.Exit(2)
	}

	port, err := freePortInRange()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	baseURL = fmt.Sprintf("%s:%d", baseURL, port)
	browserBaseURL = fmt.Sprintf("%s:%d", browserBaseURL, port)

	smtpPort, messages, stopSMTP, err := startSMTPStub()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start local E2E SMTP stub:", err)
		os.Exit(1)
	}
	smtpMessages = messages
	debugToken, err = newE2EDebugToken()
	if err != nil {
		stopSMTP()
		fmt.Fprintln(os.Stderr, "generate E2E debug credential:", err)
		os.Exit(1)
	}
	if err := writeE2EConfig(smtpPort, debugToken); err != nil {
		stopSMTP()
		fmt.Fprintln(os.Stderr, "write E2E server configuration:", err)
		os.Exit(1)
	}

	artifactDir = os.Getenv("E2E_ARTIFACTS")
	if artifactDir == "" {
		fmt.Fprintln(os.Stderr, "E2E_ARTIFACTS must name the project-scoped artifact directory")
		stopSMTP()
		os.Exit(2)
	}
	if err := os.MkdirAll(artifactDir, 0700); err != nil {
		fmt.Fprintln(os.Stderr, "create E2E artifact directory:", err)
		os.Exit(1)
	}
	logFile, err := os.OpenFile(filepath.Join(artifactDir, "server.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "create E2E server log:", err)
		os.Exit(1)
	}

	server := exec.Command(binary, "--config", "/config/quotes", "--debug", "--address", "0.0.0.0", "--port", fmt.Sprint(port))
	server.Stdout, server.Stderr = logFile, logFile
	if err := server.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start E2E server:", err)
		_ = logFile.Close()
		os.Exit(1)
	}
	if err := waitForServer(baseURL, 45*time.Second); err != nil {
		_ = server.Process.Kill()
		_ = server.Wait()
		_ = logFile.Close()
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	code := m.Run()
	_ = server.Process.Signal(os.Interrupt)
	done := make(chan error, 1)
	go func() { done <- server.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = server.Process.Kill()
		<-done
	}
	_ = logFile.Close()
	stopSMTP()
	os.Exit(code)
}

func writeE2EConfig(smtpPort int, operatorToken string) error {
	const configDir = "/config/quotes"
	if err := os.MkdirAll(filepath.Join(configDir, "yaml.d"), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("{}\n"), 0600); err != nil {
		return err
	}
	secrets := fmt.Sprintf("server:\n  token: %s\n", operatorToken)
	if err := os.WriteFile(filepath.Join(configDir, "secrets.yml"), []byte(secrets), 0600); err != nil {
		return err
	}
	notifications := fmt.Sprintf(`server:
  notifications:
    email:
      smtp:
        host: 127.0.0.1
        port: %d
        tls: none
      from:
        email: noreply@quotes.test
`, smtpPort)
	if err := os.WriteFile(filepath.Join(configDir, "yaml.d", "notifications.yml"), []byte(notifications), 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(configDir, "yaml.d", "geoip.yml"), []byte("server:\n  geoip:\n    enabled: false\n"), 0600); err != nil {
		return err
	}
	const securityConfig = `server:
  rate_limit:
    read:
      requests: 100000
      window: 60
    write:
      requests: 100000
      window: 60
    health:
      requests: 100000
      window: 60
    strict:
      requests: 100000
      window: 900
    auth_failures:
      requests: 100000
      window: 900
    global_burst: 100000
`
	if err := os.WriteFile(filepath.Join(configDir, "yaml.d", "security.yml"), []byte(securityConfig), 0600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(configDir, "yaml.d", "contact.yml"), []byte(`server:
  contact:
    security:
      email: security@quotes.test
    general:
      email: contact@quotes.test
    abuse:
      email: abuse@quotes.test
`), 0600)
}

func newE2EDebugToken() (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const limit = byte(248)
	var token strings.Builder
	token.Grow(len("adm_") + 32)
	token.WriteString("adm_")
	buffer := make([]byte, 64)
	for count := 0; count < 32; {
		if _, err := cryptorand.Read(buffer); err != nil {
			return "", err
		}
		for _, value := range buffer {
			if value >= limit {
				continue
			}
			token.WriteByte(alphabet[int(value)%len(alphabet)])
			count++
			if count == 32 {
				break
			}
		}
	}
	return token.String(), nil
}

func startSMTPStub() (int, <-chan string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, func() {}, err
	}
	messages := make(chan string, 16)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSMTPConnection(connection, messages)
		}
	}()
	stop := func() {
		_ = listener.Close()
		<-stopped
	}
	return listener.Addr().(*net.TCPAddr).Port, messages, stop, nil
}

func serveSMTPConnection(connection net.Conn, messages chan<- string) {
	defer connection.Close()
	reader := bufio.NewReader(connection)
	_, _ = io.WriteString(connection, "220 quotes-e2e.local ESMTP ready\r\n")
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(command, "EHLO "):
			_, _ = io.WriteString(connection, "250-quotes-e2e.local\r\n250 OK\r\n")
		case strings.HasPrefix(command, "HELO "), strings.HasPrefix(command, "MAIL FROM:"), strings.HasPrefix(command, "RCPT TO:"), command == "RSET", command == "NOOP":
			_, _ = io.WriteString(connection, "250 OK\r\n")
		case command == "DATA":
			_, _ = io.WriteString(connection, "354 End data with <CR><LF>.<CR><LF>\r\n")
			var message strings.Builder
			for {
				dataLine, readErr := reader.ReadString('\n')
				if readErr != nil {
					return
				}
				if dataLine == ".\r\n" {
					break
				}
				if strings.HasPrefix(dataLine, "..") {
					dataLine = dataLine[1:]
				}
				message.WriteString(dataLine)
			}
			messages <- message.String()
			_, _ = io.WriteString(connection, "250 queued\r\n")
		case command == "QUIT":
			_, _ = io.WriteString(connection, "221 bye\r\n")
			return
		default:
			_, _ = io.WriteString(connection, "250 OK\r\n")
		}
	}
}

func freePortInRange() (int, error) {
	const minimum, maximum = 64000, 64999
	start := rand.IntN(maximum - minimum + 1)
	for offset := 0; offset <= maximum-minimum; offset++ {
		port := minimum + (start+offset)%(maximum-minimum+1)
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = listener.Close()
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free E2E port in %d-%d", minimum, maximum)
}

func waitForServer(origin string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	lastResult := "no HTTP response"
	for time.Now().Before(deadline) {
		response, err := client.Get(origin + "/api/v1/server/healthz")
		if err == nil {
			body, readErr := io.ReadAll(io.LimitReader(response.Body, 4096))
			_ = response.Body.Close()
			if readErr != nil {
				lastResult = "read health response: " + readErr.Error()
			} else if response.StatusCode == http.StatusOK {
				return nil
			} else {
				lastResult = fmt.Sprintf("health returned HTTP %d (%s)", response.StatusCode, safeBodySummary(body))
			}
		} else {
			lastResult = err.Error()
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("Quotes server did not become ready at %s within %s: %s", origin, limit, lastResult)
}

type route struct {
	path        string
	status      int
	content     string
	contentType string
}

var pageRoutes = []route{
	{path: "/", status: 200, content: "A good beginning is a promise kept to your future self.", contentType: "text/html"},
	{path: "/random?category=programming", status: 200, content: "programming", contentType: "text/html"},
	{path: "/quotes/1", status: 200, content: "A good beginning is a promise kept to your future self.", contentType: "text/html"},
	{path: "/server/about", status: 200, content: "About Quotes", contentType: "text/html"},
	{path: "/server/help", status: 200, content: "Using Quotes", contentType: "text/html"},
	{path: "/server/help/mcp", status: 200, content: "MCP", contentType: "text/html"},
	{path: "/server/dpo", status: 200, content: "Data protection", contentType: "text/html"},
	{path: "/server/security", status: 200, content: "Security", contentType: "text/html"},
	{path: "/server/privacy", status: 200, content: "Privacy", contentType: "text/html"},
	{path: "/server/terms", status: 200, content: "Terms", contentType: "text/html"},
	{path: "/server/preferences", status: 200, content: "Preferences", contentType: "text/html"},
	{path: "/server/preferences/sync", status: 200, content: "Sync preferences", contentType: "text/html"},
	{path: "/server/preferences/tokens", status: 200, content: "Owner tokens", contentType: "text/html"},
	{path: "/server/contact", status: 200, content: "This form is only for", contentType: "text/html"},
	{path: "/server/security/policy", status: 200, content: "security", contentType: "text/html"},
	{path: "/server/security/thanks", status: 200, content: "security", contentType: "text/html"},
	{path: "/server/healthz", status: 200, content: "Health Status", contentType: "text/html"},
	{path: "/server/docs/swagger", status: 200, content: "OpenAPI", contentType: "text/html"},
	{path: "/server/docs/graphql", status: 200, content: "GraphQL", contentType: "text/html"},
}

// Tier 1 verifies the complete initial server response before any browser code executes.
func TestTier1ServerRenderedPagesAndQuoteFeatures(t *testing.T) {
	for _, tc := range pageRoutes {
		t.Run(tc.path, func(t *testing.T) {
			request, err := http.NewRequest(http.MethodGet, baseURL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Accept", "text/html")
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d; %s", response.StatusCode, tc.status, safeBodySummary(body))
			}
			if !strings.Contains(response.Header.Get("Content-Type"), tc.contentType) {
				t.Fatalf("content type = %q, want %q", response.Header.Get("Content-Type"), tc.contentType)
			}
			for _, fragment := range []string{"<!doctype html>", `<meta charset="utf-8">`, `<meta name="viewport"`, `<title>`, `id="main-content"`, tc.content} {
				if !strings.Contains(string(body), fragment) {
					t.Errorf("SSR body missing %q", fragment)
				}
			}
		})
	}

	assertBody(t, "/?category=programming", 200, "programming")
	assertBody(t, "/?author=Quotes%20Project", 200, "Quotes Project")
	assertBody(t, "/api/v1/quotes/random?category=programming", 200, `"programming"`)
	assertBody(t, "/api/v1/quotes/1", 200, `"id"`)
	assertBody(t, "/api/v1/categories", 200, `"anime"`)
	assertBody(t, "/api/v1/server/healthz.txt", 200, "status: healthy")
	assertBody(t, "/api/v1/server/contact", 200, "form_token")
	assertBody(t, "/quotes/999999", 404, "That quote is not available.")
	assertStatus(t, "/route-that-does-not-exist", 404)
}

func TestTier1SecurityReportStatusSSR(t *testing.T) {
	statusPath, privateSummary, privateSteps := createSecurityReportStatusPath(t, "ssr")
	response, err := getHTML(statusPath)
	if err != nil {
		t.Fatal("requesting the one-shot security status page failed")
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("security status page status=%d; %s", response.StatusCode, safeBodySummary(body))
	}
	document := string(body)
	main := mainMarkup(document)
	for _, fragment := range []string{"<title>Security report status · Quotes</title>", `lang="en"`, "Status", "Received"} {
		if !strings.Contains(document, fragment) {
			t.Errorf("server-rendered security status page is missing %q", fragment)
		}
	}
	if strings.Contains(main, privateSummary) || strings.Contains(main, privateSteps) || strings.Contains(main, "researcher-ssr@quotes.test") {
		t.Fatal("security status page exposed private report or researcher data")
	}
	assertSecurityStatusTokenConsumed(t, statusPath)
}

func TestContactReportChooserAndTypeSpecificForms(t *testing.T) {
	chooser, err := getHTML("/server/contact")
	if err != nil {
		t.Fatal(err)
	}
	chooserBody, err := io.ReadAll(chooser.Body)
	_ = chooser.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if chooser.StatusCode != http.StatusOK || chooser.Header.Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Fatalf("contact chooser status=%d X-Robots-Tag=%q", chooser.StatusCode, chooser.Header.Get("X-Robots-Tag"))
	}
	main := mainMarkup(string(chooserBody))
	if strings.Contains(main, "<input") || strings.Contains(main, "<textarea") || strings.Contains(main, "<select") {
		t.Fatalf("contact chooser must not render form fields")
	}
	for _, item := range []string{"type=abuse", "type=dmca", "type=privacy", "Security Issues", "Abuse Reports", "This form is only for"} {
		if !strings.Contains(main, item) {
			t.Errorf("contact chooser missing %q", item)
		}
	}
	if strings.Contains(main, "type=security") {
		t.Error("security form is offered without a valid security_id")
	}

	forms := []struct {
		typeName string
		mustHave []string
		mustNot  []string
		required []string
	}{
		{"abuse", []string{"name", "email", "reported_url", "reason", "subject", "message", "form_token", "website", "captcha_id", "captcha_answer", "type"}, []string{"copyrighted_work", "good_faith", "accuracy", "signature", "request_kind"}, []string{"name", "email", "reported_url", "reason", "subject", "message"}},
		{"dmca", []string{"name", "email", "reported_url", "copyrighted_work", "good_faith", "accuracy", "signature", "subject", "message", "form_token", "website", "captcha_id", "captcha_answer", "type"}, []string{"reason", "request_kind"}, []string{"name", "email", "reported_url", "copyrighted_work", "good_faith", "accuracy", "signature", "subject", "message"}},
		{"privacy", []string{"name", "email", "request_kind", "subject", "message", "form_token", "website", "captcha_id", "captcha_answer", "type"}, []string{"reported_url", "reason", "copyrighted_work", "good_faith", "accuracy", "signature"}, []string{"name", "email", "request_kind", "subject", "message"}},
	}
	for _, tc := range forms {
		t.Run(tc.typeName, func(t *testing.T) {
			response, err := getHTML("/server/contact?type=" + tc.typeName)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != http.StatusOK || response.Header.Get("X-Robots-Tag") != "noindex, nofollow" {
				t.Fatalf("form status=%d X-Robots-Tag=%q", response.StatusCode, response.Header.Get("X-Robots-Tag"))
			}
			formMain := mainMarkup(string(body))
			if !strings.Contains(formMain, "This form is only for") || !strings.Contains(string(body), `<meta name="robots" content="noindex,nofollow">`) {
				t.Fatal("contact form is missing its purpose or noindex notice")
			}
			for _, field := range tc.mustHave {
				if !hasField(formMain, field) {
					t.Errorf("%s form missing field %q", tc.typeName, field)
				}
			}
			for _, field := range tc.mustNot {
				if hasField(formMain, field) {
					t.Errorf("%s form contains unrelated field %q", tc.typeName, field)
				}
			}
			for _, field := range tc.required {
				if !requiredField(formMain, field) {
					t.Errorf("%s field %q lacks required attribute", tc.typeName, field)
				}
			}
		})
	}

	apiRequest, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/server/contact", nil)
	if err != nil {
		t.Fatal(err)
	}
	apiRequest.Header.Set("Accept", "application/json")
	apiResponse, err := client.Do(apiRequest)
	if err != nil {
		t.Fatal(err)
	}
	apiBody, err := io.ReadAll(apiResponse.Body)
	_ = apiResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if apiResponse.StatusCode != http.StatusOK {
		t.Fatalf("contact API descriptor status=%d; %s", apiResponse.StatusCode, safeBodySummary(apiBody))
	}
	for _, field := range []string{"form_token", "captcha", "security_url", "abuse_email", "reported_url", "request_kind", "copyrighted_work"} {
		if !strings.Contains(string(apiBody), field) {
			t.Errorf("contact API descriptor missing %q", field)
		}
	}
}

func TestContactFormIsReachableOnlyFromSecuritySurfaces(t *testing.T) {
	contactLink := regexp.MustCompile(`href=["'](/server/contact[^"']*)["']`)
	for _, pagePath := range []string{"/", "/random", "/quotes/1", "/server/about", "/server/help", "/server/help/mcp", "/server/privacy", "/server/terms", "/server/dpo", "/server/preferences", "/server/preferences/sync", "/server/preferences/tokens", "/server/healthz", "/server/security/policy", "/server/security/thanks"} {
		response, err := getHTML(pagePath)
		if err != nil {
			t.Errorf("GET %s: %v", pagePath, err)
			continue
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if contactLink.Match(body) {
			t.Errorf("%s must not link directly to the contact form", pagePath)
		}
	}
	security, err := getHTML("/server/security")
	if err != nil {
		t.Fatal(err)
	}
	securityBody, _ := io.ReadAll(security.Body)
	_ = security.Body.Close()
	if !contactLink.Match(securityBody) {
		t.Error("security page does not expose the reporting contact route")
	}
	sitemap, err := client.Get(baseURL + "/sitemap.xml")
	if err != nil {
		t.Fatal(err)
	}
	sitemapBody, _ := io.ReadAll(sitemap.Body)
	_ = sitemap.Body.Close()
	if bytes.Contains(sitemapBody, []byte("/server/contact")) {
		t.Error("sitemap lists the contact reporting form")
	}
	robots, err := client.Get(baseURL + "/robots.txt")
	if err != nil {
		t.Fatal(err)
	}
	robotsBody, _ := io.ReadAll(robots.Body)
	_ = robots.Body.Close()
	if bytes.Contains(robotsBody, []byte("Disallow: /server/contact")) {
		t.Error("robots.txt advertises contact form through a Disallow rule")
	}
}

func TestOwnerTokenWebIssueSetsProjectCookie(t *testing.T) {
	web := newWebClient(t)
	page, err := web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err := io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if page.StatusCode != http.StatusOK {
		t.Fatalf("new browser token page status=%d", page.StatusCode)
	}
	create := findForm(t, string(pageBody), "/server/preferences/token/create")
	csrfCookie := ""
	cookieURL, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range web.Jar.Cookies(cookieURL) {
		if cookie.Name == "csrf_token" {
			csrfCookie = cookie.Value
		}
	}
	tokenInHTML := strings.Contains(string(pageBody), `name="csrf_token" value="`+csrfCookie+`"`)
	if csrfCookie == "" || csrfCookie != create.values.Get("csrf_token") {
		t.Fatalf("token page CSRF cookie and parsed field do not match (cookie present=%t, field present=%t, matching field in raw HTML=%t, matching field in target form=%t)", csrfCookie != "", create.values.Get("csrf_token") != "", tokenInHTML, formHasFieldValue(string(pageBody), create.path, "csrf_token", csrfCookie))
	}
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	createdPage, err := submitWebForm(web, create)
	if err != nil {
		t.Fatal(err)
	}
	createdBody, err := io.ReadAll(createdPage.Body)
	_ = createdPage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if createdPage.StatusCode != http.StatusSeeOther {
		t.Fatalf("web token issue final status=%d; %s", createdPage.StatusCode, safeBodySummary(createdBody))
	}
	var ownerCookieSet bool
	for _, cookie := range createdPage.Cookies() {
		if cookie.Name == ownerCookieName && cookie.HttpOnly {
			ownerCookieSet = true
		}
	}
	if !ownerCookieSet {
		t.Fatal("web token issue did not set an HttpOnly owner cookie")
	}
	location := createdPage.Header.Get("Location")
	web.CheckRedirect = nil
	createdPage, err = web.Get(baseURL + location)
	if err != nil {
		t.Fatal(err)
	}
	createdBody, err = io.ReadAll(createdPage.Body)
	_ = createdPage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	token := findPrefixedToken(t, createdBody)
	if !strings.HasPrefix(token, "own_") {
		t.Fatal("web token issue returned a malformed owner token")
	}
	foundCookie := false
	for _, cookie := range web.Jar.Cookies(cookieURL) {
		if cookie.Name == ownerCookieName && cookie.Value == token {
			foundCookie = true
		}
	}
	if !foundCookie {
		t.Fatalf("web token issue did not persist %s in the browser cookie jar", ownerCookieName)
	}
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	duplicate, err := submitWebForm(web, create)
	if err != nil {
		t.Fatal(err)
	}
	_ = duplicate.Body.Close()
	if duplicate.StatusCode != http.StatusConflict {
		t.Errorf("web token issue with an existing owner cookie status=%d, want 409", duplicate.StatusCode)
	}
}

func TestContactReportReviewAndSingleEmailDelivery(t *testing.T) {
	getRequest, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/server/contact", nil)
	if err != nil {
		t.Fatal(err)
	}
	getRequest.Header.Set("Accept", "application/json")
	getResponse, err := client.Do(getRequest)
	if err != nil {
		t.Fatal(err)
	}
	getBody, err := io.ReadAll(getResponse.Body)
	_ = getResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if getResponse.StatusCode != http.StatusOK {
		t.Fatalf("contact form descriptor status=%d; %s", getResponse.StatusCode, safeBodySummary(getBody))
	}
	var descriptor struct {
		Data struct {
			FormToken string `json:"form_token"`
			Captcha   struct {
				ID       string `json:"captcha_id"`
				Question string `json:"question"`
			} `json:"captcha"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getBody, &descriptor); err != nil {
		t.Fatal(err)
	}
	if descriptor.Data.FormToken == "" || descriptor.Data.Captcha.ID == "" {
		t.Fatalf("contact descriptor omitted signed form token or simple captcha; %s", safeBodySummary(getBody))
	}
	answer, err := solveCaptcha(descriptor.Data.Captcha.Question)
	if err != nil {
		t.Fatalf("read simple CAPTCHA question %q: %v", descriptor.Data.Captcha.Question, err)
	}

	fields := map[string]interface{}{
		"type": "abuse", "name": "E2E Reporter", "email": "reporter@quotes.test",
		"reported_url": baseURL + "/quotes/1", "reason": "terms_violation",
		"subject": "E2E report about quote 1", "message": "This is a local end-to-end report.",
		"form_token": descriptor.Data.FormToken, "captcha_id": descriptor.Data.Captcha.ID,
		"captcha_answer": answer,
	}
	// The documented fill-time layer requires at least three seconds after rendering.
	time.Sleep(3100 * time.Millisecond)
	reviewResponse := postJSON(t, "/api/v1/server/contact", fields)
	reviewBody, err := io.ReadAll(reviewResponse.Body)
	_ = reviewResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if reviewResponse.StatusCode != http.StatusOK {
		t.Fatalf("contact submit did not return review: status=%d; %s", reviewResponse.StatusCode, safeBodySummary(reviewBody))
	}
	if strings.Contains(string(reviewBody), fields["message"].(string)) {
		t.Fatal("contact review response exposed the private message body")
	}
	var review struct {
		Data struct {
			ReviewToken  string `json:"review_token"`
			ConfirmAfter int    `json:"confirm_after_seconds"`
		} `json:"data"`
	}
	if err := json.Unmarshal(reviewBody, &review); err != nil || review.Data.ReviewToken == "" {
		t.Fatalf("contact review omitted its confirmation token; %s (error %v)", safeBodySummary(reviewBody), err)
	}
	select {
	case unexpected := <-smtpMessages:
		t.Fatalf("contact report was delivered before confirmation: %s", unexpected)
	default:
	}
	if wait := review.Data.ConfirmAfter; wait > 0 {
		time.Sleep(time.Duration(wait)*time.Second + 100*time.Millisecond)
	} else {
		time.Sleep(2100 * time.Millisecond)
	}
	fields["step"] = "confirm"
	fields["review_token"] = review.Data.ReviewToken
	fields["confirmed"] = true
	confirmedResponse := postJSON(t, "/api/v1/server/contact", fields)
	confirmedBody, err := io.ReadAll(confirmedResponse.Body)
	_ = confirmedResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if confirmedResponse.StatusCode != http.StatusOK {
		t.Fatalf("contact confirmation failed: status=%d; %s", confirmedResponse.StatusCode, safeBodySummary(confirmedBody))
	}

	var message string
	select {
	case message = <-smtpMessages:
	case <-time.After(5 * time.Second):
		t.Fatal("accepted report did not send one message to the local SMTP stub")
	}
	if !strings.Contains(message, "From:") || !strings.Contains(message, "noreply@quotes.test") {
		t.Errorf("contact message From does not use the configured sender; %s", safeBodySummary([]byte(message)))
	}
	if !strings.Contains(message, "Reply-To:") || !strings.Contains(message, "reporter@quotes.test") {
		t.Errorf("contact message Reply-To does not use the reporter address; %s", safeBodySummary([]byte(message)))
	}
	if !strings.Contains(message, "[Quotes]") || !strings.Contains(message, "This is a local end-to-end report.") {
		t.Errorf("contact notification is missing the safe subject prefix or plain-text report; %s", safeBodySummary([]byte(message)))
	}
	select {
	case extra := <-smtpMessages:
		t.Errorf("contact workflow sent more than one message (automatic reply is forbidden); %s", safeBodySummary([]byte(extra)))
	case <-time.After(350 * time.Millisecond):
	}
}

func solveCaptcha(question string) (string, error) {
	match := regexp.MustCompile(`(?i)(\d+)\s*(plus|minus|[+-])\s*(\d+)`).FindStringSubmatch(question)
	if len(match) != 4 {
		return "", fmt.Errorf("question does not contain two integers and an arithmetic operator")
	}
	left, err := strconv.Atoi(match[1])
	if err != nil {
		return "", err
	}
	right, err := strconv.Atoi(match[3])
	if err != nil {
		return "", err
	}
	if strings.EqualFold(match[2], "minus") || match[2] == "-" {
		left -= right
	} else {
		left += right
	}
	return strconv.Itoa(left), nil
}

func postJSON(t *testing.T, path string, values map[string]interface{}) *http.Response {
	t.Helper()
	body, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func createSecurityReportStatusPath(t *testing.T, tier string) (string, string, string) {
	t.Helper()

	securityPage, err := getHTML("/server/security")
	if err != nil {
		t.Fatal(err)
	}
	securityHTML, err := io.ReadAll(securityPage.Body)
	_ = securityPage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	securityIDMatch := regexp.MustCompile(`/server/contact\?security_id=([a-f0-9]{16})`).FindSubmatch(securityHTML)
	if len(securityIDMatch) != 2 {
		t.Fatalf("security page does not expose a valid report invitation: %s", safeBodySummary(securityHTML))
	}
	securityID := string(securityIDMatch[1])

	descriptorRequest, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1/server/contact?security_id="+securityID, nil)
	if err != nil {
		t.Fatal(err)
	}
	descriptorRequest.Header.Set("Accept", "application/json")
	descriptorResponse, err := client.Do(descriptorRequest)
	if err != nil {
		t.Fatal(err)
	}
	descriptorBody, err := io.ReadAll(descriptorResponse.Body)
	_ = descriptorResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if descriptorResponse.StatusCode != http.StatusOK {
		t.Fatalf("security contact descriptor status=%d; %s", descriptorResponse.StatusCode, safeBodySummary(descriptorBody))
	}
	var descriptor struct {
		Data struct {
			FormToken string `json:"form_token"`
			Captcha   struct {
				ID       string `json:"captcha_id"`
				Question string `json:"question"`
			} `json:"captcha"`
		} `json:"data"`
	}
	if err := json.Unmarshal(descriptorBody, &descriptor); err != nil {
		t.Fatal(err)
	}
	if descriptor.Data.FormToken == "" || descriptor.Data.Captcha.ID == "" {
		t.Fatalf("security contact descriptor omitted form token or CAPTCHA: %s", safeBodySummary(descriptorBody))
	}
	captchaAnswer, err := solveCaptcha(descriptor.Data.Captcha.Question)
	if err != nil {
		t.Fatalf("solve security form CAPTCHA %q: %v", descriptor.Data.Captcha.Question, err)
	}
	privateSummary := "E2E private summary " + tier
	privateSteps := "E2E private reproduction steps " + tier
	fields := map[string]interface{}{
		"type": "security", "security_id": securityID,
		"name": "E2E Researcher", "email": "researcher-" + tier + "@quotes.test",
		"component": "API", "endpoint": "/api/v1/quotes", "severity": "low",
		"summary": privateSummary, "steps": privateSteps, "impact": "E2E private impact " + tier,
		"credit_preference": "no", "agreement": true,
		"form_token": descriptor.Data.FormToken, "captcha_id": descriptor.Data.Captcha.ID,
		"captcha_answer": captchaAnswer,
	}
	time.Sleep(3100 * time.Millisecond)
	reviewResponse := postJSON(t, "/api/v1/server/contact", fields)
	reviewBody, err := io.ReadAll(reviewResponse.Body)
	_ = reviewResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if reviewResponse.StatusCode != http.StatusOK {
		t.Fatalf("security report did not enter review: status=%d; %s", reviewResponse.StatusCode, safeBodySummary(reviewBody))
	}
	var review struct {
		Data struct {
			ReviewToken  string `json:"review_token"`
			ConfirmAfter int    `json:"confirm_after_seconds"`
		} `json:"data"`
	}
	if err := json.Unmarshal(reviewBody, &review); err != nil || review.Data.ReviewToken == "" {
		t.Fatalf("security review response omitted its confirmation token: %s (error %v)", safeBodySummary(reviewBody), err)
	}
	if strings.Contains(string(reviewBody), privateSteps) {
		t.Fatal("security review response exposed private reproduction steps")
	}
	if review.Data.ConfirmAfter > 0 {
		time.Sleep(time.Duration(review.Data.ConfirmAfter)*time.Second + 100*time.Millisecond)
	} else {
		time.Sleep(2100 * time.Millisecond)
	}
	fields["step"] = "confirm"
	fields["review_token"] = review.Data.ReviewToken
	fields["confirmed"] = true
	confirmedResponse := postJSON(t, "/api/v1/server/contact", fields)
	confirmedBody, err := io.ReadAll(confirmedResponse.Body)
	_ = confirmedResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if confirmedResponse.StatusCode != http.StatusOK {
		t.Fatalf("security report confirmation failed: status=%d; %s", confirmedResponse.StatusCode, safeBodySummary(confirmedBody))
	}
	var confirmation struct {
		Data struct {
			TrackingID string `json:"tracking_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(confirmedBody, &confirmation); err != nil || !regexp.MustCompile(`^sec_[0-9a-f]{16}$`).MatchString(confirmation.Data.TrackingID) {
		t.Fatalf("security confirmation omitted a valid tracking ID: %s (error %v)", safeBodySummary(confirmedBody), err)
	}

	statusPathPattern := regexp.MustCompile(`/server/security/report/` + regexp.QuoteMeta(confirmation.Data.TrackingID) + `\?token=([A-Za-z0-9_-]+)`)
	var statusPath string
	for range 2 {
		select {
		case message := <-smtpMessages:
			if strings.Contains(message, privateSummary) || strings.Contains(message, privateSteps) {
				t.Fatal("security notification exposed report content in plaintext")
			}
			// MIME quoted-printable encoding can fold the long status URL with a soft line break.
			message = strings.ReplaceAll(message, "=\r\n", "")
			message = strings.ReplaceAll(message, "=\n", "")
			message = strings.ReplaceAll(message, "?token=3D", "?token=")
			if match := statusPathPattern.FindStringSubmatch(message); len(match) == 2 {
				statusPath = "/server/security/report/" + confirmation.Data.TrackingID + "?token=" + url.QueryEscape(match[1])
			}
		case <-time.After(10 * time.Second):
			t.Fatal("security submission did not send both operator and researcher messages through the local SMTP stub")
		}
	}
	if statusPath == "" {
		t.Fatal("researcher acknowledgment did not contain the status link for its tracking ID")
	}
	return statusPath, privateSummary, privateSteps
}

func assertSecurityStatusTokenConsumed(t *testing.T, statusPath string) {
	t.Helper()
	response, err := client.Get(baseURL + statusPath)
	if err != nil {
		t.Fatal("replaying the one-shot security status link failed")
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("reusing one-use security status link returned HTTP %d, want 404", response.StatusCode)
	}
}

func mainMarkup(document string) string {
	start := strings.Index(document, "<main")
	end := strings.Index(document, "</main>")
	if start < 0 || end < start {
		return ""
	}
	return document[start : end+len("</main>")]
}

func hasField(markup, name string) bool {
	return regexp.MustCompile(`name=["']` + regexp.QuoteMeta(name) + `["']`).MatchString(markup)
}

func requiredField(markup, name string) bool {
	pattern := regexp.MustCompile(`<[^>]+name=["']` + regexp.QuoteMeta(name) + `["'][^>]*>`)
	for _, tag := range pattern.FindAllString(markup, -1) {
		if regexp.MustCompile(`\srequired(?:\s|>)`).MatchString(tag) {
			return true
		}
	}
	return false
}

func formHasFieldValue(document, action, name, value string) bool {
	formPattern := regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	inputPattern := regexp.MustCompile(`(?is)<input\b[^>]*>`)
	for _, form := range formPattern.FindAllStringSubmatch(document, -1) {
		if htmlAttribute(form[1], "action") != action {
			continue
		}
		for _, input := range inputPattern.FindAllString(form[2], -1) {
			if htmlAttribute(input, "name") == name && htmlAttribute(input, "value") == value {
				return true
			}
		}
	}
	return false
}

func TestOwnerTokenMCPAndCredentialBoundaries(t *testing.T) {
	noToken := mcpRequest(t, "")
	if noToken.StatusCode != http.StatusUnauthorized {
		t.Fatalf("MCP without a bearer token status=%d, want 401", noToken.StatusCode)
	}
	_ = noToken.Body.Close()

	issue := newAPIRequest(t, http.MethodPost, "/api/v1/server/preferences/tokens/primary", "", nil)
	issueResponse, err := client.Do(issue)
	if err != nil {
		t.Fatal(err)
	}
	issueBody, err := io.ReadAll(issueResponse.Body)
	_ = issueResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if issueResponse.StatusCode != http.StatusCreated {
		t.Fatalf("owner token issue status=%d, want 201; %s", issueResponse.StatusCode, safeBodySummary(issueBody))
	}
	var issued struct {
		Data struct {
			OwnerToken string `json:"owner_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(issueBody, &issued); err != nil {
		t.Fatal(err)
	}
	ownerToken := issued.Data.OwnerToken
	if !strings.HasPrefix(ownerToken, "own_") || len(ownerToken) < 36 {
		t.Fatal("issued owner token has invalid format")
	}

	duplicate := newAPIRequest(t, http.MethodPost, "/api/v1/server/preferences/tokens/primary", ownerToken, nil)
	duplicateResponse, err := client.Do(duplicate)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, duplicateResponse.Body)
	_ = duplicateResponse.Body.Close()
	if duplicateResponse.StatusCode != http.StatusConflict {
		t.Errorf("a valid owner cannot issue a second primary token: status=%d want 409", duplicateResponse.StatusCode)
	}

	listRequest := newAPIRequest(t, http.MethodGet, "/api/v1/server/preferences/tokens", ownerToken, nil)
	listResponse, err := client.Do(listRequest)
	if err != nil {
		t.Fatal(err)
	}
	listBody, err := io.ReadAll(listResponse.Body)
	_ = listResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if listResponse.StatusCode != http.StatusOK {
		t.Fatalf("primary token lists own tokens: status=%d; %s", listResponse.StatusCode, safeBodySummary(listBody))
	}
	if strings.Contains(string(listBody), ownerToken) {
		t.Error("token list leaked the raw primary token")
	}

	valid := mcpRequest(t, ownerToken)
	validBody, err := io.ReadAll(valid.Body)
	_ = valid.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if valid.StatusCode != http.StatusOK || !strings.Contains(string(validBody), "quotes_list") {
		t.Fatalf("owner token MCP tools/list status=%d; %s", valid.StatusCode, safeBodySummary(validBody))
	}
	_ = valid.Body.Close()

	web := newWebClient(t)
	page, err := web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err := io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	restore := findForm(t, string(pageBody), "/server/preferences/token/restore")
	restoreField := firstEditableField(restore)
	if restoreField == "" {
		t.Fatal("restore form has no primary-token input")
	}
	restore.values.Set(restoreField, ownerToken)
	if _, err := submitWebForm(web, restore); err != nil {
		t.Fatalf("restore primary token in browser session: %v", err)
	}

	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	linkedForm := findForm(t, string(pageBody), "/server/preferences/tokens")
	nameField := firstEditableField(linkedForm)
	if nameField == "" {
		t.Fatal("linked-token form has no name field")
	}
	linkedForm.values.Set(nameField, "e2e-mcp")
	linkedPage, err := submitWebForm(web, linkedForm)
	if err != nil {
		t.Fatalf("create linked token through the public preferences page: %v", err)
	}
	linkedBody, err := io.ReadAll(linkedPage.Body)
	_ = linkedPage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`own_[A-Za-z0-9]{32}`).Match(linkedBody) {
		t.Fatalf("linked-token page has no credential: status=%d url=%q", linkedPage.StatusCode, linkedPage.Request.URL.String())
	}
	linkedToken := findPrefixedToken(t, linkedBody)

	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pageBody), ownerToken) || strings.Contains(string(pageBody), linkedToken) {
		t.Fatal("ordinary token page load revealed a raw token")
	}
	primaryReveal := findForm(t, string(pageBody), "/server/preferences/token/reveal")
	revealedPrimaryPage, err := submitWebForm(web, primaryReveal)
	if err != nil {
		t.Fatalf("explicitly reveal primary token: %v", err)
	}
	revealedPrimaryBody, err := io.ReadAll(revealedPrimaryPage.Body)
	_ = revealedPrimaryPage.Body.Close()
	if err != nil || findPrefixedToken(t, revealedPrimaryBody) != ownerToken {
		t.Fatalf("primary Reveal does not show the primary value once; %s err=%v", safeBodySummary(revealedPrimaryBody), err)
	}
	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pageBody), ownerToken) {
		t.Error("primary token did not return to masked state after its one-use reveal")
	}
	linkedReveal := findLastDynamicForm(t, string(pageBody), "/server/preferences/tokens/", "/reveal")
	revealedLinkedPage, err := submitWebForm(web, linkedReveal)
	if err != nil {
		t.Fatalf("explicitly reveal linked token: %v", err)
	}
	revealedLinkedBody, err := io.ReadAll(revealedLinkedPage.Body)
	_ = revealedLinkedPage.Body.Close()
	if err != nil || findPrefixedToken(t, revealedLinkedBody) != linkedToken {
		t.Fatalf("linked Reveal does not show the linked value once; %s err=%v", safeBodySummary(revealedLinkedBody), err)
	}
	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pageBody), linkedToken) {
		t.Error("linked token did not return to masked state after its one-use reveal")
	}
	linkedUpdate := findDynamicForm(t, string(pageBody), "/server/preferences/tokens/", "/update")
	updateNameField := firstEditableField(linkedUpdate)
	if updateNameField == "" {
		t.Fatal("linked token update form has no name field")
	}
	linkedUpdate.values.Set(updateNameField, "e2e-mcp-renamed")
	updatedPage, err := submitWebForm(web, linkedUpdate)
	if err != nil {
		t.Fatalf("rename linked token through the preferences page: %v", err)
	}
	updatedBody, err := io.ReadAll(updatedPage.Body)
	_ = updatedPage.Body.Close()
	if err != nil || updatedPage.StatusCode != http.StatusOK || !strings.Contains(string(updatedBody), "e2e-mcp-renamed") {
		t.Fatalf("linked token rename was not rendered: status=%d path=%q; %s err=%v", updatedPage.StatusCode, linkedUpdate.path, safeBodySummary(updatedBody), err)
	}

	linkedMCP := mcpRequest(t, linkedToken)
	linkedMCPBody, err := io.ReadAll(linkedMCP.Body)
	_ = linkedMCP.Body.Close()
	if err != nil || linkedMCP.StatusCode != http.StatusOK || !strings.Contains(string(linkedMCPBody), "quotes_list") {
		t.Fatalf("linked token MCP tools/list status=%d; %s error=%v", linkedMCP.StatusCode, safeBodySummary(linkedMCPBody), err)
	}
	assertMCPQuoteCall(t, ownerToken)
	assertMCPQuoteCall(t, linkedToken)
	linkedManagement := newAPIRequest(t, http.MethodGet, "/api/v1/server/preferences/tokens", linkedToken, nil)
	linkedManagementResponse, err := client.Do(linkedManagement)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, linkedManagementResponse.Body)
	_ = linkedManagementResponse.Body.Close()
	if linkedManagementResponse.StatusCode != http.StatusForbidden {
		t.Errorf("linked token cannot manage tokens: status=%d want 403", linkedManagementResponse.StatusCode)
	}

	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	primaryRotateForm := findForm(t, string(pageBody), "/server/preferences/token/rotate")
	rotatedPage, err := submitWebForm(web, primaryRotateForm)
	if err != nil {
		t.Fatalf("rotate primary token through the preferences page: %v", err)
	}
	primaryRotateBody, err := io.ReadAll(rotatedPage.Body)
	_ = rotatedPage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	rotatedPrimary := findPrefixedToken(t, primaryRotateBody)
	if rotatedPrimary == ownerToken {
		t.Fatal("primary rotation returned the previous token")
	}
	oldPrimary := mcpRequest(t, ownerToken)
	_, _ = io.Copy(io.Discard, oldPrimary.Body)
	_ = oldPrimary.Body.Close()
	if oldPrimary.StatusCode != http.StatusUnauthorized {
		t.Errorf("old primary token rejected after rotation: status=%d", oldPrimary.StatusCode)
	}
	primaryAfterRotation := mcpRequest(t, rotatedPrimary)
	_ = primaryAfterRotation.Body.Close()
	if primaryAfterRotation.StatusCode != http.StatusOK {
		t.Errorf("rotated primary remains valid: status=%d", primaryAfterRotation.StatusCode)
	}
	linkedAfterPrimaryRotation := mcpRequest(t, linkedToken)
	_ = linkedAfterPrimaryRotation.Body.Close()
	if linkedAfterPrimaryRotation.StatusCode != http.StatusOK {
		t.Errorf("primary rotation preserves linked token: status=%d", linkedAfterPrimaryRotation.StatusCode)
	}

	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	linkedRotateForm := findDynamicForm(t, string(pageBody), "/server/preferences/tokens/", "/rotate")
	linkedRotatePage, err := submitWebForm(web, linkedRotateForm)
	if err != nil {
		t.Fatalf("rotate linked token through the preferences page: %v", err)
	}
	linkedRotateBody, err := io.ReadAll(linkedRotatePage.Body)
	_ = linkedRotatePage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	rotatedLinked := findPrefixedToken(t, linkedRotateBody)
	oldLinked := mcpRequest(t, linkedToken)
	_, _ = io.Copy(io.Discard, oldLinked.Body)
	_ = oldLinked.Body.Close()
	if oldLinked.StatusCode != http.StatusUnauthorized {
		t.Errorf("old linked token rejected after rotation: status=%d", oldLinked.StatusCode)
	}
	newLinked := mcpRequest(t, rotatedLinked)
	_ = newLinked.Body.Close()
	if newLinked.StatusCode != http.StatusOK {
		t.Errorf("rotated linked token remains valid: status=%d", newLinked.StatusCode)
	}
	primaryAfterLinkedRotation := mcpRequest(t, rotatedPrimary)
	_ = primaryAfterLinkedRotation.Body.Close()
	if primaryAfterLinkedRotation.StatusCode != http.StatusOK {
		t.Errorf("linked rotation preserves primary: status=%d", primaryAfterLinkedRotation.StatusCode)
	}

	page, err = web.Get(baseURL + "/server/preferences/tokens")
	if err != nil {
		t.Fatal(err)
	}
	pageBody, err = io.ReadAll(page.Body)
	_ = page.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	linkedRevokeForm := findDynamicForm(t, string(pageBody), "/server/preferences/tokens/", "/revoke")
	linkedPath := formPath(t, linkedRevokeForm)
	linkedID := url.PathEscape(strings.TrimSuffix(strings.TrimPrefix(linkedPath, "/server/preferences/tokens/"), "/revoke"))
	linkedDelete := newAPIRequest(t, http.MethodDelete, "/api/v1/server/preferences/tokens/"+linkedID, rotatedPrimary, nil)
	linkedDeleteResponse, err := client.Do(linkedDelete)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, linkedDeleteResponse.Body)
	_ = linkedDeleteResponse.Body.Close()
	if linkedDeleteResponse.StatusCode != http.StatusOK && linkedDeleteResponse.StatusCode != http.StatusNoContent {
		t.Errorf("revoke linked token status=%d, want 200 or 204", linkedDeleteResponse.StatusCode)
	}

	primaryConfirmation, _ := json.Marshal(map[string]string{"confirm": rotatedPrimary[len(rotatedPrimary)-4:]})
	primaryDelete := newAPIRequest(t, http.MethodDelete, "/api/v1/server/preferences/tokens/primary", rotatedPrimary, bytes.NewReader(primaryConfirmation))
	primaryDeleteResponse, err := client.Do(primaryDelete)
	if err != nil {
		t.Fatal(err)
	}
	primaryDeleteBody, _ := io.ReadAll(primaryDeleteResponse.Body)
	_ = primaryDeleteResponse.Body.Close()
	if primaryDeleteResponse.StatusCode != http.StatusOK {
		t.Errorf("revoke primary token status=%d allow=%q; %s, want 200", primaryDeleteResponse.StatusCode, primaryDeleteResponse.Header.Get("Allow"), safeBodySummary(primaryDeleteBody))
	}

	invalid := mcpRequest(t, "own_invalid")
	_, _ = io.Copy(io.Discard, invalid.Body)
	_ = invalid.Body.Close()
	if invalid.StatusCode != http.StatusUnauthorized {
		t.Errorf("MCP rejects an invalid owner token: status=%d want 401", invalid.StatusCode)
	}
}

func findPrefixedToken(t *testing.T, body []byte) string {
	t.Helper()
	pattern := regexp.MustCompile(`own_[A-Za-z0-9]{32}`)
	if token := pattern.Find(body); len(token) != 0 {
		return string(token)
	}
	var values interface{}
	if err := json.Unmarshal(body, &values); err != nil {
		t.Fatal(err)
	}
	var visit func(interface{}) string
	visit = func(value interface{}) string {
		switch typed := value.(type) {
		case string:
			if strings.HasPrefix(typed, "own_") {
				return typed
			}
		case []interface{}:
			for _, item := range typed {
				if found := visit(item); found != "" {
					return found
				}
			}
		case map[string]interface{}:
			for _, item := range typed {
				if found := visit(item); found != "" {
					return found
				}
			}
		}
		return ""
	}
	if token := visit(values); token != "" {
		return token
	}
	t.Fatalf("API response has no returned own_ token; %s", safeBodySummary(body))
	return ""
}

type webForm struct {
	path   string
	values url.Values
	inputs []string
}

func newWebClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, Timeout: 20 * time.Second, Transport: acceptHeaderTransport{base: http.DefaultTransport, accept: "text/html"}}
}

func getHTML(path string) (*http.Response, error) {
	request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "text/html")
	return client.Do(request)
}

type acceptHeaderTransport struct {
	base   http.RoundTripper
	accept string
}

func (t acceptHeaderTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Header.Get("Accept") == "" {
		request = request.Clone(request.Context())
		request.Header.Set("Accept", t.accept)
	}
	return t.base.RoundTrip(request)
}

func findForm(t *testing.T, document, wantedPath string) webForm {
	t.Helper()
	form := findDynamicForm(t, document, wantedPath, "")
	if form.path != wantedPath {
		t.Fatalf("form action = %q, want exactly %q", form.path, wantedPath)
	}
	return form
}

func findDynamicForm(t *testing.T, document, pathPrefix, pathSuffix string) webForm {
	t.Helper()
	formPattern := regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	inputPattern := regexp.MustCompile(`(?is)<input\b[^>]*>`)
	selectPattern := regexp.MustCompile(`(?is)<select\b([^>]*)>(.*?)</select>`)
	optionPattern := regexp.MustCompile(`(?is)<option\b([^>]*)>(.*?)</option>`)
	for _, match := range formPattern.FindAllStringSubmatch(document, -1) {
		openTag, contents := match[1], match[2]
		action := htmlAttribute(openTag, "action")
		parsed, err := url.Parse(action)
		if err != nil {
			continue
		}
		if pathSuffix == "" {
			if parsed.Path != pathPrefix {
				continue
			}
		} else if !strings.HasPrefix(parsed.Path, pathPrefix) || !strings.HasSuffix(parsed.Path, pathSuffix) {
			continue
		}
		form := webForm{path: parsed.Path, values: make(url.Values)}
		for _, tag := range inputPattern.FindAllString(contents, -1) {
			name := htmlAttribute(tag, "name")
			if name == "" || strings.Contains(tag, " disabled") {
				continue
			}
			value := htmlAttribute(tag, "value")
			typeName := strings.ToLower(htmlAttribute(tag, "type"))
			if typeName == "hidden" {
				form.values.Add(name, value)
			} else if typeName != "checkbox" && typeName != "radio" && typeName != "submit" && typeName != "button" {
				form.inputs = append(form.inputs, name)
			}
		}
		for _, selectMatch := range selectPattern.FindAllStringSubmatch(contents, -1) {
			name := htmlAttribute(selectMatch[1], "name")
			if name != "" {
				selected := ""
				for _, option := range optionPattern.FindAllStringSubmatch(selectMatch[2], -1) {
					value := htmlAttribute(option[1], "value")
					if !regexp.MustCompile(`(?i)(?:^|\s)value\s*=`).MatchString(option[1]) {
						value = strings.TrimSpace(html.UnescapeString(option[2]))
					}
					if selected == "" || regexp.MustCompile(`(?i)(?:^|\s)selected(?:\s|$)`).MatchString(option[1]) {
						selected = value
					}
					if regexp.MustCompile(`(?i)(?:^|\s)selected(?:\s|$)`).MatchString(option[1]) {
						break
					}
				}
				form.values.Set(name, selected)
			}
		}
		return form
	}
	t.Fatalf("no form action matches %q…%q", pathPrefix, pathSuffix)
	return webForm{}
}

func findLastDynamicForm(t *testing.T, document, pathPrefix, pathSuffix string) webForm {
	t.Helper()
	formPattern := regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	lastPath, lastForm := "", ""
	for _, match := range formPattern.FindAllStringSubmatch(document, -1) {
		parsed, err := url.Parse(htmlAttribute(match[1], "action"))
		if err != nil {
			continue
		}
		matches := parsed.Path == pathPrefix
		if pathSuffix != "" {
			matches = strings.HasPrefix(parsed.Path, pathPrefix) && strings.HasSuffix(parsed.Path, pathSuffix)
		}
		if !matches {
			continue
		}
		lastPath, lastForm = parsed.Path, match[0]
	}
	if lastPath == "" {
		t.Fatalf("no form action matches %q…%q", pathPrefix, pathSuffix)
	}
	return findDynamicForm(t, lastForm, lastPath, "")
}

func htmlAttribute(tag, name string) string {
	attribute := `(?i)(?:^|\s)` + regexp.QuoteMeta(name) + `\s*=\s*`
	pattern := regexp.MustCompile(attribute + `"([^"]*)"`)
	match := pattern.FindStringSubmatch(tag)
	if len(match) != 2 {
		pattern = regexp.MustCompile(attribute + `'([^']*)'`)
		match = pattern.FindStringSubmatch(tag)
		if len(match) != 2 {
			return ""
		}
		return html.UnescapeString(match[1])
	}
	return html.UnescapeString(match[1])
}

func firstEditableField(form webForm) string {
	if len(form.inputs) == 0 {
		return ""
	}
	return form.inputs[0]
}

func formPath(t *testing.T, form webForm) string {
	t.Helper()
	parsed, err := url.Parse(form.path)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Path
}

func submitWebForm(web *http.Client, form webForm) (*http.Response, error) {
	request, err := http.NewRequest(http.MethodPost, baseURL+form.path, strings.NewReader(form.values.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", baseURL)
	request.Header.Set("Referer", baseURL+"/server/preferences/tokens")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	return web.Do(request)
}

func newAPIRequest(t *testing.T, method, path, token string, body io.Reader) *http.Request {
	t.Helper()
	request, err := http.NewRequest(method, baseURL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request
}

func mcpRequest(t *testing.T, token string) *http.Response {
	t.Helper()
	body := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`)
	request := newAPIRequest(t, http.MethodPost, "/api/v1/server/mcp", token, body)
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	request.Header.Set("Mcp-Method", "tools/list")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func assertMCPQuoteCall(t *testing.T, token string) {
	t.Helper()
	body := strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"quotes_random","arguments":{"category":"programming"}},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`)
	request := newAPIRequest(t, http.MethodPost, "/api/v1/server/mcp", token, body)
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	request.Header.Set("Mcp-Method", "tools/call")
	request.Header.Set("Mcp-Name", "quotes_random")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	result, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(result)), "programming") {
		t.Fatalf("MCP quotes_random call status=%d; %s error=%v", response.StatusCode, safeBodySummary(result), err)
	}
}

func safeBodySummary(body []byte) string {
	return fmt.Sprintf("response body redacted (%d bytes)", len(body))
}

func assertBody(t *testing.T, path string, status int, content string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(path, "/api/") {
		request.Header.Set("Accept", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != status || !strings.Contains(string(body), content) {
		t.Fatalf("GET %s: status=%d %s; wanted status %d containing %q", path, response.StatusCode, safeBodySummary(body), status, content)
	}
}

func assertStatus(t *testing.T, path string, status int) {
	t.Helper()
	response, err := client.Get(baseURL + path)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != status {
		t.Fatalf("GET %s status=%d, want %d", path, response.StatusCode, status)
	}
}

func browserContext(t *testing.T, noJavaScript bool) context.Context {
	t.Helper()
	parent, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	allocator, cancelAllocator := remote.NewAllocator(parent, cdpURL)
	t.Cleanup(cancelAllocator)
	ctx, cancelBrowser := chromedp.NewContext(allocator)
	t.Cleanup(cancelBrowser)
	if err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
		if _, err := cdp.Call(ctx, target, network.ClearBrowserCookies, cdp.Empty{}); err != nil {
			return err
		}
		_, err := cdp.Call(ctx, target, network.ClearBrowserCache, cdp.Empty{})
		return err
	})); err != nil {
		t.Fatalf("reset browser state for an isolated E2E context: %v", err)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		name := strings.NewReplacer("/", "_", "?", "_", "&", "_").Replace(t.Name())
		html, err := chromedp.Run(ctx, chromedp.OuterHTML(chromedp.CSS("html")))
		if err == nil {
			_ = os.WriteFile(filepath.Join(artifactDir, name+".html"), []byte(html), 0600)
		}
		screenshot, err := chromedp.Run(ctx, chromedp.FullScreenshot(90))
		if err == nil {
			_ = os.WriteFile(filepath.Join(artifactDir, name+".png"), screenshot, 0600)
		}
	})
	if noJavaScript {
		err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
			_, err := cdp.Call(ctx, target, emulation.SetScriptExecutionDisabled, emulation.SetScriptExecutionDisabledParams{Value: true})
			return err
		}))
		if err != nil {
			t.Fatalf("disable JavaScript: %v", err)
		}
	}
	return ctx
}

type toggleGeometry struct {
	TrackWidth  float64 `json:"trackWidth"`
	TrackHeight float64 `json:"trackHeight"`
	ThumbInside bool    `json:"thumbInside"`
}

type layoutViolation struct {
	ScrollWidth   float64  `json:"scrollWidth"`
	Viewport      float64  `json:"viewport"`
	Outside       []string `json:"outside"`
	Unlabeled     []string `json:"unlabeled"`
	EmptySelect   []string `json:"emptySelect"`
	SmallTarget   []string `json:"smallTarget"`
	CompactTarget []string `json:"compactTarget"`
	Overlaps      []string `json:"overlaps"`
	CardGap       []string `json:"cardGap"`
	ActionGap     []string `json:"actionGap"`
	CustomParts   []string `json:"customParts"`
	HeadingCount  int      `json:"headingCount"`
	RawText       bool     `json:"rawText"`
	RawMatches    []string `json:"rawMatches"`
}

type axeIssue struct {
	ID          string   `json:"id"`
	Impact      string   `json:"impact"`
	Description string   `json:"description"`
	NodeCount   int      `json:"nodeCount"`
	Targets     []string `json:"targets"`
}

func authorizedBrowserContext(t *testing.T) context.Context {
	t.Helper()
	ctx := browserContext(t, false)
	if err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
		_, err := cdp.Call(ctx, target, network.SetExtraHTTPHeaders, network.SetExtraHTTPHeadersParams{
			Headers: network.Headers{"Authorization": "Bearer " + debugToken},
		})
		return err
	})); err != nil {
		t.Fatalf("authorize internal browser test pages: %v", err)
	}
	return ctx
}

func installAxe(t *testing.T, ctx context.Context) {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("vendor", "axe.min.js"))
	if err != nil {
		t.Fatalf("read pinned axe-core browser script: %v", err)
	}
	diagnostics := `(() => {
      window.__e2eDiagnostics = {messages: [], cls: 0, shifts: []};
      window.addEventListener('error', event => window.__e2eDiagnostics.messages.push('error event: ' + (event.message || event.type)));
      window.addEventListener('unhandledrejection', event => window.__e2eDiagnostics.messages.push('unhandled rejection: ' + String(event.reason)));
      for (const level of ['error', 'warn']) {
        const original = console[level].bind(console);
        console[level] = (...args) => { window.__e2eDiagnostics.messages.push(level + ': ' + args.map(String).join(' ')); original(...args); };
      }
      new PerformanceObserver(entries => {
        for (const entry of entries.getEntries()) if (!entry.hadRecentInput) {
          window.__e2eDiagnostics.cls += entry.value;
          window.__e2eDiagnostics.shifts.push({value: entry.value, sources: entry.sources?.map(source => {
            const element = source.node;
            return element ? element.tagName.toLowerCase() + (element.id ? '#' + element.id : '') + (typeof element.className === 'string' && element.className.trim() ? '.' + element.className.trim().replaceAll(/\s+/g, '.') : '') : 'unknown';
          }) || []});
        }
      }).observe({type: 'layout-shift', buffered: true});
    })();
    `
	if err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
		_, err := cdp.Call(ctx, target, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: diagnostics + string(script)})
		return err
	})); err != nil {
		t.Fatalf("install axe-core in browser context: %v", err)
	}
}

func TestPageLayoutReviewMatrix(t *testing.T) {
	type viewport struct{ width, height int64 }
	viewports := []viewport{{320, 640}}
	themes := []struct{ name, scheme string }{
		{"theme-dark", "dark"}, {"theme-light", "light"},
		{"theme-auto", "dark"}, {"theme-auto", "light"},
	}
	paths := make([]string, 0, len(pageRoutes)+2)
	for _, route := range pageRoutes {
		paths = append(paths, route.path)
	}
	paths = append(paths, "/debug/components", "/debug/error500", "/e2e-layout-missing-page")
	if selectedPath := os.Getenv("E2E_LAYOUT_PATH"); selectedPath != "" {
		paths = []string{selectedPath}
	}
	ctx := authorizedBrowserContext(t)
	installAxe(t, ctx)

	for _, pagePath := range paths {
		if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+pagePath), chromedp.WaitReady(chromedp.CSS("body"))); err != nil {
			t.Errorf("open layout review page %s: %v", pagePath, err)
			continue
		}
		diagnostics, err := chromedp.Run(ctx, chromedp.Evaluate[struct {
			Messages []string `json:"messages"`
			CLS      float64  `json:"cls"`
			Shifts   []struct {
				Value   float64  `json:"value"`
				Sources []string `json:"sources"`
			} `json:"shifts"`
		}](`window.__e2eDiagnostics || {messages: ['diagnostics not installed'], cls: 1, shifts: []}`))
		if err != nil {
			t.Errorf("read browser diagnostics on %s: %v", pagePath, err)
		} else if len(diagnostics.Messages) > 0 || diagnostics.CLS >= 0.1 {
			t.Errorf("browser diagnostics on %s: console=%v CLS=%.3f shifts=%v", pagePath, diagnostics.Messages, diagnostics.CLS, diagnostics.Shifts)
		}
		for _, theme := range themes {
			for _, direction := range []string{"ltr", "rtl"} {
				if err := chromedp.Do(ctx,
					chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
						_, err := cdp.Call(ctx, target, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{Features: []*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: theme.scheme}}})
						return err
					}),
					chromedp.Evaluate[chromedp.Void](`(() => { document.documentElement.className = '`+theme.name+`'; document.documentElement.dir = '`+direction+`'; document.documentElement.style.overflowX = 'visible'; document.body.style.overflowX = 'visible'; })()`),
				); err != nil {
					t.Errorf("set %s %s for %s: %v", theme.name, direction, pagePath, err)
					continue
				}
				if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`document.getAnimations().filter(animation => animation.constructor.name === 'CSSTransition').every(animation => animation.playState === 'finished')`, chromedp.WithPollingInterval(25*time.Millisecond), chromedp.WithPollingTimeout(2*time.Second))); err != nil {
					t.Errorf("wait for theme transitions on %s (%s, %s): %v", pagePath, theme.name, direction, err)
				}
				for _, size := range viewports {
					if err := chromedp.Do(ctx, chromedp.EmulateViewport(size.width, size.height)); err != nil {
						t.Errorf("set %d x %d viewport for %s: %v", size.width, size.height, pagePath, err)
						continue
					}
					result, err := chromedp.Run(ctx, chromedp.Evaluate[layoutViolation](`(() => {
                  const width = window.innerWidth;
                  const visible = element => {
                    const style = getComputedStyle(element);
                    const box = element.getBoundingClientRect();
                    if (element.matches('.nav-checkbox,.nav-toggle') || (element.classList.contains('skip-link') && document.activeElement !== element)) return false;
                    return style.display !== 'none' && style.visibility !== 'hidden' && style.clipPath === 'none' && Number(style.opacity) !== 0 && box.width > 1 && box.height > 1;
                  };
                  const outside = [...document.body.querySelectorAll('*')].filter(element => {
                    if (!visible(element)) return false;
                    const scrollContainer = element.closest('.table-wrapper,.code-block,.graphiql-container');
                    if (scrollContainer && ['auto','scroll'].includes(getComputedStyle(scrollContainer).overflowX)) return false;
                    const box = element.getBoundingClientRect();
                    return box.left < -1 || box.right > width + 1;
                  }).slice(0, 8).map(element => {
                    const box = element.getBoundingClientRect();
                    const scrollRegion = element.closest('.CodeMirror-scroll');
                    const scrollBox = scrollRegion?.getBoundingClientRect();
                    return element.tagName.toLowerCase() + (element.className && typeof element.className === 'string' ? '.' + element.className.trim().replaceAll(/\s+/g, '.') : '') + ' box=' + Math.round(box.left) + ':' + Math.round(box.right) + ' scroll=' + (scrollBox ? Math.round(scrollBox.left) + ':' + Math.round(scrollBox.right) : 'none');
                  });
                  const unlabeled = [...document.querySelectorAll('input:not([type="hidden"]),select,textarea')].filter(control =>
                    !control.labels?.length && !control.getAttribute('aria-label') && !control.getAttribute('aria-labelledby')
                  ).map(control => control.tagName.toLowerCase() + (control.id ? '#' + control.id : '') + (typeof control.className === 'string' && control.className.trim() ? '.' + control.className.trim().replaceAll(/\s+/g, '.') : '') + ' title=' + (control.title || '') + ' aria-label=' + (control.getAttribute('aria-label') || ''));
                  for (const control of document.querySelectorAll('button,a[href],[role="button"]')) {
                    if (!control.textContent.trim() && !control.getAttribute('aria-label') && !control.getAttribute('aria-labelledby') && !control.title) {
                      unlabeled.push(control.tagName.toLowerCase() + (control.id ? '#' + control.id : '') + (typeof control.className === 'string' && control.className.trim() ? '.' + control.className.trim().replaceAll(/\s+/g, '.') : '') + ' title=' + (control.title || '') + ' aria-label=' + (control.getAttribute('aria-label') || ''));
                    }
                  }
                  const emptySelect = [...document.querySelectorAll('select')].filter(select => select.options.length === 0).map(select => select.id || select.name || 'select');
					const smallTarget = width < 768 ? [...document.querySelectorAll('a[href],button,input:not([type="hidden"]),select,textarea,[role="button"],[role="switch"],[role="radio"],[role="tab"],.toggle,.check')].filter(element => !element.matches('.CodeMirror textarea') && visible(element) && (element.getBoundingClientRect().width < 44 || element.getBoundingClientRect().height < 44)).slice(0, 8).map(element => element.tagName.toLowerCase() + '.' + (typeof element.className === 'string' ? element.className.trim().replaceAll(/\s+/g, '.') : '') + ' text=' + element.innerText?.trim().slice(0, 40) + ' size=' + Math.round(element.getBoundingClientRect().width) + 'x' + Math.round(element.getBoundingClientRect().height) + ' parent=' + (element.parentElement?.className || element.parentElement?.tagName)) : [];
                  const compactTarget = width >= 768 ? [...document.querySelectorAll('.btn-sm,.input-sm,.toggle-sm,.tile-sm')].filter(element => visible(element) && (element.getBoundingClientRect().width < 24 || element.getBoundingClientRect().height < 24)).slice(0, 8).map(element => element.tagName.toLowerCase() + '.' + element.className.trim().replaceAll(/\s+/g, '.')) : [];
                  const overlaps = [];
                  const textOrInteractive = [...document.querySelectorAll('h1,h2,h3,h4,h5,h6,p,li,dt,dd,td,th,label,a[href],button,input:not([type="hidden"]),select,textarea,[role="button"]')].filter(visible);
                  for (let i = 0; i < textOrInteractive.length && overlaps.length < 8; i++) for (let j = i + 1; j < textOrInteractive.length && overlaps.length < 8; j++) {
                    const a = textOrInteractive[i], b = textOrInteractive[j];
                    if (a.contains(b) || b.contains(a)) continue;
                    if (a.closest('.modal,.toast,.nav-panel,.cookie-banner') || b.closest('.modal,.toast,.nav-panel,.cookie-banner')) continue;
                    const ar = a.getBoundingClientRect(), br = b.getBoundingClientRect();
                    if (Math.min(ar.right, br.right) - Math.max(ar.left, br.left) > 1 && Math.min(ar.bottom, br.bottom) - Math.max(ar.top, br.top) > 1) {
                      const describe = element => element.tagName.toLowerCase() + (element.id ? '#' + element.id : '') + (typeof element.className === 'string' && element.className.trim() ? '.' + element.className.trim().replaceAll(/\s+/g, '.') : '');
                      overlaps.push(describe(a) + '/' + describe(b));
                    }
                  }
                  const cards = [...document.querySelectorAll('.section-card')].filter(visible).sort((a, b) => a.getBoundingClientRect().top - b.getBoundingClientRect().top);
                  const cardGap = [];
                  const requiredGap = parseFloat(getComputedStyle(document.documentElement).fontSize) * 1.5;
                  for (let i = 0; i < cards.length; i++) for (let j = i + 1; j < cards.length; j++) {
                    if (cards[i].contains(cards[j]) || cards[j].contains(cards[i])) continue;
                    const first = cards[i].getBoundingClientRect(), second = cards[j].getBoundingClientRect();
                    const horizontalOverlap = Math.min(first.right, second.right) - Math.max(first.left, second.left);
                    const verticalOverlap = Math.min(first.bottom, second.bottom) - Math.max(first.top, second.top);
                    const verticalGap = Math.max(first.top - second.bottom, second.top - first.bottom);
                    const horizontalGap = Math.max(first.left - second.right, second.left - first.right);
                    if ((horizontalOverlap > 1 && verticalOverlap <= 1 && verticalGap >= 0 && verticalGap < requiredGap) || (verticalOverlap > 1 && horizontalOverlap <= 1 && horizontalGap >= 0 && horizontalGap < requiredGap)) cardGap.push(cards[i].id || 'section-card');
                  }
                  const actionGap = [...document.querySelectorAll('.form-actions')].filter(visible).filter(row => {
                    const next = row.nextElementSibling;
                    if (!next || !visible(next)) return false;
                    return next.getBoundingClientRect().top - row.getBoundingClientRect().bottom < parseFloat(getComputedStyle(document.documentElement).fontSize) * 1.5;
                  }).map(row => row.id || 'form-actions');
                  const customParts = [];
                  for (const part of document.querySelectorAll('.toggle-track,.toggle-thumb,.tile-icon,.tile-label,[role="radio"],[role="tab"]')) {
                    if (!visible(part)) continue;
                    const partBox = part.getBoundingClientRect();
                    const container = part.closest('.toggle,.tile,[role="radiogroup"],[role="tablist"]');
                    const containerBox = container?.getBoundingClientRect();
                    if (!partBox.width || !partBox.height || !containerBox || partBox.left < containerBox.left - 1 || partBox.right > containerBox.right + 1 || partBox.top < containerBox.top - 1 || partBox.bottom > containerBox.bottom + 1) customParts.push(part.className || part.tagName.toLowerCase());
                  }
					const rawPattern = /(^|\s)([a-z0-9_]+\.)+[a-z0-9_]+($|\s)|\b(?:undefined|null|NaN|TODO)\b|\[object Object\]|\{\{|\}\}/g;
					const uiText = document.body.cloneNode(true);
					uiText.querySelectorAll('code,pre,script,style').forEach(element => element.remove());
					const rawMatches = [...uiText.innerText.matchAll(rawPattern)].filter(match => match[0].trim() !== 'server.token').slice(0, 10).map(match => match[0] + ' … ' + uiText.innerText.slice(Math.max(0, match.index - 24), match.index + match[0].length + 24));
					const rawText = rawMatches.length > 0;
					return {scrollWidth: document.documentElement.scrollWidth, viewport: width, outside, unlabeled, emptySelect, smallTarget, compactTarget, overlaps, cardGap, actionGap, customParts, headingCount: document.querySelectorAll('h1').length, rawText, rawMatches};
                })()`))
					if err != nil {
						t.Errorf("inspect %s at %dx%d (%s, %s): %v", pagePath, size.width, size.height, theme.name, direction, err)
						continue
					}
					if result.ScrollWidth > result.Viewport || len(result.Outside) > 0 || len(result.Unlabeled) > 0 || len(result.EmptySelect) > 0 || len(result.SmallTarget) > 0 || len(result.CompactTarget) > 0 || len(result.Overlaps) > 0 || len(result.CardGap) > 0 || len(result.ActionGap) > 0 || len(result.CustomParts) > 0 || result.HeadingCount != 1 || result.RawText {
						t.Errorf("layout contract on %s at %dx%d (%s, %s): %#v", pagePath, size.width, size.height, theme.name, direction, result)
					}
					if size.width == 320 {
						issues, axeErr := chromedp.Run(ctx, chromedp.Evaluate[[]axeIssue](`(async () => {
                          const results = await axe.run(document, {runOnly: {type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']}});
                          return results.violations.map(issue => ({id: issue.id, impact: issue.impact, description: issue.description, nodeCount: issue.nodes.length, targets: issue.nodes.slice(0, 3).map(node => {const selector=node.target.join(' '),element=document.querySelector(selector),style=element&&getComputedStyle(element);return selector+' data='+JSON.stringify(node.any?.[0]?.data)+' colors='+(style?style.color+'/'+style.backgroundColor:'unknown')+' failure='+node.failureSummary?.slice(0,160);})}));
                        })()`, chromedp.EvalAwaitPromise))
						if axeErr != nil {
							t.Errorf("axe-core on %s (%s, %s): %v", pagePath, theme.name, direction, axeErr)
						} else if len(issues) > 0 {
							t.Errorf("axe-core violations on %s (%s, %s): %#v", pagePath, theme.name, direction, issues)
						}
					}
				}
			}
		}
	}
}

func TestNavigationDrawerLayout(t *testing.T) {
	paths := make([]string, 0, len(pageRoutes)+3)
	for _, route := range pageRoutes {
		paths = append(paths, route.path)
	}
	paths = append(paths, "/debug/components", "/debug/error500", "/e2e-layout-missing-page")
	ctx := authorizedBrowserContext(t)
	for _, pagePath := range paths {
		if err := chromedp.Do(ctx,
			chromedp.EmulateViewport(320, 640),
			chromedp.Navigate(browserBaseURL+pagePath),
			chromedp.WaitReady(chromedp.CSS("#mobile-navigation")),
			chromedp.Click(".nav-toggle"),
		); err != nil {
			t.Errorf("open navigation drawer on %s: %v", pagePath, err)
			continue
		}
		result, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]any](`(() => {
          const drawer = document.getElementById('mobile-navigation');
          const nav = [...document.querySelectorAll('#navigation a[href]')].map(link => link.href).sort();
          const drawerLinks = [...drawer.querySelectorAll('a[href]')].map(link => link.href).sort();
          let escapedFixedContext = false;
          for (let ancestor = drawer.parentElement; ancestor && ancestor !== document.body; ancestor = ancestor.parentElement) {
            const style = getComputedStyle(ancestor);
            if (style.transform !== 'none' || style.filter !== 'none' || style.backdropFilter !== 'none' || style.contain !== 'none' || style.willChange !== 'auto') escapedFixedContext = true;
          }
          return {
            height: drawer.getBoundingClientRect().height,
            viewport: window.innerHeight,
            allLinks: JSON.stringify(nav) === JSON.stringify(drawerLinks),
            directBody: drawer.parentElement === document.body && document.getElementById('mobile-navigation-overlay').parentElement === document.body,
            focusedFirstLink: document.activeElement === drawer.querySelector('.nav-close'),
            inertWhenOpen: drawer.inert === false,
            scrollLocked: getComputedStyle(document.body).overflow === 'hidden',
            escapedFixedContext
          };
        })()`))
		if err != nil {
			t.Errorf("measure navigation drawer on %s: %v", pagePath, err)
			continue
		}
		height, _ := result["height"].(float64)
		viewport, _ := result["viewport"].(float64)
		allLinks, _ := result["allLinks"].(bool)
		directBody, _ := result["directBody"].(bool)
		focusedFirstLink, _ := result["focusedFirstLink"].(bool)
		inertWhenOpen, _ := result["inertWhenOpen"].(bool)
		scrollLocked, _ := result["scrollLocked"].(bool)
		escaped, _ := result["escapedFixedContext"].(bool)
		if height < viewport || !allLinks || !directBody || !focusedFirstLink || !inertWhenOpen || !scrollLocked || escaped {
			t.Errorf("navigation drawer on %s: %#v", pagePath, result)
		}
		escapeErr := chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`document.dispatchEvent(new KeyboardEvent('keydown', {key: 'Escape', bubbles: true}))`))
		if escapeErr == nil {
			focusedFirstLink, escapeErr = chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => { const toggle = document.getElementById('nav-toggle'); return !toggle.checked && document.activeElement === toggle && document.getElementById('mobile-navigation').inert; })()`))
		}
		if escapeErr != nil || !focusedFirstLink {
			t.Errorf("Escape should close navigation and restore focus on %s: %v", pagePath, escapeErr)
		}
		scrimErr := chromedp.Do(ctx, chromedp.Click(".nav-toggle"), chromedp.Evaluate[chromedp.Void](`document.getElementById('mobile-navigation-overlay').click()`))
		if scrimErr == nil {
			focusedFirstLink, scrimErr = chromedp.Run(ctx, chromedp.Evaluate[bool](`!document.getElementById('nav-toggle').checked`))
		}
		if scrimErr != nil || !focusedFirstLink {
			t.Errorf("scrim should close navigation on %s: %v", pagePath, scrimErr)
		}
	}
}

func TestToastQueueDismissalAndEscaping(t *testing.T) {
	ctx := authorizedBrowserContext(t)
	if err := chromedp.Do(ctx,
		chromedp.EmulateViewport(1280, 900),
		chromedp.Navigate(browserBaseURL+"/"),
		chromedp.WaitReady(chromedp.CSS("#toast-container")),
	); err != nil {
		t.Fatalf("prepare toast queue: %v", err)
	}
	initialState, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => {
          for (let index = 0; index < 6; index += 1) window.showToast('toast ' + index, 'error');
          return document.querySelectorAll('#toast-container > .toast').length === 5 &&
            document.querySelectorAll('#toast-container [data-toast-id]').length === 5 &&
            document.querySelector('#toast-container .toast-progress') === null;
	        })()`))
	if err != nil {
		t.Fatalf("create queued manual-dismiss toasts: %v", err)
	}
	if !initialState {
		t.Fatal("error toasts should remain manual and the visible queue should stop at five")
	}
	queueIsBounded, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelectorAll('#toast-container > .toast').length === 5`))
	if err != nil || !queueIsBounded {
		t.Fatalf("toast limit is not five: %v", err)
	}
	if err := chromedp.Do(ctx,
		chromedp.Evaluate[chromedp.Void](`document.dispatchEvent(new KeyboardEvent('keydown', {key: 'Escape', bubbles: true}))`),
		chromedp.Sleep(250*time.Millisecond),
	); err != nil {
		t.Fatalf("dismiss topmost toast by Escape: %v", err)
	}
	queueAdvanced, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelectorAll('#toast-container > .toast').length === 5 && document.querySelector('#toast-container').textContent.includes('toast 5')`))
	if err != nil || !queueAdvanced {
		t.Fatalf("queued toast did not advance after dismissal: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`window.dismissAllToasts()`)); err != nil {
		t.Fatalf("dismiss all toasts: %v", err)
	}
	allDismissed, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelectorAll('#toast-container > .toast').length === 0`))
	if err != nil || !allDismissed {
		t.Fatalf("dismiss all toasts: %v", err)
	}
}

func TestLocalizedAndZoomedPageLayout(t *testing.T) {
	paths := make([]string, 0, len(pageRoutes)+1)
	for _, route := range pageRoutes {
		paths = append(paths, route.path)
	}
	paths = append(paths, "/debug/components")
	ctx := authorizedBrowserContext(t)
	if err := chromedp.Do(ctx,
		chromedp.Navigate(browserBaseURL+"/"),
		chromedp.WaitReady(chromedp.CSS("#cookie-consent")),
		chromedp.Click(chromedp.CSS(`#cookie-consent form:last-of-type button`)),
		chromedp.WaitNotPresent(chromedp.CSS("#cookie-consent")),
	); err != nil {
		t.Fatalf("accept preference-cookie consent before localized layout checks: %v", err)
	}
	for _, language := range []string{"en", "de", "es", "fr", "it", "ar"} {
		for _, pagePath := range paths {
			if err := chromedp.Do(ctx,
				chromedp.EmulateViewport(320, 640),
				chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
					_, err := cdp.Call(ctx, target, network.SetCookie, network.SetCookieParams{Name: "lang", Value: language, URL: browserBaseURL})
					return err
				}),
				chromedp.Navigate(browserBaseURL+pagePath),
				chromedp.WaitReady(chromedp.CSS("body")),
			); err != nil {
				t.Errorf("render %s in %s: %v", pagePath, language, err)
				continue
			}
			if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`document.documentElement.lang === `+strconv.Quote(language)+` && document.documentElement.dir === `+strconv.Quote(map[bool]string{true: "rtl", false: "ltr"}[language == "ar"]), chromedp.WithPollingTimeout(15*time.Second))); err != nil {
				t.Errorf("wait for %s locale on %s: %v", language, pagePath, err)
				continue
			}
			for _, width := range []int64{320, 768, 1280} {
				if err := chromedp.Do(ctx, chromedp.EmulateViewport(width, 800)); err != nil {
					t.Errorf("set %d viewport for %s in %s: %v", width, pagePath, language, err)
					continue
				}
				if width == 320 {
					if err := chromedp.Do(ctx, chromedp.Evaluate[chromedp.Void](`(() => {
                    document.documentElement.style.fontSize = '200%';
                    document.documentElement.style.overflowX = 'visible';
                    document.body.style.overflowX = 'visible';
                    if (document.getElementById('gallery-code')) document.getElementById('gallery-code').textContent = 'x'.repeat(64);
                    const onion = 'a'.repeat(62) + '.onion';
                    for (const element of document.querySelectorAll('.long-string')) element.textContent = onion;
                    for (const element of document.querySelectorAll('.api-token,.copy-value,.hash')) element.textContent = 'qts_' + 'A'.repeat(64);
                    const galleryCode = document.getElementById('gallery-code');
                    if (galleryCode && !document.getElementById('layout-stress-addresses')) {
                      const addresses = document.createElement('p');
                      addresses.id = 'layout-stress-addresses';
                      addresses.innerHTML = '<span class="onion-address">' + onion + '</span> <button class="btn" type="button" aria-label="Copy onion address">Copy</button> <span class="i2p-address">' + 'b'.repeat(52) + '.b32.i2p</span> <button class="btn" type="button" aria-label="Copy I2P address">Copy</button>';
                      galleryCode.closest('.section-card').append(addresses);
                    }
                    const wrappers = document.querySelectorAll('.table-wrapper');
                    const rows = wrappers[wrappers.length - 1]?.querySelector('tbody');
                    if (rows) rows.replaceChildren(...Array.from({length: 25}, (_, index) => {
                      const row = document.createElement('tr');
                      row.innerHTML = '<td>Stress item ' + (index + 1) + '</td><td>Available</td>';
                      return row;
                    }));
				  })()`)); err != nil {
						t.Errorf("apply zoom and stress content on %s in %s: %v", pagePath, language, err)
					}
				}
				result, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]any](`(() => {
                  const width = window.innerWidth;
                  const outside = [...document.body.querySelectorAll('*')].filter(element => {
					const style = getComputedStyle(element);
                    if (element.matches('.nav-checkbox,.nav-toggle') || element.classList.contains('skip-link') || style.display === 'none' || element.closest('.table-wrapper,.code-block,.code-content,.graphiql-container,#swagger-ui')) return false;
                    const box = element.getBoundingClientRect();
                    return box.width > 1 && box.height > 1 && (box.left < -1 || box.right > width + 1);
                  }).slice(0, 8).map(element => element.tagName.toLowerCase() + (element.className && typeof element.className === 'string' ? '.' + element.className.trim().replaceAll(/\s+/g, '.') : ''));
                  const candidates = [...document.body.querySelectorAll('*')].filter(element => {
                    const style = getComputedStyle(element);
                    if (style.display === 'none' || element.closest('.table-wrapper,.code-block,.code-content,#swagger-ui')) return false;
                    const box = element.getBoundingClientRect();
                    return box.width > 1 && box.height > 1 && (box.left < -1 || box.right > width + 1);
                  }).slice(0, 8).map(element => {
                    const box = element.getBoundingClientRect();
                    const style = getComputedStyle(element);
                    return {name: element.tagName.toLowerCase() + (typeof element.className === 'string' && element.className ? '.' + element.className.trim().replaceAll(/\s+/g, '.') : ''), left: Math.round(box.left), right: Math.round(box.right), display: style.display, visibility: style.visibility, position: style.position, inline: element.getAttribute('style'), parent: element.parentElement?.className || element.parentElement?.tagName};
                  });
                  const overflowing = [...document.body.querySelectorAll('*')].filter(element => {
                    const style = getComputedStyle(element);
                    if (style.display === 'none' || style.visibility === 'hidden' || element.closest('.table-wrapper,.code-block,.code-content,.graphiql-container,#swagger-ui')) return false;
                    return element.scrollWidth > element.clientWidth + 5 && ![...element.querySelectorAll('*')].some(child => child.scrollWidth > child.clientWidth + 5 && getComputedStyle(child).display !== 'none' && getComputedStyle(child).visibility !== 'hidden');
                  }).slice(0, 8).map(element => {
                    const box = element.getBoundingClientRect();
                    return {name: element.tagName.toLowerCase() + (typeof element.className === 'string' && element.className ? '.' + element.className.trim().replaceAll(/\s+/g, '.') : ''), text: element.innerText?.trim().slice(0, 60), left: Math.round(box.left), right: Math.round(box.right), scroll: element.scrollWidth, client: element.clientWidth, overflow: getComputedStyle(element).overflowX};
                  });
                  const listCounts = [...document.querySelectorAll('.table-wrapper tbody')].map(body => body.rows.length);
                  return {scrollWidth: document.documentElement.scrollWidth, viewport: width, outside, candidates, overflowing, language: document.documentElement.lang, direction: document.documentElement.dir, listCounts};
                })()`))
				if err != nil {
					t.Errorf("inspect zoomed layout on %s at %dpx in %s: %v", pagePath, width, language, err)
					continue
				}
				scrollWidth, _ := result["scrollWidth"].(float64)
				viewport, _ := result["viewport"].(float64)
				outside, _ := result["outside"].([]any)
				listCounts, _ := result["listCounts"].([]any)
				stressLists := len(listCounts) == 3
				if stressLists {
					for index, expected := range []float64{0, 1, 25} {
						actual, _ := listCounts[index].(float64)
						if actual != expected {
							stressLists = false
						}
					}
				}
				if scrollWidth > viewport || len(outside) > 0 || result["language"] != language || (language == "ar" && result["direction"] != "rtl") || (pagePath == "/debug/components" && !stressLists) {
					t.Errorf("localized zoomed layout on %s at %dpx in %s: %#v", pagePath, width, language, result)
				}
			}
		}
	}
}

func TestComponentGalleryAndToggleLayout(t *testing.T) {
	ctx := authorizedBrowserContext(t)

	for _, variant := range []struct{ name, theme, direction, language string }{
		{"dark-ltr", "dark", "ltr", "en"},
		{"light-ltr", "light", "ltr", "en"},
		{"dark-rtl", "dark", "rtl", "ar"},
		{"light-rtl", "light", "rtl", "ar"},
	} {
		if err := chromedp.Do(ctx,
			chromedp.Navigate(browserBaseURL+"/debug/components?variant="+variant.name),
			chromedp.WaitReady(chromedp.CSS("main")),
		); err != nil {
			t.Fatalf("render %s component gallery: %v", variant.name, err)
		}
		root, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]string](`({theme: document.documentElement.className, direction: document.documentElement.dir, language: document.documentElement.lang})`))
		if err != nil {
			t.Fatalf("inspect %s gallery root: %v", variant.name, err)
		}
		if !strings.Contains(root["theme"], "theme-"+variant.theme) || root["direction"] != variant.direction || root["language"] != variant.language {
			t.Errorf("gallery variant %s root = %#v", variant.name, root)
		}
	}
	for _, width := range []int64{320, 768, 1280} {
		if err := chromedp.Do(ctx,
			chromedp.EmulateViewport(width, 900),
			chromedp.Navigate(browserBaseURL+"/debug/components"),
			chromedp.WaitReady(chromedp.CSS("main")),
		); err != nil {
			t.Errorf("open component gallery at %dpx: %v", width, err)
			continue
		}
		failures, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => {
          const root = getComputedStyle(document.documentElement);
          const size = name => parseFloat(root.getPropertyValue('--size-' + name)) * 16;
          const expected = new Map([
            ['.btn-sm', innerWidth < 768 ? size('md') : size('sm')], ['.btn-lg', size('lg')], ['.btn-xl', size('xl')],
            ['.input-sm', innerWidth < 768 ? size('md') : size('sm')], ['.input-lg', size('lg')],
            ['.tile-sm', innerWidth < 768 ? size('md') : size('sm')], ['.tile-lg', size('lg')], ['.tile-xl', size('xl')],
            ['.badge-sm', size('sm')], ['.badge-lg', size('lg')]
          ]);
          const failures = [];
          for (const [selector, minHeight] of expected) {
            const element = document.querySelector(selector);
            if (element && element.getBoundingClientRect().height + 0.5 < minHeight) failures.push(selector + ' height=' + element.getBoundingClientRect().height + ' expected>=' + minHeight);
          }
			for (const selector of ['.icon-sm', '.icon:not([class*=icon-])', '.icon-lg', '.icon-xl']) {
            const element = document.querySelector(selector);
            if (element) {
              const sizeName = selector.includes('icon-sm') ? 'sm' : selector.includes('icon-lg') ? 'lg' : selector.includes('icon-xl') ? 'xl' : 'md';
				const iconSize = parseFloat(root.getPropertyValue('--icon-' + sizeName)) * 16;
				if (element.getBoundingClientRect().width + 0.5 < iconSize) failures.push(selector + ' width below ' + sizeName);
            }
          }
          return failures;
        })()`))
		if err != nil {
			t.Errorf("inspect component size matrix at %dpx: %v", width, err)
		} else if len(failures) > 0 {
			t.Errorf("component sizes at %dpx: %v", width, failures)
		}
	}

	for _, pagePath := range append(func() []string {
		paths := make([]string, 0, len(pageRoutes)+1)
		for _, route := range pageRoutes {
			paths = append(paths, route.path)
		}
		return paths
	}(), "/debug/components") {
		for _, width := range []int64{320, 768, 1280} {
			if err := chromedp.Do(ctx,
				chromedp.EmulateViewport(width, 800),
				chromedp.Navigate(browserBaseURL+pagePath),
				chromedp.WaitReady(chromedp.CSS("body")),
			); err != nil {
				t.Errorf("render %s at %dpx: %v", pagePath, width, err)
				continue
			}
			measurements, err := chromedp.Run(ctx, chromedp.Evaluate[[]toggleGeometry](`(() => {
              document.documentElement.style.overflowX = 'visible';
              document.body.style.overflowX = 'visible';
              const rootSize = parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
              return [...document.querySelectorAll('.toggle')].map(toggle => {
                const track = toggle.querySelector('.toggle-track');
                const thumb = toggle.querySelector('.toggle-thumb');
                if (!track || !thumb) return {trackWidth: 0, trackHeight: 0, thumbInside: false};
                const trackBox = track.getBoundingClientRect();
                const thumbBox = thumb.getBoundingClientRect();
                return {
                  trackWidth: trackBox.width / rootSize,
                  trackHeight: trackBox.height / rootSize,
                  thumbInside: thumbBox.left >= trackBox.left - 0.5 && thumbBox.right <= trackBox.right + 0.5 &&
                    thumbBox.top >= trackBox.top - 0.5 && thumbBox.bottom <= trackBox.bottom + 0.5
                };
              });
            })()`))
			if err != nil {
				t.Errorf("measure toggles on %s at %dpx: %v", pagePath, width, err)
				continue
			}
			if width == 320 {
				overflow, evalErr := chromedp.Run(ctx, chromedp.Evaluate[map[string]any](`(() => {
                  const viewport = window.innerWidth;
                  const elements = [...document.body.querySelectorAll('*')].filter(element => {
                    const style = getComputedStyle(element);
                    if (style.display === 'none' || style.visibility === 'hidden') return false;
                    const box = element.getBoundingClientRect();
                    return box.width > 1 && box.right > viewport + 1;
                  }).slice(0, 8).map(element => {
                    const box = element.getBoundingClientRect();
                    return {selector: element.tagName.toLowerCase() + (typeof element.className === 'string' && element.className ? '.' + element.className.trim().replaceAll(/\\s+/g, '.') : ''), right: box.right, width: box.width, text: element.innerText.trim().slice(0, 48)};
                  });
                  return {scrollWidth: document.documentElement.scrollWidth, viewport, elements};
                })()`))
				if evalErr != nil {
					t.Errorf("check overflow on %s at %dpx: %v", pagePath, width, evalErr)
				} else if overflow["scrollWidth"].(float64) > overflow["viewport"].(float64) {
					t.Errorf("%s overflows horizontally at %dpx with the overflow backstop disabled: %#v", pagePath, width, overflow)
				}
			}
			for index, measurement := range measurements {
				if measurement.TrackWidth < 2.5 || measurement.TrackHeight < 1.5 || !measurement.ThumbInside {
					t.Errorf("toggle %d on %s at %dpx has track %.2frem x %.2frem and thumbInside=%t", index, pagePath, width, measurement.TrackWidth, measurement.TrackHeight, measurement.ThumbInside)
				}
			}
		}
	}

	if err := chromedp.Do(ctx,
		chromedp.EmulateViewport(1280, 800),
		chromedp.Navigate(browserBaseURL+"/debug/components"),
		chromedp.WaitReady(chromedp.CSS("#gallery-dialog")),
		chromedp.Click(`#gallery-dialog-trigger`),
	); err != nil {
		t.Fatalf("open native modal specimen: %v", err)
	}
	modalState, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]bool](`(() => {
      const dialog = document.querySelector('#gallery-dialog');
      const backdrop = getComputedStyle(dialog, '::backdrop').backgroundColor;
      return {open: dialog.matches(':modal'), backdrop: backdrop !== 'rgba(0, 0, 0, 0)' && backdrop !== 'transparent', labelled: dialog.getAttribute('aria-modal') === 'true' && Boolean(document.getElementById(dialog.getAttribute('aria-labelledby'))), scrollLocked: getComputedStyle(document.body).overflowY === 'hidden'};
    })()`))
	if err != nil || !modalState["open"] || !modalState["backdrop"] || !modalState["labelled"] || !modalState["scrollLocked"] {
		t.Fatalf("modal state = %#v, error=%v", modalState, err)
	}
	if err := chromedp.Do(ctx, chromedp.Focus(`#gallery-dialog form:last-of-type button`)); err != nil {
		t.Fatalf("focus the last modal action: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
		if _, err := cdp.Call(ctx, target, input.DispatchKeyEvent, input.DispatchKeyEventParams{Type: input.DispatchKeyEventTypeKeyDown, Key: "Tab", Code: "Tab"}); err != nil {
			return err
		}
		_, err := cdp.Call(ctx, target, input.DispatchKeyEvent, input.DispatchKeyEventParams{Type: input.DispatchKeyEventTypeKeyUp, Key: "Tab", Code: "Tab"})
		return err
	})); err != nil {
		t.Fatalf("tab through the modal focus trap: %v", err)
	}
	wrapped, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.activeElement === document.querySelector('#gallery-dialog form:first-of-type button')`))
	if err != nil || !wrapped {
		t.Errorf("Tab did not wrap focus to the first modal action (wrapped=%t, error=%v)", wrapped, err)
	}
	if err := chromedp.Do(ctx, chromedp.MouseClickXY(1, 1)); err != nil {
		t.Fatalf("click modal backdrop: %v", err)
	}
	stillOpen, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelector('#gallery-dialog').open`))
	if err != nil || stillOpen {
		t.Errorf("backdrop click left the modal open (open=%t, error=%v)", stillOpen, err)
	}
	focusReturned, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.activeElement === document.getElementById('gallery-dialog-trigger')`))
	if err != nil || !focusReturned {
		t.Errorf("closing the modal did not restore trigger focus (restored=%t, error=%v)", focusReturned, err)
	}
}

// Tier 2 uses Chromium with script execution disabled and exercises native GET navigation and forms.
func TestTier2NoJavaScriptBrowserFlows(t *testing.T) {
	ctx := browserContext(t, true)
	step := func(name string, actions ...chromedp.Action[chromedp.Void]) {
		t.Helper()
		stepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := chromedp.Do(stepCtx, actions...); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	step("open the no-JS home page", chromedp.Navigate(browserBaseURL+"/"))
	step("wait for the no-JS cookie consent banner", chromedp.WaitReady(chromedp.CSS("#cookie-consent")))
	step("submit cookie consent without JavaScript", chromedp.Click(chromedp.CSS(`#cookie-consent form:last-of-type button`)))
	step("wait for cookie consent to close", chromedp.WaitNotPresent(chromedp.CSS("#cookie-consent")))
	step("wait for the no-JS category filter", chromedp.WaitReady(chromedp.ID("category")))
	step("select the programming category without JavaScript", chromedp.SetValue(chromedp.ID("category"), "programming"))
	step("submit category filter without JavaScript", chromedp.Click(chromedp.CSS(`form[action="/"] button[type="submit"]`)))
	step("wait for the native filter navigation", chromedp.Sleep(250*time.Millisecond))
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`new URLSearchParams(location.search).get('category') === 'programming'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for server-rendered category filter without JavaScript: %v", err)
	}
	html, err := chromedp.Run(ctx, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"programming", "Filter quotes", "Quote ", `<title>`, `id="main-content"`} {
		if !strings.Contains(html, fragment) {
			t.Errorf("no-JS page missing %q", fragment)
		}
	}
	hrefResult, err := chromedp.Run(ctx, chromedp.AttributeValue(chromedp.CSS("a[href^='/quotes/']"), "href"))
	if err != nil {
		t.Fatalf("find quote detail link without JavaScript: %v", err)
	}
	href := hrefResult.Value
	if href == "" {
		t.Fatal("server-rendered quote detail link was empty")
	}
	if err := chromedp.Do(ctx, chromedp.Click(chromedp.CSS("a[href^='/quotes/']")), chromedp.WaitReady(chromedp.CSS("html"))); err != nil {
		t.Fatalf("follow quote detail link without JavaScript: %v", err)
	}
	html, err = chromedp.Run(ctx, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, "<title>Quote ") || !strings.Contains(html, "blockquote") {
		t.Fatalf("quote detail flow did not render in no-JS browser")
	}
	if err := chromedp.Do(ctx,
		chromedp.Navigate(browserBaseURL+"/?category=programming&author=Quotes%20Project"),
	); err != nil {
		t.Fatalf("filter by author without JavaScript: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Sleep(250*time.Millisecond)); err != nil {
		t.Fatalf("wait for no-JS author filter navigation: %v", err)
	}
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`new URLSearchParams(location.search).get('author') === 'Quotes Project'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for no-JS author filter results: %v", err)
	}
	filteredAuthor, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`(() => { const items = [...document.querySelectorAll('[aria-label="Quotes"] [role="listitem"]')]; return new URLSearchParams(location.search).get('author') === 'Quotes Project' && items.length === 1 && items[0].classList.contains('empty-state') && items[0].innerText.includes('No quotes match your filters.'); })()`))
	if err != nil || !filteredAuthor {
		t.Errorf("no-JS author filter did not render the expected empty state (match=%t, error=%v)", filteredAuthor, err)
	}
	step("open the first no-JS quote page", chromedp.Navigate(browserBaseURL+"/?category=programming&limit=10&page=1"))
	step("wait for the first no-JS quote page", chromedp.Sleep(250*time.Millisecond))
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`location.search.includes('category=programming') && location.search.includes('limit=10') && location.search.includes('page=1')`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for first no-JS quote page: %v", err)
	}
	step("wait for no-JS pagination", chromedp.WaitReady(chromedp.CSS(`nav.cluster a[href*="page=2"]`)))
	step("follow no-JS quote pagination", chromedp.Click(chromedp.CSS(`nav.cluster a[href*="page=2"]`)))
	step("wait for no-JS page-two navigation", chromedp.Sleep(250*time.Millisecond))
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`new URLSearchParams(location.search).get('page') === '2' && new URLSearchParams(location.search).get('limit') === '10'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for page-two pagination without JavaScript: %v", err)
	}
	step("wait for server-rendered page-two quotes", chromedp.WaitReady(chromedp.CSS(`[aria-label="Quotes"]`)))
	if err := chromedp.Do(ctx, chromedp.WaitReady(chromedp.CSS("body"))); err != nil {
		t.Fatalf("verify page-two document without JavaScript: %v", err)
	}
	pageNumber, err := chromedp.Run(ctx, chromedp.Evaluate[string](`new URLSearchParams(location.search).get('page')`))
	pageLimit, limitErr := chromedp.Run(ctx, chromedp.Evaluate[string](`new URLSearchParams(location.search).get('limit')`))
	if err != nil || pageNumber != "2" || limitErr != nil || pageLimit != "10" {
		t.Errorf("no-JS pagination landed on page %q with limit %q (errors: page=%v limit=%v)", pageNumber, pageLimit, err, limitErr)
	}
	if err := chromedp.Do(ctx,
		chromedp.Click(chromedp.CSS(`a[href="/random?category=programming"]`)),
		chromedp.WaitReady(chromedp.CSS("main blockquote")),
	); err != nil {
		t.Fatalf("follow random programming quote link without JavaScript: %v", err)
	}
	randomCategory, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`new URL(document.querySelector('main nav a[href^="/random?category="]').href).searchParams.get('category') === 'programming'`))
	if err != nil || !randomCategory {
		t.Errorf("no-JS random quote did not retain the programming category (match=%t, error=%v)", randomCategory, err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/server/preferences", strings.NewReader("theme=light&csrf_token=invalid"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Errorf("CSRF rejected without JavaScript, status=%d want 403", response.StatusCode)
	}
	web := newWebClient(t)
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	consentPage, err := web.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	consentBody, err := io.ReadAll(consentPage.Body)
	_ = consentPage.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	consentForm := findDynamicForm(t, string(consentBody), "/server/consent", "")
	consentForm.values.Set("choice", "accept")
	consentResponse, err := submitWebForm(web, consentForm)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, consentResponse.Body)
	_ = consentResponse.Body.Close()
	if consentResponse.StatusCode != http.StatusSeeOther {
		t.Fatalf("no-JS consent acceptance status=%d", consentResponse.StatusCode)
	}
	preferences, err := web.Get(baseURL + "/server/preferences")
	if err != nil {
		t.Fatal(err)
	}
	if preferences.StatusCode != http.StatusOK {
		t.Fatalf("preferences page status=%d", preferences.StatusCode)
	}
	preferencesBody, err := io.ReadAll(preferences.Body)
	_ = preferences.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	invalidTheme := findLastDynamicForm(t, string(preferencesBody), "/server/preferences", "")
	invalidTheme.values.Set("theme", "invalid")
	web.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	invalidResponse, err := submitWebForm(web, invalidTheme)
	if err != nil {
		t.Fatal(err)
	}
	invalidBody, err := io.ReadAll(invalidResponse.Body)
	_ = invalidResponse.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if invalidResponse.StatusCode != http.StatusSeeOther {
		t.Errorf("no-JS preferences save status=%d location=%q; %s; want 303", invalidResponse.StatusCode, invalidResponse.Header.Get("Location"), safeBodySummary(invalidBody))
	}
	web.CheckRedirect = nil
	if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+"/server/preferences"), chromedp.WaitReady(chromedp.CSS("html"))); err != nil {
		t.Fatal(err)
	}
	html, err = chromedp.Run(ctx, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, `name="csrf_token"`) || !strings.Contains(html, `name="theme"`) {
		t.Fatalf("preferences form is not server-rendered with CSRF in no-JS browser")
	}
	for _, page := range pageRoutes {
		if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+page.path), chromedp.WaitReady(chromedp.CSS("body"))); err != nil {
			t.Errorf("open %s without JavaScript: %v", page.path, err)
			continue
		}
		title, err := chromedp.Run(ctx, chromedp.Title())
		if err != nil || title == "" {
			t.Errorf("%s has no server-rendered title without JavaScript (title=%q, error=%v)", page.path, title, err)
		}
		content, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('main')?.innerText || ''`))
		if err != nil || strings.TrimSpace(content) == "" {
			t.Errorf("%s has no server-rendered main content without JavaScript (error=%v)", page.path, err)
		}
	}
	statusPath, privateSummary, privateSteps := createSecurityReportStatusPath(t, "nojs")
	if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+statusPath), chromedp.WaitReady(chromedp.CSS("main"))); err != nil {
		t.Fatal("opening the one-shot security report status page without JavaScript failed")
	}
	statusTitle, err := chromedp.Run(ctx, chromedp.Title())
	if err != nil || !strings.HasPrefix(statusTitle, "Security report status") {
		t.Errorf("no-JS security status page title=%q; title read failed=%t", statusTitle, err != nil)
	}
	statusContent, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('main')?.innerText || ''`))
	if err != nil || !strings.Contains(statusContent, "Received") {
		t.Errorf("no-JS security status page did not render its received state (content read failed=%t)", err != nil)
	}
	if strings.Contains(statusContent, privateSummary) || strings.Contains(statusContent, privateSteps) || strings.Contains(statusContent, "researcher-nojs@quotes.test") {
		t.Error("no-JS security status page exposed private report or researcher data")
	}
	assertSecurityStatusTokenConsumed(t, statusPath)
}

// Tier 3 exercises the responsive frontend and progressive enhancement with JavaScript enabled.
func TestTier3FullBrowserFlowAndPageCrawl(t *testing.T) {
	ctx := browserContext(t, false)
	var jsErrors []string
	if err := chromedp.Do(ctx,
		chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
			script := `(() => {
              window.__e2eErrors = [];
              window.addEventListener('error', e => window.__e2eErrors.push(e.message || 'resource error'));
              window.addEventListener('unhandledrejection', e => window.__e2eErrors.push(String(e.reason)));
              const consoleError = console.error.bind(console);
              console.error = (...args) => {
                window.__e2eErrors.push('console.error ' + args.map(String).join(' '));
                consoleError(...args);
              };
              const fetchOriginal = window.fetch;
              if (fetchOriginal) window.fetch = (...args) => fetchOriginal(...args).then(r => {
                if (!r.ok) window.__e2eErrors.push('fetch ' + r.status + ' ' + r.url);
                return r;
              });
              const sendOriginal = XMLHttpRequest.prototype.send;
              XMLHttpRequest.prototype.send = function(...args) {
                this.addEventListener('loadend', () => { if (this.status >= 400 || this.status === 0) window.__e2eErrors.push('xhr ' + this.status + ' ' + this.responseURL); });
                return sendOriginal.apply(this, args);
              };
            })()`
			_, err := cdp.Call(ctx, target, page.AddScriptToEvaluateOnNewDocument, page.AddScriptToEvaluateOnNewDocumentParams{Source: script})
			return err
		}),
		chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
			_, err := cdp.Call(ctx, target, network.SetBypassServiceWorker, network.SetBypassServiceWorkerParams{Bypass: true})
			return err
		}),
		chromedp.Navigate(browserBaseURL+"/"),
		chromedp.WaitReady(chromedp.CSS("body")),
		chromedp.Click(`#cookie-consent form:last-of-type button`),
		chromedp.WaitNotPresent(chromedp.CSS("#cookie-consent")),
	); err != nil {
		t.Fatalf("initialize browser and accept preference-cookie consent: %v", err)
	}

	for _, tc := range pageRoutes {
		if tc.path == "/" {
			continue
		}
		if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+tc.path)); err != nil {
			t.Errorf("navigate %s: %v", tc.path, err)
			continue
		}
		if err := chromedp.Do(ctx, chromedp.WaitReady(chromedp.CSS("html"))); err != nil {
			t.Errorf("wait for %s to render: %v", tc.path, err)
			continue
		}
		title, err := chromedp.Run(ctx, chromedp.Title())
		if err != nil {
			t.Errorf("read title for %s: %v", tc.path, err)
			continue
		}
		langResult, err := chromedp.Run(ctx, chromedp.AttributeValue(chromedp.CSS("html"), "lang"))
		if err != nil {
			t.Errorf("read language for %s: %v", tc.path, err)
			continue
		}
		lang := langResult.Value
		if title == "" || lang == "" {
			t.Errorf("%s missing title or language (title=%q lang=%q)", tc.path, title, lang)
		}
		pageErrors, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`window.__e2eErrors || []`))
		if err == nil && len(pageErrors) != 0 {
			t.Errorf("browser errors on %s: %v", tc.path, pageErrors)
		}
	}
	statusPath, privateSummary, privateSteps := createSecurityReportStatusPath(t, "fulljs")
	if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+statusPath), chromedp.WaitReady(chromedp.CSS("main"))); err != nil {
		t.Fatal("opening the one-shot security report status page with JavaScript failed")
	}
	statusTitle, err := chromedp.Run(ctx, chromedp.Title())
	if err != nil || !strings.HasPrefix(statusTitle, "Security report status") {
		t.Errorf("full-JS security status page title=%q; title read failed=%t", statusTitle, err != nil)
	}
	statusContent, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('main')?.innerText || ''`))
	if err != nil || !strings.Contains(statusContent, "Received") {
		t.Errorf("full-JS security status page did not render its received state (content read failed=%t)", err != nil)
	}
	if strings.Contains(statusContent, privateSummary) || strings.Contains(statusContent, privateSteps) || strings.Contains(statusContent, "researcher-fulljs@quotes.test") {
		t.Error("full-JS security status page exposed private report or researcher data")
	}
	pageErrors, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`window.__e2eErrors || []`))
	if err != nil || len(pageErrors) != 0 {
		t.Errorf("full-JS security status page browser errors=%v evaluation error=%v", pageErrors, err)
	}
	assertSecurityStatusTokenConsumed(t, statusPath)

	if err := chromedp.Do(ctx,
		chromedp.Navigate(browserBaseURL+"/server/preferences"),
		chromedp.SetValue(chromedp.ID("lang"), "fr"),
		chromedp.Click(chromedp.CSS(`form:has(#lang) button[type="submit"]`)),
		chromedp.WaitVisible(chromedp.CSS(`html[lang="fr"]`)),
	); err != nil {
		t.Fatalf("browser preference form: %v", err)
	}
	langResult, langErr := chromedp.Run(ctx, chromedp.AttributeValue(chromedp.CSS("html"), "lang"))
	if langErr == nil && langResult.Value != "fr" {
		t.Errorf("language form left document language %q, want fr", langResult.Value)
	}

	backgrounds := make(map[string]string)
	for _, theme := range []string{"dark", "light", "auto"} {
		actions := []chromedp.Action[chromedp.Void]{
			chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
				_, err := cdp.Call(ctx, target, network.SetCookie, network.SetCookieParams{Name: "theme", Value: theme, URL: browserBaseURL})
				return err
			}),
		}
		if theme == "auto" {
			actions = append(actions, chromedp.Func(func(ctx context.Context, target *chromedp.Target) error {
				_, err := cdp.Call(ctx, target, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{Features: []*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: "light"}}})
				return err
			}))
		}
		actions = append(actions, chromedp.Navigate(browserBaseURL+"/"))
		if err := chromedp.Do(ctx, actions...); err != nil {
			t.Errorf("render %s theme: %v", theme, err)
			continue
		}
		background, err := chromedp.Run(ctx, chromedp.Evaluate[string](`getComputedStyle(document.body).backgroundColor`))
		if err != nil {
			t.Errorf("read %s theme background: %v", theme, err)
			continue
		}
		backgrounds[theme] = background
		if background == "" {
			t.Errorf("%s theme has no computed body background", theme)
		}
	}
	if backgrounds["dark"] == backgrounds["light"] {
		t.Errorf("dark and light themes have the same computed background %q", backgrounds["dark"])
	}
	if backgrounds["auto"] != backgrounds["light"] {
		t.Errorf("auto theme under prefers-color-scheme:light has background %q, want %q", backgrounds["auto"], backgrounds["light"])
	}

	if err := chromedp.Do(ctx,
		chromedp.EmulateViewport(375, 812),
		chromedp.Navigate(browserBaseURL+"/"),
	); err != nil {
		t.Errorf("responsive viewport: %v", err)
	}
	overflow, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.documentElement.scrollWidth > window.innerWidth`))
	if err == nil && overflow {
		t.Error("375px viewport has horizontal page overflow")
	}
	jsErrors, err = chromedp.Run(ctx, chromedp.Evaluate[[]string](`window.__e2eErrors || []`))
	if err != nil {
		t.Errorf("read browser errors: %v", err)
	} else if len(jsErrors) != 0 {
		t.Errorf("browser console/runtime errors: %v", jsErrors)
	}
	navLinks, err := chromedp.Run(ctx, chromedp.Evaluate[int](`document.querySelectorAll('#navigation a').length`))
	if err != nil {
		t.Errorf("read mobile navigation: %v", err)
	} else if navLinks == 0 {
		t.Error("navigation is unavailable at the 375px viewport")
	}
}

func TestTier3QuoteFeatureFlows(t *testing.T) {
	ctx := browserContext(t, false)
	if err := chromedp.Do(ctx,
		chromedp.Navigate(browserBaseURL+"/"),
		chromedp.WaitReady(chromedp.CSS("#cookie-consent")),
		chromedp.Click(chromedp.CSS(`#cookie-consent form:last-of-type button`)),
		chromedp.WaitNotPresent(chromedp.CSS("#cookie-consent")),
		chromedp.WaitReady(chromedp.CSS("#category")),
		chromedp.SetValue(chromedp.ID("category"), "programming"),
		chromedp.SetValue(chromedp.ID("author"), "Quotes Project"),
		chromedp.Click(chromedp.CSS(`form[action="/"] button[type="submit"]`)),
	); err != nil {
		t.Fatalf("filter programming quotes by author in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Sleep(250*time.Millisecond)); err != nil {
		t.Fatalf("wait for browser filter navigation: %v", err)
	}
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`location.pathname === '/' && new URLSearchParams(location.search).get('category') === 'programming' && new URLSearchParams(location.search).get('author') === 'Quotes Project'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for programming and author filters in the browser URL: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitReady(chromedp.CSS(`[aria-label="Quotes"]`))); err != nil {
		t.Fatalf("wait for filtered quote results in the browser: %v", err)
	}
	filtered, err := chromedp.Run(ctx, chromedp.Evaluate[map[string]any](`(() => {
      const items = [...document.querySelectorAll('[aria-label="Quotes"] [role="listitem"]')];
		return {url: location.pathname + location.search, count: items.length, empty: items.length === 1 && items[0].classList.contains('empty-state') && items[0].innerText.includes('No quotes match your filters.')};
    })()`))
	if err != nil || !strings.Contains(fmt.Sprint(filtered["url"]), "category=programming") || !strings.Contains(fmt.Sprint(filtered["url"]), "author=Quotes+Project") || filtered["count"] != float64(1) || filtered["empty"] != true {
		t.Fatalf("filtered browser results = %#v, error=%v", filtered, err)
	}

	if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+"/?category=programming&limit=10&page=1")); err != nil {
		t.Fatalf("open first quote page in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Sleep(250*time.Millisecond)); err != nil {
		t.Fatalf("wait for first quote page navigation in the browser: %v", err)
	}
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`location.search.includes('category=programming') && new URLSearchParams(location.search).get('limit') === '10' && new URLSearchParams(location.search).get('page') === '1'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for first quote page in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitReady(chromedp.CSS(`nav.cluster a[href*="page=2"]`))); err != nil {
		t.Fatalf("wait for quote pagination in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Click(chromedp.CSS(`nav.cluster a[href*="page=2"]`))); err != nil {
		t.Fatalf("follow quote pagination in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Sleep(250*time.Millisecond)); err != nil {
		t.Fatalf("wait for page-two navigation in the browser: %v", err)
	}
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`new URLSearchParams(location.search).get('page') === '2' && new URLSearchParams(location.search).get('limit') === '10'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for page-two quote results in the browser: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.WaitReady(chromedp.CSS(`[aria-label="Quotes"]`))); err != nil {
		t.Fatalf("wait for quote cards on page two: %v", err)
	}
	pageNumber, err := chromedp.Run(ctx, chromedp.Evaluate[string](`new URLSearchParams(location.search).get('page')`))
	pageLimit, limitErr := chromedp.Run(ctx, chromedp.Evaluate[string](`new URLSearchParams(location.search).get('limit')`))
	if err != nil || pageNumber != "2" || limitErr != nil || pageLimit != "10" {
		t.Fatalf("pagination landed on page %q with limit %q (errors: page=%v limit=%v)", pageNumber, pageLimit, err, limitErr)
	}

	quotePath, err := chromedp.Run(ctx, chromedp.AttributeValue(chromedp.CSS(`[aria-label="Quotes"] a[href^="/quotes/"]`), "href"))
	if err != nil || quotePath.Value == "" {
		t.Fatalf("find a quote detail link on page two: %v", err)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+quotePath.Value), chromedp.WaitReady(chromedp.CSS("main blockquote"))); err != nil {
		t.Fatalf("open quote detail in the browser: %v", err)
	}
	detail, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('main blockquote').innerText.trim()`))
	if err != nil || strings.TrimSpace(detail) == "" {
		t.Fatalf("quote detail failed to render, error=%v", err)
	}
	quoteID := strings.TrimPrefix(quotePath.Value, browserBaseURL)
	apiRequest, err := http.NewRequest(http.MethodGet, baseURL+"/api/v1"+quoteID, nil)
	if err != nil {
		t.Fatalf("create quote API request for %s: %v", quoteID, err)
	}
	apiRequest.Header.Set("Accept", "application/json")
	apiResponse, err := client.Do(apiRequest)
	if err != nil {
		t.Fatalf("read quote API response for %s: %v", quoteID, err)
	}
	var apiQuote struct {
		Data struct {
			Quote string `json:"quote"`
		} `json:"data"`
	}
	decodeErr := json.NewDecoder(apiResponse.Body).Decode(&apiQuote)
	_ = apiResponse.Body.Close()
	if apiResponse.StatusCode != http.StatusOK || decodeErr != nil || !strings.Contains(detail, apiQuote.Data.Quote) {
		t.Fatalf("browser quote detail/API mismatch: status=%d decode=%v", apiResponse.StatusCode, decodeErr)
	}

	if err := chromedp.Do(ctx,
		chromedp.Navigate(browserBaseURL+"/random?category=programming"),
		chromedp.WaitReady(chromedp.CSS("main blockquote")),
	); err != nil {
		t.Fatalf("open random programming quote in the browser: %v", err)
	}
	if _, err := chromedp.Run(ctx, chromedp.Poll[bool](`location.pathname === '/random' && new URLSearchParams(location.search).get('category') === 'programming'`, chromedp.WithPollingTimeout(15*time.Second))); err != nil {
		t.Fatalf("wait for the filtered random quote URL: %v", err)
	}
	randomCategory, err := chromedp.Run(ctx, chromedp.Evaluate[bool](`document.querySelector('main').innerText.toLowerCase().includes('programming')`))
	if err != nil || !randomCategory {
		t.Fatalf("random category page lacks programming category (match=%t, error=%v)", randomCategory, err)
	}

	response, err := client.Get(baseURL + "/quotes/999999")
	if err != nil {
		t.Fatalf("request unknown quote page: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Errorf("unknown quote status=%d, want 404", response.StatusCode)
	}
	if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+"/quotes/999999"), chromedp.WaitReady(chromedp.CSS("main"))); err != nil {
		t.Fatalf("render unknown quote error page: %v", err)
	}
	notFound, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.querySelector('main').innerText`))
	if err != nil || !strings.Contains(notFound, "That quote is not available.") {
		t.Errorf("unknown quote page did not show the not-found message, error=%v", err)
	}
}

func TestTier3InternalLinkCrawl(t *testing.T) {
	ctx := browserContext(t, false)
	queue := []string{"/"}
	visited := make(map[string]struct{})
	for len(queue) > 0 {
		path := queue[0]
		queue = queue[1:]
		if _, exists := visited[path]; exists {
			continue
		}
		visited[path] = struct{}{}
		if len(visited) > 500 {
			t.Fatalf("internal crawl exceeded 500 unique URLs; last URL %q", path)
		}
		response, err := client.Get(baseURL + path)
		if err != nil {
			t.Errorf("crawl request %s: %v", path, err)
			continue
		}
		_ = response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 400 {
			t.Errorf("internal link %s returned HTTP %d", path, response.StatusCode)
			continue
		}
		if err := chromedp.Do(ctx, chromedp.Navigate(browserBaseURL+path), chromedp.WaitReady(chromedp.CSS("body"))); err != nil {
			t.Errorf("browser crawl %s: %v", path, err)
			continue
		}
		content, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.body.innerText`))
		if err != nil || strings.TrimSpace(content) == "" {
			t.Errorf("internal link %s rendered empty content (error=%v)", path, err)
			continue
		}
		links, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`(() => [...document.querySelectorAll('a[href]')].map(link => {
          const url = new URL(link.href, location.href);
          return url.origin === location.origin ? url.pathname + url.search : '';
        }).filter(path => path && path.startsWith('/')) )()`))
		if err != nil {
			t.Errorf("read internal links from %s: %v", path, err)
			continue
		}
		for _, link := range links {
			if _, exists := visited[link]; !exists {
				queue = append(queue, link)
			}
		}
	}
	if len(visited) < 2 {
		t.Errorf("internal crawl followed only %d URL(s); expected linked pages beyond the starting home page", len(visited))
	}
}

func TestStaticAssetsAndContentNegotiation(t *testing.T) {
	for _, path := range []string{"/static/css/common.css", "/static/js/app.js", "/manifest.json", "/sw.js", "/robots.txt", "/sitemap.xml", "/.well-known/security.txt"} {
		response, err := client.Get(baseURL + path)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			continue
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Errorf("GET %s status=%d", path, response.StatusCode)
		}
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/server/preferences", strings.NewReader("theme=light&csrf_token=invalid"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Errorf("preferences POST without a valid CSRF cookie status=%d, want 403", response.StatusCode)
	}
	for _, tc := range []struct{ path, accept, contentType string }{
		{"/", "text/html", "text/html"},
		{"/api/v1/quotes", "application/json", "application/json"},
		{"/api/v1/quotes.txt", "text/plain", "text/plain"},
	} {
		path := tc.path
		request, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Accept", tc.accept)
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("GET %s (%s): %v", path, tc.accept, err)
			continue
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), tc.contentType) {
			t.Errorf("GET %s Accept %s: status=%d content-type=%q", path, tc.accept, response.StatusCode, response.Header.Get("Content-Type"))
		}
	}
	if _, err := url.Parse(baseURL); err != nil {
		t.Fatalf("invalid base URL: %v", err)
	}
}
