package geoip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/oschwald/maxminddb-golang"
)

const (
	ASNDatabase      = "iptoasn-asn.mmdb"
	CountryDatabase  = "iptoasn-country.mmdb"
	CityIPv4Database = "dbip-city-ipv4.mmdb"
	CityIPv6Database = "dbip-city-ipv6.mmdb"
	maxDatabaseSize  = 512 << 20
)

var (
	databaseBaseURL = "https://github.com/sapics/ip-location-db/releases/download/latest/"
)

// Record contains fields provided by the ip-location-db ASN, country and city databases.
type Record struct {
	IP                           string  `json:"ip"`
	CountryCode                  string  `json:"country_code,omitempty"`
	AutonomousSystemNumber       uint32  `json:"autonomous_system_number,omitempty"`
	AutonomousSystemOrganization string  `json:"autonomous_system_organization,omitempty"`
	City                         string  `json:"city,omitempty"`
	State1                       string  `json:"state1,omitempty"`
	State2                       string  `json:"state2,omitempty"`
	Postcode                     string  `json:"postcode,omitempty"`
	Latitude                     float64 `json:"latitude,omitempty"`
	Longitude                    float64 `json:"longitude,omitempty"`
	Timezone                     string  `json:"timezone,omitempty"`
}

type countryFields struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	CountryCode string `maxminddb:"country_code"`
}

func (fields countryFields) normalizedCountryCode() string {
	code := fields.Country.ISOCode
	if code == "" {
		code = fields.CountryCode
	}
	return normalizeCountry(code)
}

type asnFields struct {
	Number       uint32 `maxminddb:"autonomous_system_number"`
	Organization string `maxminddb:"autonomous_system_organization"`
}
type cityFields struct {
	City        string  `maxminddb:"city"`
	CountryCode string  `maxminddb:"country_code"`
	State1      string  `maxminddb:"state1"`
	State2      string  `maxminddb:"state2"`
	Postcode    string  `maxminddb:"postcode"`
	Latitude    float64 `maxminddb:"latitude"`
	Longitude   float64 `maxminddb:"longitude"`
	Timezone    string  `maxminddb:"timezone"`
}

// Policy configures deny-only country risk filtering. AllowCountries takes precedence when set.
type Policy struct {
	Enabled        bool
	DenyCountries  []string
	AllowCountries []string
}

// Decision reports a country lookup and whether policy denies the address. Errors always fail open.
type Decision struct {
	CountryCode string
	Known       bool
	Blocked     bool
}

type Manager struct {
	dir     string
	client  *http.Client
	mu      sync.RWMutex
	readers map[string]*maxminddb.Reader
	updates []func()
	failed  map[string]bool
	closed  bool
}

type lastUpdatedRecord struct {
	UpdatedAt time.Time `json:"updated_at"`
}

var databaseMetadata = map[string]string{
	ASNDatabase:      "asn ipv4",
	CountryDatabase:  "country ipvAll",
	CityIPv4Database: "city ipv4",
	CityIPv6Database: "city ipv6",
}

// Open loads available local databases. A missing database is not an error so first-run startup is zero-config.
func Open(dir string) (*Manager, error) {
	if dir == "" {
		return nil, errors.New("GeoIP directory is required")
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve GeoIP directory: %w", err)
	}
	if err := os.MkdirAll(absolute, 0700); err != nil {
		return nil, fmt.Errorf("create GeoIP directory: %w", err)
	}
	if err := os.Chmod(absolute, 0700); err != nil {
		return nil, fmt.Errorf("secure GeoIP directory: %w", err)
	}
	m := &Manager{dir: absolute, client: &http.Client{Timeout: 2 * time.Minute}, readers: make(map[string]*maxminddb.Reader), failed: make(map[string]bool)}
	for _, filename := range databaseNames {
		path := filepath.Join(absolute, filename)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			_ = m.Close()
			return nil, fmt.Errorf("inspect GeoIP database %s: %w", filename, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		reader, err := openVerified(path, filename, time.Now())
		if err != nil {
			continue
		}
		m.readers[filename] = reader
	}
	return m, nil
}

var databaseNames = []string{ASNDatabase, CountryDatabase, CityIPv4Database, CityIPv6Database}

// Update downloads, validates, and atomically installs every canonical database.
func (m *Manager) Update(ctx context.Context) error {
	if m == nil {
		return errors.New("GeoIP manager is nil")
	}
	var errs []error
	for _, filename := range databaseNames {
		err := m.updateOne(ctx, filename)
		m.mu.Lock()
		m.failed[filename] = err != nil
		m.mu.Unlock()
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		if err := m.writeLastUpdated(time.Now().UTC()); err != nil {
			errs = append(errs, fmt.Errorf("write GeoIP update timestamp: %w", err))
			m.mu.Lock()
			for _, filename := range databaseNames {
				m.failed[filename] = true
			}
			m.mu.Unlock()
		}
	}
	m.notifyHealthChanged()
	return errors.Join(errs...)
}

// OnHealthChange registers a callback after each database refresh attempt.
func (m *Manager) OnHealthChange(callback func()) {
	if m == nil || callback == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.updates = append(m.updates, callback)
}

func (m *Manager) notifyHealthChanged() {
	m.mu.RLock()
	callbacks := append([]func(){}, m.updates...)
	m.mu.RUnlock()
	for _, callback := range callbacks {
		callback()
	}
}

func (m *Manager) updateOne(ctx context.Context, filename string) error {
	if !isDatabase(filename) {
		return fmt.Errorf("unsupported GeoIP database %q", filename)
	}
	dataURL := databaseBaseURL + filename
	data, err := m.getBounded(ctx, dataURL)
	if err != nil {
		return fmt.Errorf("download %s: %w", filename, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(m.dir, ".geoip-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary database: %w", err)
	}
	tmpPath := temporary.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := temporary.Chmod(0600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure temporary database: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write temporary database: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync temporary database: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary database: %w", err)
	}
	candidate, err := openVerified(tmpPath, filename, time.Now())
	if err != nil {
		return fmt.Errorf("validate downloaded database %s: %w", filename, err)
	}
	if err := candidate.Close(); err != nil {
		return fmt.Errorf("close validated database %s: %w", filename, err)
	}
	target := filepath.Join(m.dir, filename)
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("publish database %s: %w", filename, err)
	}
	if directory, err := os.Open(m.dir); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	reader, err := openVerified(target, filename, time.Now())
	if err != nil {
		return fmt.Errorf("open published database %s: %w", filename, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		_ = reader.Close()
		return errors.New("GeoIP manager is closed")
	}
	old := m.readers[filename]
	m.readers[filename] = reader
	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (m *Manager) getBounded(ctx context.Context, endpoint string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	response, err := m.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %s", response.Status)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDatabaseSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxDatabaseSize {
		return nil, fmt.Errorf("response size %d is outside allowed range", len(data))
	}
	return data, nil
}

func isDatabase(filename string) bool {
	for _, candidate := range databaseNames {
		if filename == candidate {
			return true
		}
	}
	return false
}

func openVerified(path, filename string, now time.Time) (*maxminddb.Reader, error) {
	reader, err := maxminddb.Open(path)
	if err != nil {
		return nil, err
	}
	if err := reader.Verify(); err != nil {
		_ = reader.Close()
		return nil, err
	}
	if err := validateMetadata(filename, reader.Metadata, now); err != nil {
		_ = reader.Close()
		return nil, err
	}
	address := validationAddress(filename)
	var record map[string]interface{}
	if err := reader.Lookup(address.AsSlice(), &record); err != nil {
		_ = reader.Close()
		return nil, fmt.Errorf("known public-address lookup failed: %w", err)
	}
	return reader, nil
}

func validationAddress(filename string) netip.Addr {
	if filename == CityIPv6Database {
		return netip.MustParseAddr("2001:4860:4860::8888")
	}
	return netip.MustParseAddr("8.8.8.8")
}

func validateMetadata(filename string, metadata maxminddb.Metadata, now time.Time) error {
	expectedType, ok := databaseMetadata[filename]
	if !ok {
		return fmt.Errorf("unsupported GeoIP database %q", filename)
	}
	if metadata.DatabaseType != expectedType {
		return fmt.Errorf("database_type %q does not match expected %q", metadata.DatabaseType, expectedType)
	}
	if metadata.BuildEpoch == 0 || uint64(metadata.BuildEpoch) > uint64(now.Add(24*time.Hour).Unix()) {
		return errors.New("build_epoch is outside the valid range")
	}
	if metadata.NodeCount == 0 || uint64(metadata.NodeCount) > uint64(1<<32-1) {
		return errors.New("node_count is outside the valid range")
	}
	if metadata.RecordSize != 24 && metadata.RecordSize != 28 && metadata.RecordSize != 32 {
		return errors.New("record_size is outside the valid range")
	}
	if metadata.NodeCount > 0 && uint64(metadata.NodeCount) > uint64(1)<<metadata.RecordSize {
		return errors.New("node_count exceeds the record_size address space")
	}
	return nil
}

func (m *Manager) writeLastUpdated(updatedAt time.Time) error {
	content, err := json.Marshal(lastUpdatedRecord{UpdatedAt: updatedAt.UTC()})
	if err != nil {
		return err
	}
	content = append(content, '\n')
	temporary, err := os.CreateTemp(m.dir, ".last_updated-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, filepath.Join(m.dir, ".last_updated")); err != nil {
		return err
	}
	if directory, err := os.Open(m.dir); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func readLastUpdated(path string) (time.Time, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	var record lastUpdatedRecord
	if err := json.Unmarshal(content, &record); err != nil {
		return time.Time{}, err
	}
	if record.UpdatedAt.IsZero() {
		return time.Time{}, errors.New("GeoIP update timestamp is empty")
	}
	return record.UpdatedAt.UTC(), nil
}

func lastUpdatedIsFresh(path string, now time.Time, maxAge time.Duration) bool {
	updatedAt, err := readLastUpdated(path)
	return err == nil && !now.Before(updatedAt) && now.Sub(updatedAt) <= maxAge
}

// Lookup reads all available fields for a globally routable address. Private/internal IPs are not looked up.
func (m *Manager) Lookup(address netip.Addr) (Record, error) {
	if !address.IsValid() {
		return Record{}, errors.New("invalid IP address")
	}
	address = address.Unmap()
	if isInternal(address) {
		return Record{IP: address.String()}, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed {
		return Record{}, errors.New("GeoIP manager is closed")
	}
	result := Record{IP: address.String()}
	if reader := m.readers[CountryDatabase]; reader != nil {
		var fields countryFields
		if err := reader.Lookup(address.AsSlice(), &fields); err == nil {
			result.CountryCode = fields.normalizedCountryCode()
		}
	}
	if reader := m.readers[ASNDatabase]; reader != nil {
		var fields asnFields
		if err := reader.Lookup(address.AsSlice(), &fields); err == nil {
			result.AutonomousSystemNumber, result.AutonomousSystemOrganization = fields.Number, fields.Organization
		}
	}
	cityDB := CityIPv4Database
	if address.Is6() {
		cityDB = CityIPv6Database
	}
	if reader := m.readers[cityDB]; reader != nil {
		var fields cityFields
		if err := reader.Lookup(address.AsSlice(), &fields); err == nil {
			result.City, result.State1, result.State2, result.Postcode = fields.City, fields.State1, fields.State2, fields.Postcode
			result.Latitude, result.Longitude, result.Timezone = fields.Latitude, fields.Longitude, fields.Timezone
			if result.CountryCode == "" {
				result.CountryCode = normalizeCountry(fields.CountryCode)
			}
		}
	}
	return result, nil
}

// Available reports whether the named canonical database loaded and passed MMDB verification.
func (m *Manager) Available(filename string) bool {
	if m == nil || !isDatabase(filename) {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !m.closed && m.readers[filename] != nil
}

// BuildEpoch reports the upstream database build time, or zero when it is unavailable.
func (m *Manager) BuildEpoch(filename string) uint {
	if m == nil || !isDatabase(filename) {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.closed || m.readers[filename] == nil {
		return 0
	}
	return m.readers[filename].Metadata.BuildEpoch
}

// HealthStatus reports whether a database is usable and fresh enough for enrichment.
func (m *Manager) HealthStatus(filename string, now time.Time, maxAge time.Duration) string {
	if m == nil || !isDatabase(filename) {
		return "degraded"
	}
	m.mu.RLock()
	reader := m.readers[filename]
	failed := m.failed[filename]
	closed := m.closed
	var built uint
	if reader != nil {
		built = reader.Metadata.BuildEpoch
	}
	m.mu.RUnlock()
	if closed || reader == nil || failed || built == 0 {
		return "degraded"
	}
	if !lastUpdatedIsFresh(filepath.Join(m.dir, ".last_updated"), now, maxAge) {
		return "degraded"
	}
	return "ok"
}

// Evaluate applies deny-only country policy. Allowlisted/private/unknown/error cases always pass this layer.
func (m *Manager) Evaluate(address netip.Addr, policy Policy, allowlisted bool) Decision {
	decision := Decision{}
	if !policy.Enabled || allowlisted || !address.IsValid() || isInternal(address) {
		return decision
	}
	record, err := m.Lookup(address)
	if err != nil || record.CountryCode == "" {
		return decision
	}
	decision.CountryCode, decision.Known = record.CountryCode, true
	allow := countrySet(policy.AllowCountries)
	deny := countrySet(policy.DenyCountries)
	if len(allow) > 0 {
		decision.Blocked = !allow[record.CountryCode]
		return decision
	}
	decision.Blocked = deny[record.CountryCode]
	return decision
}

// Close releases mapped databases. It is safe to call more than once.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	var errs []error
	for _, reader := range m.readers {
		if err := reader.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	m.readers = nil
	return errors.Join(errs...)
}

func countrySet(codes []string) map[string]bool {
	set := make(map[string]bool, len(codes))
	for _, code := range codes {
		normalized := normalizeCountry(code)
		if normalized != "" {
			set[normalized] = true
		}
	}
	return set
}

func normalizeCountry(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' {
		return ""
	}
	return code
}

func isInternal(address netip.Addr) bool {
	address = address.Unmap()
	return !address.IsValid() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() || address.IsUnspecified() || address.IsMulticast()
}
