package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/logging"
	"github.com/apimgr/quotes/src/overlay"
	owners "github.com/apimgr/quotes/src/owner"
	"github.com/apimgr/quotes/src/paths"
)

type cliBinary struct {
	filename string
	version  string
	sha256   string
}

type cliVersion struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type originRegistry struct {
	mu      sync.RWMutex
	known   map[string]struct{}
	ordered []string
}

type originRegistryContextKey struct{}

func newOriginRegistry() *originRegistry {
	return &originRegistry{known: make(map[string]struct{})}
}

func (registry *originRegistry) add(origin string) {
	if registry == nil || origin == "" || isOverlayOrigin(origin) {
		return
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if _, exists := registry.known[origin]; exists || len(registry.ordered) >= 128 {
		return
	}
	registry.known[origin] = struct{}{}
	registry.ordered = append(registry.ordered, origin)
}

func (registry *originRegistry) list() []string {
	if registry == nil {
		return nil
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return append([]string(nil), registry.ordered...)
}

func rememberDiscoveryOrigins(next http.Handler, registry *originRegistry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(context.WithValue(r.Context(), originRegistryContextKey{}, registry))
		trusted, _ := r.Context().Value(trustedProxyContextKey{}).(bool)
		if trusted {
			registry.add(requestOrigin(r))
		}
		next.ServeHTTP(w, r)
	})
}

func autodiscoverHandler(version string, registry *originRegistry, tor *overlay.TorManager, i2p *overlay.I2PManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		binaries, warnings := discoverCLIBinaries()
		for _, filename := range warnings {
			if logger := requestLogger(r); logger != nil {
				_ = logger.Log(logging.KindServer, logging.Event{Level: "warn", Message: "CLI binary checksum mismatch", Fields: map[string]any{"file": filename}})
			}
		}
		cliVersions := make(map[string]cliVersion, len(binaries))
		for platform, binary := range binaries {
			cliVersions[platform] = cliVersion{Version: binary.version, SHA256: binary.sha256}
		}
		response := map[string]interface{}{
			"name":            paths.ProjectName,
			"version":         version,
			"api":             map[string]string{"current_version": apiVersion},
			"urls":            discoveryURLs(r, registry),
			"cli_versions":    cliVersions,
			"cli_min_version": strings.TrimSpace(config.Get().Server.Update.CLIMinVersion),
		}
		if config.Get().Server.Tor.Expose && tor != nil {
			if address := tor.Status().Hostname; strings.HasSuffix(address, ".onion") {
				response["onion"] = address
			}
		}
		if config.Get().Server.I2P.Expose && i2p != nil {
			if address := i2p.Status().Hostname; strings.HasSuffix(address, ".b32.i2p") {
				response["i2p"] = address
			}
		}
		writeSuccess(w, response)
	}
}

func discoveryURLs(r *http.Request, registry *originRegistry) []string {
	urls := make([]string, 0, 8)
	seen := make(map[string]struct{})
	add := func(origin string) {
		if origin == "" || isOverlayOrigin(origin) {
			return
		}
		if _, exists := seen[origin]; exists {
			return
		}
		seen[origin] = struct{}{}
		urls = append(urls, origin)
	}
	add(requestOrigin(r))
	for _, domain := range domainList(os.Getenv("DOMAIN")) {
		add(configuredOrigin(domain, requestScheme(r)))
	}
	for _, origin := range registry.list() {
		add(origin)
	}
	return urls
}

func configuredOrigin(value, defaultScheme string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if !strings.Contains(value, "://") {
		if defaultScheme != "http" && defaultScheme != "https" {
			defaultScheme = "https"
		}
		value = defaultScheme + "://" + value
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.Host == "" || !validRequestHost(parsed.Host) || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host
}

func isOverlayOrigin(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return strings.HasSuffix(host, ".onion") || strings.HasSuffix(host, ".b32.i2p")
}

func discoverCLIBinaries() (map[string]cliBinary, []string) {
	return discoverCLIBinariesFromDirectory(cliBinaryDirectory())
}

func discoverCLIBinariesFromDirectory(directory string) (map[string]cliBinary, []string) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return map[string]cliBinary{}, nil
	}
	versionBytes, err := os.ReadFile(filepath.Join(directory, "version.txt"))
	if err != nil {
		return map[string]cliBinary{}, nil
	}
	version := strings.TrimSpace(string(versionBytes))
	if version == "" {
		return map[string]cliBinary{}, nil
	}
	checksums, err := readCLIChecksums(filepath.Join(directory, "sha256.txt"))
	if err != nil {
		return map[string]cliBinary{}, nil
	}
	binaries := make(map[string]cliBinary)
	warnings := make([]string, 0)
	for _, entry := range entries {
		platform, ok := cliBinaryPlatform(entry.Name())
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		listedHash, exists := checksums[entry.Name()]
		if !exists {
			warnings = append(warnings, entry.Name())
			continue
		}
		file, err := os.Open(filepath.Join(directory, entry.Name()))
		if err != nil {
			continue
		}
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if copyErr != nil || closeErr != nil {
			continue
		}
		actualHash := hex.EncodeToString(hash.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(strings.ToLower(listedHash)), []byte(actualHash)) != 1 {
			warnings = append(warnings, entry.Name())
			continue
		}
		binaries[platform] = cliBinary{filename: entry.Name(), version: version, sha256: actualHash}
	}
	return binaries, warnings
}

func readCLIChecksums(path string) (map[string]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	checksums := make(map[string]string)
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields[0]) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			continue
		}
		name := strings.TrimLeft(fields[len(fields)-1], "*")
		if filepath.Base(name) != name || name == "." || name == ".." {
			continue
		}
		checksums[name] = strings.ToLower(fields[0])
	}
	return checksums, nil
}

func cliBinaryPlatform(filename string) (string, bool) {
	prefix := paths.ProjectName + "-cli-"
	if !strings.HasPrefix(filename, prefix) || strings.ContainsAny(filename, `/\\`) {
		return "", false
	}
	platform := strings.TrimPrefix(filename, prefix)
	platform = strings.TrimSuffix(platform, ".exe")
	for _, supported := range []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64", "windows-arm64", "freebsd-amd64", "freebsd-arm64"} {
		if platform == supported && (strings.HasSuffix(filename, ".exe") == strings.HasPrefix(platform, "windows-")) {
			return platform, true
		}
	}
	return "", false
}

func cliBinaryDirectory() string {
	directory := strings.TrimSpace(config.Get().CLI.BinaryDownload.Dir)
	dataDirectory := paths.GetDirectories().Data
	if directory == "" {
		directory = filepath.Join(dataDirectory, "cli")
	} else {
		directory = strings.ReplaceAll(directory, "{data_dir}", dataDirectory)
		if !filepath.IsAbs(directory) {
			directory = filepath.Join(dataDirectory, directory)
		}
	}
	return filepath.Clean(directory)
}

func cliBinaryDownloadHandler(ownerService *owners.Service, operatorToken string) http.HandlerFunc {
	return cliBinaryDownloadHandlerWithSettings(ownerService, operatorToken, cliBinaryDirectory, func() bool {
		return config.Get().CLI.BinaryDownload.RequireAuth
	})
}

func cliBinaryDownloadHandlerWithSettings(ownerService *owners.Service, operatorToken string, directory func() string, requireAuth func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		filename := r.PathValue("filename")
		binaryDirectory := directory()
		binaries, warnings := discoverCLIBinariesFromDirectory(binaryDirectory)
		for _, warning := range warnings {
			if logger := requestLogger(r); logger != nil {
				_ = logger.Log(logging.KindServer, logging.Event{Level: "warn", Message: "CLI binary checksum mismatch", Fields: map[string]any{"file": warning}})
			}
		}
		var binary cliBinary
		for _, candidate := range binaries {
			if candidate.filename == filename {
				binary = candidate
				break
			}
		}
		if binary.filename == "" {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "CLI binary not found", nil)
			return
		}
		if requireAuth() && !validCLIDownloadCredential(r, ownerService, operatorToken) {
			if isOurCLI(r.UserAgent()) {
				token := bearerToken(r)
				details := map[string]any{"user_agent": r.UserAgent()}
				if token != "" {
					details["token_prefix"] = tokenPrefix(token)
				}
				auditRequest(r, logging.AuditRecord{Event: "cli.token_rejected", Category: "authentication", Severity: "warn", Actor: logging.Actor{Type: "cli"}, Details: details, Source: "api", Result: "failure"})
			}
			writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Authentication required", nil)
			return
		}
		file, err := os.Open(filepath.Join(binaryDirectory, binary.filename))
		if err != nil {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "CLI binary not found", nil)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "CLI binary not found", nil)
			return
		}
		hash := sha256.New()
		if _, err := io.Copy(hash, file); err != nil || subtle.ConstantTimeCompare([]byte(hex.EncodeToString(hash.Sum(nil))), []byte(binary.sha256)) != 1 {
			if logger := requestLogger(r); logger != nil {
				_ = logger.Log(logging.KindServer, logging.Event{Level: "warn", Message: "CLI binary checksum mismatch", Fields: map[string]any{"file": binary.filename}})
			}
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "CLI binary not found", nil)
			return
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "CLI binary not found", nil)
			return
		}
		platform, _ := cliBinaryPlatform(binary.filename)
		auditRequest(r, logging.AuditRecord{Event: "cli.update_started", Category: "system", Severity: "info", Actor: logging.Actor{Type: "cli"}, Target: &logging.Target{Type: "cli_binary", ID: platform}, Details: map[string]any{"os_arch": platform, "version": binary.version, "client_ip": clientIP(r)}, Source: "api", Result: "success"})
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, binary.filename))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, binary.filename, info.ModTime(), file)
	}
}

func validCLIDownloadCredential(r *http.Request, ownerService *owners.Service, operatorToken string) bool {
	token := bearerToken(r)
	if token == "" {
		return false
	}
	if ownerService != nil {
		if _, err := ownerService.Authenticate(r.Context(), token); err == nil {
			return true
		}
	}
	return operatorToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(operatorToken)) == 1
}

func bearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) < len("Bearer ") || !strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[len("Bearer "):])
}
