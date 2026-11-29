// Package blocklists loads, updates, and matches operator-configured network blocklists.
package blocklists

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	BuiltinID       = "firehol_level1"
	BuiltinURL      = "https://raw.githubusercontent.com/firehol/blocklist-ipsets/master/firehol_level1.netset"
	MaxAge          = 72 * time.Hour
	maxDownloadSize = 64 << 20
	maxLineSize     = 1 << 20
)

var sourceIDPattern = regexp.MustCompile(`^[a-z0-9_]+$`)

// EntryType declares how lines in a source are interpreted.
type EntryType string

const (
	IP     EntryType = "ip"
	Domain EntryType = "domain"
)

// Source identifies one downloaded list. The built-in source is added by the manager.
type Source struct {
	ID      string    `yaml:"id"`
	Type    EntryType `yaml:"type"`
	URL     string    `yaml:"url"`
	Enabled bool      `yaml:"enabled"`
}

// Config is the blocklist portion of server.security.
type Config struct {
	Enabled      bool     `yaml:"enabled"`
	AutoUpdate   bool     `yaml:"auto_update"`
	ExtraSources []Source `yaml:"extra_sources"`
}

// SourceResult reports one source's independent update result without exposing its URL.
type SourceResult struct {
	ID         string
	Updated    bool
	Entries    int
	Skipped    int
	LastUpdate time.Time
	Err        error
}

// Health reports one blocklist source's freshness. Missing and stale sources degrade,
// because blocklists fail open and the last good copy remains in use.
type Health struct {
	Name       string
	Status     string
	LastUpdate time.Time
	Age        time.Duration
	Entries    int
}

// Targets contains only request targets that the specification permits for domain matching.
type Targets struct {
	ClientIP netip.Addr
	Origin   string
	Referer  string
	Emails   []string
	URLs     []string
}

type domainEntry struct {
	name     string
	wildcard bool
}

type loadedSource struct {
	source   Source
	prefixes []netip.Prefix
	domains  []domainEntry
	updated  time.Time
}

// Manager owns the current in-memory view of every active source.
type Manager struct {
	directory string
	trusted   []netip.Prefix
	client    *http.Client
	mu        sync.RWMutex
	loaded    map[string]loadedSource
}

// Open creates a manager rooted at {data_dir}/security/blocklists. trusted contains
// operator proxy and listen-network prefixes which must never be blocked.
func Open(directory string, trusted []netip.Prefix, client *http.Client) (*Manager, error) {
	directory = strings.TrimSpace(directory)
	if directory == "" {
		return nil, errors.New("blocklist directory is required")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return nil, errors.New("create blocklist directory")
	}
	if err := os.Chmod(directory, 0700); err != nil {
		return nil, errors.New("secure blocklist directory")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	clone := *client
	previous := clone.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return errors.New("redirect must use HTTPS")
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	client = &clone
	trusted = append(append([]netip.Prefix(nil), alwaysTrustedPrefixes()...), trusted...)
	canonicalTrusted := trusted[:0]
	for _, prefix := range trusted {
		if normalized, ok := normalizePrefix(prefix); ok {
			canonicalTrusted = append(canonicalTrusted, normalized)
		}
	}
	return &Manager{directory: filepath.Clean(directory), trusted: canonicalTrusted, client: client, loaded: make(map[string]loadedSource)}, nil
}

// Update downloads every enabled source independently. A failed source retains its last
// good entries while successful sources are atomically replaced.
func (m *Manager) Update(ctx context.Context, cfg Config) ([]SourceResult, error) {
	if m == nil {
		return nil, errors.New("blocklist manager is nil")
	}
	sources, err := configuredSources(cfg)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, nil
	}
	results := make([]SourceResult, 0, len(sources))
	var failures []string
	for _, source := range sources {
		if !source.Enabled {
			continue
		}
		result := m.updateSource(ctx, source)
		results = append(results, result)
		if result.Err != nil {
			failures = append(failures, result.ID)
		}
	}
	if len(failures) > 0 {
		return results, fmt.Errorf("blocklist update failed for sources: %s", strings.Join(failures, ", "))
	}
	return results, nil
}

// Load installs the last-good files for enabled sources, including stale files. Missing or
// invalid sources remain absent and are reported as degraded by HealthChecks.
func (m *Manager) Load(cfg Config) error {
	if m == nil {
		return errors.New("blocklist manager is nil")
	}
	sources, err := configuredSources(cfg)
	if err != nil {
		return err
	}
	loaded := make(map[string]loadedSource)
	if cfg.Enabled {
		for _, source := range sources {
			if !source.Enabled {
				continue
			}
			data, readErr := os.ReadFile(m.sourcePath(source.ID))
			if readErr != nil {
				continue
			}
			entries, _, parseErr := parseEntries(source.Type, strings.NewReader(string(data)), m.trusted)
			if parseErr != nil || len(entries) == 0 {
				continue
			}
			updated, timeErr := readTimestamp(m.timestampPath(source.ID))
			if timeErr != nil {
				updated = time.Time{}
			}
			loaded[source.ID] = makeLoaded(source, entries, updated)
		}
	}
	m.mu.Lock()
	m.loaded = loaded
	m.mu.Unlock()
	return nil
}

// MatchIP reports the first source that contains address. It never matches invalid addresses.
func (m *Manager) MatchIP(address netip.Addr) (string, bool) {
	if m == nil || !address.IsValid() {
		return "", false
	}
	address = address.Unmap()
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := sortedSourceIDs(m.loaded)
	for _, id := range ids {
		for _, prefix := range m.loaded[id].prefixes {
			if prefix.Contains(address) {
				return id, true
			}
		}
	}
	return "", false
}

// MatchDomain reports the first source matching a normalized hostname.
func (m *Manager) MatchDomain(host string) (string, bool) {
	if m == nil {
		return "", false
	}
	name, err := NormalizeDomain(host)
	if err != nil || name == "" {
		return "", false
	}
	return m.matchDomainName(name)
}

// MatchTargets checks the client IP and the allowed origin, email, and URL targets.
// It intentionally does not inspect the request Host header or perform reverse DNS.
func (m *Manager) MatchTargets(targets Targets) (string, bool) {
	if id, ok := m.MatchIP(targets.ClientIP); ok {
		return id, true
	}
	if target := firstNonEmpty(targets.Origin, targets.Referer); target != "" {
		if host, err := targetHost(target); err == nil {
			if id, ok := m.MatchDomain(host); ok {
				return id, true
			}
		}
	}
	for _, email := range targets.Emails {
		if host := emailDomain(email); host != "" {
			if id, ok := m.MatchDomain(host); ok {
				return id, true
			}
		}
	}
	for _, target := range targets.URLs {
		if host, err := targetHost(target); err == nil {
			if id, ok := m.MatchDomain(host); ok {
				return id, true
			}
		}
	}
	return "", false
}

// HealthChecks returns one check per active source. Missing or older-than-72-hour data is degraded.
func (m *Manager) HealthChecks(now time.Time) []Health {
	if m == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := sortedSourceIDs(m.loaded)
	checks := make([]Health, 0, len(ids))
	for _, id := range ids {
		item := m.loaded[id]
		check := Health{Name: "blocklist_" + id, Status: Freshness(item.updated, now), LastUpdate: item.updated, Entries: len(item.prefixes) + len(item.domains)}
		if !item.updated.IsZero() {
			check.Age = now.Sub(item.updated)
			if check.Age < 0 {
				check.Age = 0
			}
		}
		checks = append(checks, check)
	}
	return checks
}

// Freshness returns "ok" for an update no older than 72 hours and "degraded" otherwise.
func Freshness(updated, now time.Time) string {
	if updated.IsZero() {
		return "degraded"
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.Sub(updated) > MaxAge {
		return "degraded"
	}
	return "ok"
}

// HealthForSources includes checks for configured sources that have never loaded.
func (m *Manager) HealthForSources(cfg Config, now time.Time) []Health {
	checks := make(map[string]Health)
	for _, check := range m.HealthChecks(now) {
		checks[strings.TrimPrefix(check.Name, "blocklist_")] = check
	}
	sources, err := configuredSources(cfg)
	if err == nil && cfg.Enabled {
		for _, source := range sources {
			if !source.Enabled {
				continue
			}
			if _, ok := checks[source.ID]; !ok {
				checks[source.ID] = Health{Name: "blocklist_" + source.ID, Status: "degraded"}
			}
		}
	}
	ids := make([]string, 0, len(checks))
	for id := range checks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]Health, 0, len(ids))
	for _, id := range ids {
		out = append(out, checks[id])
	}
	return out
}

// ParseEntries parses one source and returns canonical entries plus the number of skipped lines.
func ParseEntries(kind EntryType, input io.Reader, trusted []netip.Prefix) ([]string, int, error) {
	allTrusted := append(append([]netip.Prefix(nil), alwaysTrustedPrefixes()...), trusted...)
	canonicalTrusted := allTrusted[:0]
	for _, prefix := range allTrusted {
		if normalized, ok := normalizePrefix(prefix); ok {
			canonicalTrusted = append(canonicalTrusted, normalized)
		}
	}
	return parseEntries(kind, input, canonicalTrusted)
}

// NormalizeDomain converts a hostname to an ASCII A-label and ignores IP literals.
func NormalizeDomain(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty domain")
	}
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return "", errors.New("invalid URL host")
		}
		value = parsed.Hostname()
	} else if strings.Contains(value, "@") {
		value = emailDomain(value)
	} else if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	} else if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		value = strings.Trim(value, "[]")
	}
	value = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	if address, err := netip.ParseAddr(value); err == nil && address.IsValid() {
		return "", nil
	}
	ascii, err := idna.Lookup.ToASCII(value)
	if err != nil || ascii == "" || len(ascii) > 253 {
		return "", errors.New("invalid domain")
	}
	for _, label := range strings.Split(ascii, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid domain")
		}
		for _, char := range label {
			if !((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-') {
				return "", errors.New("invalid domain")
			}
		}
	}
	return ascii, nil
}

func (m *Manager) updateSource(ctx context.Context, source Source) SourceResult {
	result := SourceResult{ID: source.ID}
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, source.URL, nil)
	if err != nil {
		result.Err = errors.New("invalid source request")
		return result
	}
	response, err := m.client.Do(request)
	if err != nil {
		result.Err = errors.New("source download failed")
		return result
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		result.Err = fmt.Errorf("source download returned HTTP %d", response.StatusCode)
		return result
	}
	reader := io.LimitReader(response.Body, maxDownloadSize+1)
	data, err := io.ReadAll(reader)
	if err != nil || len(data) > maxDownloadSize {
		result.Err = errors.New("source download could not be read within the size limit")
		return result
	}
	entries, skipped, err := parseEntries(source.Type, strings.NewReader(string(data)), m.trusted)
	result.Skipped = skipped
	if err != nil {
		result.Err = err
		return result
	}
	if len(entries) == 0 {
		result.Err = errors.New("source contains no valid entries")
		return result
	}
	canonical := []byte(strings.Join(entries, "\n") + "\n")
	old, oldErr := os.ReadFile(m.sourcePath(source.ID))
	if oldErr != nil && !errors.Is(oldErr, os.ErrNotExist) {
		result.Err = errors.New("existing source file could not be read")
		return result
	}
	hadOld := oldErr == nil
	oldTimestamp, timestampReadErr := os.ReadFile(m.timestampPath(source.ID))
	if timestampReadErr != nil && !errors.Is(timestampReadErr, os.ErrNotExist) {
		result.Err = errors.New("existing source timestamp could not be read")
		return result
	}
	hadOldTimestamp := timestampReadErr == nil
	if err := atomicWrite(m.sourcePath(source.ID), canonical); err != nil {
		result.Err = errors.New("source could not be atomically installed")
		return result
	}
	now := time.Now().UTC()
	if err := atomicWrite(m.timestampPath(source.ID), []byte(now.Format(time.RFC3339)+"\n")); err != nil {
		if hadOld {
			_ = atomicWrite(m.sourcePath(source.ID), old)
		} else {
			_ = os.Remove(m.sourcePath(source.ID))
		}
		if hadOldTimestamp {
			_ = atomicWrite(m.timestampPath(source.ID), oldTimestamp)
		} else {
			_ = os.Remove(m.timestampPath(source.ID))
		}
		result.Err = errors.New("source timestamp could not be recorded")
		return result
	}
	loaded := makeLoaded(source, entries, now)
	m.mu.Lock()
	m.loaded[source.ID] = loaded
	m.mu.Unlock()
	result.Updated = true
	result.Entries = len(entries)
	result.LastUpdate = now
	return result
}

func configuredSources(cfg Config) ([]Source, error) {
	sources := []Source{{ID: BuiltinID, Type: IP, URL: BuiltinURL, Enabled: true}}
	seen := map[string]bool{BuiltinID: true}
	for _, source := range cfg.ExtraSources {
		if source.ID == "" || !sourceIDPattern.MatchString(source.ID) || seen[source.ID] {
			return nil, errors.New("blocklist source IDs must be unique lowercase letters, digits, or underscores")
		}
		seen[source.ID] = true
		if source.Type != IP && source.Type != Domain {
			return nil, fmt.Errorf("blocklist source %s has an unsupported type", source.ID)
		}
		parsed, err := url.ParseRequestURI(source.URL)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
			return nil, fmt.Errorf("blocklist source %s URL must be HTTPS without credentials", source.ID)
		}
		sources = append(sources, source)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].ID < sources[j].ID })
	return sources, nil
}

func parseEntries(kind EntryType, input io.Reader, trusted []netip.Prefix) ([]string, int, error) {
	if kind != IP && kind != Domain {
		return nil, 0, errors.New("unsupported source type")
	}
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64*1024), maxLineSize)
	entries := make(map[string]struct{})
	skipped := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if index := strings.IndexAny(line, " \t;"); index >= 0 {
			line = line[:index]
		}
		if line == "" {
			continue
		}
		if kind == IP {
			prefix, err := parsePrefix(line)
			if err != nil || overlapsAny(prefix, trusted) {
				skipped++
				continue
			}
			entries[prefix.String()] = struct{}{}
		} else {
			entry, err := parseDomainEntry(line)
			if err != nil {
				skipped++
				continue
			}
			canonical := entry.name
			if entry.wildcard {
				canonical = "*." + canonical
			}
			entries[canonical] = struct{}{}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, skipped, errors.New("source contains an unreadable or oversized line")
	}
	result := make([]string, 0, len(entries))
	for entry := range entries {
		result = append(result, entry)
	}
	sort.Strings(result)
	return result, skipped, nil
}

func parsePrefix(value string) (netip.Prefix, error) {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		if normalized, ok := normalizePrefix(prefix); ok {
			return normalized, nil
		}
		return netip.Prefix{}, errors.New("invalid mapped address prefix")
	}
	address, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Prefix{}, err
	}
	address = address.Unmap()
	return netip.PrefixFrom(address, address.BitLen()), nil
}

func normalizePrefix(prefix netip.Prefix) (netip.Prefix, bool) {
	if !prefix.IsValid() {
		return netip.Prefix{}, false
	}
	prefix = prefix.Masked()
	if prefix.Addr().Is4In6() {
		if prefix.Bits() < 96 {
			return netip.Prefix{}, false
		}
		prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
	}
	return prefix.Masked(), true
}

func parseDomainEntry(value string) (domainEntry, error) {
	wildcard := strings.HasPrefix(value, "*.")
	if wildcard {
		value = strings.TrimPrefix(value, "*.")
	}
	name, err := NormalizeDomain(value)
	if err != nil || name == "" {
		return domainEntry{}, errors.New("invalid domain entry")
	}
	if wildcard {
		suffix, _ := publicsuffix.PublicSuffix(name)
		if name == suffix {
			return domainEntry{}, errors.New("wildcard cannot target a public suffix")
		}
	}
	return domainEntry{name: name, wildcard: wildcard}, nil
}

func (m *Manager) matchDomainName(name string) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, id := range sortedSourceIDs(m.loaded) {
		for _, entry := range m.loaded[id].domains {
			if name == entry.name || (entry.wildcard && strings.HasSuffix(name, "."+entry.name)) {
				return id, true
			}
		}
	}
	return "", false
}

func targetHost(target string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(target))
	if err != nil || parsed.Hostname() == "" {
		return "", errors.New("target has no hostname")
	}
	return parsed.Hostname(), nil
}

func emailDomain(email string) string {
	email = strings.TrimSpace(email)
	index := strings.LastIndexByte(email, '@')
	if index < 1 || index == len(email)-1 {
		return ""
	}
	return email[index+1:]
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func overlapsAny(candidate netip.Prefix, protected []netip.Prefix) bool {
	for _, prefix := range protected {
		if !candidate.IsValid() || !prefix.IsValid() || candidate.Addr().Is4() != prefix.Addr().Is4() {
			continue
		}
		if candidate.Contains(prefix.Addr()) || prefix.Contains(candidate.Addr()) {
			return true
		}
	}
	return false
}

func alwaysTrustedPrefixes() []netip.Prefix {
	values := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.168.0.0/16", "::/128", "::1/128", "fc00::/7", "fe80::/10",
	}
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefix, _ := netip.ParsePrefix(value)
		prefixes = append(prefixes, prefix)
	}
	return prefixes
}

func makeLoaded(source Source, entries []string, updated time.Time) loadedSource {
	loaded := loadedSource{source: source, updated: updated.UTC()}
	for _, value := range entries {
		if source.Type == IP {
			prefix, err := parsePrefix(value)
			if err == nil {
				loaded.prefixes = append(loaded.prefixes, prefix)
			}
		} else if entry, err := parseDomainEntry(value); err == nil {
			loaded.domains = append(loaded.domains, entry)
		}
	}
	sort.Slice(loaded.prefixes, func(i, j int) bool { return loaded.prefixes[i].String() < loaded.prefixes[j].String() })
	sort.Slice(loaded.domains, func(i, j int) bool { return loaded.domains[i].name < loaded.domains[j].name })
	return loaded
}

func sortedSourceIDs(sources map[string]loadedSource) []string {
	ids := make([]string, 0, len(sources))
	for id := range sources {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (m *Manager) sourcePath(id string) string { return filepath.Join(m.directory, id+".txt") }
func (m *Manager) timestampPath(id string) string {
	return filepath.Join(m.directory, id+".last_updated")
}

func readTimestamp(path string) (time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
}
