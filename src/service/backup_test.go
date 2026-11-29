package service

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/paths"
)

func configureBackupTestDirectories(t *testing.T) paths.Directories {
	t.Helper()
	original := paths.GetDirectories()
	root := t.TempDir()
	dirs, err := paths.Configure(paths.Overrides{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Cache: filepath.Join(root, "cache"), Logs: filepath.Join(root, "logs"), Backup: filepath.Join(root, "backup"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = paths.Configure(paths.Overrides{Config: original.Config, Data: original.Data, Cache: original.Cache, Logs: original.Logs, Backup: original.Backup, PID: original.PID})
	})
	for _, directory := range []string{dirs.Config, dirs.Data, dirs.Backup} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return dirs
}

func TestParseBackupLimitsAndByteSizes(t *testing.T) {
	limits, err := ParseBackupLimits(config.RestoreConfig{MaxArchiveSize: "12 MiB", MaxExpandedSize: "2G", MaxFileSize: "512kb", MaxFiles: 42, MaxRatio: 8})
	if err != nil {
		t.Fatal(err)
	}
	if limits.ArchiveBytes != 12<<20 || limits.ExpandedBytes != 2<<30 || limits.FileBytes != 512<<10 || limits.Files != 42 || limits.Ratio != 8 {
		t.Fatalf("parsed limits = %#v", limits)
	}
	for _, value := range []string{"not-a-size", "-1G", "999999999999999999999999T"} {
		if _, err := ParseBackupLimits(config.RestoreConfig{MaxArchiveSize: value}); err == nil {
			t.Errorf("invalid archive size %q accepted", value)
		}
	}
	if got, err := parseByteSize("1.5 MB"); err != nil || got != 1572864 {
		t.Errorf("fractional size = (%d, %v)", got, err)
	}
	if got, err := parseByteSize("0"); err != nil || got != 0 {
		t.Errorf("zero size = (%d, %v)", got, err)
	}
}

func TestBackupEncryptionRoundTripAndAuthentication(t *testing.T) {
	plaintext := []byte("backup payload")
	ciphertext, err := encryptBackup(plaintext, "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(ciphertext, []byte(backupEncryptionHeader)) {
		t.Fatalf("encrypted payload missing header: %q", ciphertext[:len(backupEncryptionHeader)])
	}
	decrypted, err := decryptBackup(ciphertext, "correct horse")
	if err != nil || !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("decrypted = %q, %v", decrypted, err)
	}
	if _, err := encryptBackup(plaintext, ""); err == nil {
		t.Fatal("empty password accepted")
	}
	if _, err := decryptBackup(ciphertext, ""); err == nil {
		t.Fatal("empty decryption password accepted")
	}
	if _, err := decryptBackup(ciphertext, "wrong password"); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err := decryptBackup([]byte("invalid"), "correct horse"); err == nil {
		t.Fatal("malformed encrypted payload accepted")
	}
	ciphertext[len(ciphertext)-1] ^= 0x01
	if _, err := decryptBackup(ciphertext, "correct horse"); err == nil {
		t.Fatal("tampered encrypted payload accepted")
	}
}

func TestCreateAndVerifyBackupsWithAndWithoutEncryption(t *testing.T) {
	dirs := configureBackupTestDirectories(t)
	serverConfig := filepath.Join(dirs.Config, "server.yml")
	if err := os.WriteFile(serverConfig, []byte("server:\n  port: '8080'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	secretsConfig := filepath.Join(dirs.Config, "secrets.yml")
	if err := os.WriteFile(secretsConfig, []byte("server:\n  token: example-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateBackupWithOptions("../outside", false, false, "test", BackupOptions{}); err == nil {
		t.Fatal("backup path traversal was accepted")
	}
	if _, err := CreateBackupWithOptions("", false, false, "test", BackupOptions{Compliance: true}); err == nil {
		t.Fatal("unencrypted compliance backup was accepted")
	}

	plainPath, err := CreateBackup("plain", false, false, "test-version")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := VerifyBackup(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.AppVersion != "test-version" || manifest.Encrypted || len(manifest.Files) != 2 {
		t.Fatalf("plain backup manifest = %#v", manifest)
	}
	info, err := os.Stat(plainPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("plain backup mode = %v, %v", info, err)
	}

	encryptedPath, err := CreateBackupWithOptions("encrypted", false, false, "test-version", BackupOptions{Password: "backup-passphrase"})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err = VerifyBackupWithPassword(encryptedPath, "backup-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Encrypted || manifest.EncryptionMethod != "AES-256-GCM" {
		t.Fatalf("encrypted backup manifest = %#v", manifest)
	}
	if _, err := VerifyBackupWithPassword(encryptedPath, "wrong-passphrase"); err == nil {
		t.Fatal("encrypted backup accepted a wrong password")
	}
	if err := RestoreBackupAuthorizedWithPassword(encryptedPath, false, "backup-passphrase"); err == nil {
		t.Fatal("unauthorized restore was accepted")
	}
	if err := os.Remove(serverConfig); err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString("yes\nyes\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdin = reader
	t.Cleanup(func() {
		os.Stdin = oldStdin
		_ = reader.Close()
	})
	if IsElevated() {
		if err := RestoreBackup(plainPath); err != nil {
			t.Fatalf("authorized plain restore failed: %v", err)
		}
	} else {
		if err := RestoreBackup(plainPath); err == nil {
			t.Fatal("unauthorized restore wrapper succeeded")
		}
	}
	if err := os.Remove(serverConfig); err != nil {
		t.Fatal(err)
	}
	if err := RestoreBackupAuthorizedWithPassword(encryptedPath, true, "backup-passphrase"); err != nil {
		t.Fatalf("authorized encrypted restore failed: %v", err)
	}
	restored, err := os.ReadFile(serverConfig)
	if err != nil || !bytes.Contains(restored, []byte("port: '8080'")) {
		t.Fatalf("restored configuration = %q, %v", restored, err)
	}
}

func TestBackupRetentionSelectsCalendarSnapshotsAndPrunesOldFiles(t *testing.T) {
	directory := t.TempDir()
	dates := []string{"2024-02-05_000000", "2024-02-04_000000", "2024-02-01_000000", "2024-01-01_000000"}
	backups := make([]backupCandidate, 0, len(dates))
	for _, value := range dates {
		date, err := time.ParseInLocation("2006-01-02_150405", value, time.UTC)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(directory, "quotes_backup_"+value+".tar.gz")
		if err := os.WriteFile(name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		backups = append(backups, backupCandidate{path: name, modified: date})
	}
	marked := map[string]bool{}
	markCalendarBackups(backups, marked, config.BackupRetentionConfig{KeepYearly: 1, KeepMonthly: 1, KeepWeekly: 1})
	if marked[backups[0].path] || !marked[backups[1].path] || !marked[backups[2].path] || !marked[backups[3].path] {
		t.Fatalf("calendar retention marks = %#v", marked)
	}
	keep := backups[0].path
	if err := pruneTimestampedBackups(directory, keep, config.BackupRetentionConfig{MaxBackups: 1, MaxTotalSize: "disabled"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || filepath.Join(directory, entries[0].Name()) != keep {
		t.Fatalf("retained files = %v, want only %s", entries, keep)
	}
	if got := backupDate(filepath.Join(directory, "quotes_backup_2024-03-01.tar.gz"), time.Time{}); got.Format("2006-01-02") != "2024-03-01" {
		t.Fatalf("backupDate() = %s", got)
	}
}
