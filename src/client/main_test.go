package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/common/display"
	"github.com/spf13/cobra"
)

func TestGetJSON(t *testing.T) {
	original := serverURL
	t.Cleanup(func() { serverURL = original })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/quote" || r.Header.Get("Accept") != "application/json" || !strings.HasPrefix(r.Header.Get("User-Agent"), "quotes-cli/") {
			t.Errorf("unexpected request: %s %#v", r.URL, r.Header)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":7,"quote":"hello","author":"world"}}`))
	}))
	defer server.Close()
	serverURL = server.URL
	var got quote
	if err := getJSON("/quote", &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != 7 || got.Quote != "hello" || got.Author != "world" {
		t.Fatalf("decoded quote = %#v", got)
	}
}

func TestGetJSONRejectsErrors(t *testing.T) {
	original := serverURL
	t.Cleanup(func() { serverURL = original })
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"API message", http.StatusBadRequest, `{"message":"bad query"}`},
		{"empty server error", http.StatusServiceUnavailable, ""},
		{"invalid JSON", http.StatusOK, "not-json"},
		{"unsuccessful envelope", http.StatusOK, `{"ok":false,"message":"rejected"}`},
		{"invalid quote", http.StatusOK, `{"ok":true,"data":"wrong-shape"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			serverURL = server.URL
			var got quote
			if err := getJSON("/quote", &got); err == nil {
				t.Fatalf("getJSON accepted %s", tc.name)
			}
		})
	}
	serverURL = "http://127.0.0.1:1"
	var got quote
	if err := getJSON("/quote", &got); err == nil {
		t.Fatal("getJSON accepted an unavailable server")
	}
}

func TestPrintQuote(t *testing.T) {
	for _, tc := range []struct {
		format, author, want string
		wantErr              bool
	}{
		{"plain", "", "a line\n", false},
		{"plain", "Ada", `"a line" - Ada` + "\n", false},
		{"json", "Ada", `"quote": "a line"`, false},
		{"table", "Ada", "Quote", false},
		{"yaml", "Ada", "", true},
		{"csv", "Ada", "", true},
		{"xml", "Ada", "", true},
	} {
		var output bytes.Buffer
		err := printQuote(&output, quote{Quote: "a line", Author: tc.author}, tc.format)
		if (err != nil) != tc.wantErr {
			t.Fatalf("format %q err = %v", tc.format, err)
		}
		if !tc.wantErr && !strings.Contains(output.String(), tc.want) {
			t.Errorf("format %q output = %q, want %q", tc.format, output.String(), tc.want)
		}
	}
}

func TestPrintCategoriesTable(t *testing.T) {
	var output bytes.Buffer
	if err := printCategories(&output, map[string]int{"quotes": 3}, "table"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Category") || !strings.Contains(output.String(), "Quotes") || !strings.Contains(output.String(), "3") {
		t.Fatalf("table category output = %q", output.String())
	}
}

func TestPrintCategoriesRejectUnsupportedFormats(t *testing.T) {
	for _, format := range []string{"yaml", "csv"} {
		var output bytes.Buffer
		if err := printCategories(&output, map[string]int{"quotes": 1}, format); err == nil {
			t.Errorf("printCategories accepted unsupported format %q", format)
		}
	}
}

func TestPrintQuotesTable(t *testing.T) {
	var output bytes.Buffer
	if err := printQuotes(&output, []quote{{ID: 9, Quote: "line", Author: "Ada", Category: "programming"}}, "table"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ID", "9", "Programming", "Ada", "line"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("table output %q does not contain %q", output.String(), want)
		}
	}
}

func TestPrintQuotesRejectUnsupportedFormats(t *testing.T) {
	items := []quote{{ID: 9, Quote: "line", Author: "Ada", Category: "programming"}}
	for _, format := range []string{"yaml", "csv"} {
		var output bytes.Buffer
		if err := printQuotes(&output, items, format); err == nil {
			t.Errorf("printQuotes accepted unsupported format %q", format)
		}
	}
}

func TestOutputFormatOptions(t *testing.T) {
	for _, format := range []string{"table", "json", "plain"} {
		if !validOutputFormat(format) {
			t.Errorf("valid output format %q was rejected", format)
		}
	}
	for _, format := range []string{"", "xml", "toml", "yaml", "csv"} {
		if validOutputFormat(format) {
			t.Errorf("unsupported output format %q was accepted", format)
		}
	}
}

func TestDefaultOutputConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	config, err := loadCLIConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if config.Output.Format != "table" || config.Output.Color != "auto" || config.Output.Pager != "auto" || bool(config.Output.Quiet) || bool(config.Output.Verbose) {
		t.Fatalf("default output settings = %+v", config.Output)
	}
}

func TestCLIConfigDefaultsAndOverrides(t *testing.T) {
	config := cliConfig{}
	applyCLIConfigDefaults(&config)
	if config.Output.Format != "table" || config.Defaults.Output != "table" || config.TUI.Theme != "dark" {
		t.Fatalf("compiled CLI defaults = output:%q default-output:%q tui-theme:%q", config.Output.Format, config.Defaults.Output, config.TUI.Theme)
	}

	config = cliConfig{}
	config.Defaults.Output = "json"
	applyCLIConfigDefaults(&config)
	if config.Output.Format != "json" {
		t.Fatalf("defaults.output override format = %q, want json", config.Output.Format)
	}
	config.Output.Format = "json"
	applyCLIConfigDefaults(&config)
	if config.Output.Format != "json" {
		t.Fatalf("output.format did not override defaults.output: %q", config.Output.Format)
	}
}

func TestClientFlagAndEnvironmentPrecedence(t *testing.T) {
	originalLanguage, originalLimit, originalDebug := clientLanguage, defaultLimit, debugMode
	t.Cleanup(func() { clientLanguage, defaultLimit, debugMode = originalLanguage, originalLimit, originalDebug })
	command := &cobra.Command{Use: "test"}
	command.Flags().StringVar(&clientLanguage, "lang", "en", "")
	command.Flags().IntVar(&defaultLimit, "limit", 20, "")
	command.Flags().BoolVar(&debugMode, "debug", false, "")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANG", "it_IT.UTF-8")
	t.Setenv("DEBUG", "off")
	t.Setenv("MODE", "debug")
	config := defaultCLIConfig()
	config.Defaults.Lang = "es"
	config.Defaults.Limit = 45
	config.Debug = true
	if err := applyCLIDefaults(command, config); err != nil {
		t.Fatal(err)
	}
	if clientLanguage != "es" || defaultLimit != 45 || debugMode {
		t.Fatalf("applied defaults: language=%q limit=%d debug=%t", clientLanguage, defaultLimit, debugMode)
	}
	config.Defaults.Lang = "auto"
	if err := applyCLIDefaults(command, config); err != nil {
		t.Fatal(err)
	}
	if clientLanguage != "de" {
		t.Fatalf("LC_ALL did not take precedence over LANG: language=%q", clientLanguage)
	}
	t.Setenv("LC_ALL", "")
	if err := applyCLIDefaults(command, config); err != nil {
		t.Fatal(err)
	}
	if clientLanguage != "it" {
		t.Fatalf("LANG fallback language=%q, want it", clientLanguage)
	}
	if err := command.Flags().Set("lang", "de"); err != nil {
		t.Fatal(err)
	}
	if err := command.Flags().Set("limit", "12"); err != nil {
		t.Fatal(err)
	}
	if err := command.Flags().Set("debug", "true"); err != nil {
		t.Fatal(err)
	}
	if err := applyCLIDefaults(command, config); err != nil {
		t.Fatal(err)
	}
	if clientLanguage != "de" || defaultLimit != 12 || !debugMode {
		t.Fatalf("explicit flags were ignored: language=%q limit=%d debug=%t", clientLanguage, defaultLimit, debugMode)
	}
	if err := command.Flags().Set("lang", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := applyCLIDefaults(command, config); err != nil {
		t.Fatal(err)
	}
	if clientLanguage != "it" {
		t.Fatalf("explicit auto language = %q, want LANG value it", clientLanguage)
	}
	if err := command.Flags().Set("lang", "unsupported"); err != nil {
		t.Fatal(err)
	}
	if err := applyCLIDefaults(command, config); err != nil {
		t.Fatal(err)
	}
	if clientLanguage != "en" {
		t.Fatalf("unsupported language = %q, want en", clientLanguage)
	}
	t.Setenv("DEBUG", "sometimes")
	if err := applyCLIDefaults(&cobra.Command{Use: "no-flags"}, config); err == nil {
		t.Fatal("invalid DEBUG environment value was accepted")
	}
}

func TestConfiguredClientHelpLanguage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	if err := os.WriteFile(path, []byte("defaults:\n  lang: es\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := configuredClientHelpLanguage([]string{"--config", path}); got != "es" {
		t.Fatalf("configuredClientHelpLanguage() = %q, want es", got)
	}
	if got := configuredClientHelpLanguage([]string{"--config=" + filepath.Join(t.TempDir(), "missing.yml")}); got != "" {
		t.Fatalf("missing config language = %q, want empty", got)
	}
}

func TestClientOutputOptionConfiguration(t *testing.T) {
	original := struct {
		colorMode, pagerMode  string
		color, quiet, verbose bool
	}{colorMode, pagerMode, colorEnabled, quietMode, verboseMode}
	t.Cleanup(func() {
		colorMode, pagerMode, colorEnabled, quietMode, verboseMode = original.colorMode, original.pagerMode, original.color, original.quiet, original.verbose
		display.SetEmojiPreference(nil)
	})
	command := &cobra.Command{Use: "test"}
	command.Flags().StringVar(&colorMode, "color", "auto", "")
	command.Flags().StringVar(&pagerMode, "pager", "auto", "")
	command.Flags().String("output", "table", "")
	command.Flags().Var(&configBoolFlag{target: &quietMode}, "quiet", "")
	command.Flags().Var(&configBoolFlag{target: &verboseMode}, "verbose", "")
	config := defaultCLIConfig()
	config.Output.Color = "auto"
	config.Output.Pager = "never"
	config.Output.Quiet = true
	config.Output.Verbose = true
	t.Setenv("NO_COLOR", "1")
	t.Setenv("QUOTES_OUTPUT_PAGER", "always")
	if err := configureOutputOptions(command, config); err != nil {
		t.Fatal(err)
	}
	if colorEnabled || pagerMode != "always" || !quietMode || !verboseMode {
		t.Fatalf("environment/config output = color:%t pager:%q quiet:%t verbose:%t", colorEnabled, pagerMode, quietMode, verboseMode)
	}
	if err := command.Flags().Set("color", "yes"); err != nil {
		t.Fatal(err)
	}
	if err := command.Flags().Set("pager", "never"); err != nil {
		t.Fatal(err)
	}
	if err := command.Flags().Set("output", "json"); err != nil {
		t.Fatal(err)
	}
	if err := configureOutputOptions(command, config); err != nil {
		t.Fatal(err)
	}
	if !colorEnabled || pagerMode != "never" {
		t.Fatalf("explicit color/pager flags ignored: color:%t pager:%q", colorEnabled, pagerMode)
	}
	if _, err := configuredBool("QUOTES_TEST_BOOL", cliBool(false)); err != nil {
		t.Fatalf("unset configured boolean: %v", err)
	}
	t.Setenv("QUOTES_TEST_BOOL", "enabled")
	if got, err := configuredBool("QUOTES_TEST_BOOL", cliBool(false)); err != nil || !got {
		t.Fatalf("truthy configured boolean = %t, %v", got, err)
	}
	t.Setenv("QUOTES_TEST_BOOL", "invalid")
	if _, err := configuredBool("QUOTES_TEST_BOOL", cliBool(false)); err == nil {
		t.Fatal("invalid configured boolean was accepted")
	}
	if err := (&configBoolFlag{target: new(bool)}).Set("oui"); err != nil {
		t.Fatalf("truthy config flag was rejected: %v", err)
	}
	if (&configBoolFlag{target: new(bool)}).Set("invalid") == nil {
		t.Fatal("invalid config flag was accepted")
	}
	if !outputFlagChanged(command) {
		t.Fatal("changed output-related flags were not detected")
	}
}

func TestClientShellHelpers(t *testing.T) {
	for _, test := range []struct {
		shell string
		want  string
	}{
		{"bash", "source <(quotes-cli --shell completions bash)"},
		{"fish", "quotes-cli --shell completions fish | source"},
		{"sh", "no programmable completion"},
		{"powershell", "Invoke-Expression"},
	} {
		got, err := clientShellInit(test.shell, "quotes-cli")
		if err != nil || !strings.Contains(got, test.want) {
			t.Errorf("clientShellInit(%q) = %q, %v; want substring %q", test.shell, got, err, test.want)
		}
	}
	if _, err := clientShellInit("unsupported", "quotes-cli"); err == nil {
		t.Fatal("clientShellInit accepted an unsupported shell")
	}
	command := &cobra.Command{Use: "quotes-cli"}
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		var output bytes.Buffer
		if err := writeClientCompletions(command, shell, &output); err != nil || output.Len() == 0 {
			t.Errorf("writeClientCompletions(%q) output length=%d error=%v", shell, output.Len(), err)
		}
	}
	if _, ok := clientCommandHelp([]string{"--shell", "--help"}, "shell"); !ok {
		t.Fatal("client shell help pre-scan did not recognize --shell --help")
	}
	var shellHelp bytes.Buffer
	printClientShellHelp(&shellHelp, "quotes-cli")
	if !strings.Contains(shellHelp.String(), "--shell init [SHELL]") {
		t.Fatalf("shell help = %q", shellHelp.String())
	}
}

func TestClientShellCommandRouting(t *testing.T) {
	root := &cobra.Command{Use: "quotes-cli", Run: func(*cobra.Command, []string) {}}
	if handled, err := handleClientShell(root, []string{"quote"}); handled || err != nil {
		t.Fatalf("unrelated arguments: handled=%t err=%v", handled, err)
	}
	if handled, err := handleClientShell(root, []string{"--shell"}); !handled || err == nil {
		t.Fatalf("missing shell operation: handled=%t err=%v", handled, err)
	}
	if handled, err := handleClientShell(root, []string{"--shell", "other"}); !handled || err == nil {
		t.Fatalf("unsupported operation: handled=%t err=%v", handled, err)
	}
	if handled, err := handleClientShell(root, []string{"--shell", "completions", "sh"}); !handled || err == nil {
		t.Fatalf("unsupported completion shell: handled=%t err=%v", handled, err)
	}
	if handled, err := handleClientShell(root, []string{"--shell", "init", "dash"}); !handled || err != nil {
		t.Fatalf("safe no-op init: handled=%t err=%v", handled, err)
	}
	if handled, err := handleClientShell(root, []string{"--shell=bash", "completions", "unexpected"}); !handled || err == nil {
		t.Fatalf("excess arguments: handled=%t err=%v", handled, err)
	}
	t.Setenv("SHELL", "/bin/zsh")
	if got := detectClientShell(); got != "zsh" {
		t.Fatalf("detected shell = %q, want zsh", got)
	}
	t.Setenv("SHELL", "")
	if got := detectClientShell(); got != "bash" {
		t.Fatalf("fallback shell = %q, want bash", got)
	}
	output := captureClientStdout(t, func() {
		if handled, err := handleClientShell(root, []string{"--shell", "completions", "bash"}); !handled || err != nil {
			t.Errorf("bash completion: handled=%t err=%v", handled, err)
		}
	})
	if !strings.Contains(output, "__start_quotes-cli") {
		t.Fatalf("bash completion output is missing command registration: %.120s", output)
	}
}

func captureClientStdout(t *testing.T, run func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = file
	t.Cleanup(func() { os.Stdout = previous })
	run()
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	content, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestReadCLITokenFilePreservesRawValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("own_secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readCLITokenFile(path)
	if err != nil || got != "own_secret\n" {
		t.Fatalf("readCLITokenFile() = %q, %v", got, err)
	}
}

func TestClientBuildDateFromEpoch(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
	}{
		{"1765112713", "2025-12-07T13:05:13Z"},
		{"0", "N/A"},
		{"invalid", "N/A"},
	} {
		if got := clientBuildDateFromEpoch(test.input); got != test.want {
			t.Errorf("clientBuildDateFromEpoch(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestSaveCLIConnectionAndLogPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "cli.yml")
	if err := saveCLIConnectionTo(path, "https://quotes.example", "own_test"); err != nil {
		t.Fatal(err)
	}
	config, err := loadCLIConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if config.Server.Primary != "https://quotes.example" || config.Auth.Token != "own_test" {
		t.Fatalf("saved connection = server %q token %q", config.Server.Primary, config.Auth.Token)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("saved connection mode = %v, error = %v", info, err)
	}
	logPath, err := cliLogPath()
	if err != nil || !strings.HasSuffix(logPath, filepath.Join("apimgr", "quotes", "cli.log")) {
		t.Fatalf("CLI log path = %q, %v", logPath, err)
	}
}

func TestCLIConfigRoundTripAndInvalidYAML(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	if err := saveServerURL("https://quotes.example"); err != nil {
		t.Fatal(err)
	}
	got, err := loadServerURL()
	if err != nil || got != "https://quotes.example" {
		t.Fatalf("loadServerURL() = %q, %v", got, err)
	}
	path, err := configFilePath()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("CLI config permissions = %v, error = %v", info, err)
	}
	if err := os.WriteFile(path, []byte("server:\n  primary: https://quotes.example\noutput:\n  format: table\n  color: auto\n  pager: never\n  quiet: yes\n  verbose: on\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := loadCLIConfig("")
	if err != nil || config.Output.Format != "table" {
		t.Fatalf("loaded output format = %q, error = %v", config.Output.Format, err)
	}
	if config.Output.Pager != "never" || !bool(config.Output.Quiet) || !bool(config.Output.Verbose) {
		t.Fatalf("loaded output settings = %+v", config.Output)
	}
	if err := os.WriteFile(path, []byte("server: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadServerURL(); err == nil {
		t.Fatal("invalid YAML configuration was accepted")
	}
	if filepath.Dir(path) == root {
		t.Fatal("configuration path omitted the application subdirectory")
	}
}

func TestQuoteCommands(t *testing.T) {
	originalServer, originalLanguage, originalFormat, originalToken := serverURL, clientLanguage, outputFormat, apiToken
	t.Cleanup(func() {
		serverURL, clientLanguage, outputFormat, apiToken = originalServer, originalLanguage, originalFormat, originalToken
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Language") != "fr" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("request headers missing client preferences: %v", r.Header)
		}
		var body string
		switch r.URL.Path {
		case "/api/v1/quotes/random":
			if r.URL.Query().Get("category") != "anime" {
				t.Errorf("random category query = %q", r.URL.RawQuery)
			}
			body = `{"ok":true,"data":{"id":3,"quote":"random line","author":"Ada"}}`
		case "/api/v1/categories":
			body = `{"ok":true,"data":{"quotes":4,"anime":2}}`
		case "/api/v1/quotes/7":
			body = `{"ok":true,"data":{"id":7,"quote":"specific line","author":"Grace"}}`
		case "/api/v1/quotes":
			if r.URL.Query().Get("category") != "anime" || r.URL.Query().Get("author") != "Ada" || r.URL.Query().Get("page") != "2" || r.URL.Query().Get("limit") != "10" {
				t.Errorf("list query = %q", r.URL.RawQuery)
			}
			body = `{"ok":true,"data":[{"id":7,"quote":"listed line","author":"Ada"}]}`
		default:
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	defer server.Close()
	serverURL, clientLanguage, outputFormat, apiToken = server.URL, "fr", "plain", "test-token"

	var output bytes.Buffer
	random := randomCommand()
	if err := random.Flags().Set("category", "anime"); err != nil {
		t.Fatal(err)
	}
	random.SetOut(&output)
	if err := random.RunE(random, nil); err != nil || output.String() != `"random line" - Ada`+"\n" {
		t.Fatalf("random command output=%q err=%v", output.String(), err)
	}
	output.Reset()
	categories := categoriesCommand()
	categories.SetOut(&output)
	if err := categories.RunE(categories, nil); err != nil || !strings.Contains(output.String(), "Anime\t2") {
		t.Fatalf("categories command output=%q err=%v", output.String(), err)
	}
	output.Reset()
	quoteCmd := quoteCommand()
	quoteCmd.SetOut(&output)
	if err := quoteCmd.RunE(quoteCmd, []string{"7"}); err != nil || output.String() != `"specific line" - Grace`+"\n" {
		t.Fatalf("quote command output=%q err=%v", output.String(), err)
	}
	if err := quoteCmd.RunE(quoteCmd, []string{"%2Fetc"}); err == nil {
		t.Fatal("encoded path separator accepted as quote ID")
	}
	output.Reset()
	list := listCommand()
	for name, value := range map[string]string{"category": "anime", "author": "Ada", "page": "2", "limit": "10"} {
		if err := list.Flags().Set(name, value); err != nil {
			t.Fatal(err)
		}
	}
	list.SetOut(&output)
	if err := list.RunE(list, nil); err != nil || output.String() != `"listed line" - Ada`+"\n" {
		t.Fatalf("list command output=%q err=%v", output.String(), err)
	}
	output.Reset()
	outputFormat = "json"
	if err := printQuotes(&output, []quote{{ID: 1}}, outputFormat); err != nil || !strings.Contains(output.String(), `"id": 1`) {
		t.Fatalf("JSON list output=%q err=%v", output.String(), err)
	}
}

func TestValidServerURLAndConfigResolution(t *testing.T) {
	for _, value := range []string{"https://quotes.example", "http://127.0.0.1:8080"} {
		if !validServerURL(value) {
			t.Errorf("valid URL rejected: %q", value)
		}
	}
	for _, value := range []string{"", "quotes.example", "ftp://quotes.example", "https:///missing-host"} {
		if validServerURL(value) {
			t.Errorf("invalid URL accepted: %q", value)
		}
	}
	base := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", base)
	configDirectory := filepath.Join(base, "apimgr", "quotes")
	if err := os.MkdirAll(configDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDirectory, "work.yml"), []byte("server:\n  primary: https://work.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveConfigPath("work")
	if err != nil || resolved != filepath.Join(configDirectory, "work.yml") {
		t.Fatalf("profile resolution = %q, %v", resolved, err)
	}
}
