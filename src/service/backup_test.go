package service

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/paths"
	"gopkg.in/yaml.v3"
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
	limits, err := ParseBackupLimits(config.RestoreConfig{MaxArchiveSize: "12 MiB", MaxExpandedSize: "2G", MaxFiles: 42, MaxPathLength: 256})
	if err != nil {
		t.Fatal(err)
	}
	if limits.ArchiveBytes != 12<<20 || limits.ExpandedBytes != 2<<30 || limits.FileBytes != 2<<30 || limits.Files != 42 || limits.PathLength != 256 {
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
	info, err := parseBackupEncryptionHeader(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if !backupPasswordMatches(info, "correct horse") || backupPasswordMatches(info, "wrong password") || backupPasswordMatches(info, "") {
		t.Fatal("backup password matching did not distinguish the configured password")
	}
	if _, err := decryptBackup([]byte("invalid"), "correct horse"); err == nil {
		t.Fatal("malformed encrypted payload accepted")
	}
	ciphertext[len(ciphertext)-1] ^= 0x01
	if _, err := decryptBackup(ciphertext, "correct horse"); err == nil {
		t.Fatal("tampered encrypted payload accepted")
	}
}

func TestBackupTargetSelectionAndMappingLookup(t *testing.T) {
	dirs := configureBackupTestDirectories(t)
	full := filepath.Join(dirs.Backup, "quotes_backup_2025-01-01_000000.tar.gz")
	daily := filepath.Join(dirs.Backup, "quotes-daily.tar.gz.enc")
	hourly := filepath.Join(dirs.Backup, "quotes-hourly.tar.gz")
	for _, path := range []string{full, daily, hourly} {
		if err := os.WriteFile(path, []byte("archive"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	targets, err := BackupTestTargets("")
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 3 || targets[0] != full || targets[1] != daily || targets[2] != hourly {
		t.Fatalf("default backup test targets = %v", targets)
	}
	if selected, err := BackupTestTargets("named-backup.tar.gz"); err != nil || len(selected) != 1 || selected[0] != "named-backup.tar.gz" {
		t.Fatalf("explicit backup test target = %v, %v", selected, err)
	}
	if selected, err := DefaultRestoreBackup(); err != nil || selected != full {
		t.Fatalf("default restore backup = %q, %v", selected, err)
	}
	total, available, err := DiskSpace(dirs.Backup)
	if err != nil || total <= 0 || available <= 0 {
		t.Fatalf("backup volume statistics = %d/%d, %v", total, available, err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  mode: production\n"), &document); err != nil {
		t.Fatal(err)
	}
	server := mappingValue(document.Content[0], "server")
	if mappingValue(server, "mode") == nil || mappingValue(server, "missing") != nil || mappingValue(nil, "mode") != nil {
		t.Fatal("YAML mapping lookup returned incorrect values")
	}
}

func TestHourlyBackupComplianceAndMissingBase(t *testing.T) {
	dirs := configureBackupTestDirectories(t)
	if _, err := CreateHourlyIncremental("test", BackupOptions{Compliance: true}); err == nil {
		t.Fatal("compliance hourly backup accepted an empty encryption password")
	}
	path, err := CreateHourlyIncremental("test", BackupOptions{})
	if err != nil || path != "" {
		t.Fatalf("hourly backup without a full base = %q, %v", path, err)
	}
	if _, err := TestBackup(filepath.Join(dirs.Backup, "missing.tar.gz"), "", BackupLimits{}); err == nil {
		t.Fatal("missing backup archive was accepted")
	}
	if err := ensureBackupDirectory(filepath.Join(dirs.Backup, "created")); err != nil {
		t.Fatalf("secure backup directory setup failed: %v", err)
	}
}

func TestBackupEncryptionHeaderCarriesIncrementalBase(t *testing.T) {
	ciphertext, err := encryptBackup([]byte("payload"), "correct horse", "quotes_backup_2025-01-01.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseBackupEncryptionHeader(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if info.base != "quotes_backup_2025-01-01.tar.gz" || len(info.header) != backupHeaderFixedSize+len(info.base) {
		t.Fatalf("parsed encrypted header = %#v", info)
	}
	for _, tc := range []struct {
		name   string
		offset int
		value  uint32
	}{
		{name: "excessive memory", offset: 21, value: 1048576},
		{name: "excessive iterations", offset: 25, value: 10},
		{name: "excessive parallelism", offset: 29, value: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			corrupt := append([]byte(nil), ciphertext...)
			binary.BigEndian.PutUint32(corrupt[tc.offset:tc.offset+4], tc.value)
			if _, err := parseBackupEncryptionHeader(corrupt); err == nil {
				t.Fatal("unsupported Argon2 parameters were accepted")
			}
		})
	}
}

func TestBackupDirectoryErrorIncludesContext(t *testing.T) {
	err := backupDirectoryError("/restricted/backups", os.ErrPermission)
	for _, expected := range []string{"/restricted/backups", "owner=", "mode=", "running_user=", "permission denied"} {
		if !strings.Contains(err.Error(), expected) {
			t.Errorf("backup directory error %q does not include %q", err, expected)
		}
	}
}

func TestDailyBackupCreatesCumulativeIncrementalFromPreviousFull(t *testing.T) {
	dirs := configureBackupTestDirectories(t)
	serverConfig := filepath.Join(dirs.Config, "server.yml")
	dropInDir := filepath.Join(dirs.Config, "server.d")
	if err := os.MkdirAll(dropInDir, 0700); err != nil {
		t.Fatal(err)
	}
	removedDropIn := filepath.Join(dropInDir, "removed.yml")
	if err := os.WriteFile(removedDropIn, []byte("server:\n  debug: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serverConfig, []byte("server:\n  mode: first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	options := BackupOptions{Retention: config.BackupRetentionConfig{MaxBackups: 1, MaxTotalSize: "0"}, Limits: defaultBackupLimits(), DiskThreshold: 100}
	first, err := CreateDailyBackupSet("test-version", options)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(serverConfig, []byte("server:\n  mode: second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(removedDropIn); err != nil {
		t.Fatal(err)
	}
	second, err := CreateDailyBackupSet("test-version", options)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("daily full backup overwrote an existing full archive")
	}
	daily := filepath.Join(dirs.Backup, "quotes-daily.tar.gz")
	manifest, err := VerifyBackup(daily)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Type != "incremental" || manifest.BaseBackup != filepath.Base(first) || len(manifest.Files) != 1 || manifest.Files[0].Path != "server.yml" {
		t.Fatalf("daily incremental manifest = %#v", manifest)
	}
	if len(manifest.Deleted) != 1 || manifest.Deleted[0] != "server.d/removed.yml" {
		t.Fatalf("daily incremental deletions = %#v", manifest.Deleted)
	}
	if err := os.WriteFile(removedDropIn, []byte("server:\n  debug: stale\n"), 0600); err != nil {
		t.Fatal(err)
	}
	oldStdin := os.Stdin
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString("yes\n"); err != nil {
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
	if err := RestoreBackupAuthorizedWithPasswordAndLimits(daily, true, "", defaultBackupLimits()); err != nil {
		t.Fatalf("restore daily incremental: %v", err)
	}
	restored, err := os.ReadFile(serverConfig)
	if err != nil || !bytes.Contains(restored, []byte("mode: second")) {
		t.Fatalf("restored configuration = %q, %v", restored, err)
	}
	if _, err := os.Stat(removedDropIn); !os.IsNotExist(err) {
		t.Fatalf("deleted drop-in still exists after incremental restore: %v", err)
	}
}

func TestCleanupFailedBackupFilesPreservesValidArchives(t *testing.T) {
	directory := t.TempDir()
	valid := filepath.Join(directory, "quotes_backup_2026-01-01.tar.gz")
	partial := filepath.Join(directory, ".quotes-backup-abcd.tmp")
	for _, path := range []string{valid, partial} {
		if err := os.WriteFile(path, []byte("contents"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cleanupFailedBackupFiles(directory); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(valid); err != nil {
		t.Fatalf("valid backup was removed: %v", err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial backup remains, stat error = %v", err)
	}
}

func TestCollectBackupFilesIncludesSecurityKeyState(t *testing.T) {
	dirs := configureBackupTestDirectories(t)
	securityDir := filepath.Join(dirs.Config, "security")
	if err := os.MkdirAll(securityDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(securityDir, "keyservers.state"), []byte("state"), 0600); err != nil {
		t.Fatal(err)
	}
	files, err := collectBackupFiles(dirs, false, false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, filename := range files {
		if filename == "security/keyservers.state" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("backup files omit PGP keyserver state: %v", files)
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

func TestBackupSizeCapAcceptsDocumentedSizeUnits(t *testing.T) {
	directory := t.TempDir()
	for _, test := range []struct {
		value string
		want  int64
	}{
		{value: "1.5 MB", want: 1572864},
		{value: "2 GiB", want: 2 << 30},
		{value: "4096", want: 4096},
	} {
		got, err := parseBackupSizeCap(test.value, directory)
		if err != nil || got != test.want {
			t.Errorf("parseBackupSizeCap(%q) = %d, %v; want %d", test.value, got, err, test.want)
		}
	}
}
