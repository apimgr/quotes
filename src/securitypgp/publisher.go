package securitypgp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	keyserverStateFilename = "keyservers.state"
	keyserverMaxStateBytes = 1 << 20
	keyserverMaxResponse   = 64 << 10
	keyserverMaxAttempts   = 8
)

var keyserverLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type keyserverState struct {
	Status      string    `json:"status"`
	Attempts    int       `json:"attempts"`
	LastAttempt time.Time `json:"last_attempt,omitempty"`
	NextAttempt time.Time `json:"next_attempt,omitempty"`
	PublishedAt time.Time `json:"published_at,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
}

type keyserverStateFile struct {
	Version    int                                  `json:"version"`
	Keyservers map[string]map[string]keyserverState `json:"keyservers"`
}

// PublishResult reports a single keyserver submission without including key material.
type PublishResult struct {
	Host        string    `json:"host"`
	Fingerprint string    `json:"fingerprint"`
	Status      string    `json:"status"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"next_attempt,omitempty"`
	Error       string    `json:"error,omitempty"`
}

// PublishToKeyservers submits the current public key to configured keyservers
// that do not already have state for its fingerprint.
func (m *Manager) PublishToKeyservers(ctx context.Context, hosts []string) ([]PublishResult, error) {
	if m == nil {
		return nil, errors.New("security PGP manager is nil")
	}
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	key, metadata, err := m.PublicKey()
	if err != nil {
		return nil, err
	}
	state, err := m.readKeyserverState()
	if err != nil {
		return nil, err
	}
	results := make([]PublishResult, 0, len(hosts))
	now := time.Now().UTC()
	for _, rawHost := range hosts {
		host, err := normalizeKeyserverHost(rawHost)
		if err != nil {
			results = append(results, PublishResult{Host: strings.TrimSpace(rawHost), Fingerprint: metadata.Fingerprint, Status: "invalid", Error: err.Error()})
			continue
		}
		if entry, exists := state.Keyservers[metadata.Fingerprint][host]; exists {
			results = append(results, resultFor(host, metadata.Fingerprint, entry))
			continue
		}
		entry := keyserverState{Status: "pending"}
		result := submitKeyserver(ctx, host, string(key), metadata.Fingerprint)
		entry = applyPublishResult(entry, result, now)
		state.set(metadata.Fingerprint, host, entry)
		if err := m.writeKeyserverState(state); err != nil {
			return results, err
		}
		results = append(results, resultFor(host, metadata.Fingerprint, entry))
	}
	return results, nil
}

// RetryKeyservers retries only due pending submissions for the current key.
func (m *Manager) RetryKeyservers(ctx context.Context, hosts []string) ([]PublishResult, error) {
	if m == nil {
		return nil, errors.New("security PGP manager is nil")
	}
	m.publishMu.Lock()
	defer m.publishMu.Unlock()
	key, metadata, err := m.PublicKey()
	if errors.Is(err, ErrNoKey) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state, err := m.readKeyserverState()
	if err != nil {
		return nil, err
	}
	configured := make(map[string]struct{}, len(hosts))
	for _, rawHost := range hosts {
		host, parseErr := normalizeKeyserverHost(rawHost)
		if parseErr == nil {
			configured[host] = struct{}{}
		}
	}
	now := time.Now().UTC()
	entries := state.Keyservers[metadata.Fingerprint]
	orderedHosts := make([]string, 0, len(entries))
	for host, entry := range entries {
		if _, allowed := configured[host]; allowed && entry.Status == "pending" && !entry.NextAttempt.After(now) {
			orderedHosts = append(orderedHosts, host)
		}
	}
	sort.Strings(orderedHosts)
	results := make([]PublishResult, 0, len(orderedHosts))
	for _, host := range orderedHosts {
		entry := entries[host]
		result := submitKeyserver(ctx, host, string(key), metadata.Fingerprint)
		entry = applyPublishResult(entry, result, now)
		state.set(metadata.Fingerprint, host, entry)
		if err := m.writeKeyserverState(state); err != nil {
			return results, err
		}
		results = append(results, resultFor(host, metadata.Fingerprint, entry))
	}
	return results, nil
}

func (m *Manager) readKeyserverState() (keyserverStateFile, error) {
	state := keyserverStateFile{Version: 1, Keyservers: map[string]map[string]keyserverState{}}
	path := filepath.Join(m.directory, keyserverStateFilename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("inspect keyserver state: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > keyserverMaxStateBytes {
		return state, errors.New("keyserver state is not a bounded regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state, fmt.Errorf("read keyserver state: %w", err)
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("parse keyserver state: %w", err)
	}
	if state.Version != 1 {
		return state, errors.New("unsupported keyserver state version")
	}
	if state.Keyservers == nil {
		state.Keyservers = map[string]map[string]keyserverState{}
	}
	return state, nil
}

func (m *Manager) writeKeyserverState(state keyserverStateFile) error {
	if err := os.MkdirAll(m.directory, 0700); err != nil {
		return fmt.Errorf("create keyserver state directory: %w", err)
	}
	if err := os.Chmod(m.directory, 0700); err != nil {
		return fmt.Errorf("secure keyserver state directory: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode keyserver state: %w", err)
	}
	data = append(data, '\n')
	if len(data) > keyserverMaxStateBytes {
		return errors.New("keyserver state exceeds size limit")
	}
	file, err := os.CreateTemp(m.directory, ".keyservers-*.tmp")
	if err != nil {
		return fmt.Errorf("create keyserver state temporary file: %w", err)
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure keyserver state: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("write keyserver state: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync keyserver state: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close keyserver state: %w", err)
	}
	if err := os.Rename(tempPath, filepath.Join(m.directory, keyserverStateFilename)); err != nil {
		return fmt.Errorf("install keyserver state: %w", err)
	}
	if directory, err := os.Open(m.directory); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func (state *keyserverStateFile) set(fingerprint, host string, entry keyserverState) {
	if state.Keyservers == nil {
		state.Keyservers = map[string]map[string]keyserverState{}
	}
	if state.Keyservers[fingerprint] == nil {
		state.Keyservers[fingerprint] = map[string]keyserverState{}
	}
	state.Keyservers[fingerprint][host] = entry
}

func normalizeKeyserverHost(host string) (string, error) {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" || len(host) > 253 || strings.ContainsAny(host, ":/@?#\\[]") {
		return "", errors.New("keyserver must be a bare DNS host name")
	}
	if net.ParseIP(host) != nil {
		return "", errors.New("keyserver must be a DNS host name")
	}
	parsed, err := url.Parse("https://" + host)
	if err != nil || parsed.Host != host || parsed.Path != "" || parsed.User != nil {
		return "", errors.New("keyserver must be a bare DNS host name")
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", errors.New("keyserver must be a fully qualified DNS host name")
	}
	for _, label := range labels {
		if !keyserverLabel.MatchString(label) {
			return "", errors.New("keyserver contains an invalid DNS label")
		}
	}
	return host, nil
}

func submitKeyserver(ctx context.Context, host string, armored, fingerprint string) PublishResult {
	result := PublishResult{Host: host, Fingerprint: fingerprint, Status: "pending"}
	var endpoint, contentType string
	var body []byte
	if host == "keys.openpgp.org" {
		endpoint = "https://keys.openpgp.org/vks/v1/upload"
		contentType = "application/json"
		body, _ = json.Marshal(struct {
			KeyText string `json:"keytext"`
		}{KeyText: string(armored)})
	} else {
		endpoint = "https://" + host + "/pks/add"
		contentType = "application/x-www-form-urlencoded"
		body = []byte(url.Values{"keytext": {string(armored)}}.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		result.Error = safePublishError(err)
		return result
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Accept", "application/json, text/plain;q=0.9")
	client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		result.Error = safePublishError(err)
		return result
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, keyserverMaxResponse+1))
	closeErr := response.Body.Close()
	if readErr != nil {
		result.Error = safePublishError(readErr)
		return result
	}
	if closeErr != nil {
		result.Error = safePublishError(closeErr)
		return result
	}
	if len(responseBody) > keyserverMaxResponse {
		result.Error = "keyserver response exceeded size limit"
		return result
	}
	if response.StatusCode == http.StatusOK {
		if host == "keys.openpgp.org" {
			var vks struct {
				Fingerprint string `json:"key_fpr"`
				Status      string `json:"status"`
			}
			if err := json.Unmarshal(responseBody, &vks); err != nil || !strings.EqualFold(strings.ReplaceAll(vks.Fingerprint, " ", ""), fingerprint) || strings.TrimSpace(vks.Status) == "" {
				result.Error = "keyserver returned an invalid VKS submission response"
				return result
			}
		}
		result.Status = "published"
		return result
	}
	result.Error = fmt.Sprintf("keyserver returned HTTP %d", response.StatusCode)
	return result
}

func applyPublishResult(previous keyserverState, result PublishResult, now time.Time) keyserverState {
	previous.Attempts++
	previous.LastAttempt = now
	previous.LastError = result.Error
	switch {
	case result.Status == "published":
		previous.Status = "published"
		previous.PublishedAt = now
		previous.NextAttempt = time.Time{}
	case previous.Attempts >= keyserverMaxAttempts:
		previous.Status = "failed_final"
		previous.NextAttempt = time.Time{}
		log.Printf("ERROR PGP keyserver submission stopped host=%s attempt=%d error=%s", result.Host, previous.Attempts, result.Error)
	case result.Error != "" && isFinalPublishError(result.Error):
		previous.Status = "failed_final"
		previous.NextAttempt = time.Time{}
		log.Printf("ERROR PGP keyserver submission permanently rejected host=%s attempt=%d error=%s", result.Host, previous.Attempts, result.Error)
	default:
		previous.Status = "pending"
		previous.NextAttempt = now.Add(keyserverRetryDelay(previous.Attempts))
		log.Printf("WARN PGP keyserver submission failed host=%s attempt=%d next_attempt=%s error=%s", result.Host, previous.Attempts, previous.NextAttempt.Format(time.RFC3339), result.Error)
	}
	return previous
}

func isFinalPublishError(message string) bool {
	var code int
	if _, err := fmt.Sscanf(message, "keyserver returned HTTP %d", &code); err == nil {
		return code >= 400 && code < 500 && code != http.StatusTooManyRequests
	}
	return false
}

func keyserverRetryDelay(attempt int) time.Duration {
	delay := time.Minute
	for i := 1; i < attempt && delay < 6*time.Hour; i++ {
		delay *= 2
	}
	if delay > 6*time.Hour {
		return 6 * time.Hour
	}
	return delay
}

func resultFor(host, fingerprint string, state keyserverState) PublishResult {
	return PublishResult{Host: host, Fingerprint: fingerprint, Status: state.Status, Attempts: state.Attempts, NextAttempt: state.NextAttempt, Error: state.LastError}
}

func safePublishError(err error) string {
	if err == nil {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, err.Error())
	return strings.TrimSpace(clean)
}
