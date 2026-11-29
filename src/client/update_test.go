package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		left, right string
		want        int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.2.0", "1.1.9", 1},
		{"2.0.0", "2.1.0", -1},
		{"v1.10.0", "1.9.99", 1},
		{"1.0.0-beta.2", "1.0.0-beta.10", -1},
		{"1.0.0-rc.1", "1.0.0", -1},
		{"dev", "1.0.0", -1},
	}
	for _, test := range tests {
		if got := compareVersions(test.left, test.right); got != test.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", test.left, test.right, got, test.want)
		}
	}
}

func TestCheckForCLIUpdateWarnsOnlyOnMajorVersionMismatch(t *testing.T) {
	originalURL, originalVersion, originalStderr := serverURL, Version, os.Stderr
	t.Cleanup(func() { serverURL, Version, os.Stderr = originalURL, originalVersion, originalStderr })
	Version = "1.2.3"
	for _, test := range []struct {
		name, serverVersion string
		wantWarning         bool
	}{
		{name: "major mismatch", serverVersion: "2.0.0", wantWarning: true},
		{name: "minor mismatch", serverVersion: "1.3.0"},
		{name: "patch mismatch", serverVersion: "1.2.4"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				_, _ = io.WriteString(writer, `{"ok":true,"data":{"version":"`+test.serverVersion+`","cli_versions":{}}}`)
			}))
			defer server.Close()
			serverURL = server.URL
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			os.Stderr = writer
			if err := checkForCLIUpdate(false, ""); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			os.Stderr = originalStderr
			warning, err := io.ReadAll(reader)
			_ = reader.Close()
			if err != nil {
				t.Fatal(err)
			}
			gotWarning := len(warning) != 0
			if gotWarning != test.wantWarning {
				t.Fatalf("warning = %q, want warning %t", warning, test.wantWarning)
			}
		})
	}
}

func TestSemanticVersionValidationAndPrereleaseOrdering(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{"1.2.3", true}, {"v1.2.3-rc.1+build.5", true}, {"0.0.0", true},
		{"", false}, {"1.2", false}, {"1.2.3.4", false}, {"01.2.3", false},
		{"1.02.3", false}, {"1.2.03", false}, {"1.2.x", false},
		{"1.2.3-", false}, {"1.2.3-rc..1", false}, {"1.2.3-01", false},
		{"1.2.3+", false}, {"1.2.3+build..5", false}, {"1.2.3+bad_thing", false},
	} {
		if got := isSemanticVersion(test.value); got != test.valid {
			t.Errorf("isSemanticVersion(%q) = %t, want %t", test.value, got, test.valid)
		}
	}
	for _, test := range []struct {
		left, right string
		want        int
	}{
		{"1.0.0-1", "1.0.0-2", -1},
		{"1.0.0-alpha", "1.0.0-1", 1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0-alpha", "1.0.0-beta", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.1.1", -1},
		{"1.0.0", "1.0.0-alpha", 1},
	} {
		if got := compareVersions(test.left, test.right); got != test.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", test.left, test.right, got, test.want)
		}
	}
}

func TestCheckForCLIUpdateDiscoveryValidation(t *testing.T) {
	originalURL, originalVersion := serverURL, Version
	originalLanguage := clientLanguage
	t.Cleanup(func() { serverURL, Version, clientLanguage = originalURL, originalVersion, originalLanguage })
	t.Setenv("HOME", t.TempDir())
	clientLanguage = "en"
	Version = "1.0.0"
	if err := checkForCLIUpdate(false, ""); err != nil {
		t.Fatalf("automatic check without server: %v", err)
	}
	if err := checkForCLIUpdate(false, "check"); err == nil || !strings.Contains(err.Error(), "required to check for updates") {
		t.Fatalf("explicit check without server error = %v", err)
	}
	for _, test := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"http failure", ``, http.StatusServiceUnavailable, clientTextFormat("cli.update.error_discovery_status", map[string]string{"status": "503 Service Unavailable"})},
		{"invalid JSON", `{`, http.StatusOK, clientText("cli.update.error_decode_discovery")},
		{"unsuccessful envelope", `{"ok":false}`, http.StatusOK, clientText("cli.update.error_discovery_unsuccessful")},
		{"bad version", `{"ok":true,"data":{"cli_versions":{"linux-amd64":{"version":"latest"}}}}`, http.StatusOK, clientText("cli.update.error_invalid_version")},
		{"bad checksum", `{"ok":true,"data":{"cli_versions":{"linux-amd64":{"version":"2.0.0","sha256":"bad"}}}}`, http.StatusOK, clientText("cli.update.error_invalid_checksum")},
		{"forced minimum", `{"ok":true,"data":{"cli_min_version":"2.0.0","cli_versions":{"linux-amd64":{"version":"2.0.0","sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}}}`, http.StatusOK, clientTextFormat("cli.update.minimum_required", map[string]string{"minimum": "2.0.0"})},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path != "/api/autodiscover" {
					t.Errorf("discovery request path = %q", request.URL.Path)
				}
				writer.WriteHeader(test.status)
				body := strings.ReplaceAll(test.body, "linux-amd64", runtime.GOOS+"-"+runtime.GOARCH)
				_, _ = writer.Write([]byte(body))
			}))
			defer server.Close()
			serverURL = server.URL
			err := checkForCLIUpdate(false, "check")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("checkForCLIUpdate() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestUpdateMetadataAndInteractiveDetection(t *testing.T) {
	originalURL := serverURL
	t.Cleanup(func() { serverURL = originalURL })
	for _, test := range []struct {
		server string
		sha    string
	}{
		{"http://quotes.example", strings.Repeat("a", 64)},
		{"https://quotes.example", "short"},
	} {
		serverURL = test.server
		if err := downloadAndReplaceCLI(discoveredCLI{Version: "2.0.0", SHA256: test.sha}); err == nil || !strings.Contains(err.Error(), "Update metadata is invalid.") {
			t.Errorf("invalid metadata error = %v", err)
		}
	}
	t.Setenv("TERM", "dumb")
	if isInteractive() {
		t.Fatal("TERM=dumb was reported as interactive")
	}
}
