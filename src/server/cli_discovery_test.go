package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverCLIBinariesRequiresMatchingReleaseMetadata(t *testing.T) {
	directory := t.TempDir()
	filename := "quotes-cli-linux-amd64"
	binary := []byte("release binary")
	if err := os.WriteFile(filepath.Join(directory, filename), binary, 0600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(binary)
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	checksums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(hash[:]), filename)
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(checksums), 0600); err != nil {
		t.Fatal(err)
	}

	versions, warnings := discoverCLIBinariesFromDirectory(directory)
	if len(warnings) != 0 {
		t.Fatalf("valid release warnings = %v", warnings)
	}
	if got := versions["linux-amd64"]; got.version != "1.2.3" || got.sha256 != hex.EncodeToString(hash[:]) || got.filename != filename {
		t.Fatalf("discovered release = %+v", got)
	}

	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(strings.Repeat("0", 64)+"  "+filename+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	versions, warnings = discoverCLIBinariesFromDirectory(directory)
	if len(versions) != 0 || len(warnings) != 1 || warnings[0] != filename {
		t.Fatalf("mismatched release versions=%v warnings=%v", versions, warnings)
	}
}

func TestCLIBinaryPlatformUsesReleaseNames(t *testing.T) {
	for filename, want := range map[string]string{
		"quotes-cli-linux-amd64":       "linux-amd64",
		"quotes-cli-darwin-arm64":      "darwin-arm64",
		"quotes-cli-windows-amd64.exe": "windows-amd64",
	} {
		got, ok := cliBinaryPlatform(filename)
		if !ok || got != want {
			t.Errorf("cliBinaryPlatform(%q) = %q, %t; want %q", filename, got, ok, want)
		}
	}
	for _, filename := range []string{"quotes-cli-windows-amd64", "quotes-cli-linux-amd64.exe", "quotes-cli-linux-amd64/../other", "other-cli-linux-amd64"} {
		if platform, ok := cliBinaryPlatform(filename); ok {
			t.Errorf("cliBinaryPlatform(%q) accepted %q", filename, platform)
		}
	}
}

func TestCLIBinaryDownloadServesVerifiedPublicReleaseAndCanRequireAuth(t *testing.T) {
	directory := t.TempDir()
	filename := "quotes-cli-linux-amd64"
	binary := []byte("verified CLI release")
	if err := os.WriteFile(filepath.Join(directory, filename), binary, 0600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(binary)
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(fmt.Sprintf("%s  %s\n", hex.EncodeToString(hash[:]), filename)), 0600); err != nil {
		t.Fatal(err)
	}
	getDirectory := func() string { return directory }
	publicHandler := cliBinaryDownloadHandlerWithSettings(nil, "", getDirectory, func() bool { return false })
	publicMux := http.NewServeMux()
	publicMux.HandleFunc("GET /cli/binaries/{filename}", publicHandler)
	publicResponse := httptest.NewRecorder()
	publicMux.ServeHTTP(publicResponse, httptest.NewRequest(http.MethodGet, "/cli/binaries/"+filename, nil))
	if publicResponse.Code != http.StatusOK || publicResponse.Body.String() != string(binary) {
		t.Fatalf("public binary response: status=%d body=%q", publicResponse.Code, publicResponse.Body.String())
	}
	if publicResponse.Header().Get("Content-Disposition") == "" || publicResponse.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("binary response security headers = %v", publicResponse.Header())
	}

	protectedHandler := cliBinaryDownloadHandlerWithSettings(nil, "", getDirectory, func() bool { return true })
	protectedMux := http.NewServeMux()
	protectedMux.HandleFunc("GET /cli/binaries/{filename}", protectedHandler)
	unauthorized := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/cli/binaries/"+filename, nil)
	request.Header.Set("User-Agent", "quotes-cli/1.0.0")
	protectedMux.ServeHTTP(unauthorized, request)
	if unauthorized.Code != http.StatusUnauthorized || !strings.Contains(unauthorized.Body.String(), "Authentication is required or the credential is invalid.") {
		t.Fatalf("protected binary response: status=%d body=%q", unauthorized.Code, unauthorized.Body.String())
	}
}

func TestAutodiscoverUsesEnvelopeAndOmitsOverlayOriginsFromURLs(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example,mirror.example")
	request := httptest.NewRequest("GET", "https://quotes.example/api/autodiscover", nil)
	request.RemoteAddr = "192.0.2.10:1234"
	response := httptest.NewRecorder()
	autodiscoverHandler("1.2.3", newOriginRegistry(), nil, nil).ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("autodiscover status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		OK   bool `json:"ok"`
		Data struct {
			Name          string            `json:"name"`
			Version       string            `json:"version"`
			API           map[string]string `json:"api"`
			URLs          []string          `json:"urls"`
			CLIVersions   map[string]any    `json:"cli_versions"`
			CLIMinVersion string            `json:"cli_min_version"`
			Onion         string            `json:"onion"`
			I2P           string            `json:"i2p"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.OK || payload.Data.Name != "quotes" || payload.Data.Version != "1.2.3" || payload.Data.API["current_version"] != apiVersion {
		t.Fatalf("autodiscover identity = %+v", payload)
	}
	if len(payload.Data.URLs) < 2 || payload.Data.URLs[0] != "https://quotes.example" || payload.Data.URLs[1] != "https://mirror.example" {
		t.Fatalf("autodiscover URLs = %v", payload.Data.URLs)
	}
	if payload.Data.Onion != "" || payload.Data.I2P != "" {
		t.Fatalf("unconfigured overlay addresses were exposed: onion=%q i2p=%q", payload.Data.Onion, payload.Data.I2P)
	}
	for _, origin := range payload.Data.URLs {
		if strings.Contains(origin, ".onion") || strings.Contains(origin, ".b32.i2p") {
			t.Errorf("overlay address appeared in public origins: %q", origin)
		}
	}
}
