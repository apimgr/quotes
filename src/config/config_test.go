package config

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestLoadSaveAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "server.yml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Address != "::" || cfg.WebUI.Theme != "dark" || !cfg.Server.PIDFile || cfg.Server.Tokens.MaxLinked != 25 || cfg.Server.Notifications.WebUI.Position != "top-right" || cfg.Server.Notifications.WebUI.Duration != 3 || cfg.Server.Notifications.WebUI.WarningDuration != 5 {
		t.Fatalf("unexpected defaults: address=%q theme=%q pidfile=%t max_linked=%d toast=%#v", cfg.Server.Address, cfg.WebUI.Theme, cfg.Server.PIDFile, cfg.Server.Tokens.MaxLinked, cfg.Server.Notifications.WebUI)
	}
	if err := Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if got := GetTheme(); got != "dark" {
		t.Fatalf("theme = %q", got)
	}
	if got := GetCORS(); got != "*" {
		t.Fatalf("CORS = %q", got)
	}

	if err := os.WriteFile(path, []byte("web-ui:\n  theme: light\nweb-security:\n  cors: https://example.test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebUI.Theme != "light" || GetCORS() != "https://example.test" {
		t.Fatalf("loaded values: theme=%q cors=%q", cfg.WebUI.Theme, GetCORS())
	}
	if err := Save(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("web-security:\n  cors: \"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if got := GetCORS(); got != "" {
		t.Fatalf("empty CORS setting = %q, want disabled", got)
	}
}

func TestSchedulerTasksUseDirectYAMLKeys(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  scheduler:\n    public_ip_refresh:\n      enabled: false\n      schedule: '@every 12h'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if task := cfg.Server.Scheduler.Tasks["public_ip_refresh"]; task.Enabled || task.Schedule != "@every 12h" {
		t.Fatalf("direct scheduler task = %#v", task)
	}
	encoded, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "public_ip_refresh:") || strings.Contains(string(encoded), "tasks:") {
		t.Fatalf("scheduler YAML did not use direct task keys: %s", encoded)
	}
}

func TestLoadRejectsRateLimitWindowsOutsideSupportedRange(t *testing.T) {
	for _, test := range []struct {
		name   string
		window int
	}{
		{name: "zero", window: 0},
		{name: "negative", window: -1},
		{name: "over one day", window: 86401},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "server.yml")
			contents := "server:\n  rate_limit:\n    read:\n      window: " + strconv.Itoa(test.window) + "\n"
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "server.rate_limit.read.window") {
				t.Fatalf("Load() error = %v, want rate-limit window validation error", err)
			}
		})
	}
}

func TestLoadSecretsIncludesDatabaseAndCacheCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	encryptionKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	content := "server:\n  token: operator-token\n  security:\n    encryption_key: " + encryptionKey + "\n  database:\n    token: database-token\n    url: libsql://db.example.test?authToken=database-token\n  cache:\n    password: cache-password\n    url: rediss://cache-user:cache-password@cache.example.test/0\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if err := loadSecrets(cfg, path); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Database.Token != "database-token" || cfg.Server.Database.URL != "libsql://db.example.test?authToken=database-token" {
		t.Fatal("database credentials were not loaded from secrets.yml")
	}
	if cfg.Server.Cache.Password != "cache-password" || cfg.Server.Cache.URL != "rediss://cache-user:cache-password@cache.example.test/0" {
		t.Fatal("cache credentials were not loaded from secrets.yml")
	}
}

func TestLoadMovesOperatorSecretsOutOfConfigurationSources(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	values := []string{"smtp-secret", "database-secret", "cache-secret", "captcha-secret", "cve-secret", "backup-secret", "webhook-secret"}
	content := "notify:\n  email:\n    smtp_password: " + values[0] + "\ndb:\n  password: " + values[1] + "\ncache:\n  password: " + values[2] + "\npage:\n  contact:\n    captcha_secret_key: " + values[3] + "\ndata:\n  cve:\n    api_key: " + values[4] + "\nbackup:\n  encryption:\n    password: " + values[5] + "\ncontact:\n  admin:\n    webhooks_telegram: https://hooks.example.test/private\n    webhooks_telegram_secret: " + values[6] + "\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		if strings.Contains(string(updated), value) {
			t.Errorf("secret remains in server.yml: %s", value)
		}
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values {
		if !strings.Contains(string(backup), value) {
			t.Errorf("backup omitted migrated secret: %s", value)
		}
	}
	secrets, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range values[:5] {
		if !strings.Contains(string(secrets), value) {
			t.Errorf("secrets.yml omitted migrated value: %s", value)
		}
	}
	if strings.Contains(string(secrets), values[5]) || !strings.Contains(string(secrets), "enc:v1:") {
		t.Error("backup password was not encrypted in secrets.yml")
	}
	if !strings.Contains(string(secrets), values[6]) {
		t.Error("webhook secret was not migrated to secrets.yml")
	}
}

func TestLoadCanonicalFlatSecretsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	content := "server:\n  token: operator-token\nsecurity:\n  encryption_key: " + key + "\n  encryption_key_version: 1\ndb:\n  token: database-token\ncache:\n  password: cache-password\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if err := loadSecrets(cfg, path); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Database.Token != "database-token" || cfg.Server.Cache.Password != "cache-password" || cfg.Server.Security.EncryptionKey != key {
		t.Fatalf("canonical secrets did not load: database=%q cache=%q security=%#v", cfg.Server.Database.Token, cfg.Server.Cache.Password, cfg.Server.Security)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), "security:") || !strings.Contains(string(stored), "db:") || strings.Contains(string(stored), "database:") || strings.Contains(string(stored), "server:\n  security:") {
		t.Fatalf("secrets were not persisted in canonical flat sections: %s", stored)
	}
}

func TestLoadSecretsIncludesOptionalSecretAreas(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	encryptionKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	content := "server:\n  token: operator-token\n  security:\n    encryption_key: " + encryptionKey + "\n    encryption_key_version: 1\n  backup:\n    encryption_password: backup-encryption-password\n  pages:\n    contact:\n      captcha_secret_key: captcha-secret\n  ssl:\n    letsencrypt:\n      dns_credentials:\n        CF_DNS_API_TOKEN: provider-secret\n  contact:\n    abuse:\n      webhooks:\n        slack: https://hooks.example.test/private\n        slack_secret: webhook-secret\ndata:\n  cve:\n    api_key: cve-secret\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if err := loadSecrets(cfg, path); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Security.EncryptionKeyVersion != 1 || cfg.Server.Pages.Contact.CaptchaSecretKey != "captcha-secret" || cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"] != "provider-secret" || cfg.Data.CVE.APIKey != "cve-secret" || cfg.Server.Backup.EncryptionPassword != "backup-encryption-password" {
		t.Fatalf("optional secrets were not loaded: security=%#v pages=%#v ssl=%#v data=%#v", cfg.Server.Security, cfg.Server.Pages, cfg.Server.SSL, cfg.Data)
	}
	saved, err := readYAMLMapIfExists(path)
	if err != nil {
		t.Fatal(err)
	}
	encodedCredential := getYAMLPathValue(saved, []string{"server", "ssl", "letsencrypt", "dns_credentials", "CF_DNS_API_TOKEN"})
	if encrypted, ok := encodedCredential.(string); !ok || !strings.HasPrefix(encrypted, "enc:v1:") || strings.Contains(encrypted, "provider-secret") {
		t.Fatalf("DNS credential was not stored encrypted: %v", encodedCredential)
	}
	encodedBackupPassword := getYAMLPathValue(saved, []string{"server", "backup", "encryption_password"})
	if encrypted, ok := encodedBackupPassword.(string); !ok || !strings.HasPrefix(encrypted, "enc:v1:") || strings.Contains(encrypted, "backup-encryption-password") {
		t.Fatalf("backup password was not stored encrypted: %v", encodedBackupPassword)
	}
	if got := cfg.Server.Contact.Abuse.Webhooks["slack_secret"]; got != "webhook-secret" {
		t.Fatalf("webhook secret = %q", got)
	}
}

func TestLoadMigratesDNSCredentialsIntoEncryptedSecrets(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	contents := "server:\n  ssl:\n    enabled: true\n    letsencrypt:\n      enabled: true\n      dns_provider: cloudflare\n      dns_credentials:\n        CF_DNS_API_TOKEN: dns-input-secret\n"
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"]; got != "dns-input-secret" {
		t.Fatalf("decrypted DNS credential = %q", got)
	}
	secretsPath := filepath.Join(directory, "secrets.yml")
	secrets, err := readYAMLMapIfExists(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	stored, ok := getYAMLPathValue(secrets, []string{"server", "ssl", "letsencrypt", "dns_credentials", "CF_DNS_API_TOKEN"}).(string)
	if !ok || !strings.HasPrefix(stored, "enc:v1:") || strings.Contains(stored, "dns-input-secret") {
		t.Fatalf("DNS credential in secrets.yml was not encrypted: %v", stored)
	}
	key, err := base64.StdEncoding.DecodeString(cfg.Server.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	decrypted, err := DecryptSecretValue(stored, key)
	if err != nil || decrypted != "dns-input-secret" {
		t.Fatalf("decrypt persisted DNS credential = %q, %v", decrypted, err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "dns-input-secret") {
		t.Errorf("plaintext DNS credential remains in server.yml: %v", err)
	}
	if data, err := os.ReadFile(path + ".bak"); err != nil || !strings.Contains(string(data), "dns-input-secret") {
		t.Errorf("server.yml.bak did not preserve the pre-removal configuration: %v", err)
	}
	dropins, err := filepath.Glob(filepath.Join(directory, "server.d", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, filename := range dropins {
		data, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "dns-input-secret") {
			t.Errorf("plaintext DNS credential remains in drop-in %s", filepath.Base(filename))
		}
	}
}

func TestEncryptDecryptSecretValue(t *testing.T) {
	key := bytes.Repeat([]byte{0x37}, 32)
	encoded, err := EncryptSecretValue("sensitive-value", key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encoded, "enc:v1:") || strings.Contains(encoded, "sensitive-value") {
		t.Fatalf("encrypted value = %q", encoded)
	}
	decoded, err := DecryptSecretValue(encoded, key)
	if err != nil || decoded != "sensitive-value" {
		t.Fatalf("decrypted value = %q, %v", decoded, err)
	}
	if _, err := DecryptSecretValue(encoded, bytes.Repeat([]byte{0x38}, 32)); err == nil {
		t.Fatal("encrypted secret authenticated with the wrong key")
	}
}

func TestLoadSecretsRepairsMissingGeneratedValuesAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	encryptionKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	content := "server:\n  security:\n    encryption_key: " + encryptionKey + "\n  contact:\n    abuse:\n      webhooks:\n        slack: https://hooks.example.test/private\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	if err := loadSecrets(cfg, path); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.Server.Token, "adm_") || len(cfg.Server.Token) != len("adm_")+32 {
		t.Fatalf("generated operator token has invalid format: %q", cfg.Server.Token)
	}
	if cfg.Server.Security.EncryptionKeyVersion != 1 {
		t.Fatalf("encryption key version = %d, want 1", cfg.Server.Security.EncryptionKeyVersion)
	}
	if secret := cfg.Server.Contact.Abuse.Webhooks["slack_secret"]; secret == "" {
		t.Fatal("webhook URL did not receive a generated signing secret")
	}
	if got := fileMode(t, path); got != 0600 {
		t.Fatalf("secrets file mode = %04o, want 0600", got)
	}
	saved, err := readYAMLMapIfExists(path)
	if err != nil {
		t.Fatal(err)
	}
	if token := getYAMLPathValue(saved, []string{"server", "token"}); token != cfg.Server.Token {
		t.Fatal("generated operator token was not saved")
	}
	if secret := getYAMLPathValue(saved, []string{"server", "contact", "abuse", "webhooks", "slack_secret"}); secret != cfg.Server.Contact.Abuse.Webhooks["slack_secret"] {
		t.Fatal("generated webhook secret was not saved")
	}
}

func TestLoadMigratesServerSecretsBeforeGeneratingDefaults(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	content := "server:\n  token: preserved-operator-token\n  security:\n    encryption_key: " + key + "\n    encryption_key_version: 1\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Token != "preserved-operator-token" || cfg.Server.Security.EncryptionKey != key {
		t.Fatalf("legacy secrets changed during migration: token=%q security=%#v", cfg.Server.Token, cfg.Server.Security)
	}
	secrets, err := readYAMLMapIfExists(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := getYAMLPathValue(secrets, []string{"server", "token"}); got != "preserved-operator-token" {
		t.Fatalf("migrated operator token = %v", got)
	}
	if got := getYAMLPathValue(secrets, []string{"server", "security", "encryption_key"}); got != key {
		t.Fatalf("migrated encryption key = %v", got)
	}
	serverConfig, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serverConfig), "preserved-operator-token") || strings.Contains(string(serverConfig), key) {
		t.Fatal("migrated secret remained in server.yml")
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(backup), "preserved-operator-token") || !strings.Contains(string(backup), key) {
		t.Fatalf("migration backup did not preserve pre-removal secrets: %q", backup)
	}
}

func TestSaveKeepsSecretsOutOfServerConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	cfg := DefaultConfig()
	cfg.Server.Token = "operator-secret"
	cfg.Server.Database.Token = "database-secret"
	cfg.Server.Cache.Password = "cache-secret"
	cfg.Server.Cache.URL = "rediss://user:cache-url-secret@cache.example.test/0"
	cfg.Server.SSL.LetsEncrypt.DNSCredentials = map[string]string{"CF_DNS_API_TOKEN": "dns-secret"}
	cfg.Server.Pages.Contact.CaptchaSecretKey = "captcha-secret"
	cfg.Server.Notifications.Email.SMTP.Password = "smtp-secret"
	cfg.Server.Contact.Abuse.Webhooks = map[string]string{"slack": "https://hooks.example.test/private", "slack_secret": "webhook-secret"}
	cfg.Server.Metrics.Auth.Tokens = map[string]string{"prometheus": "metrics-secret"}
	cfg.Data.CVE.APIKey = "cve-secret"
	if err := saveConfig(cfg, path); err != nil {
		t.Fatal(err)
	}
	serialized, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"operator-secret", "database-secret", "cache-secret", "cache-url-secret", "dns-secret", "captcha-secret", "smtp-secret", "webhook-secret", "metrics-secret", "cve-secret"} {
		if strings.Contains(string(serialized), secret) {
			t.Errorf("server.yml contains secret %q", secret)
		}
	}
}

func TestLoadMigratesYAMLAndKeepsLastGoodConfigWhenMalformed(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "server.yaml")
	current := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(legacy, []byte("web-ui:\n  theme: light\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(current)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebUI.Theme != "light" {
		t.Fatalf("theme = %q", cfg.WebUI.Theme)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy file still exists: %v", err)
	}
	if err := os.WriteFile(current, []byte("web-ui: ["), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(current)
	if err != nil {
		t.Fatalf("Load rejected malformed YAML instead of retaining the last good configuration: %v", err)
	}
	if cfg.WebUI.Theme != "light" {
		t.Fatalf("malformed config replaced the last good value: theme=%q", cfg.WebUI.Theme)
	}
	freshMalformed := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(freshMalformed, []byte("server:\n  address: 127.0.0.1\n  port: [broken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(freshMalformed)
	if err != nil {
		t.Fatalf("Load rejected malformed first-run configuration: %v", err)
	}
	if cfg.Server.Address != "::" {
		t.Fatalf("malformed first-run configuration partially applied: address=%q", cfg.Server.Address)
	}
}

func TestLoadIgnoresUnknownKeysWithoutDroppingKnownValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	content := "server:\n  address: 127.0.0.1\n  unknown_setting: ignored\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Address != "127.0.0.1" {
		t.Fatalf("known setting was dropped with unknown key: address=%q", cfg.Server.Address)
	}
}

func TestLoadFallsBackPerInvalidConfigurationKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	content := "server:\n  address: 127.0.0.1\n  port: [invalid]\n  pidfile: yup\n  daemonize: sometimes\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Address != "127.0.0.1" || cfg.Server.Port != "" || !cfg.Server.PIDFile || cfg.Server.Daemonize {
		t.Fatalf("invalid key did not retain defaults independently: address=%q port=%q pidfile=%t daemonize=%t", cfg.Server.Address, cfg.Server.Port, cfg.Server.PIDFile, cfg.Server.Daemonize)
	}
}

func TestLoadCorrectsServerConfigPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  address: 127.0.0.1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if got := fileMode(t, path); got != 0600 {
		t.Fatalf("server.yml mode = %04o, want 0600", got)
	}
}

func TestFormatStringSlice(t *testing.T) {
	if got := formatStringSlice(nil); got != "[]" {
		t.Fatalf("empty slice = %q", got)
	}
	if got := formatStringSlice([]string{"/", "/api"}); got != `["/", "/api"]` {
		t.Fatalf("slice = %q", got)
	}
	if !strings.Contains(generateConfigYAML(DefaultConfig()), "web-security:") {
		t.Fatal("generated config omits web security")
	}
}

func TestLLMSConfigLoadsFromWebAreaAndSerializes(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dropIns := filepath.Join(dir, "server.d")
	if err := os.Mkdir(dropIns, 0700); err != nil {
		t.Fatal(err)
	}
	content := "web:\n  llms:\n    include_endpoints: false\n    include_schemas: true\n    custom_sections:\n      - title: Project notes\n        content: '[API](https://example.test/docs)'\n  security:\n    report_url: https://security.example.test/report\n    publish_pgp_key: true\n    expires: 2030-01-02T03:04:05Z\n    policy: '# Disclosure policy'\n"
	if err := os.WriteFile(filepath.Join(dropIns, "web.yml"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Web.LLMS.IncludeEndpoints || !cfg.Web.LLMS.IncludeSchemas || len(cfg.Web.LLMS.CustomSections) != 1 || cfg.Web.LLMS.CustomSections[0].Title != "Project notes" || cfg.Web.Security.ReportURL != "https://security.example.test/report" || !cfg.Web.Security.PublishPGPKey || cfg.Web.Security.Expires != "2030-01-02T03:04:05Z" || cfg.Web.Security.Policy != "# Disclosure policy" {
		t.Fatalf("llms settings not loaded: %#v", cfg.Web.LLMS)
	}
	generated := generateConfigYAML(cfg)
	if !strings.Contains(generated, "include_endpoints: false") || !strings.Contains(generated, "include_schemas: true") || !strings.Contains(generated, "report_url: https://security.example.test/report") || !strings.Contains(generated, `expires: "2030-01-02T03:04:05Z"`) || !strings.Contains(generated, "policy: '# Disclosure policy'") {
		t.Fatalf("generated configuration omitted llms settings: %s", generated)
	}
	if err := SetPublishPGPKey(configPath, false); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Web.Security.PublishPGPKey || !cfg.Web.LLMS.IncludeSchemas || len(cfg.Web.LLMS.CustomSections) != 1 || cfg.Web.Security.ReportURL != "https://security.example.test/report" || cfg.Web.Security.Policy != "# Disclosure policy" {
		t.Fatalf("PGP setting update did not preserve other web settings: %#v", cfg.Web)
	}
}

func TestServerLanguageConfigurationTracksExplicitDropInValue(t *testing.T) {
	for _, test := range []struct {
		name       string
		content    string
		configured bool
		language   string
	}{
		{name: "default is not an explicit setting", language: "en"},
		{name: "drop-in setting is explicit", content: "server:\n  i18n:\n    default_language: fr\n", configured: true, language: "fr"},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			serverPath := filepath.Join(directory, "server.yml")
			if err := os.WriteFile(serverPath, []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if test.content != "" {
				dropInDirectory := filepath.Join(directory, "server.d")
				if err := os.Mkdir(dropInDirectory, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dropInDirectory, "web.yml"), []byte(test.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := Load(serverPath)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.I18N.DefaultLanguageConfigured != test.configured || cfg.Server.I18N.DefaultLanguage != test.language {
				t.Fatalf("language config = (%q, configured=%t), want (%q, configured=%t)", cfg.Server.I18N.DefaultLanguage, cfg.Server.I18N.DefaultLanguageConfigured, test.language, test.configured)
			}
		})
	}
}

func TestBrandingPageContentSurvivesYAMLRoundTrip(t *testing.T) {
	configuration := DefaultConfig()
	configuration.Server.Branding.Content.About = &PageContentConfig{
		Format: "md",
		Body: LocalizedTextConfig{Languages: map[string]string{
			"default": "About text",
			"fr":      "À propos",
		}},
	}
	configuration.Server.Branding.Content.Header = &PageContentConfig{
		Format: "html",
		Body:   LocalizedTextConfig{Text: "<p>Header</p>"},
	}
	configuration.Server.Branding.Content.Footer = &PageContentConfig{
		Format: "html",
		Body:   LocalizedTextConfig{Text: "<p>Footer</p>"},
	}
	configuration.Server.Pages.Help = HelpPagesConfig{Content: "Help text", MCP: "MCP project help"}

	data, err := yaml.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	decoded, err := Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Server.Branding.Content.About == nil || decoded.Server.Branding.Content.About.Format != "md" || decoded.Server.Branding.Content.About.Body.Languages["fr"] != "À propos" {
		t.Fatalf("branding content did not survive YAML round trip: %#v", decoded.Server.Branding.Content.About)
	}
	if decoded.Server.Branding.Content.Header == nil || decoded.Server.Branding.Content.Footer == nil || decoded.Server.Branding.Content.Header.Body.Text != "<p>Header</p>" || decoded.Server.Branding.Content.Footer.Body.Text != "<p>Footer</p>" {
		t.Fatalf("header/footer content did not survive YAML round trip: %#v", decoded.Server.Branding.Content)
	}
	if decoded.Server.Pages.Help.Content != "Help text" || decoded.Server.Pages.Help.MCP != "MCP project help" {
		t.Fatalf("help pages did not survive YAML round trip: %#v", decoded.Server.Pages.Help)
	}
}

func TestLocalizedPageBodyRejectsNonStringEntries(t *testing.T) {
	for _, input := range []string{"server:\n  branding:\n    content:\n      about:\n        body: [invalid]\n", "server:\n  branding:\n    content:\n      about:\n        body:\n          default: 42\n"} {
		var configuration Config
		decoder := yaml.NewDecoder(strings.NewReader(input))
		decoder.KnownFields(true)
		if err := decoder.Decode(&configuration); err == nil {
			t.Errorf("accepted invalid localized body: %s", input)
		}
	}
}

func TestSetModeAndUpdateBranchPersistCanonicalFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := SetMode(path, "development"); err != nil {
		t.Fatal(err)
	}
	if err := SetUpdateBranch(path, "rolling"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Mode != "development" || cfg.Server.Update.Branch != "devel" {
		t.Fatalf("persisted settings = mode %q, branch %q", cfg.Server.Mode, cfg.Server.Update.Branch)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "mode: development") {
		t.Fatalf("node setting missing: %s", data)
	}
	maintenance, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(maintenance), "branch: devel") {
		t.Fatalf("maintenance setting missing: %s", maintenance)
	}
}

func TestSetUpdateBranchWritesSupplyingDropInAndPreservesOtherText(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(path, []byte("# Base comment\nserver:\n  port: '8123'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dropInDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	dropIn := filepath.Join(dropInDirectory, "20-update.yml")
	original := "# Operator comment\nupdate:\n  branch: stable # release channel\nserver:\n  mode: production\n"
	if err := os.WriteFile(dropIn, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SetUpdateBranch(path, "beta"); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(dropIn)
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "# Operator comment") || !strings.Contains(string(updated), "# release channel") || !strings.Contains(string(updated), "mode: production") || !strings.Contains(string(updated), "branch: beta") {
		t.Fatalf("drop-in text was not preserved during update: %s", updated)
	}
	if string(base) != "# Base comment\nserver:\n  port: '8123'\n" {
		t.Fatalf("base config changed: %s", base)
	}
}

func TestLoadCanonicalTopLevelSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	content := "server:\n  port: '8123'\nweb:\n  cors: https://example.test\ni18n:\n  default_language: fr\ndb:\n  driver: postgres\n  host: db.example.test\ntor:\n  enabled: true\nssl:\n  enabled: true\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != "8123" || cfg.Web.Security.CORS != "https://example.test" || cfg.Server.I18N.DefaultLanguage != "fr" || !cfg.Server.I18N.DefaultLanguageConfigured || cfg.Server.Database.Driver != "postgres" || cfg.Server.Database.Host != "db.example.test" || !cfg.Server.Tor.Enabled || !cfg.Server.SSL.Enabled {
		t.Fatalf("canonical top-level settings did not map to runtime config: %#v", cfg)
	}
}

func TestLoadCanonicalizesAndValidatesServerBaseURL(t *testing.T) {
	for input, want := range map[string]string{"/": "/", "": "/", "//quotes//api/": "/quotes/api", "/../escape": "/", "/Bad": "/"} {
		path := filepath.Join(t.TempDir(), "server.yml")
		content := "server:\n  baseurl: " + strconv.Quote(input) + "\n"
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Server.BaseURL != want {
			t.Errorf("baseurl %q = %q, want %q", input, cfg.Server.BaseURL, want)
		}
	}
}

func TestLoadAppliesDropInsDeeplyThenSecrets(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  privacy:\n    data:\n      sold: false\n    consent:\n      message: base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dropIns := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropIns, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"10-a.yml": "server:\n  privacy:\n    data:\n      sold: true\n    consent:\n      show_until_acknowledged: true\n", "20-b.yaml": "server:\n  privacy:\n    consent:\n      message: override\n"} {
		if err := os.WriteFile(filepath.Join(dropIns, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "secrets.yml"), []byte("server:\n  token: secret-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Server.Privacy.Data.Sold || !cfg.Server.Privacy.Consent.ShowUntilAcknowledged || cfg.Server.Privacy.Consent.Message != "override" || cfg.Server.Token != "secret-token" {
		t.Fatalf("layer merge result = privacy %#v token=%q", cfg.Server.Privacy, cfg.Server.Token)
	}
}

func TestSetModeAndUpdateBranchRejectInvalidValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := SetMode(path, "unsafe"); err == nil {
		t.Fatal("SetMode accepted an invalid mode")
	}
	if err := SetUpdateBranch(path, "unknown"); err == nil {
		t.Fatal("SetUpdateBranch accepted an invalid branch")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid setting created config: %v", err)
	}
}

func TestDefaultConfigIncludesServerPolicySettings(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.Server.PIDFile || cfg.Server.Address != "::" || cfg.Server.Update.Branch != "stable" || cfg.Server.Update.AutoInstall || cfg.Server.Update.DeferDays != 0 || cfg.Server.Update.CLIMinVersion != "" {
		t.Fatalf("unexpected server defaults: %#v", cfg.Server)
	}
	if cfg.Server.Tokens.MaxLinked != 25 || cfg.Server.Tokens.CookieMaxAge != "1y" || cfg.Server.Tokens.IdlePurgeDays != 0 {
		t.Fatalf("unexpected token policy defaults: %#v", cfg.Server.Tokens)
	}
	if cfg.Server.TrustedProxies.ClientIPHeader != "auto" || len(cfg.Server.TrustedProxies.Additional) != 0 {
		t.Fatalf("unexpected trusted proxy defaults: %#v", cfg.Server.TrustedProxies)
	}
	if cfg.Server.RateLimit.Read != (RateLimitBucketConfig{Requests: 120, Window: 60}) ||
		cfg.Server.RateLimit.Write != (RateLimitBucketConfig{Requests: 10, Window: 60}) ||
		cfg.Server.RateLimit.Health != (RateLimitBucketConfig{Requests: 120, Window: 60}) ||
		cfg.Server.RateLimit.Strict != (RateLimitBucketConfig{Requests: 10, Window: 900}) ||
		cfg.Server.RateLimit.AuthFailures != (RateLimitBucketConfig{Requests: 5, Window: 900}) ||
		cfg.Server.RateLimit.GlobalBurst != 240 {
		t.Fatalf("unexpected rate-limit defaults: %#v", cfg.Server.RateLimit)
	}
	if cfg.CLI.BinaryDownload.Dir != "{data_dir}/cli" || cfg.CLI.BinaryDownload.RequireAuth {
		t.Fatalf("unexpected CLI download defaults: %#v", cfg.CLI.BinaryDownload)
	}
	serialized := generateConfigYAML(cfg)
	for _, expected := range []string{"pidfile: true", "auto_install: false", "defer_days: 0", "max_linked: 25", "cookie_max_age: \"1y\"", "client_ip_header: \"auto\"", "dir: \"{data_dir}/cli\"", "require_auth: false", "read:\n      requests: 120\n      window: 60", "auth_failures:\n      requests: 5\n      window: 900", "global_burst: 240"} {
		if !strings.Contains(serialized, expected) {
			t.Errorf("generated config omits %q", expected)
		}
	}
}

func TestDefaultConfigIncludesCSPSettings(t *testing.T) {
	csp := DefaultConfig().Web.CSP
	if !csp.Enabled || !csp.ReportsEnabled || csp.ReportsSampleRate != 1 || csp.Mode != "" {
		t.Fatalf("unexpected CSP defaults: %#v", csp)
	}
	var loaded Config
	if err := yaml.Unmarshal([]byte("web:\n  csp:\n    mode: report-only\n    script_src_extra: https://scripts.example.test\n    script_src_override: \"'self'\"\n    reports_sample_rate: 0.5\n"), &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded.Web.CSP.Mode != "report-only" || loaded.Web.CSP.ScriptSrcExtra != "https://scripts.example.test" || loaded.Web.CSP.ScriptSrcOverride != "'self'" || loaded.Web.CSP.ReportsSampleRate != 0.5 {
		t.Fatalf("CSP settings did not deserialize: %#v", loaded.Web.CSP)
	}
}

func TestGenerateConfigYAMLMasksDNSCredentials(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.SSL.LetsEncrypt.DNSCredentials = map[string]string{"CF_DNS_API_TOKEN": "private-provider-token"}
	serialized := generateConfigYAML(cfg)
	if !strings.Contains(serialized, `CF_DNS_API_TOKEN: "********"`) {
		t.Fatalf("generated configuration does not mask the DNS credential: %s", serialized)
	}
	if strings.Contains(serialized, "private-provider-token") {
		t.Fatal("generated configuration exposed a DNS credential")
	}
}

func TestSeedFirstRunWritesNodeAndOptionalBrandingConfigOnce(t *testing.T) {
	directory := t.TempDir()
	serverPath := filepath.Join(directory, "server.yml")
	t.Setenv("PORT", "8123")
	t.Setenv("LISTEN", "127.0.0.1")
	t.Setenv("APPLICATION_NAME", "Example Quotes")
	t.Setenv("APPLICATION_TAGLINE", "A first-run tagline")
	t.Setenv("DATABASE_DRIVER", "libsql")
	t.Setenv("DATABASE_URL", "libsql://db.example.test?authToken=token")
	t.Setenv("CACHE_URL", "valkey://cache.example.test:6379/0")
	if err := SeedFirstRun(serverPath); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	seeded := DefaultConfig()
	if err := decodeConfigYAML(serverPath, data, seeded); err != nil {
		t.Fatal(err)
	}
	if seeded.Server.Port != "" || seeded.Server.Address != "::" || seeded.Server.Database.Driver != "libsql" || seeded.Server.Database.URL == "libsql://db.example.test?authToken=token" || seeded.Server.Cache.Type != "valkey" || seeded.Server.Cache.URL != "valkey://cache.example.test:6379/0" {
		t.Fatalf("first-run server settings were not seeded: %#v", seeded.Server)
	}
	secretBytes, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var secrets map[string]interface{}
	if err := yaml.Unmarshal(secretBytes, &secrets); err != nil {
		t.Fatal(err)
	}
	if databaseURL, ok := getYAMLPathValue(secrets, []string{"db", "url"}).(string); !ok || databaseURL != "libsql://db.example.test?authToken=token" {
		t.Fatal("credential-bearing database URL was not stored in secrets.yml")
	}
	if _, exists := getYAMLPathValue(secrets, []string{"cache", "url"}).(string); exists {
		t.Fatal("credential-free cache URL was incorrectly stored in secrets.yml")
	}
	branding, err := Load(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	if branding.Server.Database.URL != "libsql://db.example.test?authToken=token" {
		t.Fatal("credential-bearing database URL was not loaded from secrets.yml")
	}
	if branding.Server.Branding.Title != "Example Quotes" || branding.Server.Branding.Tagline != "A first-run tagline" || branding.Server.Branding.Description != "A first-run tagline" {
		t.Fatalf("first-run branding was not seeded: %#v", branding.Server.Branding)
	}
	if _, err := os.Stat(filepath.Join(directory, "server.d")); !os.IsNotExist(err) {
		t.Fatalf("first-run seeding created server.d: %v", err)
	}

	t.Setenv("PORT", "9999")
	t.Setenv("APPLICATION_NAME", "Later value")
	if err := SeedFirstRun(serverPath); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `port: "8123"`) || strings.Contains(string(data), `address: "127.0.0.1"`) {
		t.Fatalf("runtime listener environment variables were persisted: %s", data)
	}
}

func TestLoadAppliesOrderedPrivateDropIns(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "server.yml")
	dropIns := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropIns, 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"05-privacy.yml":    "server:\n  privacy:\n    data:\n      sold: true\n    consent:\n      show_until_acknowledged: true\n      message: configured privacy notice\n",
		"20-server.yml":     "server:\n  port: \"8080\"\n  i2p:\n    enabled: true\n",
		"10-server.yaml":    "server:\n  port: \"7070\"\n",
		"30-server.yml.bak": "server:\n  port: \"9090\"\n",
	} {
		if err := os.WriteFile(filepath.Join(dropIns, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != "8080" || !cfg.Server.I2P.Enabled || !cfg.Server.Privacy.Data.Sold || cfg.Server.Privacy.Consent.Message != "configured privacy notice" {
		t.Fatalf("drop-in configuration = port %q, i2p enabled %t, privacy %#v", cfg.Server.Port, cfg.Server.I2P.Enabled, cfg.Server.Privacy)
	}
	if got := fileMode(t, dropIns); got != 0700 {
		t.Fatalf("server.d mode = %04o, want 0700", got)
	}
	if got := fileMode(t, filepath.Join(dropIns, "20-server.yml")); got != 0600 {
		t.Fatalf("drop-in mode = %04o, want 0600", got)
	}
}

func TestSaveMetricsTokensUpdatesOnlyTheSecretsDocument(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "secrets.yml")
	original := []byte("server:\n  token: operator-token\nmetrics:\n  auth:\n    enabled: true\nother:\n  value: preserved\n")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	tokens := map[string]string{"prometheus": "metrics-token"}
	if err := SaveMetricsTokens(path, tokens); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	for _, expected := range []string{"operator-token", "metrics-token", "preserved", "enabled: true"} {
		if !strings.Contains(content, expected) {
			t.Errorf("saved secrets document omitted %q: %s", expected, content)
		}
	}
	if got := fileMode(t, path); got != 0600 {
		t.Fatalf("secrets file mode = %04o, want 0600", got)
	}
	if err := SaveMetricsTokens(filepath.Join(directory, "missing.yml"), tokens); err == nil {
		t.Fatal("missing secrets file was accepted")
	}
	malformed := filepath.Join(directory, "malformed.yml")
	if err := os.WriteFile(malformed, []byte("server: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SaveMetricsTokens(malformed, tokens); err == nil {
		t.Fatal("malformed secrets YAML was accepted")
	}
}

func TestSeedFirstRunSeparateDatabaseAndCacheVariables(t *testing.T) {
	directory := t.TempDir()
	serverPath := filepath.Join(directory, "server.yml")
	for name, value := range map[string]string{
		"DATABASE_URL": "", "DATABASE_DRIVER": "", "DB_TYPE": "postgres", "DB_HOST": "db.example.test",
		"DB_PORT": "5432", "DB_NAME": "quotes", "DB_USER": "quotes_user", "DB_PASSWORD": "database-secret", "DB_TOKEN": "",
		"CACHE_URL": "", "CACHE_TYPE": "redis", "CACHE_HOST": "cache.example.test", "CACHE_PORT": "6380",
		"CACHE_DB": "2", "CACHE_USER": "cache_user", "CACHE_PASSWORD": "cache-secret", "I2P_ENABLED": "true",
		"SMTP_HOST": "mail.example.test", "SMTP_PORT": "2525", "SMTP_USERNAME": "mailer", "SMTP_TLS": "starttls",
		"SMTP_PASSWORD": "smtp-secret", "SMTP_FROM_NAME": "Quotes Mailer", "SMTP_FROM_EMAIL": "quotes@example.test",
	} {
		t.Setenv(name, value)
	}
	if err := SeedFirstRun(serverPath); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	seeded := DefaultConfig()
	if err := decodeConfigYAML(serverPath, content, seeded); err != nil {
		t.Fatal(err)
	}
	if seeded.Server.Database.Driver != "postgres" || seeded.Server.Database.Host != "db.example.test" || seeded.Server.Database.Port != "5432" || seeded.Server.Database.Name != "quotes" || seeded.Server.Database.Username != "quotes_user" || seeded.Server.Database.Password != "" {
		t.Fatalf("database settings were not seeded safely: %#v", seeded.Server.Database)
	}
	if seeded.Server.Cache.Type != "redis" || seeded.Server.Cache.Host != "cache.example.test" || seeded.Server.Cache.Port != 6380 || seeded.Server.Cache.DB != 2 || seeded.Server.Cache.Username != "cache_user" || seeded.Server.Cache.Password != "" {
		t.Fatalf("cache settings were not seeded safely: %#v", seeded.Server.Cache)
	}
	if !seeded.Server.I2P.Enabled || seeded.Server.Notifications.Email.SMTP.Host != "mail.example.test" || seeded.Server.Notifications.Email.SMTP.Port != "2525" || seeded.Server.Notifications.Email.SMTP.Username != "mailer" || seeded.Server.Notifications.Email.SMTP.TLS != "starttls" || seeded.Server.Notifications.Email.SMTP.Password != "" || seeded.Server.Notifications.Email.From.Name != "Quotes Mailer" || seeded.Server.Notifications.Email.From.Email != "quotes@example.test" {
		t.Fatalf("notification and overlay settings were not seeded safely: i2p=%#v email=%#v", seeded.Server.I2P, seeded.Server.Notifications.Email)
	}
	secretBytes, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var secrets map[string]interface{}
	if err := yaml.Unmarshal(secretBytes, &secrets); err != nil {
		t.Fatal(err)
	}
	if getYAMLPathValue(secrets, []string{"db", "password"}) != "database-secret" || getYAMLPathValue(secrets, []string{"cache", "password"}) != "cache-secret" {
		t.Fatal("database and cache passwords were not stored in secrets.yml")
	}
	if getYAMLPathValue(secrets, []string{"notify", "email", "smtp_password"}) != "smtp-secret" || strings.Contains(string(content), "smtp-secret") {
		t.Fatal("SMTP password was not stored only in secrets.yml")
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}
