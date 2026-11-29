package server

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/contact"
	"github.com/apimgr/quotes/src/database"
	htmlnode "golang.org/x/net/html"
)

func TestRegisteredHTMLPagesConformToAISpec(t *testing.T) {
	handler := testHandler(t)
	pagePaths := make([]string, 0, len(pageRegistry))
	for path := range registeredPagePaths() {
		if path != "/server/contact" && !strings.HasPrefix(path, "/debug/") {
			pagePaths = append(pagePaths, path)
		}
	}
	for _, path := range pagePaths {
		t.Run(path, func(t *testing.T) {
			request := browserRequest(http.MethodGet, path, nil)
			request.RemoteAddr = conformanceClientAddress(path)
			request.Header.Set("Accept", "text/html")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
				t.Fatalf("page response: status=%d content-type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
			}
			assertPageConformance(t, handler, path, request.Host, response.Body.String())
		})
	}
	request := browserRequest(http.MethodGet, "/debug/components", nil)
	response := httptest.NewRecorder()
	componentGalleryPage(response, request)
	assertPageConformance(t, nil, request.URL.Path, request.Host, response.Body.String())
	for _, required := range []string{
		"btn-spinner", "input-sm", "input-lg", "toggle-lg", "check-box", "tile-xl",
		"badge-warning", "alert-error", "toast-warning", "data-state=\"closing\"",
		"aria-sort=\"ascending\"", "aria-current=\"page\"", "hub-link", "info-list",
		"empty-state-xl", "site-banner-error", "icon-xl", "cookie-banner", "code-block",
		"long-string", "stats-grid", "feature-list", "node-list", "skip-link",
		"?variant=dark-ltr", "?variant=light-ltr", "?variant=dark-rtl", "?variant=light-rtl",
	} {
		if !strings.Contains(response.Body.String(), required) {
			t.Errorf("component gallery is missing required catalog/state sample %q", required)
		}
	}
}

func TestComponentGalleryThemeAndDirectionVariants(t *testing.T) {
	for _, variant := range []struct {
		name, theme, direction, lang string
	}{
		{name: "dark-ltr", theme: "dark", direction: "ltr", lang: "en"},
		{name: "light-ltr", theme: "light", direction: "ltr", lang: "en"},
		{name: "dark-rtl", theme: "dark", direction: "rtl", lang: "ar"},
		{name: "light-rtl", theme: "light", direction: "rtl", lang: "ar"},
	} {
		t.Run(variant.name, func(t *testing.T) {
			request := browserRequest(http.MethodGet, "/debug/components?variant="+variant.name, nil)
			response := httptest.NewRecorder()
			componentGalleryPage(response, request)
			wantRoot := `<html lang="` + variant.lang + `" dir="` + variant.direction + `" class="theme-` + variant.theme + `">`
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), wantRoot) {
				t.Fatalf("gallery variant returned status %d or missing root %q: %s", response.Code, wantRoot, response.Body.String())
			}
			if strings.Contains(response.Body.String(), `<iframe`) {
				t.Fatal("gallery variant recursively embedded the variant index")
			}
		})
	}
}

func TestContactPageConformsToAISpec(t *testing.T) {
	databaseStore, err := database.OpenSQLite(filepath.Join(t.TempDir(), "contact.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = databaseStore.Close() })
	options := contact.DefaultOptions()
	options.EncryptionKey = make([]byte, 32)
	options.Enabled = true
	options.SecurityRecipient = "security@example.test"
	service, err := contact.New(context.Background(), databaseStore, options)
	if err != nil {
		t.Fatal(err)
	}
	contactHandler := injectSSRAssets(ContactHandler(service, ContactHTTPOptions{
		Enabled: true,
		Types:   []string{"abuse", "dmca", "privacy"},
	}), "test")
	request := browserRequest(http.MethodGet, "/server/contact", nil)
	response := httptest.NewRecorder()
	contactHandler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("contact page response: status=%d content-type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
	assertPageConformance(t, nil, "/server/contact", request.Host, response.Body.String())
}

func TestSecurityThanksEmptyStateUsesSelectedLanguage(t *testing.T) {
	request := browserRequest(http.MethodGet, "/server/security/thanks?lang=es", nil)
	response := httptest.NewRecorder()
	securityThanksPage(nil).ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("security acknowledgments page returned status %d: %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "Aún no se han publicado agradecimientos de seguridad.") {
		t.Fatalf("Spanish security acknowledgments empty state was not rendered: %s", response.Body.String())
	}
	if strings.Contains(response.Body.String(), "No security acknowledgments have been published yet.") {
		t.Fatal("security acknowledgments page leaked its English empty state")
	}
}

func TestSecurityAndDPOPagesUseSelectedLanguage(t *testing.T) {
	securityRequest := browserRequest(http.MethodGet, "/server/security?lang=es", nil)
	securityResponse := httptest.NewRecorder()
	securityOverviewPage(nil, false).ServeHTTP(securityResponse, securityRequest)
	if !strings.Contains(securityResponse.Body.String(), "Informar de una vulnerabilidad") || strings.Contains(securityResponse.Body.String(), "Use the private vulnerability reporting channel") {
		t.Fatalf("Spanish security page did not localize its reporting content: %s", securityResponse.Body.String())
	}

	dpoRequest := browserRequest(http.MethodGet, "/server/dpo?lang=es", nil)
	dpoResponse := httptest.NewRecorder()
	dpoPage(dpoResponse, dpoRequest)
	if !strings.Contains(dpoResponse.Body.String(), "delegado de protección de datos") || strings.Contains(dpoResponse.Body.String(), "No Data Protection Officer contact is configured") {
		t.Fatalf("Spanish DPO page did not localize its empty contact state: %s", dpoResponse.Body.String())
	}

	if policy := securityPolicyMarkdown("es"); !strings.Contains(policy, "Política de divulgación coordinada") || strings.Contains(policy, "This policy covers the Quotes service") {
		t.Fatalf("Spanish default security policy was not localized: %s", policy)
	}
}

func TestInteractiveDocumentationAssetsAreEmbeddedLocally(t *testing.T) {
	handler := testHandler(t)
	assetPaths := []string{
		"/static/vendor/swagger-ui/swagger-ui-bundle.js",
		"/static/vendor/swagger-ui/swagger-ui-standalone-preset.js",
		"/static/vendor/swagger-ui/swagger-ui.css",
		"/static/vendor/graphiql/react.production.min.js",
		"/static/vendor/graphiql/react-dom.production.min.js",
		"/static/vendor/graphiql/graphiql.min.js",
		"/static/vendor/graphiql/graphiql.min.css",
		"/static/js/docs-swagger.js",
		"/static/js/docs-graphql.js",
	}
	for _, path := range assetPaths {
		t.Run(path, func(t *testing.T) {
			request := browserRequest(http.MethodGet, path, nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusOK || response.Body.Len() == 0 {
				t.Fatalf("vendored asset %s returned status %d and %d bytes", path, response.Code, response.Body.Len())
			}
			if response.Header().Get("ETag") == "" {
				t.Errorf("vendored asset %s is missing its content ETag", path)
			}
		})
	}
}

func assertPageConformance(t *testing.T, handler http.Handler, pagePath, host, markup string) {
	t.Helper()
	root, err := htmlnode.Parse(strings.NewReader(markup))
	if err != nil {
		t.Fatalf("parse rendered page: %v", err)
	}
	var mainCount, h1Count, siteFooterCount int
	var bodyNode, mainNode *htmlnode.Node
	var allNodes []*htmlnode.Node
	var visit func(*htmlnode.Node)
	visit = func(node *htmlnode.Node) {
		allNodes = append(allNodes, node)
		if node.Type == htmlnode.ElementNode {
			switch node.Data {
			case "body":
				bodyNode = node
			case "main":
				mainCount++
				mainNode = node
			case "h1":
				h1Count++
			}
			if node.Data == "footer" && hasClass(node, "site-footer") {
				siteFooterCount++
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(root)
	if mainCount != 1 || h1Count != 1 {
		t.Errorf("%s has %d main elements and %d h1 elements; want exactly one of each", pagePath, mainCount, h1Count)
	}
	if mainNode != nil {
		if !hasDescendantClass(mainNode, "container") || !(hasDescendantClass(mainNode, "container-sm") || hasDescendantClass(mainNode, "container-md") || hasDescendantClass(mainNode, "container-lg")) {
			t.Errorf("%s main content is missing the shared container width", pagePath)
		}
		if heading := findElement(mainNode, "h1"); heading != nil && !hasClass(heading, "page-title") {
			t.Errorf("%s page heading is missing .page-title", pagePath)
		}
		if !hasDescendantClass(mainNode, "page-lead") {
			t.Errorf("%s page header is missing .page-lead", pagePath)
		}
		if strings.HasPrefix(pagePath, "/server/preferences/") || strings.HasPrefix(pagePath, "/server/help/") {
			hub := "/server/preferences"
			if strings.HasPrefix(pagePath, "/server/help/") {
				hub = "/server/help"
			}
			if breadcrumb := findElementByClass(mainNode, "breadcrumb"); breadcrumb == nil || descendantLinkCount(breadcrumb) != 1 || firstDescendantLink(breadcrumb) != hub {
				t.Errorf("%s must have one breadcrumb link to its hub", pagePath)
			}
		}
	}
	if siteFooterCount != 1 {
		t.Errorf("%s has %d application footers; want exactly one", pagePath, siteFooterCount)
	}
	assertSkipLinksFirst(t, pagePath, bodyNode)
	assertRenderedHTMLSafety(t, pagePath, allNodes)
	assertFormsAndTables(t, pagePath, allNodes)
	assertPageShellCards(t, pagePath, allNodes)
	assertSharedHeader(t, pagePath, root, mainNode)
	stylesheetOrder := []string{
		`href="/static/css/common.css?v=`, `href="/static/css/runtime.css?v=`,
		`href="/static/css/components.css?v=`, `href="/static/css/public.css?v=`,
	}
	previousIndex := -1
	for _, stylesheet := range stylesheetOrder {
		index := strings.Index(markup, stylesheet)
		if index < 0 || index <= previousIndex {
			t.Errorf("%s is missing shared stylesheet order at %q", pagePath, stylesheet)
		}
		previousIndex = index
	}
	if !strings.Contains(markup, `id="toast-container"`) || !strings.Contains(markup, `data-toast-duration="`) || !strings.Contains(markup, `data-toast-warning-duration="`) {
		t.Errorf("%s is missing the configured notification shell", pagePath)
	}
	if pagePath == "/server/docs/swagger" {
		for _, required := range []string{`id="swagger-ui"`, `</noscript>`, `/static/css/swagger-theme.css?v=`, `/static/vendor/swagger-ui/swagger-ui-bundle.js`, `/static/js/docs-swagger.js`, `/api/v1/server/swagger`} {
			if !strings.Contains(markup, required) {
				t.Errorf("%s is missing interactive tool requirement %q", pagePath, required)
			}
		}
	}
	if pagePath == "/server/docs/graphql" {
		for _, required := range []string{`id="graphiql"`, `</noscript>`, `/static/css/graphql-theme.css?v=`, `/static/vendor/graphiql/graphiql.min.js`, `/static/js/docs-graphql.js`, `/api/v1/server/graphql`} {
			if !strings.Contains(markup, required) {
				t.Errorf("%s is missing interactive tool requirement %q", pagePath, required)
			}
		}
	}
	if handler != nil {
		assertInternalLinksResolve(t, handler, pagePath, host, allNodes)
	}
}

func assertSkipLinksFirst(t *testing.T, pagePath string, body *htmlnode.Node) {
	t.Helper()
	if body == nil {
		t.Errorf("%s has no body element", pagePath)
		return
	}
	firstFocusable := make([]*htmlnode.Node, 0, 2)
	var scan func(*htmlnode.Node)
	scan = func(parent *htmlnode.Node) {
		for child := parent.FirstChild; child != nil && len(firstFocusable) < 2; child = child.NextSibling {
			if child.Type == htmlnode.ElementNode && isFocusable(child) {
				firstFocusable = append(firstFocusable, child)
			}
			if child.Type == htmlnode.ElementNode {
				scan(child)
			}
		}
	}
	scan(body)
	if len(firstFocusable) != 2 {
		t.Errorf("%s has %d initial focusable elements; want two skip links", pagePath, len(firstFocusable))
		return
	}
	for index, expected := range []string{"main-content", "navigation"} {
		link := firstFocusable[index]
		if link.Data != "a" || !hasClass(link, "skip-link") || attribute(link, "href") != "#"+expected {
			t.Errorf("%s focusable element %d is not the %q skip link", pagePath, index+1, expected)
		}
	}
}

func isFocusable(node *htmlnode.Node) bool {
	if attribute(node, "tabindex") == "-1" || hasAttribute(node, "disabled") {
		return false
	}
	switch node.Data {
	case "a":
		return attribute(node, "href") != ""
	case "button", "select", "textarea", "summary":
		return true
	case "input":
		return strings.ToLower(attribute(node, "type")) != "hidden"
	default:
		return attribute(node, "tabindex") != ""
	}
}

func assertRenderedHTMLSafety(t *testing.T, pagePath string, nodes []*htmlnode.Node) {
	t.Helper()
	for _, node := range nodes {
		if node.Type != htmlnode.ElementNode {
			continue
		}
		if node.Data == "style" {
			t.Errorf("%s contains a style element", pagePath)
		}
		if node.Data == "img" && !hasAttribute(node, "alt") {
			t.Errorf("%s contains an image without alt text", pagePath)
		}
		if node.Data == "script" && strings.TrimSpace(nodeText(node)) != "" && attribute(node, "type") != "application/ld+json" {
			t.Errorf("%s contains an executable inline script", pagePath)
		}
		for _, attr := range node.Attr {
			key := strings.ToLower(attr.Key)
			if key == "style" {
				t.Errorf("%s contains an inline style attribute", pagePath)
			}
			if strings.HasPrefix(key, "on") {
				t.Errorf("%s contains an inline event handler %q", pagePath, key)
			}
		}
	}
}

func assertFormsAndTables(t *testing.T, pagePath string, nodes []*htmlnode.Node) {
	t.Helper()
	labels := make(map[string]bool)
	for _, node := range nodes {
		if node.Type == htmlnode.ElementNode && node.Data == "label" {
			if id := attribute(node, "for"); id != "" {
				labels[id] = true
			}
		}
	}
	for _, node := range nodes {
		if node.Type != htmlnode.ElementNode {
			continue
		}
		if isFormControl(node) && !controlHasLabel(node, labels) {
			t.Errorf("%s has an unlabeled %s control", pagePath, node.Data)
		}
		if node.Data == "form" && strings.EqualFold(attribute(node, "method"), http.MethodPost) && !containsNamedInput(node, "csrf_token") {
			t.Errorf("%s has a POST form without csrf_token", pagePath)
		}
		if node.Data == "table" {
			if !hasDescendant(node, "thead") {
				t.Errorf("%s has a table without a thead", pagePath)
			}
			if !hasAncestorClass(node, "table-wrapper") {
				t.Errorf("%s has a table outside .table-wrapper", pagePath)
			}
		}
	}
}

func assertPageShellCards(t *testing.T, pagePath string, nodes []*htmlnode.Node) {
	t.Helper()
	for _, node := range nodes {
		if node.Type != htmlnode.ElementNode || node.Data != "section" {
			continue
		}
		if !hasClass(node, "section-card") {
			t.Errorf("%s contains a section outside the shared card component", pagePath)
		}
		heading := findElement(node, "h2")
		if heading == nil {
			t.Errorf("%s contains a card without an h2 heading", pagePath)
			continue
		}
		if id := attribute(heading, "id"); id == "" || attribute(node, "aria-labelledby") != id {
			t.Errorf("%s contains a card not labelled by its h2", pagePath)
		}
	}
}

func isFormControl(node *htmlnode.Node) bool {
	switch node.Data {
	case "input":
		return strings.ToLower(attribute(node, "type")) != "hidden"
	case "select", "textarea":
		return true
	case "button":
		return true
	default:
		return false
	}
}

func controlHasLabel(node *htmlnode.Node, labels map[string]bool) bool {
	if attribute(node, "aria-label") != "" || attribute(node, "aria-labelledby") != "" {
		return true
	}
	if id := attribute(node, "id"); id != "" && labels[id] {
		return true
	}
	for parent := node.Parent; parent != nil; parent = parent.Parent {
		if parent.Type == htmlnode.ElementNode && parent.Data == "label" {
			return true
		}
	}
	return node.Data == "button" && strings.TrimSpace(nodeText(node)) != ""
}

func assertSharedHeader(t *testing.T, pagePath string, root, main *htmlnode.Node) {
	t.Helper()
	body := findElement(root, "body")
	if body == nil || main == nil {
		return
	}
	var siteHeader *htmlnode.Node
	for child := body.FirstChild; child != nil && child != main; child = child.NextSibling {
		if child.Type == htmlnode.ElementNode && child.Data == "header" && hasDescendantWithID(child, "navigation") {
			siteHeader = child
			break
		}
	}
	if siteHeader == nil {
		t.Errorf("%s is missing the shared site header", pagePath)
		return
	}
	if !hasDescendantWithID(siteHeader, "navigation") || !hasDescendantClass(siteHeader, "site-header-actions") {
		t.Errorf("%s shared header is missing navigation or header actions", pagePath)
	}
	if !hasDescendantClass(siteHeader, "nav-toggle") || pagePath != "/server/preferences" && !hasDescendantAttribute(siteHeader, "name", "theme") {
		t.Errorf("%s shared header is missing the mobile menu or no-JavaScript theme toggle", pagePath)
	}
	assertHeaderChildOrder(t, pagePath, siteHeader)
	drawer := findElementByID(root, "mobile-navigation")
	if drawer == nil {
		t.Errorf("%s page is missing the mobile navigation drawer", pagePath)
	} else if navigation := findElementByID(siteHeader, "navigation"); navigation != nil && strings.Join(linkHrefs(drawer), "\n") != strings.Join(linkHrefs(navigation), "\n") {
		t.Errorf("%s mobile drawer does not contain exactly the primary navigation links", pagePath)
	}
}

func assertHeaderChildOrder(t *testing.T, pagePath string, header *htmlnode.Node) {
	t.Helper()
	container := findElementByClass(header, "container-lg")
	if container == nil {
		t.Errorf("%s shared header is missing its content container", pagePath)
		return
	}
	var elements []*htmlnode.Node
	for child := container.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == htmlnode.ElementNode {
			elements = append(elements, child)
		}
	}
	if len(elements) != 4 || elements[0].Data != "a" || elements[1].Data != "nav" || !hasClass(elements[2], "nav-toggle") || !hasClass(elements[3], "site-header-actions") {
		t.Errorf("%s header items are not brand, navigation, menu button, and actions in order", pagePath)
	}
}

func linkHrefs(node *htmlnode.Node) []string {
	var hrefs []string
	var visit func(*htmlnode.Node)
	visit = func(current *htmlnode.Node) {
		if current.Type == htmlnode.ElementNode && current.Data == "a" {
			hrefs = append(hrefs, attribute(current, "href"))
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(node)
	return hrefs
}

func findElement(node *htmlnode.Node, tag string) *htmlnode.Node {
	if node.Type == htmlnode.ElementNode && node.Data == tag {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if match := findElement(child, tag); match != nil {
			return match
		}
	}
	return nil
}

func findElementByClass(node *htmlnode.Node, class string) *htmlnode.Node {
	if node.Type == htmlnode.ElementNode && hasClass(node, class) {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if match := findElementByClass(child, class); match != nil {
			return match
		}
	}
	return nil
}

func findElementByID(node *htmlnode.Node, id string) *htmlnode.Node {
	if node.Type == htmlnode.ElementNode && attribute(node, "id") == id {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if match := findElementByID(child, id); match != nil {
			return match
		}
	}
	return nil
}

func firstDescendantLink(node *htmlnode.Node) string {
	if node.Type == htmlnode.ElementNode && node.Data == "a" {
		return attribute(node, "href")
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if href := firstDescendantLink(child); href != "" {
			return href
		}
	}
	return ""
}

func descendantLinkCount(node *htmlnode.Node) int {
	count := 0
	var visit func(*htmlnode.Node)
	visit = func(current *htmlnode.Node) {
		if current.Type == htmlnode.ElementNode && current.Data == "a" {
			count++
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(node)
	return count
}

func assertInternalLinksResolve(t *testing.T, handler http.Handler, pagePath, host string, nodes []*htmlnode.Node) {
	t.Helper()
	checked := make(map[string]bool)
	for _, node := range nodes {
		if node.Type != htmlnode.ElementNode || node.Data != "a" {
			continue
		}
		href := strings.TrimSpace(attribute(node, "href"))
		if href == "" || strings.HasPrefix(href, "#") {
			continue
		}
		parsed, err := url.Parse(href)
		if err != nil || (parsed.Scheme != "" && parsed.Scheme != "http" && parsed.Scheme != "https") {
			continue
		}
		if parsed.Host != "" && parsed.Host != host {
			continue
		}
		if parsed.Path == "" {
			parsed.Path = pagePath
		}
		if strings.HasPrefix(parsed.Path, "/quotes/") || strings.HasPrefix(parsed.Path, "/server/security/report/") {
			continue
		}
		target := parsed.RequestURI()
		if target == "" {
			target = "/"
		}
		if checked[target] {
			continue
		}
		checked[target] = true
		request := browserRequest(http.MethodGet, target, nil)
		request.RemoteAddr = conformanceClientAddress(pagePath)
		request.Header.Set("Accept", "text/html")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code == http.StatusNotFound || response.Code == http.StatusMethodNotAllowed {
			t.Errorf("%s links to unresolved internal URL %q (status %d)", pagePath, target, response.Code)
		}
	}
}

func conformanceClientAddress(pagePath string) string {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(pagePath))
	value := hash.Sum32()
	return fmt.Sprintf("10.%d.%d.%d:1234", byte(value>>16), byte(value>>8), byte(value))
}

func hasDescendant(node *htmlnode.Node, tag string) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == htmlnode.ElementNode && child.Data == tag {
			return true
		}
		if hasDescendant(child, tag) {
			return true
		}
	}
	return false
}

func hasDescendantWithID(node *htmlnode.Node, id string) bool {
	if node.Type == htmlnode.ElementNode && attribute(node, "id") == id {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if hasDescendantWithID(child, id) {
			return true
		}
	}
	return false
}

func hasDescendantClass(node *htmlnode.Node, class string) bool {
	if hasClass(node, class) {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if hasDescendantClass(child, class) {
			return true
		}
	}
	return false
}

func hasDescendantAttribute(node *htmlnode.Node, name, value string) bool {
	if node.Type == htmlnode.ElementNode && attribute(node, name) == value {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if hasDescendantAttribute(child, name, value) {
			return true
		}
	}
	return false
}

func hasAncestorClass(node *htmlnode.Node, class string) bool {
	for parent := node.Parent; parent != nil; parent = parent.Parent {
		if hasClass(parent, class) {
			return true
		}
	}
	return false
}

func hasClass(node *htmlnode.Node, class string) bool {
	return strings.Contains(" "+attribute(node, "class")+" ", " "+class+" ")
}

func attribute(node *htmlnode.Node, name string) string {
	for _, attr := range node.Attr {
		if strings.EqualFold(attr.Key, name) {
			return attr.Val
		}
	}
	return ""
}

func hasAttribute(node *htmlnode.Node, name string) bool {
	for _, attr := range node.Attr {
		if strings.EqualFold(attr.Key, name) {
			return true
		}
	}
	return false
}

func nodeText(node *htmlnode.Node) string {
	var text strings.Builder
	var visit func(*htmlnode.Node)
	visit = func(current *htmlnode.Node) {
		if current.Type == htmlnode.TextNode {
			text.WriteString(current.Data)
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(node)
	return text.String()
}

func containsNamedInput(node *htmlnode.Node, name string) bool {
	if node.Type == htmlnode.ElementNode && node.Data == "input" && attribute(node, "name") == name {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if containsNamedInput(child, name) {
			return true
		}
	}
	return false
}
