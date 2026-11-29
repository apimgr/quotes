package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/paths"
)

func TestCheckForUpdateSelectsChannelAndIgnoresCurrentRelease(t *testing.T) {
	originalAPI := releaseAPI
	releaseAPI = ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/releases/latest" {
			_, _ = w.Write([]byte(`{"tag_name":"v1.2.0","prerelease":false,"assets":[]}`))
			return
		}
		_, _ = w.Write([]byte(`[{"tag_name":"devel","prerelease":true,"published_at":"2026-01-02T00:00:00Z"},{"tag_name":"v1.2.0","prerelease":false},{"tag_name":"v1.3.0-beta","prerelease":true}]`))
	}))
	defer server.Close()
	releaseAPI = server.URL
	defer func() { releaseAPI = originalAPI }()
	ctx := context.Background()
	got, err := CheckForUpdate(ctx, "v1.2.0", "stable", 0)
	if err != nil || got != nil {
		t.Fatalf("stable current release = (%#v, %v), want no update", got, err)
	}
	got, err = CheckForUpdate(ctx, "v1.2.0", "beta", 0)
	if err != nil || got == nil || got.TagName != "v1.3.0-beta" {
		t.Fatalf("beta update = (%#v, %v)", got, err)
	}
	got, err = CheckForUpdate(ctx, "v1.2.0", "devel", 1767225600)
	if err != nil || got == nil || got.TagName != "devel" {
		t.Fatalf("devel update = (%#v, %v)", got, err)
	}
}

func TestBackupDestinationRejectsTraversal(t *testing.T) {
	dirs := testDirectories(t)
	for _, name := range []string{"../server.yml", "data/../../outside", `data/..\\outside`, "/etc/passwd", "other/file"} {
		if _, err := backupDestination(name, dirs); err == nil {
			t.Errorf("backupDestination(%q) accepted unsafe path", name)
		}
	}
}

func testDirectories(t *testing.T) paths.Directories {
	t.Helper()
	root := t.TempDir()
	return paths.Directories{Config: filepath.Join(root, "config"), Database: filepath.Join(root, "database"), Data: filepath.Join(root, "data"), SSL: filepath.Join(root, "ssl")}
}

func TestReadExpectedChecksum(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sha256.txt")
	const checksum = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(file, []byte(checksum+"  quotes-linux-amd64\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readExpectedChecksum(file, "quotes-linux-amd64")
	if err != nil || got != checksum {
		t.Fatalf("checksum = %q, %v", got, err)
	}
	if _, err := readExpectedChecksum(file, "other"); err == nil {
		t.Fatal("missing checksum was accepted")
	}
}

func TestInstallUpdateVerifiesAndReplacesOnlyTheConfiguredExecutable(t *testing.T) {
	originalClient, originalTempRoot, originalExecutable := updateHTTPClient, updateTempRoot, executableLookup
	t.Cleanup(func() {
		updateHTTPClient, updateTempRoot, executableLookup = originalClient, originalTempRoot, originalExecutable
	})
	root := t.TempDir()
	updateTempRoot = filepath.Join(root, "updates")
	current := filepath.Join(root, "quotes")
	if err := os.WriteFile(current, []byte("old binary"), 0700); err != nil {
		t.Fatal(err)
	}
	executableLookup = func() (string, error) { return current, nil }
	assetName := "quotes-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		assetName += ".exe"
	}
	updated := []byte("verified update binary")
	digest := sha256.Sum256(updated)
	checksum := hex.EncodeToString(digest[:])
	checksumBody := checksum + "  " + assetName + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/binary":
			_, _ = w.Write(updated)
		case "/sha256.txt":
			_, _ = fmt.Fprint(w, checksumBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	updateHTTPClient = server.Client()
	release := &Release{TagName: "v2.0.0", Assets: []ReleaseAsset{{Name: assetName, BrowserDownloadURL: server.URL + "/binary"}, {Name: "sha256.txt", BrowserDownloadURL: server.URL + "/sha256.txt"}}}
	if err := InstallUpdate(context.Background(), release); err != nil {
		t.Fatalf("InstallUpdate() rejected a valid release: %v", err)
	}
	got, err := os.ReadFile(current)
	if err != nil || string(got) != string(updated) {
		t.Fatalf("installed executable = %q, %v", got, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(current)
		if err != nil || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("updated executable is not executable: mode=%v err=%v", info, err)
		}
	} else if backup, err := os.ReadFile(current + ".quotes-old"); err != nil || string(backup) != "old binary" {
		t.Fatalf("Windows replacement backup = %q, %v", backup, err)
	}
	if !CanReplaceExecutable() {
		t.Fatal("CanReplaceExecutable() rejected a writable temporary executable directory")
	}

	if err := os.WriteFile(current, []byte("old binary"), 0700); err != nil {
		t.Fatal(err)
	}
	checksumBody = strings.Repeat("0", 64) + "  " + assetName + "\n"
	if err := InstallUpdate(context.Background(), release); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("InstallUpdate() with a mismatched checksum = %v", err)
	}
	got, err = os.ReadFile(current)
	if err != nil || string(got) != "old binary" {
		t.Fatalf("failed update altered the executable: %q, %v", got, err)
	}
	if err := InstallUpdate(context.Background(), &Release{TagName: "v2.0.0"}); err == nil || !strings.Contains(err.Error(), "lacks the platform binary") {
		t.Fatalf("InstallUpdate() accepted a release without required assets: %v", err)
	}
}
