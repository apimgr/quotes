package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"
)

func TestProbeServerUsesDiscoveryEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/autodiscover" {
			t.Errorf("request path = %q, want /api/autodiscover", request.URL.Path)
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"ok":true,"data":{"name":"Quotes"}}`))
	}))
	defer server.Close()
	if err := probeServer(server.URL, ""); err != nil {
		t.Fatalf("probeServer() error = %v", err)
	}
}

func TestTUIIncludesEveryReadOnlyClientOperation(t *testing.T) {
	originalLanguage := clientLanguage
	clientLanguage = "en"
	t.Cleanup(func() { clientLanguage = originalLanguage })
	view := (tuiModel{mode: "menu"}).View()
	commands := []*cobra.Command{randomCommand(), categoriesCommand(), quoteCommand(), listCommand()}
	want := []string{"Random quote", "Show categories", "Look up a quote by ID", "List quotes"}
	if len(tuiCommandScreenNames()) != len(commands) {
		t.Fatalf("TUI screen count=%d, CLI command count=%d", len(tuiCommandScreenNames()), len(commands))
	}
	for index, command := range commands {
		if got := tuiCommandScreenNames()[index]; got != want[index] {
			t.Errorf("TUI screen %d=%q, want %q for CLI command %q", index, got, want[index], command.Name())
		}
		if !strings.Contains(view, want[index]) {
			t.Errorf("TUI menu missing %q", want[index])
		}
	}
	for index, name := range want {
		if commands[index].Name() == "" {
			t.Errorf("CLI command %d has no name for screen %q", index, name)
		}
	}
}

func TestTUIKeyHelpSupportsASCII(t *testing.T) {
	got := tuiKeyHelp(false, "↑/↓ select", "Enter open")
	if got != "Up/Down select | Enter open" {
		t.Fatalf("ASCII key help = %q", got)
	}
	if got := tuiKeyHelp(true, "↑/↓ select", "Enter open"); !strings.Contains(got, " · ") {
		t.Fatalf("Unicode key help = %q", got)
	}
}

func TestTUIFieldAndDisplayHelpers(t *testing.T) {
	model := tuiModel{}
	for index, field := range []struct {
		value string
		set   func(string)
	}{
		{"category", func(value string) { model.listCategory = value }},
		{"author", func(value string) { model.listAuthor = value }},
		{"3", func(value string) { model.listPage = value }},
		{"40", func(value string) { model.listLimit = value }},
	} {
		model.focus = index
		model.updateListField(field.value)
		field.set(field.value)
		if got := model.listField(index); got != field.value {
			t.Errorf("listField(%d) = %q, want %q", index, got, field.value)
		}
	}
	model.focus = 10
	if got := model.listField(model.focus); got != "40" {
		t.Fatalf("fallback listField = %q", got)
	}
	model.updateListField("unchanged")
	if model.listLimit != "40" {
		t.Fatalf("out-of-range field update changed limit to %q", model.listLimit)
	}
	if tuiCheckbox(true) != "x" || tuiCheckbox(false) != " " {
		t.Fatal("checkbox rendered an unexpected marker")
	}
	if trimLastRune("quotes🧭") != "quotes" || trimLastRune("") != "" {
		t.Fatal("trimLastRune did not remove exactly one Unicode rune")
	}
	if !terminalUsesLightTheme("light") || terminalUsesLightTheme("dark") {
		t.Fatal("explicit TUI theme selection failed")
	}
	t.Setenv("COLORFGBG", "0;15")
	if !terminalUsesLightTheme("system") {
		t.Fatal("system theme did not detect a light terminal background")
	}
	t.Setenv("COLORFGBG", "invalid")
	if terminalUsesLightTheme("system") {
		t.Fatal("invalid terminal background was treated as light")
	}
}

func TestTUIModelNavigationAndViewModes(t *testing.T) {
	model := tuiModel{mode: "setup", serverText: "https://quotes.example", unicode: false, saveConfig: true}
	if model.Init() != nil {
		t.Fatal("TUI Init returned an unexpected command")
	}
	updated, command := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	if command != nil || model.focus != 1 {
		t.Fatalf("setup Enter = focus %d, command %v", model.focus, command)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	model = updated.(tuiModel)
	if model.tokenText != "x" {
		t.Fatalf("setup token input = %q", model.tokenText)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	model = updated.(tuiModel)
	if model.tokenText != "" {
		t.Fatalf("setup token after backspace = %q", model.tokenText)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyTab})
	model = updated.(tuiModel)
	if model.focus != 2 {
		t.Fatalf("setup tab focus = %d, want 2", model.focus)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeySpace})
	model = updated.(tuiModel)
	if model.saveConfig {
		t.Fatal("setup space did not toggle save-config off")
	}
	model.mode, model.focus = "menu", 0
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(tuiModel)
	if model.selection != 3 {
		t.Fatalf("menu up selection = %d, want 3", model.selection)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	if model.mode != "list" || model.listPage != "1" || model.listLimit != "20" {
		t.Fatalf("list screen defaults = %#v", model)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("anime")})
	model = updated.(tuiModel)
	if model.listCategory != "anime" {
		t.Fatalf("list category input = %q", model.listCategory)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(tuiModel)
	if model.mode != "menu" {
		t.Fatalf("Escape returned to %q, want menu", model.mode)
	}
	model.mode = "quote-id"
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("0")})
	model = updated.(tuiModel)
	updated, command = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	if command != nil || model.busy || !strings.Contains(model.message, "positive") {
		t.Fatalf("invalid quote ID response = %#v, command %v", model, command)
	}
	if got := model.View(); strings.Contains(got, "▏") || strings.Contains(got, "↑") {
		t.Fatalf("ASCII TUI view includes Unicode controls: %q", got)
	}

	updated, command = model.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if command == nil {
		t.Fatal("Ctrl+C did not return quit command")
	}
	_ = updated
}

func TestTUIFetchCommandsAndTokenProbe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/v1/quotes/random", "/api/v1/quotes/7":
			_, _ = writer.Write([]byte(`{"ok":true,"data":{"id":7,"quote":"hello"}}`))
		case "/api/v1/quotes":
			if request.URL.Query().Get("category") != "anime" {
				t.Errorf("list category query = %q", request.URL.Query().Get("category"))
			}
			_, _ = writer.Write([]byte(`{"ok":true,"data":[{"id":7,"quote":"hello"}]}`))
		case "/api/v1/categories":
			_, _ = writer.Write([]byte(`{"ok":true,"data":{"anime":2}}`))
		case "/api/autodiscover":
			_, _ = writer.Write([]byte(`{"ok":true,"data":{"name":"Quotes"}}`))
		case "/api/v1/server/auth/check":
			if request.Header.Get("Authorization") != "Bearer own_example" {
				t.Errorf("token validation authorization header missing")
			}
			_, _ = writer.Write([]byte(`{"ok":true,"data":{"kind":"owner"}}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	originalServer, originalToken := serverURL, apiToken
	serverURL, apiToken = server.URL, "own_example"
	t.Cleanup(func() { serverURL, apiToken = originalServer, originalToken })

	for name, command := range map[string]tea.Cmd{
		"random":     fetchQuotesCmd("/api/v1/quotes/random"),
		"list":       fetchQuotesCmd("/api/v1/quotes?category=anime"),
		"quote":      fetchQuoteByIDCmd("7"),
		"categories": fetchCategoriesCmd(),
	} {
		message, ok := command().(tuiResult)
		if !ok || message.err != nil {
			t.Errorf("%s command = %#v", name, message)
		}
	}
	if kind, err := probeServerDetails(server.URL, "own_example"); err != nil || kind != "owner" {
		t.Fatalf("probeServerDetails() = %q, %v", kind, err)
	}
	updated, _ := (tuiModel{mode: "setup"}).Update(tuiResult{setup: true, server: server.URL, tokenKind: "owner"})
	model := updated.(tuiModel)
	if model.mode != "menu" || !strings.Contains(model.message, "owner") {
		t.Fatalf("verified setup result = %#v", model)
	}
	data, err := json.Marshal(model.items)
	if err != nil || len(data) == 0 {
		t.Fatalf("quote model JSON = %q, %v", data, err)
	}
}

func TestTUICommandAndCategoryNavigation(t *testing.T) {
	model := tuiModel{mode: "menu"}
	updated, command := model.Update(tea.KeyMsg{Type: tea.KeyDown})
	model = updated.(tuiModel)
	if command != nil || model.selection != 1 {
		t.Fatalf("menu down = selection %d, command %v", model.selection, command)
	}
	updated, command = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	if command == nil || model.message != "Loading categories…" {
		t.Fatalf("categories menu action = %#v, command %v", model, command)
	}
	updated, _ = model.Update(tuiResult{categories: map[string]int{"anime": 3}})
	model = updated.(tuiModel)
	if model.mode != "categories" || model.categories["anime"] != 3 || model.selection != 0 {
		t.Fatalf("category result = %#v", model)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyUp})
	model = updated.(tuiModel)
	if model.selection != 4 {
		t.Fatalf("category up = %d, want 4", model.selection)
	}
	updated, command = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	if command == nil || !model.busy || model.message != "Loading category quotes…" {
		t.Fatalf("category selection action = %#v, command %v", model, command)
	}
	updated, _ = model.Update(tuiResult{quotes: []quote{{ID: 9, Quote: "test"}}})
	model = updated.(tuiModel)
	if model.mode != "results" || len(model.items) != 1 || model.busy {
		t.Fatalf("quote result = %#v", model)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEscape})
	model = updated.(tuiModel)
	if model.mode != "menu" {
		t.Fatalf("result escape mode = %q", model.mode)
	}
	updated, command = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if command == nil {
		t.Fatal("q did not quit from the menu")
	}
	_ = updated

	model = tuiModel{mode: "list", listPage: "1", listLimit: "20"}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	model = updated.(tuiModel)
	if model.focus != 3 {
		t.Fatalf("list shift-tab focus = %d, want 3", model.focus)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("5")})
	model = updated.(tuiModel)
	if model.listLimit != "205" {
		t.Fatalf("list limit input = %q", model.listLimit)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	model = updated.(tuiModel)
	if model.listLimit != "20" {
		t.Fatalf("list limit after backspace = %q", model.listLimit)
	}
	updated, _ = model.Update(tuiResult{err: http.ErrServerClosed})
	model = updated.(tuiModel)
	if model.busy || !strings.Contains(model.message, "Server closed") {
		t.Fatalf("TUI error result = %#v", model)
	}
}

func TestRunTUIRejectsUnavailableModes(t *testing.T) {
	originalLanguage := clientLanguage
	clientLanguage = "en"
	t.Cleanup(func() { clientLanguage = originalLanguage })
	for _, test := range []struct {
		name, config, term, want string
	}{
		{"forced GUI in static build", "display:\n  mode: gui\n", "xterm", "The graphical interface is unavailable."},
		{"disabled TUI", "display:\n  mode: auto\ntui:\n  enabled: false\n", "xterm", "The interactive interface is disabled."},
		{"invalid theme", "tui:\n  theme: blue\n", "xterm", "Invalid theme mode."},
		{"unknown mode", "display:\n  mode: unknown\n", "xterm", "Invalid display mode."},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := t.TempDir() + "/cli.yml"
			if err := os.WriteFile(path, []byte(test.config), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("TERM", test.term)
			err := runTUI(path)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("runTUI() error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestRunInlineBrowserCommands(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api/v1/quotes/random", "/api/v1/quotes/8":
			_, _ = writer.Write([]byte(`{"ok":true,"data":{"id":8,"quote":"hello","author":"Ada"}}`))
		case "/api/v1/categories":
			_, _ = writer.Write([]byte(`{"ok":true,"data":{"anime":3}}`))
		case "/api/v1/quotes":
			_, _ = writer.Write([]byte(`{"ok":true,"data":[{"id":8,"quote":"hello","author":"Ada"}]}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	originalServer, originalStdout, originalToken := serverURL, os.Stdout, apiToken
	serverURL, apiToken = server.URL, ""
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	t.Cleanup(func() { os.Stdout = originalStdout; serverURL = originalServer; apiToken = originalToken })
	input := strings.NewReader("1\n2\n3\n8\n4\nanime\nAda\n1\n20\ninvalid\nq\n")
	if err := runInlineBrowser(bufio.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "hello") || !strings.Contains(strings.ToLower(output.String()), "anime") {
		t.Fatalf("inline browser output = %q", output.String())
	}
}
