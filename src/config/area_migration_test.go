package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMigrateAreaConfigSplitsSectionsAndPreservesNodeSettings(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	if err := os.Mkdir(filepath.Join(directory, "yaml.d"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("server:\n  port: \"8080\"\n  address: \"127.0.0.1\"\n  custom_setting: preserve-me\n  branding:\n    title: Old title\n  pages:\n    help:\n      content: Help\n  contact:\n    general:\n      email: reports@example.test\nweb:\n  ui:\n    theme: light\n  robots:\n    enabled: true\nproject:\n  feature: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	brandingPath := filepath.Join(directory, "yaml.d", "branding.yml")
	if err := os.WriteFile(brandingPath, []byte("server:\n  branding:\n    title: Existing title\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := migrateAreaConfig(path); err != nil {
		t.Fatal(err)
	}
	server, err := readYAMLMapIfExists(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mustReadFile(t, path)), serverConfigHeader) {
		t.Fatal("rewritten server.yml is missing the required header")
	}
	serverSettings, ok := asYAMLMap(server["server"])
	if !ok || serverSettings["port"] != "8080" || serverSettings["address"] != "127.0.0.1" {
		t.Fatalf("node settings were not retained: port=%v address=%v", serverSettings["port"], serverSettings["address"])
	}
	if _, exists := serverSettings["branding"]; exists {
		t.Fatal("branding remained in server.yml")
	}
	if serverSettings["custom_setting"] != "preserve-me" {
		t.Fatal("unknown server key was removed during migration")
	}
	if _, exists := server["project"]; exists {
		t.Fatal("unknown project settings remained in server.yml")
	}
	branding, err := readYAMLMapIfExists(brandingPath)
	if err != nil {
		t.Fatal(err)
	}
	brandingSettings, _ := getYAMLPath(branding, []string{"server", "branding"})
	brandingValues, _ := asYAMLMap(brandingSettings)
	if brandingValues["title"] != "Existing title" {
		t.Fatalf("existing destination did not win: title=%v", brandingValues["title"])
	}
	ui, exists := getYAMLPath(branding, []string{"web", "ui", "theme"})
	if !exists || ui != "light" {
		t.Fatal("web.ui was not moved to branding.yml")
	}
	pages, err := readYAMLMapIfExists(filepath.Join(directory, "yaml.d", "pages.yml"))
	if err != nil {
		t.Fatal(err)
	}
	help, exists := getYAMLPath(pages, []string{"server", "pages", "help", "content"})
	if !exists || help != "Help" {
		t.Fatal("server.pages was not moved to pages.yml")
	}
	app, err := readYAMLMapIfExists(filepath.Join(directory, "yaml.d", "app.yml"))
	if err != nil {
		t.Fatal(err)
	}
	projectFeature, exists := getYAMLPath(app, []string{"project", "feature"})
	if !exists || projectFeature != true {
		t.Fatal("unknown project section was not moved to app.yml")
	}
	backup := mustReadFile(t, filepath.Join(directory, "server.yml.bak"))
	if !strings.Contains(string(backup), "Old title") {
		t.Fatalf("backup did not preserve original server.yml: %s", backup)
	}
}

func TestMigrateAreaConfigMovesServerAndDropInSecrets(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	dropIns := filepath.Join(directory, "yaml.d")
	if err := os.Mkdir(dropIns, 0700); err != nil {
		t.Fatal(err)
	}
	databaseURL := "postgres://" + "user" + ":" + "password" + "@" + "db.example.test/app"
	if err := os.WriteFile(path, []byte("server:\n  port: \"8080\"\n  token: source-token\n  database:\n    url: "+databaseURL+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropIns, "metrics.yml"), []byte("server:\n  metrics:\n    auth:\n      tokens:\n        prometheus: generated-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropIns, "contact.yml"), []byte("server:\n  contact:\n    abuse:\n      webhooks:\n        slack: https://hooks.example.test/incoming/private\n        slack_secret: webhook-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, "secrets.yml")
	if err := os.WriteFile(secretsPath, []byte("server:\n  token: destination-token\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := migrateAreaConfig(path); err != nil {
		t.Fatal(err)
	}
	secrets, err := readYAMLMapIfExists(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	if token, _ := getYAMLPath(secrets, []string{"server", "token"}); token != "destination-token" {
		t.Fatal("existing secret did not win")
	}
	if movedDatabaseURL, exists := getYAMLPath(secrets, []string{"server", "database", "url"}); !exists || movedDatabaseURL != databaseURL {
		t.Fatal("credential URL was not moved to secrets.yml")
	}
	if webhook, exists := getYAMLPath(secrets, []string{"server", "contact", "abuse", "webhooks", "slack"}); !exists || webhook != "https://hooks.example.test/incoming/private" {
		t.Fatal("webhook URL was not moved to secrets.yml")
	}
	if webhookSecret, exists := getYAMLPath(secrets, []string{"server", "contact", "abuse", "webhooks", "slack_secret"}); !exists || webhookSecret != "webhook-secret" {
		t.Fatal("webhook secret was not moved to secrets.yml")
	}
	if _, exists := getYAMLPath(mustYAMLMap(t, filepath.Join(dropIns, "metrics.yml")), []string{"server", "metrics", "auth", "tokens", "prometheus"}); exists {
		t.Fatal("metrics token remained in its drop-in")
	}
	if _, exists := getYAMLPath(mustYAMLMap(t, filepath.Join(dropIns, "contact.yml")), []string{"server", "contact", "abuse", "webhooks"}); exists {
		t.Fatal("webhook credentials remained in their drop-in")
	}
	if _, exists := getYAMLPath(mustYAMLMap(t, path), []string{"server", "token"}); exists {
		t.Fatal("operator token remained in server.yml")
	}
}

func TestMigrateLegacyLoggingSchedulerAndWebSections(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	content := "server:\n  logging:\n    level: debug\n  logs:\n    level: warn\n  schedule:\n    timezone: UTC\n  web:\n    llms:\n      include_endpoints: false\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateAreaConfig(path); err != nil {
		t.Fatal(err)
	}
	logs, err := readYAMLMapIfExists(filepath.Join(directory, "yaml.d", "logs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := getYAMLPathValue(logs, []string{"server", "logs", "level"}); got != "warn" {
		t.Fatalf("canonical logs setting lost precedence: level=%v", got)
	}
	maintenance, err := readYAMLMapIfExists(filepath.Join(directory, "yaml.d", "maintenance.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := getYAMLPathValue(maintenance, []string{"server", "scheduler", "timezone"}); got != "UTC" {
		t.Fatalf("legacy scheduler setting was not migrated: timezone=%v", got)
	}
	web, err := readYAMLMapIfExists(filepath.Join(directory, "yaml.d", "web.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := getYAMLPathValue(web, []string{"web", "llms", "include_endpoints"}); got != false {
		t.Fatalf("legacy web settings were not migrated: include_endpoints=%v", got)
	}
}

func TestMigrateAreaConfigIsIdempotentWhenThereIsNothingToMove(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	content := []byte("server:\n  port: \"8080\"\n  address: \"127.0.0.1\"\n")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateAreaConfig(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, "server.yml.bak")); !os.IsNotExist(err) {
		t.Fatalf("no-op migration created a backup: %v", err)
	}
	got := mustReadFile(t, path)
	if string(got) != string(content) {
		t.Fatalf("no-op migration rewrote the source: %q", got)
	}
}

func TestLegacyDatabaseSecretsSurviveUntilSuccessfulImport(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	content := []byte("server:\n  security:\n    encryption_key: current-key\n    installation_secret: current-installation\n    installation_secret_previous: old-installation\n    installation_secret_previous_expires: '2026-12-01T00:00:00Z'\n    encryption_key_previous: wrapped-old-key\n    encryption_key_previous_expires: '2026-12-20T00:00:00Z'\n")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateAreaConfig(path); err != nil {
		t.Fatal(err)
	}
	secretsPath := filepath.Join(directory, "secrets.yml")
	legacy, err := LegacyDatabaseSecrets(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"installation_secret":                "current-installation",
		"installation_secret_previous":       "old-installation",
		"installation_secret_previous_until": "2026-12-01T00:00:00Z",
		"encryption_key_previous":            "wrapped-old-key",
		"encryption_key_previous_until":      "2026-12-20T00:00:00Z",
	}
	if !reflect.DeepEqual(legacy, want) {
		t.Fatalf("legacy database secrets = %#v, want %#v", legacy, want)
	}
	if err := RemoveLegacyDatabaseSecrets(secretsPath); err != nil {
		t.Fatal(err)
	}
	remaining, err := readYAMLMapIfExists(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := getYAMLPathValue(remaining, []string{"server", "security", "encryption_key"}); got != "current-key" {
		t.Fatalf("canonical encryption key was removed with legacy values: %v", got)
	}
	for _, keyPath := range [][]string{
		{"server", "security", "installation_secret"},
		{"server", "security", "installation_secret_previous"},
		{"server", "security", "installation_secret_previous_expires"},
		{"server", "security", "encryption_key_previous"},
		{"server", "security", "encryption_key_previous_expires"},
	} {
		if _, exists := getYAMLPath(remaining, keyPath); exists {
			t.Errorf("legacy value %v remains after import", keyPath)
		}
	}
}

func TestIsCredentialURL(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "postgres://db.example.test/app", want: false},
		{value: "postgres://" + "user" + ":" + "password" + "@" + "db.example.test/app", want: true},
		{value: "redis://cache.example.test/db?token=secret", want: true},
	} {
		if got := isCredentialURL(test.value); got != test.want {
			t.Errorf("isCredentialURL(%q) = %t, want %t", test.value, got, test.want)
		}
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func mustYAMLMap(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	content := mustReadFile(t, path)
	var document map[string]interface{}
	if err := yaml.Unmarshal(content, &document); err != nil {
		t.Fatal(err)
	}
	return document
}
