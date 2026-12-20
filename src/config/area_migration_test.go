package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMigrateAreaConfigOnlyRenamesLegacyDropInDirectory(t *testing.T) {
	directory := t.TempDir()
	server := filepath.Join(directory, "server.yml")
	legacy := filepath.Join(directory, "yaml.d")
	content := []byte("server:\n  port: 8123\n")
	if err := os.WriteFile(server, content, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	dropIn := []byte("web:\n  ui:\n    theme: light\n")
	if err := os.WriteFile(filepath.Join(legacy, "custom.yml"), dropIn, 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateAreaConfig(server); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy directory remains: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(directory, "server.d", "custom.yml")); err != nil || string(got) != string(dropIn) {
		t.Fatalf("renamed drop-in = %q, %v", got, err)
	}
	if got, err := os.ReadFile(server); err != nil || string(got) != string(content) {
		t.Fatalf("server.yml changed: %q, %v", got, err)
	}
}

func TestMigrateAreaConfigUsesServerDirectoryWhenBothExist(t *testing.T) {
	directory := t.TempDir()
	server := filepath.Join(directory, "server.yml")
	legacy := filepath.Join(directory, "yaml.d")
	current := filepath.Join(directory, "server.d")
	if err := os.WriteFile(server, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(current, 0700); err != nil {
		t.Fatal(err)
	}
	if err := migrateAreaConfig(server); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy directory was moved or removed: %v", err)
	}
	if effectiveDropInDirectory(server) != current {
		t.Fatalf("effective directory = %q, want %q", effectiveDropInDirectory(server), current)
	}
}

func TestMigrateLegacyKeysInPlaceAndBacksUpEachChangedFile(t *testing.T) {
	directory := t.TempDir()
	server := filepath.Join(directory, "server.yml")
	original := "# Preserve this comment\nserver:\n  port: '8123'\n  title: Example Quotes\n  logging:\n    access_format: apache\n    access:\n      filename: access.log\n      format: json\n  database:\n    type: postgres\n    primary:\n      host: db.example.test\n"
	if err := os.WriteFile(server, []byte(original), 0644); err != nil {
		t.Fatal(err)
	}
	dropDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropDirectory, 0755); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(dropDirectory, "20-legacy.yml")
	dropIn := "server:\n  cors: https://example.test\n  tokens:\n    max_linked: 5\n"
	if err := os.WriteFile(dropInPath, []byte(dropIn), 0644); err != nil {
		t.Fatal(err)
	}
	if err := migrateAreaConfig(server); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(server)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"# Preserve this comment", "branding:\n    title: Example Quotes", "log:", "type: json", "file: access.log", "db:", "driver: postgres", "host: db.example.test"} {
		if !strings.Contains(string(updated), expected) {
			t.Errorf("migrated server.yml omits %q:\n%s", expected, updated)
		}
	}
	if got, err := os.ReadFile(server + ".bak"); err != nil || string(got) != original {
		t.Fatalf("server.yml backup = %q, %v", got, err)
	}
	updatedDropIn, err := os.ReadFile(dropInPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updatedDropIn), "web:") || !strings.Contains(string(updatedDropIn), "cors: https://example.test") || !strings.Contains(string(updatedDropIn), "token:") || !strings.Contains(string(updatedDropIn), "max_linked: 5") {
		t.Fatalf("drop-in was not migrated in place:\n%s", updatedDropIn)
	}
	if got, err := os.ReadFile(dropInPath + ".bak"); err != nil || string(got) != dropIn {
		t.Fatalf("drop-in backup = %q, %v", got, err)
	}
	if got := fileMode(t, server); got != 0600 {
		t.Fatalf("server.yml mode = %04o, want 0600", got)
	}
	if got := fileMode(t, dropInPath); got != 0600 {
		t.Fatalf("drop-in mode = %04o, want 0600", got)
	}
}

func TestNormalizeLegacyConfigurationSections(t *testing.T) {
	content := []byte("server:\n  email:\n    smtp:\n      host: mail.example.test\n      password: smtp-secret\n    from_name: Quotes\n  security_headers:\n    hsts: true\n    hsts_max_age: 31536000\n  pages:\n    about:\n      content: About text\n  seo:\n    default_title: Quotes\n    opengraph:\n      image: /social.png\n  admin:\n    email: admin@example.test\n    password: discarded\n  logging:\n    access:\n      format: json\n      filename: access.log\n  database:\n    type: sqlite\n    primary:\n      host: db.example.test\n  notifications:\n    email:\n      from_email: admin@example.test\n      smtp:\n        port: 465\n  rate_limit:\n    enabled: true\n  users:\n    enabled: false\n  orgs:\n    enabled: false\n  tokens:\n    max_linked: 5\n  trusted_proxies:\n    additional: [192.0.2.1]\ndb:\n  type: postgres\n  primary:\n    host: db.example.test\n")
	updated, changed, err := normalizeLegacyConfigYAML(content, t.TempDir())
	if err != nil || !changed {
		t.Fatalf("normalize legacy configuration: changed=%t err=%v", changed, err)
	}
	for _, expected := range []string{
		"smtp_host: mail.example.test", "smtp_password: smtp-secret", "from_name: Quotes",
		"hsts:", "max_age_seconds: 31536000", "format: md", "body: About text",
		"title: Quotes", "og_image: /social.png", "admin:", "email: admin@example.test",
		"type: json", "file: access.log", "driver: postgres", "host: db.example.test",
		"smtp_port: 465", "from_email: admin@example.test", "max_linked: 5", "additional:",
	} {
		if !strings.Contains(string(updated), expected) {
			t.Errorf("normalized configuration omits %q:\n%s", expected, updated)
		}
	}
	if strings.Contains(string(updated), "password: discarded") {
		t.Fatal("legacy administrator password was retained")
	}
}

func TestNormalizeLegacyEncryptedDNSFailurePreservesInput(t *testing.T) {
	content := []byte("server:\n  ssl:\n    letsencrypt:\n      credentials_encrypted: enc:v1:invalid\n")
	legacyMigrationFailed.Store(false)
	updated, changed, err := normalizeLegacyConfigYAML(content, t.TempDir())
	if err != nil || changed || !LegacyMigrationFailed() {
		t.Fatalf("invalid encrypted DNS migration: changed=%t failed=%t err=%v", changed, LegacyMigrationFailed(), err)
	}
	if string(updated) != string(content) {
		t.Fatalf("failed migration changed source: %q", updated)
	}
}

func TestDecodeConfigYAMLUsesLegacyValuesBeforeWriting(t *testing.T) {
	config := DefaultConfig()
	content := []byte("server:\n  security_headers:\n    hsts: true\n    hsts_max_age: 31536000\n")
	if err := decodeConfigYAML(filepath.Join(t.TempDir(), "server.yml"), content, config); err != nil {
		t.Fatal(err)
	}
	if !config.Web.HSTS.Enabled || config.Web.HSTS.MaxAgeSeconds != 31536000 {
		t.Fatalf("legacy read-only values were not applied: %#v", config.Web.HSTS)
	}
}
