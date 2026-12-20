package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"context"
	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
	"github.com/apimgr/quotes/src/paths"
)

const (
	maxBackupArchiveBytes  = 20 << 30
	maxBackupExpandedBytes = 50 << 30
	maxBackupFileBytes     = 50 << 30
	maxBackupFiles         = 1000000
	maxBackupPathLength    = 4096
)

type backupFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	MTime  int64  `json:"mtime"`
	SHA256 string `json:"sha256"`
}

type backupManifest struct {
	Version          string       `json:"version"`
	CreatedAt        string       `json:"created_at"`
	CreatedBy        string       `json:"created_by"`
	AppVersion       string       `json:"app_version"`
	Contents         []string     `json:"contents"`
	Encrypted        bool         `json:"encrypted"`
	EncryptionMethod string       `json:"encryption_method,omitempty"`
	Type             string       `json:"type"`
	SnapshotAt       string       `json:"snapshot_at"`
	BaseBackup       string       `json:"base_backup,omitempty"`
	BaseSHA256       string       `json:"base_sha256,omitempty"`
	Deleted          []string     `json:"deleted,omitempty"`
	Files            []backupFile `json:"files"`
	SHA256           string       `json:"sha256"`
}

type BackupOptions struct {
	Password      string
	Retention     config.BackupRetentionConfig
	Limits        BackupLimits
	Compliance    bool
	ExternalTLS   map[string]string
	Type          string
	SnapshotAt    string
	BaseBackup    string
	BaseSHA256    string
	Deleted       []string
	Files         []string
	SourceFiles   map[string]string
	SkipRetention bool
	Audit         func(event string, severity string, details map[string]any, result string) error
	DiskThreshold int
}

func emitBackupAudit(options BackupOptions, event, severity string, details map[string]any, result string) {
	if options.Audit == nil {
		return
	}
	if err := options.Audit(event, severity, details, result); err != nil {
		log.Printf("WARN backup audit event could not be recorded: %s", event)
	}
}

func ensureBackupDirectory(directory string) error {
	mode := os.FileMode(0700)
	if current, err := user.Current(); err == nil && current.Username == "root" {
		mode = 0755
	}
	if err := os.MkdirAll(directory, mode); err != nil {
		return backupDirectoryError(directory, err)
	}
	if err := os.Chmod(directory, mode); err != nil {
		return backupDirectoryError(directory, err)
	}
	probe, err := os.CreateTemp(directory, ".backup-write-probe-*")
	if err != nil {
		return backupDirectoryError(directory, err)
	}
	probePath := probe.Name()
	if _, err = probe.Write([]byte("probe")); err == nil {
		err = probe.Sync()
	}
	closeErr := probe.Close()
	removeErr := os.Remove(probePath)
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = removeErr
	}
	if err != nil {
		return backupDirectoryError(directory, err)
	}
	return nil
}

func backupDirectoryError(directory string, cause error) error {
	owner, mode := "unknown", "unknown"
	runningUser := "unknown"
	if info, err := os.Stat(directory); err == nil {
		mode = info.Mode().Perm().String()
		owner = directoryOwnerName(info)
	}
	if current, err := user.Current(); err == nil {
		runningUser = current.Username
	}
	return fmt.Errorf("backup.failed: backup directory %s owner=%s mode=%s running_user=%s: %w", directory, owner, mode, runningUser, cause)
}

func cleanupFailedBackupFiles(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("read backup directory %s: %w", directory, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !(strings.HasSuffix(name, ".partial") || strings.HasSuffix(name, ".unverified") || strings.HasPrefix(name, ".backup-tmp-") || (strings.HasPrefix(name, ".quotes-backup-") && strings.HasSuffix(name, ".tmp"))) {
			continue
		}
		if err := os.Remove(filepath.Join(directory, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove failed backup leftover %s: %w", name, err)
		}
	}
	return nil
}

type BackupLimits struct {
	ArchiveBytes, ExpandedBytes, FileBytes int64
	Files, Ratio, PathLength               int
}

// DiskSpace returns total and currently available bytes for the filesystem at path.
func DiskSpace(path string) (int64, int64, error) { return volumeStats(path) }

func ParseBackupLimits(restore config.RestoreConfig) (BackupLimits, error) {
	limits := defaultBackupLimits()
	for _, item := range []struct {
		value  string
		target *int64
	}{{restore.MaxArchiveSize, &limits.ArchiveBytes}, {restore.MaxExpandedSize, &limits.ExpandedBytes}} {
		value, target := item.value, item.target
		if strings.TrimSpace(value) == "" {
			continue
		}
		parsed, err := parseByteSize(value)
		if err != nil || parsed <= 0 {
			return BackupLimits{}, fmt.Errorf("invalid restore size limit %q", value)
		}
		*target = parsed
	}
	if restore.MaxFiles > 0 {
		limits.Files = restore.MaxFiles
	}
	if restore.MaxPathLength > 0 {
		limits.PathLength = restore.MaxPathLength
	}
	limits.FileBytes = limits.ExpandedBytes
	return limits, nil
}

func parseByteSize(value string) (int64, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	units := map[string]float64{"b": 1, "k": 1 << 10, "kb": 1 << 10, "kib": 1 << 10, "m": 1 << 20, "mb": 1 << 20, "mib": 1 << 20, "g": 1 << 30, "gb": 1 << 30, "gib": 1 << 30, "t": 1 << 40, "tb": 1 << 40, "tib": 1 << 40}
	multiplier := float64(1)
	for _, suffix := range []string{"kib", "mib", "gib", "tib", "kb", "mb", "gb", "tb", "b", "k", "m", "g", "t"} {
		if strings.HasSuffix(value, suffix) {
			multiplier = units[suffix]
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix))
			break
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	if err != nil || amount < 0 || amount*multiplier > float64(^uint64(0)>>1) {
		return 0, fmt.Errorf("invalid size %q", value)
	}
	return int64(amount * multiplier), nil
}

func defaultBackupLimits() BackupLimits {
	return BackupLimits{ArchiveBytes: maxBackupArchiveBytes, ExpandedBytes: maxBackupExpandedBytes, FileBytes: maxBackupFileBytes, Files: maxBackupFiles, PathLength: maxBackupPathLength}
}

type backupCandidate struct {
	path     string
	modified time.Time
}

// CreateBackup builds a verified tar.gz backup containing operator configuration and selected runtime data.
func CreateBackup(filename string, includeSSL, includeData bool, appVersion string) (string, error) {
	return CreateBackupWithOptions(filename, includeSSL, includeData, appVersion, BackupOptions{})
}

func backupMetadata(options BackupOptions, snapshotAt time.Time) backupManifest {
	metadata := backupManifest{Type: options.Type, SnapshotAt: options.SnapshotAt, BaseBackup: options.BaseBackup, BaseSHA256: options.BaseSHA256, Deleted: append([]string(nil), options.Deleted...)}
	if metadata.Type == "" {
		metadata.Type = "full"
	}
	if metadata.SnapshotAt == "" {
		metadata.SnapshotAt = snapshotAt.UTC().Format(time.RFC3339)
	}
	return metadata
}

func newestFullBackup(directory string) (string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	candidates := make([]backupCandidate, 0)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "quotes_backup_") || (!strings.HasSuffix(name, ".tar.gz") && !strings.HasSuffix(name, ".tar.gz.enc")) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, backupCandidate{path: filepath.Join(directory, name), modified: info.ModTime()})
	}
	sort.Slice(candidates, func(i, j int) bool {
		left := backupDate(candidates[i].path, candidates[i].modified)
		right := backupDate(candidates[j].path, candidates[j].modified)
		if left.Equal(right) {
			return candidates[i].modified.After(candidates[j].modified)
		}
		return left.After(right)
	})
	if len(candidates) == 0 {
		return "", nil
	}
	return candidates[0].path, nil
}

func fullManifestForIncremental(filename, password string, limits BackupLimits) (*backupManifest, bool, error) {
	if filename == "" {
		return nil, false, nil
	}
	if strings.HasSuffix(strings.ToLower(filename), ".enc") {
		data, err := os.ReadFile(filename)
		if err != nil {
			return nil, false, err
		}
		info, err := parseBackupEncryptionHeader(data)
		if err != nil {
			return nil, false, fmt.Errorf("corrupt backup base header: %w", err)
		}
		if !backupPasswordMatches(info, password) {
			return nil, false, nil
		}
	} else if password != "" {
		return nil, false, nil
	}
	manifest, err := VerifyBackupWithPasswordAndLimits(filename, password, limits)
	if err != nil {
		return nil, false, err
	}
	if manifest.Type != "full" {
		return nil, false, fmt.Errorf("backup base is not a full archive")
	}
	return manifest, true, nil
}

func incrementalFileSet(current, base []backupFile) ([]string, []string) {
	previous := make(map[string]backupFile, len(base))
	for _, item := range base {
		previous[item.Path] = item
	}
	changed := make([]string, 0)
	for _, item := range current {
		old, exists := previous[item.Path]
		if !exists || old.Size != item.Size || old.MTime != item.MTime || old.SHA256 != item.SHA256 {
			changed = append(changed, item.Path)
		}
		delete(previous, item.Path)
	}
	deleted := make([]string, 0, len(previous))
	for name := range previous {
		deleted = append(deleted, name)
	}
	sort.Strings(changed)
	sort.Strings(deleted)
	return changed, deleted
}

// CreateDailyBackupSet creates the previous-full delta first and today's full from one captured snapshot.
func CreateDailyBackupSet(appVersion string, options BackupOptions) (created string, err error) {
	defer func() {
		if err != nil {
			emitBackupAudit(options, "backup.failed", "error", map[string]any{"task": "backup_daily", "error": err.Error()}, "failure")
		}
	}()
	dirs := paths.GetDirectories()
	if err := ensureBackupDirectory(dirs.Backup); err != nil {
		return "", err
	}
	if err := cleanupFailedBackupFiles(dirs.Backup); err != nil {
		return "", err
	}
	threshold := options.DiskThreshold
	if threshold < 1 || threshold > 100 {
		threshold = 90
	}
	total, available, err := volumeStats(dirs.Backup)
	if err != nil {
		return "", fmt.Errorf("check backup disk space at %s: %w", dirs.Backup, err)
	}
	usedPercent := 0
	if total > 0 {
		usedPercent = int((total - available) * 100 / total)
	}
	basePath, err := newestFullBackup(dirs.Backup)
	if err != nil {
		return "", err
	}
	var required int64
	if basePath != "" {
		if info, statErr := os.Stat(basePath); statErr == nil {
			required = info.Size() * 2
		}
	}
	if (required > 0 && available < required) || usedPercent > threshold {
		emitBackupAudit(options, "backup.skipped_disk_full", "error", map[string]any{"free_bytes": available, "disk_usage_percent": usedPercent, "threshold_percent": threshold}, "failure")
		return "", fmt.Errorf("backup skipped: insufficient disk space at %s (free=%d bytes, usage=%d%%, threshold=%d%%)", dirs.Backup, available, usedPercent, threshold)
	}
	if options.Compliance && options.Password == "" {
		return "", fmt.Errorf("backup encryption is required by compliance settings; set server.backup.encryption_password in secrets.yml")
	}
	if options.Password == "" {
		fmt.Fprintln(os.Stderr, serviceText("backup_unencrypted_warning"))
	}
	snapshotAt := time.Now().UTC()
	files, overrides, cleanup, err := captureBackupSources(false, false, options.ExternalTLS)
	if err != nil {
		return "", err
	}
	defer cleanup()
	currentFiles, err := snapshotManifest(files, overrides)
	if err != nil {
		return "", err
	}
	basePath, err = newestFullBackup(dirs.Backup)
	if err != nil {
		return "", err
	}
	if basePath != "" {
		base, usable, baseErr := fullManifestForIncremental(basePath, options.Password, options.Limits)
		if baseErr != nil {
			fmt.Fprintf(os.Stderr, "WARN backup base %s is corrupt; daily incremental skipped: %v\n", filepath.Base(basePath), baseErr)
		} else if !usable {
			fmt.Fprintln(os.Stderr, "INFO backup password or encryption mode changed; daily incremental skipped")
		} else {
			changed, deleted := incrementalFileSet(currentFiles, base.Files)
			incrementalName := "quotes-daily.tar.gz"
			if options.Password != "" {
				incrementalName += ".enc"
			}
			incrementalOptions := options
			incrementalOptions.Type = "incremental"
			incrementalOptions.SnapshotAt = snapshotAt.Format(time.RFC3339)
			incrementalOptions.BaseBackup = filepath.Base(basePath)
			incrementalOptions.BaseSHA256 = base.SHA256
			incrementalOptions.Deleted = deleted
			incrementalOptions.Files = changed
			incrementalOptions.SourceFiles = overrides
			incrementalOptions.SkipRetention = true
			incrementalPath, err := CreateBackupWithOptions(incrementalName, false, false, appVersion, incrementalOptions)
			if err != nil {
				return "", fmt.Errorf("create daily incremental: %w", err)
			}
			if info, statErr := os.Stat(incrementalPath); statErr == nil {
				emitBackupAudit(options, "backup.daily_updated", "info", map[string]any{"filename": filepath.Base(incrementalPath), "size": info.Size(), "changes_since_base": len(changed)}, "success")
			}
		}
	}
	fullName := "quotes_backup_" + snapshotAt.Format("2006-01-02") + ".tar.gz"
	if options.Password != "" {
		fullName += ".enc"
	}
	if _, err := os.Lstat(filepath.Join(dirs.Backup, fullName)); err == nil {
		fullName = "quotes_backup_" + snapshotAt.Format("2006-01-02_150405") + ".tar.gz"
		if options.Password != "" {
			fullName += ".enc"
		}
	}
	fullOptions := options
	fullOptions.Type = "full"
	fullOptions.SnapshotAt = snapshotAt.Format(time.RFC3339)
	fullOptions.Files = files
	fullOptions.SourceFiles = overrides
	fullOptions.SkipRetention = true
	created, err = CreateBackupWithOptions(fullName, false, false, appVersion, fullOptions)
	if err != nil {
		return "", err
	}
	if err := pruneTimestampedBackups(dirs.Backup, created, options.Retention, options.Audit); err != nil {
		return created, fmt.Errorf("backup created but retention cleanup failed: %w", err)
	}
	return created, nil
}

// CreateHourlyIncremental creates a cumulative delta from the newest full snapshot.
func CreateHourlyIncremental(appVersion string, options BackupOptions) (string, error) {
	var runErr error
	defer func() {
		if runErr != nil {
			emitBackupAudit(options, "backup.failed", "error", map[string]any{"task": "backup_hourly", "error": runErr.Error()}, "failure")
		}
	}()
	dirs := paths.GetDirectories()
	if options.Compliance && options.Password == "" {
		return "", fmt.Errorf("backup encryption is required by compliance settings; set server.backup.encryption_password in secrets.yml")
	}
	basePath, err := newestFullBackup(dirs.Backup)
	runErr = err
	if err != nil || basePath == "" {
		return "", err
	}
	base, usable, err := fullManifestForIncremental(basePath, options.Password, options.Limits)
	if err != nil || !usable {
		if err != nil {
			fmt.Fprintf(os.Stderr, "WARN backup base %s cannot be used; hourly incremental skipped: %v\n", filepath.Base(basePath), err)
		}
		return "", nil
	}
	snapshotAt := time.Now().UTC()
	files, overrides, cleanup, err := captureBackupSources(false, false, options.ExternalTLS)
	runErr = err
	if err != nil {
		return "", err
	}
	defer cleanup()
	current, err := snapshotManifest(files, overrides)
	runErr = err
	if err != nil {
		return "", err
	}
	changed, deleted := incrementalFileSet(current, base.Files)
	name := "quotes-hourly.tar.gz"
	if options.Password != "" {
		name += ".enc"
	}
	options.Type = "incremental"
	options.SnapshotAt = snapshotAt.Format(time.RFC3339)
	options.BaseBackup = filepath.Base(basePath)
	options.BaseSHA256 = base.SHA256
	options.Deleted = deleted
	options.Files = changed
	options.SourceFiles = overrides
	options.SkipRetention = true
	path, err := CreateBackupWithOptions(name, false, false, appVersion, options)
	runErr = err
	return path, err
}

// BackupTestTargets returns the newest full and the active rolling incrementals when no file is named.
func BackupTestTargets(filename string) ([]string, error) {
	if filename != "" {
		return []string{filename}, nil
	}
	directory := paths.GetDirectories().Backup
	full, err := newestFullBackup(directory)
	if err != nil {
		return nil, err
	}
	targets := make([]string, 0, 3)
	if full != "" {
		targets = append(targets, full)
	}
	for _, stem := range []string{"quotes-daily.tar.gz", "quotes-hourly.tar.gz"} {
		for _, suffix := range []string{".enc", ""} {
			candidate := filepath.Join(directory, stem+suffix)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				targets = append(targets, candidate)
				break
			} else if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	return targets, nil
}

// DefaultRestoreBackup selects the newest full by its UTC filename date and modification-time tie-break.
func DefaultRestoreBackup() (string, error) {
	return newestFullBackup(paths.GetDirectories().Backup)
}

// TestBackup verifies one archive and any full base required by an incremental.
func TestBackup(filename, password string, limits BackupLimits) (*backupManifest, error) {
	return VerifyBackupWithPasswordAndLimits(filename, password, limits)
}

func CreateBackupWithOptions(filename string, includeSSL, includeData bool, appVersion string, options BackupOptions) (string, error) {
	dirs := paths.GetDirectories()
	if err := os.MkdirAll(dirs.Backup, 0700); err != nil {
		return "", fmt.Errorf("create backup directory: %w", err)
	}
	if options.Retention.MaxBackups <= 0 {
		options.Retention.MaxBackups = 1
	}
	if options.Limits.ArchiveBytes <= 0 {
		options.Limits = defaultBackupLimits()
	}
	if options.Compliance && options.Password == "" {
		return "", fmt.Errorf("backup encryption is required by compliance settings; set server.backup.encryption_password in secrets.yml")
	}
	if options.Password == "" {
		fmt.Fprintln(os.Stderr, serviceText("backup_unencrypted_warning"))
	}
	extension := ".tar.gz"
	if options.Password != "" {
		extension = ".tar.gz.enc"
	}
	if filename == "" {
		filename = fmt.Sprintf("quotes_backup_%s%s", time.Now().UTC().Format("2006-01-02_150405"), extension)
	}
	requestedPath := filepath.IsAbs(filename)
	if !requestedPath && (filepath.Base(filename) != filename || strings.ContainsAny(filename, `/\\`) || strings.HasPrefix(filename, ".")) {
		return "", fmt.Errorf("backup filename must be a simple file name or absolute path")
	}
	if strings.HasSuffix(strings.ToLower(filename), ".enc") && options.Password == "" {
		return "", fmt.Errorf("backup filename requests encryption but server.backup.encryption_password is not configured")
	}
	if options.Password != "" {
		filename = strings.TrimSuffix(strings.TrimSuffix(filename, ".enc"), ".tar.gz") + ".tar.gz.enc"
	} else if !strings.HasSuffix(strings.ToLower(filename), ".tar.gz") {
		filename += ".tar.gz"
	}
	outputPath := filepath.Join(dirs.Backup, filename)
	if requestedPath {
		outputPath = filepath.Clean(filename)
	}
	if options.Password != "" {
		if !strings.HasSuffix(strings.ToLower(outputPath), ".tar.gz.enc") {
			outputPath = strings.TrimSuffix(outputPath, ".tar.gz") + ".tar.gz.enc"
		}
	} else if !strings.HasSuffix(strings.ToLower(outputPath), ".tar.gz") {
		outputPath += ".tar.gz"
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0700); err != nil {
		return "", fmt.Errorf("create backup destination directory: %w", err)
	}
	if info, err := os.Lstat(filepath.Dir(outputPath)); err != nil {
		return "", fmt.Errorf("check backup destination directory: %w", err)
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("backup destination parent must be a real directory")
	}
	if _, err := os.Lstat(outputPath); err == nil && options.Type != "incremental" {
		return "", fmt.Errorf("backup already exists: %s", filename)
	} else if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("check backup path: %w", err)
	}
	snapshotAt := time.Now().UTC()
	files := append([]string{}, options.Files...)
	sourceOverrides := make(map[string]string, len(options.SourceFiles)+4)
	for name, source := range options.SourceFiles {
		sourceOverrides[name] = source
	}
	if options.Files == nil {
		collected, err := collectBackupFiles(dirs, includeSSL, includeData)
		if err != nil {
			return "", err
		}
		files = collected
		if err := addExternalTLSFiles(dirs, options.ExternalTLS, &files, sourceOverrides); err != nil {
			return "", err
		}
	}
	if len(files) == 0 && options.Type != "incremental" {
		return "", fmt.Errorf("there is no application data to back up")
	}
	databasePath := filepath.Join(dirs.Database, "server.db")
	if _, provided := sourceOverrides["server.db"]; !provided {
		if info, statErr := os.Stat(databasePath); statErr == nil && info.Mode().IsRegular() {
			snapshotDir, err := backupTempDir()
			if err != nil {
				return "", err
			}
			defer func() { _ = os.RemoveAll(snapshotDir) }()
			snapshotPath := filepath.Join(snapshotDir, "server.db")
			db, err := database.OpenSQLite(databasePath, database.Pool{})
			if err != nil {
				return "", fmt.Errorf("open database for backup snapshot: %w", err)
			}
			snapshotErr := db.Snapshot(context.Background(), snapshotPath)
			closeErr := db.Close()
			if snapshotErr != nil {
				return "", snapshotErr
			}
			if closeErr != nil {
				return "", fmt.Errorf("close backup database: %w", closeErr)
			}
			sourceOverrides["server.db"] = snapshotPath
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return "", fmt.Errorf("inspect database for backup: %w", statErr)
		}
	}
	tempPattern := ".quotes-backup-*.tmp"
	if options.Password != "" {
		tempPattern += ".enc"
	}
	tmp, err := os.CreateTemp(filepath.Dir(outputPath), tempPattern)
	if err != nil {
		return "", fmt.Errorf("create temporary backup: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Chmod(0600)
	defer func() { _ = os.Remove(tmpPath) }()
	if options.Password != "" {
		var archive bytes.Buffer
		metadata := backupMetadata(options, snapshotAt)
		if err := writeBackupArchiveWithMetadata(&archive, files, appVersion, sourceOverrides, true, metadata); err != nil {
			_ = tmp.Close()
			return "", err
		}
		ciphertext, err := encryptBackup(archive.Bytes(), options.Password, options.BaseBackup)
		if err != nil {
			_ = tmp.Close()
			return "", err
		}
		if _, err := tmp.Write(ciphertext); err != nil {
			_ = tmp.Close()
			return "", fmt.Errorf("write encrypted backup: %w", err)
		}
	} else if err := writeBackupArchiveWithMetadata(tmp, files, appVersion, sourceOverrides, false, backupMetadata(options, snapshotAt)); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync backup: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close backup: %w", err)
	}
	if _, err := VerifyBackupWithPasswordAndLimits(tmpPath, options.Password, options.Limits); err != nil {
		emitBackupAudit(options, "backup.verification_failed", "error", map[string]any{"filename": filepath.Base(outputPath), "check": "verification"}, "failure")
		return "", fmt.Errorf("verify new backup: %w", err)
	}
	if options.Type == "incremental" {
		previous := fmt.Sprintf("%s.previous-%d", outputPath, time.Now().UnixNano())
		if _, statErr := os.Lstat(outputPath); statErr == nil {
			if err := os.Rename(outputPath, previous); err != nil {
				return "", fmt.Errorf("stage previous incremental: %w", err)
			}
		}
		if err := os.Rename(tmpPath, outputPath); err != nil {
			_ = os.Rename(previous, outputPath)
			return "", fmt.Errorf("publish incremental backup: %w", err)
		}
		_ = os.Remove(previous)
	} else if err := os.Rename(tmpPath, outputPath); err != nil {
		return "", fmt.Errorf("publish backup: %w", err)
	}
	if info, err := os.Stat(outputPath); err == nil {
		emitBackupAudit(options, "backup.created", "info", map[string]any{"filename": filepath.Base(outputPath), "size": info.Size(), "encrypted": options.Password != "", "verification_status": "passed"}, "success")
	}
	if !requestedPath && !options.SkipRetention && filepath.Dir(outputPath) == filepath.Clean(dirs.Backup) {
		if err := pruneTimestampedBackups(dirs.Backup, outputPath, options.Retention, options.Audit); err != nil {
			return outputPath, fmt.Errorf("backup created but retention cleanup failed: %w", err)
		}
	}
	return outputPath, nil
}

func pruneTimestampedBackups(directory, keep string, retention config.BackupRetentionConfig, audits ...func(string, string, map[string]any, string) error) error {
	var audit func(string, string, map[string]any, string) error
	if len(audits) > 0 {
		audit = audits[0]
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	backups := make([]backupCandidate, 0)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "quotes_backup_") || (!strings.HasSuffix(name, ".tar.gz") && !strings.HasSuffix(name, ".tar.gz.enc")) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		backups = append(backups, backupCandidate{path: filepath.Join(directory, name), modified: info.ModTime()})
	}
	sort.Slice(backups, func(i, j int) bool {
		left := backupDate(backups[i].path, backups[i].modified)
		right := backupDate(backups[j].path, backups[j].modified)
		return left.After(right)
	})
	protected, err := protectedIncrementalFiles(directory)
	if err != nil {
		return err
	}
	marked := make(map[string]bool, len(backups))
	markCalendarBackups(backups, marked, retention)
	remainingDaily := retention.MaxBackups
	if keep != "" && !marked[keep] {
		marked[keep] = true
		remainingDaily--
	}
	deleted := make([]string, 0)
	for _, backup := range backups {
		if marked[backup.path] || protected[filepath.Base(backup.path)] {
			continue
		}
		if remainingDaily > 0 {
			marked[backup.path] = true
			remainingDaily--
		}
	}
	for _, backup := range backups {
		if marked[backup.path] || protected[filepath.Base(backup.path)] {
			continue
		}
		if err := os.Remove(backup.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		deleted = append(deleted, filepath.Base(backup.path))
		emitBackupAudit(BackupOptions{Audit: audit}, "backup.deleted", "info", map[string]any{"filename": filepath.Base(backup.path), "reason": "retention"}, "success")
	}
	if len(deleted) > 0 {
		entries, readErr := os.ReadDir(directory)
		remaining := 0
		if readErr == nil {
			for _, entry := range entries {
				if isBackupArchiveName(entry.Name()) && !entry.IsDir() {
					remaining++
				}
			}
		}
		emitBackupAudit(BackupOptions{Audit: audit}, "backup.retention_cleanup", "info", map[string]any{"deleted_files": deleted, "reason": "retention", "remaining_count": remaining}, "success")
	}
	return enforceBackupSizeCap(directory, retention.MaxTotalSize, protected, audit)
}

func markCalendarBackups(backups []backupCandidate, marked map[string]bool, retention config.BackupRetentionConfig) {
	seenYear, seenMonth, seenWeek := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, backup := range backups {
		date := backupDate(backup.path, backup.modified)
		switch {
		case date.Month() == time.January && date.Day() == 1:
			period := fmt.Sprint(date.Year())
			if !seenYear[period] && len(seenYear) < retention.KeepYearly {
				marked[backup.path] = true
			}
			seenYear[period] = true
		case date.Day() == 1:
			period := date.Format("2006-01")
			if !seenMonth[period] && len(seenMonth) < retention.KeepMonthly {
				marked[backup.path] = true
			}
			seenMonth[period] = true
		case date.Weekday() == time.Sunday:
			year, week := date.ISOWeek()
			period := fmt.Sprintf("%d-%02d", year, week)
			if !seenWeek[period] && len(seenWeek) < retention.KeepWeekly {
				marked[backup.path] = true
			}
			seenWeek[period] = true
		}
	}
}

func backupDate(filename string, modified time.Time) time.Time {
	name := filepath.Base(filename)
	name = strings.TrimSuffix(strings.TrimSuffix(name, ".enc"), ".tar.gz")
	name = strings.TrimPrefix(name, "quotes_backup_")
	for _, layout := range []string{"2006-01-02_150405", "2006-01-02"} {
		if value, err := time.ParseInLocation(layout, name, time.UTC); err == nil {
			return value
		}
	}
	return modified.UTC()
}

func enforceBackupSizeCap(directory, configured string, protected map[string]bool, audits ...func(string, string, map[string]any, string) error) error {
	var audit func(string, string, map[string]any, string) error
	if len(audits) > 0 {
		audit = audits[0]
	}
	limit, err := parseBackupSizeCap(configured, directory)
	if err != nil {
		return err
	}
	if limit <= 0 {
		return nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	type sizedBackup struct {
		path     string
		size     int64
		modified time.Time
	}
	backups := make([]sizedBackup, 0)
	var total int64
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !isBackupArchiveName(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		backups = append(backups, sizedBackup{filepath.Join(directory, name), info.Size(), info.ModTime()})
		total += info.Size()
	}
	sort.Slice(backups, func(i, j int) bool { return backups[i].modified.Before(backups[j].modified) })
	for _, backup := range backups {
		if total <= limit {
			break
		}
		if protected[filepath.Base(backup.path)] {
			continue
		}
		if err := os.Remove(backup.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		total -= backup.size
		emitBackupAudit(BackupOptions{Audit: audit}, "backup.deleted", "info", map[string]any{"filename": filepath.Base(backup.path), "reason": "size_cap"}, "success")
	}
	if total > limit {
		log.Printf("WARN backup.cap_exceeded_protected_restore_set: protected restore files total %d bytes, target %d bytes", total, limit)
		emitBackupAudit(BackupOptions{Audit: audit}, "backup.cap_exceeded_protected_restore_set", "warning", map[string]any{"protected_bytes": total, "target_bytes": limit}, "failure")
	}
	return nil
}

func isBackupArchiveName(name string) bool {
	return (strings.HasPrefix(name, "quotes_backup_") || name == "quotes-daily.tar.gz" || name == "quotes-daily.tar.gz.enc" || name == "quotes-hourly.tar.gz" || name == "quotes-hourly.tar.gz.enc") && (strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tar.gz.enc"))
}

func protectedIncrementalFiles(directory string) (map[string]bool, error) {
	protected := make(map[string]bool)
	for _, stem := range []string{"quotes-daily.tar.gz", "quotes-hourly.tar.gz"} {
		var filename string
		for _, suffix := range []string{".enc", ""} {
			candidate := filepath.Join(directory, stem+suffix)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				filename = candidate
				break
			} else if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
		}
		if filename == "" {
			continue
		}
		name := filepath.Base(filename)
		protected[name] = true
		base, err := backupBaseName(filename)
		if err != nil {
			continue
		}
		if base != "" {
			protected[base] = true
		}
	}
	return protected, nil
}

func backupBaseName(filename string) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	if strings.HasSuffix(strings.ToLower(filename), ".enc") {
		header := make([]byte, backupHeaderFixedSize)
		if _, err := io.ReadFull(file, header); err != nil {
			return "", err
		}
		baseLen := int(binary.BigEndian.Uint16(header[53:55]))
		if baseLen > 255 {
			return "", fmt.Errorf("invalid backup header base length")
		}
		name := make([]byte, baseLen)
		if _, err := io.ReadFull(file, name); err != nil {
			return "", err
		}
		parsed, err := parseBackupEncryptionHeader(append(header, name...))
		return parsed.base, err
	}
	gz, err := gzip.NewReader(file)
	if err != nil {
		return "", err
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err != nil {
			return "", err
		}
		if header.Name != "manifest.json" {
			continue
		}
		var manifest backupManifest
		if err := json.NewDecoder(io.LimitReader(reader, 1<<20)).Decode(&manifest); err != nil {
			return "", err
		}
		return manifest.BaseBackup, nil
	}
}

func parseBackupSizeCap(configured, directory string) (int64, error) {
	value := strings.TrimSpace(strings.ToLower(configured))
	if value == "" || value == "0" || value == "false" || value == "no" || value == "none" || value == "off" || value == "disable" || value == "disabled" {
		return 0, nil
	}
	if strings.HasSuffix(value, "%") {
		percentage, err := strconv.Atoi(strings.TrimSuffix(value, "%"))
		if err != nil || percentage < 1 || percentage > 100 {
			return 0, fmt.Errorf("invalid backup max_total_size %q", configured)
		}
		capacity, err := volumeCapacity(directory)
		if err != nil {
			return 0, err
		}
		return capacity * int64(percentage) / 100, nil
	}
	limit, err := parseByteSize(value)
	if err != nil {
		return 0, fmt.Errorf("invalid backup max_total_size %q", configured)
	}
	return limit, nil
}

func collectBackupFiles(dirs paths.Directories, includeSSL, includeData bool) ([]string, error) {
	files := make([]string, 0)
	addFile := func(source, archivePath string) error {
		info, err := os.Lstat(source)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("backup source contains a symbolic link: %s", archivePath)
		}
		if info.IsDir() {
			return filepath.Walk(source, func(fullPath string, childInfo os.FileInfo, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if childInfo.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("backup source contains a symbolic link: %s", archivePath)
				}
				if childInfo.IsDir() {
					return nil
				}
				relative, err := filepath.Rel(source, fullPath)
				if err != nil {
					return err
				}
				archiveRel := path.Join(filepath.ToSlash(archivePath), filepath.ToSlash(relative))
				files = append(files, archiveRel)
				return nil
			})
		}
		files = append(files, filepath.ToSlash(archivePath))
		return nil
	}

	for _, name := range []string{"server.yml", "secrets.yml", "server.d", "assets", "template", "security"} {
		if err := addFile(filepath.Join(dirs.Config, name), name); err != nil {
			return nil, fmt.Errorf("collect configuration backup: %w", err)
		}
	}
	if err := addFile(filepath.Join(dirs.Database, "server.db"), "server.db"); err != nil {
		return nil, fmt.Errorf("collect database backup: %w", err)
	}
	if includeSSL {
		if err := addFile(dirs.SSL, "ssl"); err != nil {
			return nil, fmt.Errorf("collect SSL backup: %w", err)
		}
	}
	if includeData {
		if err := addFile(dirs.Data, "data"); err != nil {
			return nil, fmt.Errorf("collect data backup: %w", err)
		}
		databaseRelative, relativeErr := filepath.Rel(dirs.Data, dirs.Database)
		databasePrefix := ""
		if relativeErr == nil && databaseRelative != ".." && !strings.HasPrefix(databaseRelative, ".."+string(filepath.Separator)) {
			databasePrefix = path.Join("data", filepath.ToSlash(databaseRelative))
		}
		filtered := files[:0]
		for _, name := range files {
			if databasePrefix != "" && (name == databasePrefix || strings.HasPrefix(name, databasePrefix+"/")) {
				continue
			}
			filtered = append(filtered, name)
		}
		files = filtered
	}
	sort.Strings(files)
	return files, nil
}

func addExternalTLSFiles(dirs paths.Directories, configured map[string]string, files *[]string, overrides map[string]string) error {
	for _, kind := range []string{"cert", "key"} {
		configuredPath := strings.TrimSpace(configured[kind])
		if configuredPath == "" {
			continue
		}
		if !filepath.IsAbs(configuredPath) {
			configuredPath = filepath.Join(dirs.Config, configuredPath)
		}
		resolved, err := filepath.Abs(configuredPath)
		if err != nil {
			return fmt.Errorf("resolve configured TLS %s path: %w", kind, err)
		}
		inside, err := filepath.Rel(dirs.SSL, resolved)
		if err == nil && inside != ".." && !strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
			continue
		}
		info, err := os.Lstat(resolved)
		if err != nil {
			return fmt.Errorf("configured TLS %s file %s: %w", kind, resolved, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("configured TLS %s path is not a regular file", kind)
		}
		archivePath := "ssl-external/" + kind + ".pem"
		*files = append(*files, archivePath)
		overrides[archivePath] = resolved
	}
	sort.Strings(*files)
	return nil
}

func rewriteExternalTLSConfig(staging string, manifest *backupManifest, dirs paths.Directories) error {
	values := map[string]string{}
	for _, item := range manifest.Files {
		switch item.Path {
		case "ssl-external/cert.pem":
			values["cert"] = "external-cert.pem"
		case "ssl-external/key.pem":
			values["key"] = "external-key.pem"
		}
	}
	if len(values) == 0 {
		return nil
	}
	stagedSSL := filepath.Join(staging, "ssl")
	for kind, filename := range values {
		oldPath := filepath.Join(stagedSSL, kind+".pem")
		if err := os.Rename(oldPath, filepath.Join(stagedSSL, filename)); err != nil {
			return fmt.Errorf("stage restored TLS %s: %w", kind, err)
		}
	}
	configPath := filepath.Join(staging, "config", "server.yml")
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read restored server configuration: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse restored server configuration: %w", err)
	}
	root := &document
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	serverNode := mappingValue(root, "server")
	if serverNode == nil || serverNode.Kind != yaml.MappingNode {
		return fmt.Errorf("restored configuration has no server mapping")
	}
	sslNode := mappingValue(serverNode, "ssl")
	if sslNode == nil {
		sslNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		serverNode.Content = append(serverNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "ssl"}, sslNode)
	}
	for kind, filename := range values {
		field := mappingValue(sslNode, kind)
		if field == nil {
			field = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str"}
			sslNode.Content = append(sslNode.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: kind}, field)
		}
		field.Value = filepath.Join(dirs.SSL, filename)
		field.Tag = "!!str"
	}
	updated, err := yaml.Marshal(&document)
	if err != nil {
		return err
	}
	if err := os.WriteFile(configPath, updated, 0600); err != nil {
		return fmt.Errorf("write restored TLS paths: %w", err)
	}
	return nil
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return nil
}

func writeBackupArchiveWithMetadata(output io.Writer, files []string, appVersion string, sourceOverrides map[string]string, encrypted bool, metadata backupManifest) error {
	now := time.Now().UTC()
	manifest := metadata
	manifest.Version = appVersion
	manifest.CreatedAt = now.Format(time.RFC3339)
	manifest.CreatedBy = "operator"
	manifest.AppVersion = appVersion
	manifest.Encrypted = encrypted
	if manifest.Type == "" {
		manifest.Type = "full"
	}
	if manifest.SnapshotAt == "" {
		manifest.SnapshotAt = manifest.CreatedAt
	}
	if encrypted {
		manifest.EncryptionMethod = "AES-256-GCM"
	}
	manifestFiles := make(map[string]backupFile, len(files))
	for _, name := range files {
		fullPath, err := backupSourcePath(name)
		if override := sourceOverrides[name]; override != "" {
			fullPath = override
			err = nil
		}
		if err != nil {
			return err
		}
		file, err := os.Open(fullPath)
		if err != nil {
			return fmt.Errorf("open backup source %s: %w", name, err)
		}
		content, readErr := io.ReadAll(io.LimitReader(file, maxBackupFileBytes+1))
		closeErr := file.Close()
		if readErr != nil {
			return fmt.Errorf("read backup source %s: %w", name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close backup source %s: %w", name, closeErr)
		}
		if int64(len(content)) > maxBackupFileBytes {
			return fmt.Errorf("backup source exceeds the maximum file size: %s", name)
		}
		digest := sha256.Sum256(content)
		info, err := os.Stat(fullPath)
		if err != nil {
			return fmt.Errorf("stat backup source %s: %w", name, err)
		}
		entry := backupFile{Path: name, Size: int64(len(content)), MTime: info.ModTime().Unix(), SHA256: hex.EncodeToString(digest[:])}
		manifest.Files = append(manifest.Files, entry)
		manifestFiles[name] = entry
		manifest.Contents = append(manifest.Contents, name)
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	manifest.SHA256 = backupManifestChecksum(manifest.Files)
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("encode backup manifest: %w", err)
	}
	gz := gzip.NewWriter(output)
	tarWriter := tar.NewWriter(gz)
	for _, name := range files {
		fullPath, err := backupSourcePath(name)
		if override := sourceOverrides[name]; override != "" {
			fullPath = override
			err = nil
		}
		if err != nil {
			return err
		}
		file, err := os.Open(fullPath)
		if err != nil {
			return fmt.Errorf("open backup source %s: %w", name, err)
		}
		content, readErr := io.ReadAll(io.LimitReader(file, maxBackupFileBytes+1))
		closeErr := file.Close()
		if readErr != nil {
			return fmt.Errorf("read backup source %s: %w", name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close backup source %s: %w", name, closeErr)
		}
		if int64(len(content)) > maxBackupFileBytes {
			return fmt.Errorf("backup source exceeds the maximum file size: %s", name)
		}
		expected := manifestFiles[name]
		digest := sha256.Sum256(content)
		if int64(len(content)) != expected.Size || hex.EncodeToString(digest[:]) != expected.SHA256 {
			return fmt.Errorf("backup source changed while creating archive: %s", name)
		}
		currentInfo, err := os.Stat(fullPath)
		if err != nil {
			return fmt.Errorf("stat backup source %s: %w", name, err)
		}
		if currentInfo.ModTime().Unix() != expected.MTime {
			return fmt.Errorf("backup source changed while creating archive: %s", name)
		}
		mode := int64(0644)
		if strings.Contains(name, "secrets.yml") || strings.HasSuffix(name, ".key") || strings.HasSuffix(name, ".pem") {
			mode = 0600
		}
		header := &tar.Header{Name: name, Mode: mode, Size: int64(len(content)), ModTime: time.Unix(expected.MTime, 0).UTC(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tarWriter.WriteHeader(header); err != nil {
			return fmt.Errorf("write backup header %s: %w", name, err)
		}
		if _, err := tarWriter.Write(content); err != nil {
			return fmt.Errorf("write backup file %s: %w", name, err)
		}
	}
	if err := tarWriter.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0600, Size: int64(len(manifestBytes)), ModTime: time.Now().UTC(), Typeflag: tar.TypeReg}); err != nil {
		return fmt.Errorf("write backup manifest header: %w", err)
	}
	if _, err := tarWriter.Write(manifestBytes); err != nil {
		return fmt.Errorf("write backup manifest: %w", err)
	}
	if err := tarWriter.Close(); err != nil {
		return fmt.Errorf("finish backup archive: %w", err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("compress backup archive: %w", err)
	}
	return nil
}

func backupManifestChecksum(files []backupFile) string {
	ordered := append([]backupFile(nil), files...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	hash := sha256.New()
	for _, item := range ordered {
		_, _ = fmt.Fprintf(hash, "%s  %s\n", item.SHA256, item.Path)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func captureBackupSources(includeSSL, includeData bool, externalTLS map[string]string) ([]string, map[string]string, func(), error) {
	dirs := paths.GetDirectories()
	files, err := collectBackupFiles(dirs, includeSSL, includeData)
	if err != nil {
		return nil, nil, func() {}, err
	}
	overrides := map[string]string{}
	if err := addExternalTLSFiles(dirs, externalTLS, &files, overrides); err != nil {
		return nil, nil, func() {}, err
	}
	databasePath := filepath.Join(dirs.Database, "server.db")
	if info, statErr := os.Stat(databasePath); statErr == nil && info.Mode().IsRegular() {
		temp, err := backupTempDir()
		if err != nil {
			return nil, nil, func() {}, err
		}
		db, err := database.OpenSQLite(databasePath, database.Pool{})
		if err != nil {
			_ = os.RemoveAll(temp)
			return nil, nil, func() {}, fmt.Errorf("open database for backup snapshot: %w", err)
		}
		snapshot := filepath.Join(temp, "server.db")
		snapshotErr := db.Snapshot(context.Background(), snapshot)
		closeErr := db.Close()
		if snapshotErr != nil {
			_ = os.RemoveAll(temp)
			return nil, nil, func() {}, snapshotErr
		}
		if closeErr != nil {
			_ = os.RemoveAll(temp)
			return nil, nil, func() {}, fmt.Errorf("close backup database: %w", closeErr)
		}
		overrides["server.db"] = snapshot
		return files, overrides, func() { _ = os.RemoveAll(temp) }, nil
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return nil, nil, func() {}, fmt.Errorf("inspect database for backup: %w", statErr)
	}
	return files, overrides, func() {}, nil
}

func snapshotManifest(files []string, overrides map[string]string) ([]backupFile, error) {
	entries := make([]backupFile, 0, len(files))
	for _, name := range files {
		fullPath, err := backupSourcePath(name)
		if override := overrides[name]; override != "" {
			fullPath, err = override, nil
		}
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(fullPath)
		if err != nil {
			return nil, fmt.Errorf("stat backup source %s: %w", name, err)
		}
		file, err := os.Open(fullPath)
		if err != nil {
			return nil, fmt.Errorf("open backup source %s: %w", name, err)
		}
		digest := sha256.New()
		size, copyErr := io.Copy(digest, io.LimitReader(file, maxBackupFileBytes+1))
		closeErr := file.Close()
		if copyErr != nil {
			return nil, fmt.Errorf("hash backup source %s: %w", name, copyErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close backup source %s: %w", name, closeErr)
		}
		if size > maxBackupFileBytes {
			return nil, fmt.Errorf("backup source exceeds the maximum file size: %s", name)
		}
		entries = append(entries, backupFile{Path: name, Size: size, MTime: info.ModTime().Unix(), SHA256: hex.EncodeToString(digest.Sum(nil))})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

func backupSourcePath(archivePath string) (string, error) {
	dirs := paths.GetDirectories()
	clean := path.Clean(archivePath)
	if clean != archivePath || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, '\\') {
		return "", fmt.Errorf("invalid backup path %q", archivePath)
	}
	if clean == "server.yml" || clean == "secrets.yml" || clean == "server.db" {
		root := dirs.Config
		name := clean
		if clean == "server.db" {
			root, name = dirs.Database, clean
		}
		return filepath.Join(root, name), nil
	}
	parts := strings.SplitN(clean, "/", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid backup path %q", archivePath)
	}
	var root string
	subpath := parts[1]
	switch parts[0] {
	case "server.d", "yaml.d", "assets", "template":
		root = dirs.Config
		subpath = clean
	case "data":
		root = dirs.Data
	case "ssl":
		root = dirs.SSL
	case "ssl-external":
		root = dirs.SSL
	default:
		return "", fmt.Errorf("unsupported backup path %q", archivePath)
	}
	resolved := filepath.Join(root, filepath.FromSlash(subpath))
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid backup path %q", archivePath)
	}
	return resolved, nil
}

// VerifyBackup validates the gzip stream, archive paths, expansion limits, manifest, and file checksums.
func VerifyBackup(filename string) (*backupManifest, error) {
	return VerifyBackupWithLimits(filename, defaultBackupLimits())
}

func VerifyBackupWithLimits(filename string, limits BackupLimits) (*backupManifest, error) {
	if limits.ArchiveBytes <= 0 {
		limits = defaultBackupLimits()
	}
	info, err := os.Stat(filename)
	if err != nil {
		return nil, err
	}
	if info.Size() <= 0 || info.Size() > limits.ArchiveBytes {
		return nil, fmt.Errorf("backup archive size is outside the allowed limit")
	}
	file, err := os.Open(filename)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	manifest, err := verifyBackupReader(file, info.Size(), limits)
	if err != nil {
		return nil, err
	}
	if manifest.Encrypted {
		return nil, fmt.Errorf("backup manifest says encrypted but archive is plaintext")
	}
	if err := verifyBackupExtraction(func() (io.ReadCloser, error) { return os.Open(filename) }, manifest); err != nil {
		return nil, err
	}
	if err := verifyBackupBase(filename, manifest, "", limits); err != nil {
		return nil, err
	}
	return manifest, nil
}

func VerifyBackupWithPassword(filename, password string) (*backupManifest, error) {
	return VerifyBackupWithPasswordAndLimits(filename, password, defaultBackupLimits())
}

func VerifyBackupWithPasswordAndLimits(filename, password string, limits BackupLimits) (*backupManifest, error) {
	if limits.ArchiveBytes <= 0 {
		limits = defaultBackupLimits()
	}
	if strings.HasSuffix(strings.ToLower(filename), ".enc") {
		info, err := os.Stat(filename)
		if err != nil {
			return nil, err
		}
		if info.Size() <= 0 || info.Size() > limits.ArchiveBytes {
			return nil, fmt.Errorf("encrypted backup size is outside the allowed limit")
		}
		ciphertext, err := os.ReadFile(filename)
		if err != nil {
			return nil, err
		}
		plaintext, err := decryptBackup(ciphertext, password)
		if err != nil {
			return nil, err
		}
		manifest, err := verifyBackupReader(bytes.NewReader(plaintext), int64(len(plaintext)), limits)
		if err != nil {
			return nil, err
		}
		if !manifest.Encrypted || manifest.EncryptionMethod != "AES-256-GCM" {
			return nil, fmt.Errorf("encrypted backup manifest is invalid")
		}
		header, err := parseBackupEncryptionHeader(ciphertext)
		if err != nil || header.base != manifest.BaseBackup || (manifest.Type == "full" && header.base != "") {
			return nil, fmt.Errorf("encrypted backup header does not match its manifest")
		}
		if err := verifyBackupExtraction(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(plaintext)), nil }, manifest); err != nil {
			return nil, err
		}
		if err := verifyBackupBase(filename, manifest, password, limits); err != nil {
			return nil, err
		}
		return manifest, nil
	}
	return VerifyBackupWithLimits(filename, limits)
}

func verifyBackupBase(filename string, manifest *backupManifest, password string, limits BackupLimits) error {
	if manifest.Type != "incremental" {
		return nil
	}
	basePath := filepath.Join(filepath.Dir(filename), manifest.BaseBackup)
	if _, err := os.Stat(basePath); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("ERR_BASE_MISSING: incremental base %s is missing", manifest.BaseBackup)
		}
		return err
	}
	baseManifest, err := VerifyBackupWithPasswordAndLimits(basePath, password, limits)
	if err != nil {
		return fmt.Errorf("ERR_BASE_CORRUPT: verify incremental base %s: %w", manifest.BaseBackup, err)
	}
	if baseManifest.Type != "full" || baseManifest.SHA256 != manifest.BaseSHA256 {
		return fmt.Errorf("ERR_BASE_CORRUPT: incremental base checksum does not match")
	}
	if err := validateCombinedExpansion(baseManifest, manifest, limits); err != nil {
		return err
	}
	return nil
}

func validateCombinedExpansion(base, incremental *backupManifest, limits BackupLimits) error {
	combined := make(map[string]backupFile, len(base.Files)+len(incremental.Files))
	for _, item := range base.Files {
		combined[item.Path] = item
	}
	for _, item := range incremental.Files {
		combined[item.Path] = item
	}
	for _, name := range incremental.Deleted {
		delete(combined, name)
	}
	if len(combined) > limits.Files {
		return fmt.Errorf("combined restore contains too many files")
	}
	var expanded int64
	for name, item := range combined {
		if limits.PathLength > 0 && len(name) > limits.PathLength {
			return fmt.Errorf("combined restore path exceeds the allowed length")
		}
		if item.Size > limits.FileBytes {
			return fmt.Errorf("combined restore file exceeds the allowed size: %s", name)
		}
		expanded += item.Size
		if expanded > limits.ExpandedBytes {
			return fmt.Errorf("combined restore expands beyond the allowed size")
		}
	}
	return nil
}

func mergeBackupManifests(base, incremental *backupManifest) *backupManifest {
	merged := *base
	files := make(map[string]backupFile, len(base.Files)+len(incremental.Files))
	for _, item := range base.Files {
		files[item.Path] = item
	}
	for _, item := range incremental.Files {
		files[item.Path] = item
	}
	for _, name := range incremental.Deleted {
		delete(files, name)
	}
	merged.Files = make([]backupFile, 0, len(files))
	merged.Contents = make([]string, 0, len(files))
	for _, item := range files {
		merged.Files = append(merged.Files, item)
		merged.Contents = append(merged.Contents, item.Path)
	}
	sort.Slice(merged.Files, func(i, j int) bool { return merged.Files[i].Path < merged.Files[j].Path })
	sort.Strings(merged.Contents)
	merged.SHA256 = backupManifestChecksum(merged.Files)
	return &merged
}

func verifyBackupReader(input io.Reader, compressedSize int64, limits BackupLimits) (*backupManifest, error) {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, fmt.Errorf("invalid gzip archive: %w", err)
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	manifest := (*backupManifest)(nil)
	seen := map[string]backupFile{}
	manifestSeen := false
	var expanded int64
	count := 0
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read backup archive: %w", err)
		}
		clean := path.Clean(header.Name)
		if clean != header.Name || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, '\\') {
			return nil, fmt.Errorf("unsafe backup archive path %q", header.Name)
		}
		if limits.PathLength > 0 && len(header.Name) > limits.PathLength {
			return nil, fmt.Errorf("backup path exceeds the allowed length")
		}
		if header.Typeflag == tar.TypeDir {
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != 0 {
			return nil, fmt.Errorf("unsupported archive entry type for %q", header.Name)
		}
		if header.Size < 0 || header.Size > limits.FileBytes {
			return nil, fmt.Errorf("backup entry exceeds the allowed file size: %s", header.Name)
		}
		count++
		if count > limits.Files {
			return nil, fmt.Errorf("backup archive contains too many files")
		}
		expanded += header.Size
		if expanded > limits.ExpandedBytes {
			return nil, fmt.Errorf("backup archive expands beyond the allowed size")
		}
		content, err := io.ReadAll(io.LimitReader(reader, header.Size+1))
		if err != nil {
			return nil, fmt.Errorf("read backup entry %s: %w", header.Name, err)
		}
		if int64(len(content)) != header.Size {
			return nil, fmt.Errorf("truncated backup entry %s", header.Name)
		}
		if header.Name == "manifest.json" {
			if manifestSeen {
				return nil, fmt.Errorf("backup contains duplicate manifest entries")
			}
			manifestSeen = true
			var value backupManifest
			if err := json.Unmarshal(content, &value); err != nil {
				return nil, fmt.Errorf("invalid backup manifest: %w", err)
			}
			manifest = &value
			continue
		}
		if _, exists := seen[header.Name]; exists {
			return nil, fmt.Errorf("backup contains duplicate file %q", header.Name)
		}
		if _, err := backupDestination(header.Name, paths.GetDirectories()); err != nil {
			return nil, err
		}
		digest := sha256.Sum256(content)
		seen[header.Name] = backupFile{Path: header.Name, Size: header.Size, MTime: header.ModTime.Unix(), SHA256: hex.EncodeToString(digest[:])}
	}
	if compressedSize <= 0 || (limits.Ratio > 0 && expanded > compressedSize*int64(limits.Ratio)) {
		return nil, fmt.Errorf("backup archive exceeds the maximum compression ratio")
	}
	if manifest == nil {
		return nil, fmt.Errorf("backup manifest is missing")
	}
	if manifest.Version == "" {
		return nil, fmt.Errorf("backup manifest version is missing")
	}
	if manifest.Type != "full" && manifest.Type != "incremental" {
		return nil, fmt.Errorf("backup manifest type is invalid")
	}
	if manifest.SnapshotAt == "" || manifest.SHA256 != backupManifestChecksum(manifest.Files) {
		return nil, fmt.Errorf("backup manifest checksum is invalid")
	}
	if manifest.Type == "incremental" && (manifest.BaseBackup == "" || manifest.BaseSHA256 == "" || filepath.Base(manifest.BaseBackup) != manifest.BaseBackup || strings.ContainsAny(manifest.BaseBackup, `/\\`)) {
		return nil, fmt.Errorf("incremental backup base metadata is invalid")
	}
	deleted := make(map[string]struct{}, len(manifest.Deleted))
	for _, name := range manifest.Deleted {
		if limits.PathLength > 0 && len(name) > limits.PathLength {
			return nil, fmt.Errorf("incremental deleted path exceeds the allowed length")
		}
		if _, duplicate := deleted[name]; duplicate {
			return nil, fmt.Errorf("incremental manifest contains duplicate deleted path %q", name)
		}
		deleted[name] = struct{}{}
		if _, err := backupDestination(name, paths.GetDirectories()); err != nil {
			return nil, fmt.Errorf("incremental manifest contains unsafe deleted path: %w", err)
		}
	}
	if len(manifest.Files) != len(seen) {
		return nil, fmt.Errorf("backup manifest does not match archive contents")
	}
	listed := make(map[string]struct{}, len(manifest.Files))
	for _, expected := range manifest.Files {
		if _, duplicate := listed[expected.Path]; duplicate {
			return nil, fmt.Errorf("backup manifest contains duplicate path %q", expected.Path)
		}
		listed[expected.Path] = struct{}{}
		actual, ok := seen[expected.Path]
		if !ok || actual.Size != expected.Size || actual.MTime != expected.MTime || actual.SHA256 != expected.SHA256 {
			return nil, fmt.Errorf("backup content checksum mismatch for %s", expected.Path)
		}
	}
	if len(manifest.Contents) != len(manifest.Files) {
		return nil, fmt.Errorf("backup manifest contents list is incomplete")
	}
	contents := make(map[string]struct{}, len(manifest.Contents))
	for _, name := range manifest.Contents {
		if _, duplicate := contents[name]; duplicate {
			return nil, fmt.Errorf("backup manifest contents list has duplicate path %q", name)
		}
		contents[name] = struct{}{}
		if _, ok := listed[name]; !ok {
			return nil, fmt.Errorf("backup manifest contents list does not match files")
		}
	}
	return manifest, nil
}

func verifyBackupExtraction(open func() (io.ReadCloser, error), manifest *backupManifest) error {
	root, err := backupTempDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(root) }()
	archive, err := open()
	if err != nil {
		return err
	}
	if err := extractBackupReader(archive, root); err != nil {
		_ = archive.Close()
		return err
	}
	if err := archive.Close(); err != nil {
		return err
	}
	databasePath := filepath.Join(root, "database", "server.db")
	for _, item := range manifest.Files {
		if item.Path == "server.db" {
			if err := database.IntegrityCheck(databasePath); err != nil {
				return fmt.Errorf("backup database integrity check: %w", err)
			}
			break
		}
	}
	return nil
}

func backupDestination(archivePath string, dirs paths.Directories) (string, error) {
	clean := path.Clean(archivePath)
	if clean != archivePath || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.ContainsRune(clean, '\\') {
		return "", fmt.Errorf("unsafe backup path %q", archivePath)
	}
	if clean == "server.yml" || clean == "secrets.yml" {
		return filepath.Join(dirs.Config, clean), nil
	}
	if clean == "server.db" {
		return filepath.Join(dirs.Database, clean), nil
	}
	parts := strings.SplitN(clean, "/", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid backup path %q", archivePath)
	}
	var root string
	switch parts[0] {
	case "server.d", "yaml.d", "assets", "template":
		root = dirs.Config
	case "data":
		root = dirs.Data
	case "ssl":
		root = dirs.SSL
	case "ssl-external":
		root = dirs.SSL
	default:
		return "", fmt.Errorf("unsupported backup path %q", archivePath)
	}
	if parts[0] == "server.d" || parts[0] == "yaml.d" || parts[0] == "assets" || parts[0] == "template" {
		parts[1] = clean
	}
	resolved := filepath.Join(root, filepath.FromSlash(parts[1]))
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe backup path %q", archivePath)
	}
	return resolved, nil
}

// RestoreBackup validates and restores an archive into the configured application directories.
func RestoreBackup(filename string) error {
	return RestoreBackupAuthorized(filename, isPrivileged())
}

// RestoreBackupAuthorized restores only after the caller has completed the project authorization flow.
func RestoreBackupAuthorized(filename string, authorized bool) error {
	return RestoreBackupAuthorizedWithPassword(filename, authorized, "")
}

func RestoreBackupAuthorizedWithPassword(filename string, authorized bool, password string) error {
	return RestoreBackupAuthorizedWithPasswordAndLimits(filename, authorized, password, defaultBackupLimits())
}

func RestoreBackupAuthorizedWithPasswordAndLimits(filename string, authorized bool, password string, limits BackupLimits) error {
	if limits.ArchiveBytes <= 0 {
		limits = defaultBackupLimits()
	}
	if !authorized {
		return fmt.Errorf("restoring over application data requires authorization")
	}
	if err := confirmRestore(); err != nil {
		return err
	}
	tempRoot, err := backupTempDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tempRoot) }()
	archiveToRestore, manifest, err := stageBackupForRestore(filename, password, tempRoot, "selected", limits)
	if err != nil {
		return err
	}
	restoreRoot := filepath.Join(tempRoot, "restored")
	if err := os.MkdirAll(restoreRoot, 0700); err != nil {
		return err
	}
	isIncremental := manifest.Type == "incremental"
	if isIncremental {
		basePath := filepath.Join(filepath.Dir(filename), manifest.BaseBackup)
		baseArchive, baseManifest, err := stageBackupForRestore(basePath, password, tempRoot, "base", limits)
		if err != nil {
			return fmt.Errorf("ERR_BASE_CORRUPT: stage incremental base: %w", err)
		}
		if baseManifest.Type != "full" || baseManifest.SHA256 != manifest.BaseSHA256 {
			return fmt.Errorf("ERR_BASE_CORRUPT: incremental base checksum does not match")
		}
		if err := extractBackup(baseArchive, restoreRoot); err != nil {
			return err
		}
		overlayRoot := filepath.Join(tempRoot, "incremental")
		if err := os.MkdirAll(overlayRoot, 0700); err != nil {
			return err
		}
		if err := extractBackup(archiveToRestore, overlayRoot); err != nil {
			return err
		}
		if err := mergeBackupTree(overlayRoot, restoreRoot); err != nil {
			return err
		}
		if err := applyDeletedBackupFiles(restoreRoot, manifest.Deleted); err != nil {
			return err
		}
		manifest = mergeBackupManifests(baseManifest, manifest)
	}
	if !isIncremental {
		if err := extractBackup(archiveToRestore, restoreRoot); err != nil {
			return err
		}
	}
	if err := rewriteExternalTLSConfig(restoreRoot, manifest, paths.GetDirectories()); err != nil {
		return err
	}
	return applyBackup(restoreRoot, manifest, paths.GetDirectories())
}

func stageBackupForRestore(filename, password, tempRoot, prefix string, limits BackupLimits) (string, *backupManifest, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limits.ArchiveBytes {
		return "", nil, fmt.Errorf("backup must be a regular file within the archive size limit")
	}
	extension := ".tar.gz"
	if strings.HasSuffix(strings.ToLower(filename), ".enc") {
		extension += ".enc"
	}
	copyPath := filepath.Join(tempRoot, prefix+extension)
	if err := copyBackupArchive(filename, copyPath, limits.ArchiveBytes); err != nil {
		return "", nil, err
	}
	archivePath := copyPath
	if strings.HasSuffix(strings.ToLower(filename), ".enc") {
		ciphertext, err := os.ReadFile(copyPath)
		if err != nil {
			return "", nil, err
		}
		plaintext, err := decryptBackup(ciphertext, password)
		if err != nil {
			return "", nil, err
		}
		if int64(len(plaintext)) > limits.ArchiveBytes {
			return "", nil, fmt.Errorf("decrypted backup exceeds the archive size limit")
		}
		archivePath = filepath.Join(tempRoot, prefix+"-decrypted.tar.gz")
		if err := os.WriteFile(archivePath, plaintext, 0600); err != nil {
			return "", nil, fmt.Errorf("stage decrypted backup: %w", err)
		}
	}
	manifest, err := VerifyBackupWithPasswordAndLimits(filename, password, limits)
	if err != nil {
		return "", nil, err
	}
	return archivePath, manifest, nil
}

func mergeBackupTree(source, destination string) error {
	return filepath.Walk(source, func(sourcePath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, sourcePath)
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		target := filepath.Join(destination, relative)
		if info.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("incremental overlay contains an unsupported file type")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		mode := info.Mode().Perm() & 0755
		if strings.Contains(relative, "secrets.yml") || strings.HasSuffix(relative, ".key") || strings.HasSuffix(relative, ".pem") {
			mode = 0600
		}
		input, err := os.Open(sourcePath)
		if err != nil {
			return err
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			_ = input.Close()
			return err
		}
		_, copyErr := io.Copy(output, input)
		inputErr := input.Close()
		outputErr := output.Close()
		if copyErr != nil {
			return copyErr
		}
		if inputErr != nil {
			return inputErr
		}
		if outputErr != nil {
			return outputErr
		}
		return os.Chtimes(target, info.ModTime(), info.ModTime())
	})
}

func applyDeletedBackupFiles(root string, deleted []string) error {
	dirs := stagingDirectories(root)
	for _, name := range deleted {
		target, err := backupDestination(name, dirs)
		if err != nil {
			return err
		}
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func copyBackupArchive(source, destination string, maxBytes int64) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, io.LimitReader(input, maxBytes+1))
	closeErr := output.Close()
	if copyErr != nil {
		return fmt.Errorf("stage backup archive: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close staged backup archive: %w", closeErr)
	}
	info, err := os.Stat(destination)
	if err != nil {
		return err
	}
	if info.Size() > maxBytes {
		return fmt.Errorf("backup archive exceeds the allowed size")
	}
	return nil
}

func backupTempDir() (string, error) {
	parent := filepath.Join(os.TempDir(), paths.OrgName)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", fmt.Errorf("create private temporary directory: %w", err)
	}
	if err := os.Chmod(parent, 0700); err != nil {
		return "", fmt.Errorf("secure temporary directory: %w", err)
	}
	temp, err := os.MkdirTemp(parent, "quotes-restore-")
	if err != nil {
		return "", fmt.Errorf("create restore staging directory: %w", err)
	}
	return temp, nil
}

func extractBackup(filename, destination string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return extractBackupReader(file, destination)
}

func extractBackupReader(input io.Reader, destination string) error {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read backup archive: %w", err)
		}
		if header.Name == "manifest.json" {
			continue
		}
		target, err := backupDestination(header.Name, stagingDirectories(destination))
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0700); err != nil {
				return err
			}
			continue
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != 0 {
			return fmt.Errorf("unsupported archive entry type for %q", header.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		mode := os.FileMode(header.Mode) & 0755
		if strings.Contains(header.Name, "secrets.yml") || strings.HasSuffix(header.Name, ".key") || strings.HasSuffix(header.Name, ".pem") {
			mode = 0600
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, copyErr := io.CopyN(output, reader, header.Size)
		closeErr := output.Close()
		if copyErr != nil {
			return fmt.Errorf("extract %s: %w", header.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close extracted file %s: %w", header.Name, closeErr)
		}
		if err := os.Chtimes(target, header.ModTime, header.ModTime); err != nil {
			return fmt.Errorf("restore file time for %s: %w", header.Name, err)
		}
	}
}

func stagingDirectories(root string) paths.Directories {
	return paths.Directories{Config: filepath.Join(root, "config"), Database: filepath.Join(root, "database"), Data: filepath.Join(root, "data"), SSL: filepath.Join(root, "ssl")}
}

func confirmRestore() error {
	fmt.Fprintln(os.Stderr, serviceText("restore_confirmation"))
	var answer string
	if _, err := fmt.Fscanln(os.Stdin, &answer); err != nil || answer != "yes" {
		return fmt.Errorf("restore cancelled")
	}
	return nil
}

func applyBackup(staging string, manifest *backupManifest, dirs paths.Directories) error {
	roots := []struct{ source, target string }{
		{filepath.Join(staging, "config"), dirs.Config},
		{filepath.Join(staging, "data"), dirs.Data},
		{filepath.Join(staging, "database"), dirs.Database},
		{filepath.Join(staging, "ssl"), dirs.SSL},
	}
	type swapped struct {
		target, previous string
		hadPrevious      bool
	}
	changes := make([]swapped, 0, len(roots))
	rollback := func() {
		for i := len(changes) - 1; i >= 0; i-- {
			change := changes[i]
			_ = os.RemoveAll(change.target)
			if change.hadPrevious {
				_ = os.Rename(change.previous, change.target)
			}
		}
	}
	for _, root := range roots {
		if _, err := os.Stat(root.source); os.IsNotExist(err) {
			continue
		} else if err != nil {
			rollback()
			return err
		}
		parent := filepath.Dir(root.target)
		if err := os.MkdirAll(parent, 0755); err != nil {
			rollback()
			return err
		}
		staged, err := os.MkdirTemp(parent, ".quotes-restore-")
		if err != nil {
			rollback()
			return err
		}
		if err := copyDirectory(root.source, staged); err != nil {
			_ = os.RemoveAll(staged)
			rollback()
			return err
		}
		previous := filepath.Join(parent, fmt.Sprintf(".quotes-restore-previous-%d", os.Getpid()))
		if _, err := os.Lstat(previous); err == nil {
			_ = os.RemoveAll(staged)
			rollback()
			return fmt.Errorf("restore rollback path already exists")
		} else if !os.IsNotExist(err) {
			_ = os.RemoveAll(staged)
			rollback()
			return err
		}
		hadPrevious := false
		if _, err := os.Stat(root.target); err == nil {
			if err := os.Rename(root.target, previous); err != nil {
				_ = os.RemoveAll(staged)
				rollback()
				return fmt.Errorf("stage current data: %w", err)
			}
			hadPrevious = true
		} else if !os.IsNotExist(err) {
			_ = os.RemoveAll(staged)
			rollback()
			return err
		}
		changes = append(changes, swapped{target: root.target, previous: previous, hadPrevious: hadPrevious})
		if err := os.Rename(staged, root.target); err != nil {
			rollback()
			return fmt.Errorf("publish restored data: %w", err)
		}
	}
	for _, change := range changes {
		if change.hadPrevious {
			_ = os.RemoveAll(change.previous)
		}
	}
	_ = manifest
	return nil
}

func copyDirectory(source, destination string) error {
	return filepath.Walk(source, func(sourcePath string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, sourcePath)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("staged restore contains a symbolic link")
		}
		if info.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
		input, err := os.Open(sourcePath)
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() & 0755
		if strings.Contains(sourcePath, "secrets.yml") || strings.HasSuffix(sourcePath, ".key") || strings.HasSuffix(sourcePath, ".pem") {
			mode = 0600
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			_ = input.Close()
			return err
		}
		_, copyErr := io.Copy(output, input)
		inputErr := input.Close()
		outputErr := output.Close()
		if copyErr != nil {
			return copyErr
		}
		if inputErr != nil {
			return inputErr
		}
		return outputErr
	})
}
