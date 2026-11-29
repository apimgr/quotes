package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/blocklists"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/logging"
	"github.com/apimgr/quotes/src/paths"
	"github.com/apimgr/quotes/src/securitypgp"
)

func TestBlocklistConfigAndInitialUpdate(t *testing.T) {
	disabled := false
	got := blocklistConfigFromServer(config.BlocklistsConfig{
		Enabled:    true,
		AutoUpdate: true,
		ExtraSources: []config.BlocklistSourceConfig{
			{ID: "enabled", Type: "ip", URL: "https://example.test/enabled", Enabled: nil},
			{ID: "disabled", Type: "domain", URL: "https://example.test/disabled", Enabled: &disabled},
		},
	})
	if !got.Enabled || !got.AutoUpdate || len(got.ExtraSources) != 2 || !got.ExtraSources[0].Enabled || got.ExtraSources[0].Type != blocklists.EntryType("ip") || got.ExtraSources[1].Enabled {
		t.Fatalf("server blocklist config conversion = %#v", got)
	}
	directory := t.TempDir()
	if !blocklistsNeedInitialUpdate(directory, got) {
		t.Fatal("missing built-in and enabled source files did not request an initial update")
	}
	for _, name := range []string{
		blocklists.BuiltinID + ".txt", blocklists.BuiltinID + ".last_updated",
		"enabled.txt", "enabled.last_updated",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if blocklistsNeedInitialUpdate(directory, got) {
		t.Fatal("complete enabled source files requested an unnecessary update")
	}
	if err := os.Remove(filepath.Join(directory, "enabled.txt")); err != nil {
		t.Fatal(err)
	}
	if !blocklistsNeedInitialUpdate(directory, got) {
		t.Fatal("missing enabled source file did not request an update")
	}
}

func TestCleanupOldLogArchives(t *testing.T) {
	if err := cleanupOldLogArchives(filepath.Join(t.TempDir(), "missing"), 0); err != nil {
		t.Fatalf("missing log directory: %v", err)
	}
	directory := t.TempDir()
	oldArchive := "audit.log.2000-01-01T000000Z.gz"
	freshArchive := "audit.log." + time.Now().UTC().Format("2006-01-02T150405Z") + ".gz"
	for _, name := range []string{oldArchive, freshArchive, "audit.log.invalid.gz", "unrelated", "directory.log.2000-01-01T000000Z.gz"} {
		path := filepath.Join(directory, name)
		if name == "directory.log.2000-01-01T000000Z.gz" {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.WriteFile(path, []byte("archive"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanupOldLogArchives(directory, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, oldArchive)); !os.IsNotExist(err) {
		t.Fatalf("expired archive still exists: %v", err)
	}
	for _, name := range []string{freshArchive, "audit.log.invalid.gz", "unrelated", "directory.log.2000-01-01T000000Z.gz"} {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Errorf("non-expired or non-archive entry %q was removed: %v", name, err)
		}
	}
}

func TestInstallAuditMirrorWritesAfterFileAudit(t *testing.T) {
	if err := logging.SetAuditMirror(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logging.SetAuditMirror(nil) })
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := installAuditMirror(store); err != nil {
		t.Fatal(err)
	}
	logDir := t.TempDir()
	logger, err := logging.Open(logging.Config{Directory: logDir, Logs: map[string]logging.KindConfig{logging.KindAudit: {Enabled: boolPointer(true)}}})
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	record := logging.AuditRecord{
		Event: "test.mirrored", Category: "system", Severity: "info",
		Actor: logging.Actor{Type: "system"}, Target: &logging.Target{Type: "test", ID: "target-1"},
		Details: map[string]any{"result": "checked"}, Result: "success",
	}
	if err := logger.Audit(record); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(logDir, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	var fileRecord logging.AuditRecord
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &fileRecord); err != nil {
		t.Fatal(err)
	}
	reader, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var category, action, targetType, targetID, details string
	var success bool
	if err := reader.QueryRow(`SELECT category,action,target_type,target_id,details,success FROM audit_log`).Scan(&category, &action, &targetType, &targetID, &details, &success); err != nil {
		t.Fatal(err)
	}
	var mirroredDetails map[string]any
	if err := json.Unmarshal([]byte(details), &mirroredDetails); err != nil {
		t.Fatal(err)
	}
	if category != fileRecord.Category || action != fileRecord.Event || targetType != "test" || targetID != "target-1" || !success || mirroredDetails["audit_id"] != fileRecord.ID {
		t.Fatalf("database mirror does not match authoritative file event: category=%q action=%q target=%s/%s success=%t details=%#v", category, action, targetType, targetID, success, mirroredDetails)
	}
}

func TestMaintenanceAndBackupAuditCallbacks(t *testing.T) {
	enabled := true
	directory := t.TempDir()
	logger, err := logging.Open(logging.Config{Directory: directory, Logs: map[string]logging.KindConfig{logging.KindAudit: {Enabled: &enabled, Format: "json"}}})
	if err != nil {
		t.Fatal(err)
	}
	state := database.SchemaMaintenance{Reason: "schema check failed", Attempts: 3, Since: time.Now().Add(-time.Minute)}
	recordMaintenanceAudit(logger, "server.maintenance_entered", state, time.Minute, "success")
	callback := backupAuditCallback(logger)
	if err := callback("backup.started", "info", map[string]any{"task": "nightly"}, "success"); err != nil {
		t.Fatal(err)
	}
	recordBackupFailure(logger, nil, "", "nightly", errors.New("disk full"))
	recordMaintenanceExhausted(logger, nil, "", "en", state)
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var content string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "audit") {
			data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			content += string(data)
		}
	}
	for _, event := range []string{"server.maintenance_entered", "backup.started", "backup.failed", "server.self_healing_exhausted"} {
		if !strings.Contains(content, event) {
			t.Errorf("audit log omitted %s", event)
		}
	}
	if backupAuditCallback(nil)("backup.ignored", "info", nil, "success") != nil {
		t.Fatal("nil backup audit callback returned an error")
	}
	recordMaintenanceAudit(nil, "ignored", state, 0, "success")
	recordBackupFailure(nil, nil, "", "nightly", errors.New("ignored"))
}

func TestStoredValueEncryptionFormats(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, table, value string
	}{
		{name: "owner token", table: "api_tokens", value: "own_test-token"},
		{name: "report body", table: "security_reports", value: "confidential report"},
	} {
		t.Run(test.name, func(t *testing.T) {
			sealed, err := encryptStoredValue([]byte(test.value), test.table, "token_enc", key)
			if err != nil {
				t.Fatal(err)
			}
			plain, err := decryptStoredValue(string(sealed), test.table, "token_enc", key)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(plain)
			if string(plain) != test.value {
				t.Fatalf("decrypted value = %q, want %q", plain, test.value)
			}
			wrongKey := append([]byte(nil), key...)
			wrongKey[0] ^= 0xff
			defer clear(wrongKey)
			if _, err := decryptStoredValue(string(sealed), test.table, "token_enc", wrongKey); err == nil {
				t.Fatal("ciphertext decrypted under a different key")
			}
		})
	}
	if _, err := openAESValue([]byte("short"), key); err == nil {
		t.Fatal("truncated AES value was accepted")
	}
	if _, err := decryptStoredValue("not-base64", "api_tokens", "token_enc", key); err == nil {
		t.Fatal("malformed token ciphertext was accepted")
	}
}

func TestSecretPreviousRowsAndRetirement(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	if err := persistPreviousSecret(ctx, store, "cookie_signing_key", "old-cookie", now.Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := persistPreviousSecret(ctx, store, "installation_secret", "old-installation", now.Add(time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	value, until, err := readSecretRow(ctx, store, "installation_secret_previous")
	if err != nil || value != "old-installation" || until == "" {
		t.Fatalf("read previous installation secret = %q, %q, %v", value, until, err)
	}
	if err := RetireExpiredSecretRotations(ctx, store, now); err != nil {
		t.Fatal(err)
	}
	reader, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cookieRows, installationRows int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM app_secrets WHERE name IN ('cookie_signing_key_previous','cookie_signing_key_previous_until')`).Scan(&cookieRows); err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRow(`SELECT COUNT(*) FROM app_secrets WHERE name IN ('installation_secret_previous','installation_secret_previous_until')`).Scan(&installationRows); err != nil {
		t.Fatal(err)
	}
	if cookieRows != 0 || installationRows != 2 {
		t.Fatalf("previous row counts after retirement: cookie=%d installation=%d", cookieRows, installationRows)
	}
	if err := persistPreviousSecret(ctx, store, "encryption_key", "old-encryption", "not-a-timestamp"); err != nil {
		t.Fatal(err)
	}
	if err := RetireExpiredSecretRotations(ctx, store, now); err == nil {
		t.Fatal("malformed grace deadline was accepted")
	}
}

func TestAutomaticSecretRotationAndAudit(t *testing.T) {
	if err := logging.SetAuditMirror(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logging.SetAuditMirror(nil) })
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	oldUpdated := time.Now().UTC().Add(-365 * 24 * time.Hour).Format(time.RFC3339Nano)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE app_secrets SET updated_at=? WHERE name IN ('cookie_signing_key','csrf_token_secret')`, oldUpdated)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	logDir := t.TempDir()
	dirs := paths.Directories{Logs: logDir}
	now := time.Now().UTC()
	if err := rotateAutomaticSecrets(ctx, store, false, now, dirs); err != nil {
		t.Fatal(err)
	}
	reader, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	secrets := make(map[string]string)
	for _, name := range []string{"cookie_signing_key", "cookie_signing_key_previous", "cookie_signing_key_previous_until", "csrf_token_secret"} {
		var value string
		if err := reader.QueryRow(`SELECT value FROM app_secrets WHERE name=?`, name).Scan(&value); err != nil {
			t.Fatalf("read rotated secret %s: %v", name, err)
		}
		secrets[name] = value
	}
	for _, name := range []string{"cookie_signing_key", "csrf_token_secret"} {
		decoded, err := base64.StdEncoding.DecodeString(secrets[name])
		if err != nil || len(decoded) != 32 {
			t.Fatalf("rotated secret %s has invalid length: %v", name, err)
		}
		clear(decoded)
	}
	if _, err := time.Parse(time.RFC3339Nano, secrets["cookie_signing_key_previous_until"]); err != nil {
		t.Fatalf("cookie rotation grace deadline is invalid: %v", err)
	}
	if secrets["cookie_signing_key_previous"] == "" {
		t.Fatal("previous cookie signing key was not retained")
	}
	before := map[string]string{"cookie_signing_key": secrets["cookie_signing_key"], "csrf_token_secret": secrets["csrf_token_secret"]}
	if err := rotateAutomaticSecrets(ctx, store, false, now, dirs); err != nil {
		t.Fatal(err)
	}
	for name, value := range before {
		var current string
		if err := reader.QueryRow(`SELECT value FROM app_secrets WHERE name=?`, name).Scan(&current); err != nil {
			t.Fatal(err)
		}
		if current != value {
			t.Errorf("secret %s rotated again during its cooldown", name)
		}
	}
	var auditEvents int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action IN ('security.cookie_signing_key_rotated','security.csrf_token_secret_rotated')`).Scan(&auditEvents); err != nil {
		t.Fatal(err)
	}
	if auditEvents != 2 {
		t.Fatalf("automatic secret audit count = %d, want 2", auditEvents)
	}
}

func TestManualSecretRotationsAndStartupRecovery(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	directory := t.TempDir()
	dirs := paths.Directories{Config: directory, Logs: filepath.Join(directory, "logs")}
	if err := os.MkdirAll(dirs.Logs, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(configPath, []byte("server: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldInstallation, err := store.Secret(ctx, "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	if err := rotateInstallationSecret(ctx, store, dirs, cfg); err != nil {
		t.Fatal(err)
	}
	newInstallation, err := store.Secret(ctx, "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	if string(oldInstallation) == string(newInstallation) {
		t.Fatal("installation secret did not change")
	}
	defer clear(oldInstallation)
	defer clear(newInstallation)
	previousInstallation, previousUntil, err := readSecretRow(ctx, store, "installation_secret_previous")
	if err != nil || previousInstallation != base64.StdEncoding.EncodeToString(oldInstallation) || previousUntil == "" {
		t.Fatalf("previous installation secret = %q, deadline=%q, err=%v", previousInstallation, previousUntil, err)
	}
	oldEncryption := make([]byte, 32)
	if _, err := rand.Read(oldEncryption); err != nil {
		t.Fatal(err)
	}
	defer clear(oldEncryption)
	cfg.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString(oldEncryption)
	secretsPath := filepath.Join(directory, "secrets.yml")
	secretsYAML := "server:\n  security:\n    encryption_key: " + cfg.Server.Security.EncryptionKey + "\n    encryption_key_version: 1\n"
	if err := os.WriteFile(secretsPath, []byte(secretsYAML), 0600); err != nil {
		t.Fatal(err)
	}
	sealedToken, err := encryptStoredValue([]byte("own_rotation-test-token"), "api_tokens", "token_enc", oldEncryption)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO owners(id) VALUES('rotation-owner')`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO api_tokens(id,owner_id,kind,scope,token_hash,token_prefix,token_last4,token_enc) VALUES('rotation-token','rotation-owner','primary','global','hash-rotation','own_rotat','test',?)`, string(sealedToken))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := rotateEncryptionKey(ctx, store, dirs, cfg); err != nil {
		t.Fatal(err)
	}
	newEncryption, err := config.ReadEncryptionKey(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(newEncryption)
	if string(newEncryption) == string(oldEncryption) {
		t.Fatal("encryption key did not change")
	}
	reader, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rotatedCiphertext string
	if err := reader.QueryRow(`SELECT token_enc FROM api_tokens WHERE id='rotation-token'`).Scan(&rotatedCiphertext); err != nil {
		t.Fatal(err)
	}
	plain, err := decryptStoredValue(rotatedCiphertext, "api_tokens", "token_enc", newEncryption)
	if err != nil || string(plain) != "own_rotation-test-token" {
		t.Fatalf("rotated owner token could not be read: plaintext=%q err=%v", plain, err)
	}
	clear(plain)
	recoveryKey := make([]byte, 32)
	if _, err := rand.Read(recoveryKey); err != nil {
		t.Fatal(err)
	}
	defer clear(recoveryKey)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM app_secrets WHERE name IN ('encryption_key_previous','encryption_key_previous_until')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.StageEncryptionKeyRotation(secretsPath, newEncryption, recoveryKey); err != nil {
		t.Fatal(err)
	}
	if err := RecoverSecretRotations(ctx, store, configPath, filepath.Join(directory, "security")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(secretsPath + ".new"); !os.IsNotExist(err) {
		t.Fatalf("staged secrets file remains after recovery: %v", err)
	}
	recoveredEncryption, err := config.ReadEncryptionKey(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(recoveredEncryption)
	if string(recoveredEncryption) != string(recoveryKey) {
		t.Fatal("startup recovery did not install staged encryption key")
	}
	if err := reader.QueryRow(`SELECT token_enc FROM api_tokens WHERE id='rotation-token'`).Scan(&rotatedCiphertext); err != nil {
		t.Fatal(err)
	}
	plain, err = decryptStoredValue(rotatedCiphertext, "api_tokens", "token_enc", recoveredEncryption)
	if err != nil || string(plain) != "own_rotation-test-token" {
		t.Fatalf("recovered owner token could not be read: plaintext=%q err=%v", plain, err)
	}
	clear(plain)
}

func TestSecretMaintenanceRotatesAndAuditsInstallationSecret(t *testing.T) {
	if err := logging.SetAuditMirror(nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logging.SetAuditMirror(nil) })
	directory := t.TempDir()
	databasePath := filepath.Join(directory, "server.db")
	configPath := filepath.Join(directory, "server.yml")
	configYAML := "server:\n  database:\n    driver: sqlite\n    url: " + databasePath + "\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0600); err != nil {
		t.Fatal(err)
	}
	encryptionKey := make([]byte, 32)
	if _, err := rand.Read(encryptionKey); err != nil {
		t.Fatal(err)
	}
	defer clear(encryptionKey)
	secretsPath := filepath.Join(directory, "secrets.yml")
	secretsYAML := "server:\n  security:\n    encryption_key: " + base64.StdEncoding.EncodeToString(encryptionKey) + "\n    encryption_key_version: 1\n"
	if err := os.WriteFile(secretsPath, []byte(secretsYAML), 0600); err != nil {
		t.Fatal(err)
	}
	dirs := paths.Directories{Config: directory, Database: directory, Logs: filepath.Join(directory, "logs")}
	store, err := database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	clear(before)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	rotate := func(name string) error {
		originalStdin := os.Stdin
		stdinReader, stdinWriter, err := os.Pipe()
		if err != nil {
			return err
		}
		os.Stdin = stdinReader
		_, writeErr := io.WriteString(stdinWriter, "ROTATE SECRET\n")
		closeErr := stdinWriter.Close()
		if writeErr != nil || closeErr != nil {
			os.Stdin = originalStdin
			_ = stdinReader.Close()
			return errors.Join(writeErr, closeErr)
		}
		runErr := runSecretMaintenance([]string{"rotate", name}, configPath, dirs)
		os.Stdin = originalStdin
		if err := stdinReader.Close(); runErr == nil {
			runErr = err
		}
		return runErr
	}
	if err := rotate("installation_secret"); err != nil {
		t.Fatal(err)
	}
	store, err = database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rejectUnretiredSecretRotation(context.Background(), store, "installation_secret"); err == nil {
		t.Fatal("rotation was allowed while the previous installation secret remained in grace")
	}
	if err := rejectUnretiredSecretRotation(context.Background(), store, "csrf_token_secret"); err != nil {
		t.Fatalf("unrotated CSRF secret was incorrectly blocked: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rotate("encryption_key"); err != nil {
		t.Fatal(err)
	}
	store, err = database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reader, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action IN ('security.installation_secret_rotated','security.encryption_key_rotated') AND success=1`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("manual secret rotation audit entries = %d, want 2", count)
	}
}

func TestPGPMaintenancePublishesAndExportsPublicKey(t *testing.T) {
	original := paths.GetDirectories()
	root := t.TempDir()
	dirs, err := paths.Configure(paths.Overrides{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Cache: filepath.Join(root, "cache"), Logs: filepath.Join(root, "logs"),
		Backup: filepath.Join(root, "backup"), Database: filepath.Join(root, "database"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = paths.Configure(paths.Overrides{Config: original.Config, Data: original.Data, Cache: original.Cache, Logs: original.Logs, Backup: original.Backup, PID: original.PID, Database: original.Database})
	})
	if err := os.MkdirAll(dirs.Config, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dirs.Config, "server.yml")
	databasePath := filepath.Join(dirs.Database, "server.db")
	configYAML := "server:\n  database:\n    driver: sqlite\n    url: " + databasePath + "\nweb:\n  security:\n    keyservers: []\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := securitypgp.New(filepath.Join(dirs.Config, "security"), secret)
	clear(secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Generate("Quotes Security", "security@example.test", time.Now()); err != nil {
		t.Fatal(err)
	}
	manager.Close()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runPGPMaintenance([]string{"publish"}, configPath, dirs.Database); err != nil {
		t.Fatal(err)
	}
	publicPath := filepath.Join(root, "public.asc")
	if err := runPGPMaintenance([]string{"export", "public", publicPath}, configPath, dirs.Database); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(publicPath); err != nil || info.Size() == 0 || info.Mode().Perm() != 0600 {
		t.Fatalf("exported PGP public key = %v, %v", info, err)
	}
}

func boolPointer(value bool) *bool { return &value }
