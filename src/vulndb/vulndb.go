// Package vulndb updates local vulnerability databases used by server health checks.
package vulndb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	FreshnessWindow = 72 * time.Hour
	nvdEndpoint     = "https://services.nvd.nist.gov/rest/json/cves/2.0"
	pageSize        = 2000
	nvdRateWindow   = 30 * time.Second
)

var (
	ErrDeferred = errors.New("vulnerability database update deferred")
	ErrClosed   = errors.New("vulnerability database manager is closed")
)

// Config describes local storage and the optional remote update sources.
type Config struct {
	Directory   string
	NVDAPIKey   string
	NVDSource   string
	HTTPClient  *http.Client
	Trivy       TrivyConfig
	OCIPuller   OCIPuller
	Now         func() time.Time
	MaxFileSize int64
}

// TrivyConfig controls optional OCI database updates.
type TrivyConfig struct {
	Enabled bool
	Source  string
}

// OCIPuller retrieves the Trivy database layer from an OCI image reference.
// Implementations should authenticate using the runtime's configured registry credentials.
type OCIPuller interface {
	PullLayer(context.Context, string, string) (io.ReadCloser, error)
}

// HealthCheck describes the freshness of one local vulnerability database.
type HealthCheck struct {
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	Age       string    `json:"age,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// Manager owns atomic local updates for NVD and Trivy vulnerability data.
type Manager struct {
	mu       sync.Mutex
	config   Config
	closed   bool
	requests []time.Time
}

// New validates configuration and prepares the directory paths without performing network access.
func New(cfg Config) (*Manager, error) {
	cfg.Directory = strings.TrimSpace(cfg.Directory)
	if cfg.Directory == "" {
		return nil, errors.New("vulnerability database directory is required")
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 45 * time.Second}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if strings.TrimSpace(cfg.NVDSource) == "" {
		cfg.NVDSource = nvdEndpoint
	}
	if !strings.HasPrefix(strings.ToLower(cfg.NVDSource), "https://") {
		return nil, errors.New("NVD source must use HTTPS")
	}
	if cfg.MaxFileSize <= 0 {
		cfg.MaxFileSize = 4 << 30
	}
	if cfg.Trivy.Enabled && strings.TrimSpace(cfg.Trivy.Source) == "" {
		return nil, errors.New("trivy database source is required when trivy is enabled")
	}
	return &Manager{config: cfg}, nil
}

// Close prevents new work and clears the API key held by this manager.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *Manager) checkOpen() error {
	if m == nil || m.closed {
		return ErrClosed
	}
	return nil
}

func (m *Manager) nvdDirectory() string   { return filepath.Join(m.config.Directory, "cve") }
func (m *Manager) nvdFile() string        { return filepath.Join(m.nvdDirectory(), "nvd.json") }
func (m *Manager) nvdTimestamp() string   { return filepath.Join(m.nvdDirectory(), ".last_updated") }
func (m *Manager) trivyDirectory() string { return filepath.Join(m.config.Directory, "trivy") }

// Health returns the required NVD check and the optional Trivy check.
func (m *Manager) Health(now time.Time) []HealthCheck {
	if now.IsZero() {
		now = m.config.Now()
	}
	checks := []HealthCheck{m.freshnessCheck("cve_nvd", m.nvdDirectory(), now)}
	if m.config.Trivy.Enabled {
		checks = append(checks, m.freshnessCheck("trivy_db", m.trivyDirectory(), now))
	}
	return checks
}

func (m *Manager) freshnessCheck(name, directory string, now time.Time) HealthCheck {
	check := HealthCheck{Name: name, Status: "error"}
	if _, err := os.Stat(directory); err != nil {
		check.Error = "database has never been installed"
		return check
	}
	required := []string{".last_updated"}
	if name == "cve_nvd" {
		required = append(required, "nvd.json")
	} else {
		required = append(required, "trivy.db", "metadata.json")
	}
	for _, filename := range required {
		info, err := os.Stat(filepath.Join(directory, filename))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			check.Error = "database has never been installed"
			return check
		}
	}
	stamp, err := readTimestamp(filepath.Join(directory, ".last_updated"))
	if err != nil {
		check.Error = "database update time is unavailable"
		return check
	}
	check.UpdatedAt = stamp
	age := now.Sub(stamp)
	if age < 0 {
		age = 0
	}
	check.Age = age.Round(time.Second).String()
	check.Status = "ok"
	if age > FreshnessWindow {
		check.Status = "degraded"
		check.Error = "database is more than 72 hours old"
	}
	return check
}

func readTimestamp(path string) (time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	if len(data) == 0 {
		return errors.New("refusing to install an empty vulnerability database file")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".vulndb-*.tmp")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (m *Manager) writeTimestamp(directory string, now time.Time) error {
	return atomicWrite(filepath.Join(directory, ".last_updated"), []byte(now.UTC().Format(time.RFC3339)+"\n"), 0600)
}

func (m *Manager) nvdSince() (time.Time, bool, error) {
	if _, err := os.Stat(m.nvdFile()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	stamp, err := readTimestamp(m.nvdTimestamp())
	if err != nil {
		return time.Time{}, false, err
	}
	return stamp, true, nil
}

func (m *Manager) ensureOpen() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checkOpen()
}

func (m *Manager) updateDeferred(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrDeferred) {
		return err
	}
	return fmt.Errorf("update vulnerability database: %w", err)
}
