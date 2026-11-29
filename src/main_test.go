package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/logging"
	"github.com/apimgr/quotes/src/securitypgp"
)

func TestRunVersion(t *testing.T) {
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	defer func() { os.Stdout = original }()
	if err := run([]string{"--version"}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), filepath.Base(os.Args[0])+" "+Version+" ("+CommitID+")") || !strings.Contains(output.String(), "Built: "+BuildDate) || !strings.Contains(output.String(), "OS/Arch: ") {
		t.Fatalf("version output missing build information: %s", output.String())
	}
}

func TestPrivateKeyExportAuditIsRateLimitedByOperator(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := recordPrivateKeyExport(context.Background(), store, "operator", "incident response", "A1B2"); err != nil {
		t.Fatal(err)
	}
	if err := recordPrivateKeyExport(context.Background(), store, "operator", "second export", "A1B2"); err == nil {
		t.Fatal("second private-key export for the same operator within an hour was accepted")
	}
	if err := recordPrivateKeyExport(context.Background(), store, "another-operator", "incident response", "A1B2"); err != nil {
		t.Fatalf("separate operator was rate limited: %v", err)
	}
	reader, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action='security.private_key_exported'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("private-key export audit entries = %d, want 2", count)
	}
}

func TestPGPKeyserverStatusIsPersistedWithPublicationTime(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := recordPGPKeyserverStatuses(context.Background(), store, []securitypgp.PublishResult{{Host: "keys.example.test", Fingerprint: "A1B2", Status: "published", Attempts: 1}}); err != nil {
		t.Fatal(err)
	}
	reader, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var encoded string
	if err := reader.QueryRow(`SELECT value FROM security_pgp_metadata WHERE key='pgp.keyservers_published'`).Scan(&encoded); err != nil {
		t.Fatal(err)
	}
	var statuses map[string]map[string]pgpKeyserverStatus
	if err := json.Unmarshal([]byte(encoded), &statuses); err != nil {
		t.Fatal(err)
	}
	status := statuses["A1B2"]["keys.example.test"]
	if status.Status != "published" || status.Attempts != 1 || status.PublishedAt.IsZero() || status.UpdatedAt.IsZero() {
		t.Fatalf("stored keyserver status = %+v", status)
	}
}

func TestDNSValidationStateClearsAfterCredentialChanges(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	credentials := map[string]string{"CF_DNS_API_TOKEN": "first-value"}
	if err := syncDNSValidationState(ctx, store, "cloudflare", credentials); err != nil {
		t.Fatal(err)
	}
	if err := markDNSCredentialValidated(ctx, store); err != nil {
		t.Fatal(err)
	}
	if err := syncDNSValidationState(ctx, store, "cloudflare", credentials); err != nil {
		t.Fatal(err)
	}
	reader, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var validatedAt string
	if err := reader.QueryRow(`SELECT value FROM app_secrets WHERE name='dns_validated_at'`).Scan(&validatedAt); err != nil {
		t.Fatal(err)
	}
	if validatedAt == "" {
		t.Fatal("unchanged credentials unexpectedly cleared validation time")
	}
	credentials["CF_DNS_API_TOKEN"] = "second-value"
	if err := syncDNSValidationState(ctx, store, "cloudflare", credentials); err != nil {
		t.Fatal(err)
	}
	reader, err = store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM app_secrets WHERE name='dns_validated_at'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("credential validation row count after a value change = %d, want 0", count)
	}
}

func TestLoggingConfigMapsEveryLogKindAndDefault(t *testing.T) {
	cfg := config.LoggingConfig{
		Level:    "warn",
		Defaults: config.LogPolicyConfig{Custom: "{message}", Rotate: "daily", Keep: "7d"},
		Access:   config.LogKindConfig{Enabled: true, Filename: "http.log", Format: "json", Custom: "{path}", Rotate: "weekly", Keep: "4", Compress: true},
		Server:   config.LogKindConfig{Enabled: true, Filename: "application.log", Format: "text"},
		Error:    config.LogKindConfig{Enabled: true},
		Audit:    config.LogKindConfig{Enabled: true, Format: "json"},
		Security: config.LogKindConfig{Enabled: true, Format: "cef"},
		Debug:    config.LogKindConfig{Enabled: true},
	}
	logDirectory := filepath.Join(t.TempDir(), "logs")
	got := loggingConfig(cfg, logDirectory, "quotes.example.test")
	if got.Directory != logDirectory || got.ProjectName != "quotes" || got.Hostname != "quotes.example.test" || got.Level != "warn" {
		t.Fatalf("logging identity/configuration = %+v", got)
	}
	if got.Defaults.Custom != "{message}" || got.Defaults.Rotate != "daily" || got.Defaults.Keep != "7d" {
		t.Fatalf("logging defaults = %+v", got.Defaults)
	}
	if len(got.Logs) != 6 {
		t.Fatalf("configured log kinds = %d", len(got.Logs))
	}
	access := got.Logs[logging.KindAccess]
	if access.Enabled == nil || !*access.Enabled || access.Filename != "http.log" || access.Format != "json" || access.Custom != "{path}" || access.Rotate != "weekly" || access.Keep != "4" || !access.Compress {
		t.Fatalf("access log mapping = %+v", access)
	}
	if got.Logs[logging.KindServer].Filename != "application.log" || got.Logs[logging.KindAudit].Format != "json" || got.Logs[logging.KindSecurity].Format != "cef" {
		t.Fatalf("per-kind logging overrides missing: %+v", got.Logs)
	}
}

func TestLocalServiceStateTranslationAndFallback(t *testing.T) {
	for _, test := range []struct{ value, key string }{
		{"installed", "installed"}, {"not installed", "not_installed"}, {"running", "running"},
		{"stopped", "stopped"}, {"enabled", "enabled"}, {"disabled", "disabled"},
	} {
		if got, want := localServiceState(test.value), serverCLIText("cli.server.service_state."+test.key, nil); got != want {
			t.Errorf("localServiceState(%q) = %q, want %q", test.value, got, want)
		}
	}
	if got := localServiceState("custom-state"); got != "custom-state" {
		t.Fatalf("unknown service state = %q", got)
	}
}

func TestBlocklistConfigAndInitialUpdateDetection(t *testing.T) {
	disabled := false
	sourceConfig := config.BlocklistsConfig{Enabled: true, AutoUpdate: true, ExtraSources: []config.BlocklistSourceConfig{
		{ID: "default_enabled", Type: "ip", URL: "https://lists.example.test/default"},
		{ID: "disabled_source", Type: "domain", URL: "https://lists.example.test/disabled", Enabled: &disabled},
	}}
	converted := blocklistConfigFromServer(sourceConfig)
	if !converted.Enabled || !converted.AutoUpdate || len(converted.ExtraSources) != 2 || !converted.ExtraSources[0].Enabled || converted.ExtraSources[1].Enabled {
		t.Fatalf("blocklist config conversion = %+v", converted)
	}
	directory := t.TempDir()
	if !blocklistsNeedInitialUpdate(directory, converted) {
		t.Fatal("missing built-in and configured lists did not request an initial update")
	}
	for _, filename := range []string{"firehol_level1.txt", "firehol_level1.last_updated", "default_enabled.txt", "default_enabled.last_updated"} {
		if err := os.WriteFile(filepath.Join(directory, filename), []byte("present"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if blocklistsNeedInitialUpdate(directory, converted) {
		t.Fatal("complete active sources requested an initial update")
	}
	if blocklistsNeedInitialUpdate(directory, blocklistConfigFromServer(config.BlocklistsConfig{ExtraSources: []config.BlocklistSourceConfig{{ID: "disabled_source", Enabled: &disabled}}})) {
		t.Fatal("disabled source triggered an initial update")
	}
}

func TestCleanupOldLogArchivesRemovesOnlyExpiredArchives(t *testing.T) {
	directory := t.TempDir()
	files := []string{
		"server.2000-01-01T000000Z.gz",
		"server." + time.Now().UTC().Format("2006-01-02T150405Z") + ".gz",
		"server.not-a-date.gz",
		"server.log",
	}
	for _, filename := range files {
		if err := os.WriteFile(filepath.Join(directory, filename), []byte("archive"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(directory, "server.2000-01-01T000000Z"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cleanupOldLogArchives(directory, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, files[0])); !os.IsNotExist(err) {
		t.Fatalf("expired archive remains: %v", err)
	}
	for _, filename := range files[1:] {
		if _, err := os.Stat(filepath.Join(directory, filename)); err != nil {
			t.Errorf("non-expired or non-archive file %q was removed: %v", filename, err)
		}
	}
	if err := cleanupOldLogArchives(filepath.Join(directory, "missing"), 0); err != nil {
		t.Fatalf("missing archive directory error = %v", err)
	}
}

func TestResolveI2PEnabledPrecedence(t *testing.T) {
	cases := []struct {
		name    string
		config  bool
		flagSet bool
		flag    bool
		env     string
		envSet  bool
		want    bool
	}{
		{name: "config default", config: true, want: true},
		{name: "environment overrides config", config: true, env: "false", envSet: true, want: false},
		{name: "flag overrides environment", config: false, flagSet: true, flag: true, env: "false", envSet: true, want: true},
		{name: "explicit flag false", config: true, flagSet: true, flag: false, want: false},
		{name: "invalid environment uses config default", config: true, env: "sometimes", envSet: true, want: true},
		{name: "empty explicit environment uses config default", config: true, envSet: true, want: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveI2PEnabled(test.config, test.flagSet, test.flag, test.env, test.envSet)
			if err != nil {
				t.Fatalf("resolveI2PEnabled() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("resolveI2PEnabled() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestServerLanguageEnvironmentPrecedence(t *testing.T) {
	t.Setenv("LC_ALL", "fr_CA.UTF-8")
	t.Setenv("LANG", "de_DE.UTF-8")
	if got := languageFromCLIArgs(nil); got != "fr" {
		t.Fatalf("languageFromCLIArgs() = %q, want fr from LC_ALL", got)
	}
	if got := languageFromCLIArgs([]string{"--lang", "it"}); got != "it" {
		t.Fatalf("explicit language = %q, want it", got)
	}
	t.Setenv("LC_ALL", "")
	if got := languageFromCLIArgs(nil); got != "de" {
		t.Fatalf("LANG fallback = %q, want de", got)
	}
}

func TestConfiguredServerLanguageReadsDropIns(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  i18n:\n    default_language: es\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dropInDirectory := filepath.Join(root, "yaml.d")
	if err := os.Mkdir(dropInDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDirectory, "web.yml"), []byte("server:\n  i18n:\n    default_language: fr\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := configuredServerLanguage(configPath, "de"); got != "fr" {
		t.Fatalf("configuredServerLanguage() = %q, want drop-in value fr", got)
	}
}

func TestResolveListenSettingsPrecedence(t *testing.T) {
	tests := []struct {
		name                      string
		configAddress, configPort string
		flagAddress, flagPort     string
		envAddress, envPort       string
		wantAddress, wantPort     string
		wantGeneratedPort         bool
	}{
		{
			name:        "defaults",
			wantAddress: "::", wantGeneratedPort: true,
		},
		{
			name:          "configuration fallback",
			configAddress: "127.0.0.1", configPort: "64580",
			wantAddress: "127.0.0.1", wantPort: "64580",
		},
		{
			name:          "environment overrides configuration",
			configAddress: "127.0.0.1", configPort: "64580", envAddress: "[::1]", envPort: "8080",
			wantAddress: "::1", wantPort: "8080",
		},
		{
			name:          "flags override environment",
			configAddress: "127.0.0.1", configPort: "64580", flagAddress: "0.0.0.0", flagPort: "9090", envAddress: "::1", envPort: "8080",
			wantAddress: "0.0.0.0", wantPort: "9090",
		},
		{
			name:    "environment port is not persisted as generated",
			envPort: "8080", wantAddress: "::", wantPort: "8080",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			address, port, generated := resolveListenSettings(test.configAddress, test.configPort, test.flagAddress, test.flagPort, test.envAddress, test.envPort)
			if address != test.wantAddress || port != test.wantPort || generated != test.wantGeneratedPort {
				t.Fatalf("resolveListenSettings() = (%q, %q, %t), want (%q, %q, %t)", address, port, generated, test.wantAddress, test.wantPort, test.wantGeneratedPort)
			}
		})
	}
}

func TestParseServerPorts(t *testing.T) {
	tests := []struct {
		name, configured    string
		ssl                 bool
		wantHTTP, wantHTTPS string
		wantError           bool
	}{
		{name: "HTTP only", configured: "64580", wantHTTP: "64580"},
		{name: "HTTPS special port", configured: "443", wantHTTPS: "443"},
		{name: "SSL override", configured: "8443", ssl: true, wantHTTPS: "8443"},
		{name: "dual port", configured: "80,443", wantHTTP: "80", wantHTTPS: "443"},
		{name: "too many ports", configured: "80,443,8443", wantError: true},
		{name: "empty dual port", configured: "80,", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			httpPort, httpsPort, err := parseServerPorts(test.configured, test.ssl)
			if (err != nil) != test.wantError || httpPort != test.wantHTTP || httpsPort != test.wantHTTPS {
				t.Fatalf("parseServerPorts(%q, %v) = (%q, %q, %v)", test.configured, test.ssl, httpPort, httpsPort, err)
			}
		})
	}
}

func TestRunStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "healthy\n") }))
	defer server.Close()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	defer func() { os.Stdout = original }()
	if err := run([]string{"--status", "--config", t.TempDir(), "--address", host, "--port", port}); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(output) != "healthy\n" {
		t.Fatalf("status output = %q", output)
	}
}

func TestRunWithStopServerLifecycle(t *testing.T) {
	if os.Getenv("QUOTES_SERVER_LIFECYCLE_CHILD") == "1" {
		root := os.Getenv("QUOTES_SERVER_LIFECYCLE_ROOT")
		port := os.Getenv("QUOTES_SERVER_LIFECYCLE_PORT")
		stop := make(chan struct{})
		timer := time.AfterFunc(5*time.Second, func() { close(stop) })
		err := runWithStop([]string{
			"--address", "127.0.0.1", "--port", port,
			"--config", filepath.Join(root, "config"), "--data", filepath.Join(root, "data"),
			"--cache", filepath.Join(root, "cache"), "--log", filepath.Join(root, "logs"),
			"--backup", filepath.Join(root, "backup"), "--pid", filepath.Join(root, "run", "quotes.pid"),
			"--i2p=false",
		}, stop)
		timer.Stop()
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Skip("server lifecycle test requires the project Docker test environment")
	}
	portListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(portListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := portListener.Close(); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(os.TempDir(), "apimgr-quotes-lifecycle-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	coverageDir := filepath.Join(root, "coverage")
	if err := os.Mkdir(coverageDir, 0700); err != nil {
		t.Fatal(err)
	}
	childBinary := filepath.Join(root, "quotes.test")
	source, err := os.Open(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	destination, err := os.OpenFile(childBinary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		_ = source.Close()
		t.Fatal(err)
	}
	_, copyErr := io.Copy(destination, source)
	sourceErr, destinationErr := source.Close(), destination.Close()
	if copyErr != nil || sourceErr != nil || destinationErr != nil {
		t.Fatalf("copy test executable: copy=%v source close=%v destination close=%v", copyErr, sourceErr, destinationErr)
	}
	command := exec.Command(childBinary, "-test.run=^TestRunWithStopServerLifecycle$")
	if !prepareLifecycleTestChild(command, root, childBinary) {
		t.Skip("cannot create an unprivileged server lifecycle child")
	}
	command.Env = make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GOCOVERDIR=") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "TMPDIR="+coverageDir, "GOCOVERDIR="+coverageDir, "QUOTES_SERVER_LIFECYCLE_CHILD=1", "QUOTES_SERVER_LIFECYCLE_ROOT="+root, "QUOTES_SERVER_LIFECYCLE_PORT="+port)
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	var health string
	for time.Now().Before(deadline) {
		response, requestErr := http.Get("http://127.0.0.1:" + port + "/server/healthz")
		if requestErr == nil {
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if readErr == nil && response.StatusCode == http.StatusOK {
				health = string(body)
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if health == "" {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("server did not return a health response; child output: %s", output.String())
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("server child exited with %v after health %q; output: %s", err, strings.TrimSpace(health), output.String())
	}
	if !strings.Contains(health, `"status": "degraded"`) && !strings.Contains(health, `"status": "healthy"`) {
		t.Fatalf("health response omitted a recognized status: %q", health)
	}
	if !strings.Contains(health, `"database": "ok"`) {
		t.Fatalf("health response reports an unhealthy database: %q", health)
	}
}

func TestValidateListenAddress(t *testing.T) {
	for _, tc := range []struct {
		address string
		port    string
		wantErr bool
	}{
		{address: "127.0.0.1", port: "8080"},
		{address: "::1", port: "443"},
		{address: "", port: "8080", wantErr: true},
		{address: "localhost", port: "0", wantErr: true},
		{address: "localhost", port: "65536", wantErr: true},
		{address: "localhost", port: "https", wantErr: true},
	} {
		err := validateListenAddress(tc.address, tc.port)
		if (err != nil) != tc.wantErr {
			t.Errorf("validateListenAddress(%q, %q) error = %v", tc.address, tc.port, err)
		}
	}
}

func TestIsExpectedHTTPServerClose(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil"},
		{name: "server closed", err: http.ErrServerClosed, want: true},
		{name: "listener closed", err: net.ErrClosed, want: true},
		{name: "wrapped listener close", err: fmt.Errorf("serve backend: %w", net.ErrClosed), want: true},
		{name: "unexpected error", err: fmt.Errorf("accept failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isExpectedHTTPServerClose(tc.err); got != tc.want {
				t.Fatalf("isExpectedHTTPServerClose(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

func TestCommandHelpRecognizesSupportedForms(t *testing.T) {
	for _, args := range [][]string{
		{"--service", "--help"},
		{"--service", "-h"},
		{"--service", "help"},
	} {
		command, ok := commandHelp(args, "service")
		if !ok || command != "service" {
			t.Errorf("commandHelp(%q) = (%q, %t), want service help", args, command, ok)
		}
	}
	if command, ok := commandHelp([]string{"--help"}, "service"); ok || command != "" {
		t.Fatalf("plain help was treated as command help: (%q, %t)", command, ok)
	}
}

func TestCommandHelpOutputAndBuildStamp(t *testing.T) {
	originalStdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	printCommandHelp("maintenance")
	printCommandHelp("update")
	printCommandHelp("unknown")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = originalStdout
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Maintenance commands:", "Update commands:", "command help is not available"} {
		if !strings.Contains(string(output), expected) {
			t.Errorf("help output omitted %q", expected)
		}
	}

	originalVersion, originalCommit := Version, CommitID
	t.Cleanup(func() { Version, CommitID = originalVersion, originalCommit })
	Version, CommitID = " 1.2.3 ", " abc123 "
	if got := buildStamp(); got != "1.2.3-abc123" {
		t.Fatalf("buildStamp() = %q", got)
	}
	CommitID = "unknown"
	if got := buildStamp(); got != "1.2.3" {
		t.Fatalf("buildStamp() without commit = %q", got)
	}
	Version, CommitID = " ", " "
	if got := buildStamp(); got != "dev" {
		t.Fatalf("buildStamp() without version = %q", got)
	}
}

func TestConfirmationPromptsRequireExpectedAnswers(t *testing.T) {
	originalStdin := os.Stdin
	setInput := func(value string) {
		t.Helper()
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.WriteString(value); err != nil {
			t.Fatal(err)
		}
		_ = writer.Close()
		os.Stdin = reader
		t.Cleanup(func() { _ = reader.Close() })
	}
	t.Cleanup(func() { os.Stdin = originalStdin })
	setInput("Y\n")
	if !confirmYes() {
		t.Fatal("case-insensitive y confirmation was rejected")
	}
	setInput("yes\n")
	if confirmYes() {
		t.Fatal("typed yes was accepted by the short confirmation prompt")
	}
	setInput("yes\n")
	if !confirmTypedYes() {
		t.Fatal("typed yes confirmation was rejected")
	}
	setInput("YES\n")
	if confirmTypedYes() {
		t.Fatal("uppercase confirmation bypassed the exact typed confirmation")
	}
}

func TestConfiguredListenAddress(t *testing.T) {
	t.Setenv("QUOTES_SERVER_ADDRESS", "")
	t.Setenv("QUOTES_SERVER_PORT", "")
	configPath := filepath.Join(t.TempDir(), "server.yml")
	address, port, err := configuredListenAddress(configPath)
	if err != nil || address != "127.0.0.1" || port != "8080" {
		t.Fatalf("missing config defaults = (%q, %q, %v)", address, port, err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  address: '::'\n  port: '9443'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	address, port, err = configuredListenAddress(configPath)
	if err != nil || address != "127.0.0.1" || port != "9443" {
		t.Fatalf("wildcard address normalization = (%q, %q, %v)", address, port, err)
	}
	t.Setenv("QUOTES_SERVER_ADDRESS", "192.0.2.10")
	t.Setenv("QUOTES_SERVER_PORT", "8123")
	address, port, err = configuredListenAddress(configPath)
	if err != nil || address != "127.0.0.1" || port != "9443" {
		t.Fatalf("legacy environment variables must be ignored = (%q, %q, %v)", address, port, err)
	}
	if err := os.WriteFile(configPath, []byte("server: [invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	address, port, err = configuredListenAddress(configPath)
	if err != nil || address != "127.0.0.1" || port != "8080" {
		t.Fatalf("malformed status config did not use safe defaults = (%q, %q, %v)", address, port, err)
	}
}

func TestCheckServerStatusResponses(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		body    string
		want    string
		wantErr bool
	}{
		{name: "health text", status: http.StatusOK, body: "healthy\n", want: "healthy"},
		{name: "degraded health", status: http.StatusOK, body: "status: degraded\n", wantErr: true},
		{name: "localized degraded health", status: http.StatusOK, body: "Status: " + serverCLIText("health.status.degraded", nil) + "\n", wantErr: true},
		{name: "localized healthy status", status: http.StatusOK, body: "Status: " + serverCLIText("health.status.healthy", nil) + "\n", want: "Status: " + serverCLIText("health.status.healthy", nil)},
		{name: "empty success", status: http.StatusNoContent, want: "OK"},
		{name: "unhealthy status", status: http.StatusServiceUnavailable, body: "down", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/server/healthz" || r.Header.Get("Accept") != "text/plain" {
					t.Errorf("unexpected health request: %s headers=%v", r.URL, r.Header)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			got, err := checkServerStatus(host, port)
			if (err != nil) != test.wantErr || (err == nil && got != test.want) {
				t.Fatalf("checkServerStatus() = (%q, %v), want (%q, error=%t)", got, err, test.want, test.wantErr)
			}
		})
	}
	if _, err := checkServerStatus("", "8080"); err == nil {
		t.Fatal("invalid address was accepted")
	}
}

func TestTokenCookieDuration(t *testing.T) {
	for _, test := range []struct {
		value string
		want  time.Duration
		bad   bool
	}{
		{value: "1y", want: 365 * 24 * time.Hour},
		{value: "30d", want: 30 * 24 * time.Hour},
		{value: "2h", want: 2 * time.Hour},
		{value: "0", bad: true},
		{value: "invalid", bad: true},
	} {
		got, err := tokenCookieDuration(test.value)
		if (err != nil) != test.bad || (err == nil && got != test.want) {
			t.Errorf("tokenCookieDuration(%q) = (%v, %v), want (%v, error=%t)", test.value, got, err, test.want, test.bad)
		}
	}
}

func TestMaintenanceHelpers(t *testing.T) {
	if err := runMaintenance(nil, ""); err == nil {
		t.Fatal("empty maintenance command accepted")
	}
	if err := runMaintenance([]string{"unavailable"}, ""); err == nil {
		t.Fatal("unknown maintenance command accepted")
	}
	invalidConfig := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(invalidConfig, []byte("server: [invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	for label, err := range map[string]error{
		"email usage":                runEmailMaintenance(nil, "", ""),
		"email recipient":            runEmailMaintenance([]string{"test", "--to"}, "", ""),
		"email option":               runEmailMaintenance([]string{"test", "--unknown"}, "", ""),
		"email config":               runEmailMaintenance([]string{"test"}, filepath.Join(t.TempDir(), "missing.yml"), t.TempDir()),
		"scheduler usage":            runSchedulerMaintenance(nil, "", ""),
		"security usage":             runSecurityMaintenance(nil, "", ""),
		"update usage":               runUpdateMaintenance([]string{"invalid"}, ""),
		"update branch usage":        runUpdateMaintenance([]string{"branch"}, ""),
		"security status validation": updateSecurityReport(nil, "report", map[string]string{"status": "unknown"}),
		"security date validation":   updateSecurityReport(nil, "report", map[string]string{"disclosure-date": "not-a-date"}),
	} {
		if err == nil {
			t.Errorf("%s accepted invalid input", label)
		}
	}
	for label, err := range map[string]error{
		"scheduler malformed config fallback": runSchedulerMaintenance([]string{"list"}, invalidConfig, t.TempDir()),
		"security malformed config fallback":  runSecurityMaintenance([]string{"list"}, invalidConfig, t.TempDir()),
	} {
		if err != nil {
			t.Errorf("%s did not use default configuration: %v", label, err)
		}
	}
	wrapped := maintenanceExitError{code: 65, err: fmt.Errorf("template validation failed")}
	if wrapped.Error() != "template validation failed" || wrapped.ExitCode() != 65 || wrapped.Unwrap() == nil {
		t.Fatalf("maintenance exit error contract failed: %q / %d / %v", wrapped.Error(), wrapped.ExitCode(), wrapped.Unwrap())
	}
	if !valuesHas(map[string]string{"comment": ""}, "comment") || valuesHas(nil, "comment") {
		t.Fatal("valuesHas did not distinguish a present empty field")
	}
	if got := formatUnix(sql.NullInt64{}); got != "" {
		t.Fatalf("invalid timestamp formatted as %q", got)
	}
	if got := formatUnix(sql.NullInt64{Int64: 0, Valid: true}); got != "1970-01-01T00:00:00Z" {
		t.Fatalf("epoch formatted as %q", got)
	}
	if complianceEnabled(config.ComplianceConfig{}) {
		t.Fatal("empty compliance settings were enabled")
	}
	if !complianceEnabled(config.ComplianceConfig{CCPA: true}) {
		t.Fatal("CCPA compliance setting was ignored")
	}
	databasePath := filepath.Join(t.TempDir(), "missing", "server.db")
	empty, err := databaseIsEmpty(databasePath)
	if err != nil || !empty {
		t.Fatalf("missing database emptiness = (%t, %v)", empty, err)
	}
	if err := os.MkdirAll(filepath.Dir(databasePath), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	empty, err = databaseIsEmpty(databasePath)
	if err != nil || !empty {
		t.Fatalf("empty database = (%t, %v)", empty, err)
	}
	if err := os.WriteFile(databasePath, []byte("not a database"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := databaseIsEmpty(databasePath); err == nil {
		t.Fatal("corrupt database was treated as empty")
	}
}

func TestRunEarlyArgumentValidation(t *testing.T) {
	configDir := t.TempDir()
	if err := runWithStop([]string{"--color", "invalid", "--config", configDir}, nil); err == nil {
		t.Fatal("invalid color mode accepted")
	}
	if err := runWithStop([]string{"--service", "--install", "--uninstall", "--config", configDir}, nil); err == nil {
		t.Fatal("multiple service actions accepted")
	}
	if err := runWithStop([]string{"--maintenance", "--config", configDir}, nil); err == nil {
		t.Fatal("empty maintenance action accepted")
	}
	if err := runWithStop([]string{"--update", "invalid", "--config", configDir}, nil); err == nil {
		t.Fatal("invalid update action accepted")
	}
	if err := runWithStop([]string{"--unknown-flag"}, nil); err == nil {
		t.Fatal("unknown command-line flag accepted")
	}
	if err := runWithStop([]string{"unexpected-argument", "--config", configDir}, nil); err == nil {
		t.Fatal("unexpected positional argument accepted")
	}
	if err := runMaintenance([]string{"unknown"}, filepath.Join(configDir, "server.yml")); err == nil {
		t.Fatal("unknown maintenance subcommand accepted")
	}
}

func TestRunStartupRejectsInvalidOverridesBeforeListening(t *testing.T) {
	baseDir := t.TempDir()
	configDir := filepath.Join(baseDir, "config")
	args := func(extra ...string) []string {
		values := []string{"--config", configDir, "--data", filepath.Join(baseDir, "data"), "--cache", filepath.Join(baseDir, "cache"), "--log", filepath.Join(baseDir, "log"), "--backup", filepath.Join(baseDir, "backup"), "--port", "64581", "--address", "127.0.0.1"}
		return append(values, extra...)
	}
	for _, name := range []string{"QUOTES_SERVER_ADDRESS", "QUOTES_SERVER_PORT", "PORT", "LISTEN", "APPLICATION_NAME", "APPLICATION_TAGLINE", "SMTP_HOST", "SMTP_PORT", "SMTP_USERNAME", "SMTP_PASSWORD", "SMTP_TLS", "SMTP_FROM_NAME", "SMTP_FROM_EMAIL"} {
		t.Setenv(name, "")
	}
	t.Setenv("I2P_ENABLED", "false")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("I2P_ENABLED", "false")
	if err := runWithStop(args("--mode", "unknown"), nil); err == nil || !strings.Contains(err.Error(), "invalid mode") {
		t.Fatalf("invalid application mode error = %v", err)
	}
	if err := runWithStop(args("--port", "not-a-port"), nil); err == nil || !strings.Contains(err.Error(), "port") {
		t.Fatalf("invalid listen port error = %v", err)
	}
}
