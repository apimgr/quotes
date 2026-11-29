package logging

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type logFile struct {
	file   *os.File
	path   string
	cfg    KindConfig
	kind   string
	opened time.Time
	bytes  int64
}

func openLogFile(dir, kind string, cfg KindConfig) (*logFile, error) {
	path := filepath.Join(dir, cfg.Filename)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0640)
	if err != nil {
		return nil, fmt.Errorf("open %s log: %w", kind, err)
	}
	if err = f.Chmod(0640); err != nil {
		_ = f.Close()
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return &logFile{file: f, path: path, cfg: cfg, kind: kind, opened: info.ModTime().UTC(), bytes: info.Size()}, nil
}

func (l *Logger) writeLocked(kind, line string) error {
	f := l.files[kind]
	if f == nil {
		return nil
	}
	line = sanitize(line)
	if _, err := io.WriteString(f.file, line+"\n"); err != nil {
		return err
	}
	f.bytes += int64(len(line) + 1)
	if kind == KindAudit {
		l.auditPrev = hashLine(line)
		if err := f.file.Sync(); err != nil {
			return err
		}
	}
	return nil
}

func (l *Logger) rotationLoop() {
	defer close(l.done)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case now := <-ticker.C:
			l.mu.Lock()
			for kind, f := range l.files {
				if rotationDue(f, now.UTC()) {
					_ = l.rotateLocked(kind, now.UTC())
				}
			}
			l.mu.Unlock()
		}
	}
}

// RotateDueNow checks configured rotation rules against UTC and rotates files whose schedules are due.
func (l *Logger) RotateDueNow(now time.Time) error {
	if l == nil {
		return nil
	}
	now = now.UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	for kind, file := range l.files {
		if rotationDue(file, now) {
			if err := l.rotateLocked(kind, now); err != nil {
				return fmt.Errorf("rotate %s log: %w", kind, err)
			}
		}
	}
	return nil
}

func rotationDue(f *logFile, now time.Time) bool {
	policy := strings.ToLower(strings.TrimSpace(f.cfg.Rotate))
	parts := strings.Split(policy, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if size := parseBytes(part); size > 0 && f.bytes >= size {
			return true
		}
	}
	period := strings.TrimSpace(parts[0])
	switch period {
	case "daily":
		return now.UTC().Format("2006-01-02") != f.opened.UTC().Format("2006-01-02")
	case "weekly":
		y1, w1 := now.UTC().ISOWeek()
		y2, w2 := f.opened.UTC().ISOWeek()
		return y1 != y2 || w1 != w2
	case "monthly":
		return now.UTC().Format("2006-01") != f.opened.UTC().Format("2006-01")
	case "yearly":
		return now.UTC().Year() != f.opened.UTC().Year()
	}
	return false
}

func parseBytes(value string) int64 {
	value = strings.ToUpper(strings.TrimSpace(value))
	var multiplier int64
	if strings.HasSuffix(value, "GB") {
		multiplier = 1 << 30
		value = strings.TrimSuffix(value, "GB")
	} else if strings.HasSuffix(value, "MB") {
		multiplier = 1 << 20
		value = strings.TrimSuffix(value, "MB")
	} else {
		return 0
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 1 {
		return 0
	}
	return n * multiplier
}

func (l *Logger) rotateLocked(kind string, now time.Time) error {
	f := l.files[kind]
	if f == nil {
		return nil
	}
	if err := f.file.Sync(); err != nil {
		return err
	}
	if kind == KindAudit {
		if err := l.verifyAuditChain(f); err != nil {
			l.auditBroken = true
		}
		if err := l.writeAnchor(l.auditPrev); err != nil {
			return err
		}
	}
	if err := f.file.Close(); err != nil {
		return err
	}
	stamp := now.UTC().Format("2006-01-02T150405Z")
	rotated := f.path + "." + stamp
	if err := os.Rename(f.path, rotated); err != nil {
		return err
	}
	if f.cfg.Compress && f.cfg.Keep != "none" {
		if err := compressFile(rotated); err != nil {
			return err
		}
	}
	if f.cfg.Keep == "none" {
		_ = os.Remove(rotated)
	}
	next, err := openLogFile(filepath.Dir(f.path), kind, f.cfg)
	if err != nil {
		return err
	}
	l.files[kind] = next
	if kind == KindAudit {
		l.auditPrev = readAnchor(filepath.Dir(f.path))
	}
	return pruneRotated(f.path, f.cfg.Keep)
}

func compressFile(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(path+".gz", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, copyErr := io.Copy(zw, in)
	closeErr := zw.Close()
	fileErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(path + ".gz")
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if fileErr != nil {
		return fileErr
	}
	return os.Remove(path)
}

func pruneRotated(path, keep string) error {
	entries, err := filepath.Glob(path + ".*")
	if err != nil {
		return err
	}
	if keep == "forever" {
		return nil
	}
	if keep == "none" {
		for _, p := range entries {
			if strings.HasSuffix(p, ".gz") || strings.Contains(filepath.Base(p), "T") {
				_ = os.Remove(p)
			}
		}
		return nil
	}
	count, err := strconv.Atoi(keep)
	if err == nil {
		if count < 0 {
			return fmt.Errorf("invalid retention %q", keep)
		}
		if len(entries) > count {
			for _, p := range entries[:len(entries)-count] {
				_ = os.Remove(p)
			}
		}
		return nil
	}
	unit := keep[len(keep)-1:]
	amount, err := strconv.Atoi(keep[:len(keep)-1])
	if err != nil || amount < 1 {
		return fmt.Errorf("invalid retention %q", keep)
	}
	span := time.Duration(amount) * 24 * time.Hour
	switch unit {
	case "d":
	case "w":
		span *= 7
	case "m":
		span *= 30
	default:
		return fmt.Errorf("invalid retention %q", keep)
	}
	cutoff := time.Now().Add(-span)
	for _, p := range entries {
		info, e := os.Stat(p)
		if e == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(p)
		}
	}
	return nil
}

func (f *logFile) close() error {
	if f == nil || f.file == nil {
		return nil
	}
	if err := f.file.Sync(); err != nil {
		return err
	}
	return f.file.Close()
}
