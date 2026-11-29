package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/paths"
)

var releaseAPI = "https://api.github.com/repos/apimgr/quotes"

const maxReleaseResponse = 16 << 20
const maxUpdateBinary = 512 << 20

type Release struct {
	TagName     string         `json:"tag_name"`
	Prerelease  bool           `json:"prerelease"`
	PublishedAt time.Time      `json:"published_at"`
	Assets      []ReleaseAsset `json:"assets"`
}

type ReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

var updateHTTPClient = &http.Client{Timeout: 30 * time.Second}
var updateTempRoot = filepath.Join(os.TempDir(), paths.OrgName)
var executableLookup = os.Executable

// CheckForUpdate queries the project release channel and returns the newest eligible release.
func CheckForUpdate(ctx context.Context, currentVersion, branch string, buildEpoch int64) (*Release, error) {
	branch = normalizeBranch(branch)
	endpoint := releaseAPI + "/releases/latest"
	if branch != "stable" {
		endpoint = releaseAPI + "/releases"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := updateHTTPClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub Releases API returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReleaseResponse+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxReleaseResponse {
		return nil, fmt.Errorf("GitHub Releases response exceeds size limit")
	}
	var releases []Release
	if branch == "stable" {
		var latest Release
		if err := json.Unmarshal(body, &latest); err != nil {
			return nil, fmt.Errorf("decode latest release: %w", err)
		}
		releases = []Release{latest}
	} else if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("decode releases: %w", err)
	}
	for _, release := range releases {
		if !matchesBranch(release, branch) {
			continue
		}
		if release.TagName == "devel" {
			if release.PublishedAt.Unix() > buildEpoch {
				return &release, nil
			}
			continue
		}
		if sameVersion(release.TagName, currentVersion) {
			continue
		}
		return &release, nil
	}
	return nil, nil
}

func normalizeBranch(branch string) string {
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "beta":
		return "beta"
	case "devel", "daily", "rolling", "dev", "development":
		return "devel"
	default:
		return "stable"
	}
}

func matchesBranch(release Release, branch string) bool {
	if !release.Prerelease {
		return true
	}
	isBeta := strings.HasSuffix(release.TagName, "-beta")
	isDevel := release.TagName == "devel"
	switch branch {
	case "beta":
		return isBeta
	case "devel":
		return isBeta || isDevel
	default:
		return false
	}
}

func sameVersion(left, right string) bool {
	left = strings.TrimPrefix(strings.TrimSpace(left), "v")
	right = strings.TrimPrefix(strings.TrimSpace(right), "v")
	return left != "" && left == right
}

// InstallUpdate downloads the platform binary and replaces the current executable only after checksum verification.
func InstallUpdate(ctx context.Context, release *Release) error {
	assetName := "quotes-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		assetName += ".exe"
	}
	var binaryURL, checksumURL string
	for _, asset := range release.Assets {
		if asset.Name == assetName {
			binaryURL = asset.BrowserDownloadURL
		}
		if asset.Name == "sha256.txt" {
			checksumURL = asset.BrowserDownloadURL
		}
	}
	if binaryURL == "" || checksumURL == "" {
		return fmt.Errorf("release %s lacks the platform binary or sha256.txt", release.TagName)
	}
	tempParent := updateTempRoot
	if err := os.MkdirAll(tempParent, 0700); err != nil {
		return fmt.Errorf("create private update temp parent: %w", err)
	}
	if err := os.Chmod(tempParent, 0700); err != nil {
		return fmt.Errorf("secure update temp parent: %w", err)
	}
	tempDir, err := os.MkdirTemp(tempParent, "quotes-")
	if err != nil {
		return fmt.Errorf("create update temp directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	archive := filepath.Join(tempDir, "binary")
	if err := downloadUpdateFile(ctx, binaryURL, archive, maxUpdateBinary); err != nil {
		return err
	}
	checksums := filepath.Join(tempDir, "sha256.txt")
	if err := downloadUpdateFile(ctx, checksumURL, checksums, 1<<20); err != nil {
		return err
	}
	expected, err := readExpectedChecksum(checksums, assetName)
	if err != nil {
		return err
	}
	if err := verifyUpdateChecksum(archive, expected); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(archive, 0755); err != nil {
			return err
		}
	}
	current, err := executableLookup()
	if err != nil {
		return err
	}
	current, err = filepath.EvalSymlinks(current)
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	return replaceUpdateBinary(current, archive)
}

// CanReplaceExecutable reports whether the current executable directory can create an atomic replacement file.
func CanReplaceExecutable() bool {
	path, err := executableLookup()
	if err != nil {
		return false
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".quotes-update-check-")
	if err != nil {
		return false
	}
	name := file.Name()
	closeErr := file.Close()
	removeErr := os.Remove(name)
	return closeErr == nil && removeErr == nil
}

func downloadUpdateFile(ctx context.Context, address, destination string, limit int64) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := updateHTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s returned HTTP %d", filepath.Base(destination), response.StatusCode)
	}
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, io.LimitReader(response.Body, limit+1))
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("download %s: %w", filepath.Base(destination), copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	info, err := os.Stat(destination)
	if err != nil {
		return err
	}
	if info.Size() > limit {
		return fmt.Errorf("download %s exceeds size limit", filepath.Base(destination))
	}
	return nil
}

func readExpectedChecksum(filename, assetName string) (string, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == assetName {
			if len(fields[0]) != 64 {
				return "", fmt.Errorf("release checksum has invalid length")
			}
			if _, err := hex.DecodeString(fields[0]); err != nil {
				return "", fmt.Errorf("release checksum is invalid")
			}
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("release checksum list does not contain %s", assetName)
}

func verifyUpdateChecksum(filename, expected string) error {
	file, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if actual != expected {
		return fmt.Errorf("update checksum mismatch: expected %s, got %s", expected, actual)
	}
	return nil
}

func replaceUpdateBinary(current, downloaded string) error {
	staged := current + ".quotes-new"
	backup := current + ".quotes-old"
	if _, err := os.Lstat(staged); err == nil {
		return fmt.Errorf("staged update path already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Lstat(backup); err == nil {
		return fmt.Errorf("previous update backup path already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	input, err := os.Open(downloaded)
	if err != nil {
		return err
	}
	stagedMode := os.FileMode(0755)
	if runtime.GOOS == "windows" {
		stagedMode = 0700
	}
	output, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, stagedMode)
	if err != nil {
		_ = input.Close()
		return err
	}
	_, copyErr := io.Copy(output, input)
	inputErr, outputErr := input.Close(), output.Close()
	if copyErr != nil {
		_ = os.Remove(staged)
		return copyErr
	}
	if inputErr != nil {
		_ = os.Remove(staged)
		return inputErr
	}
	if outputErr != nil {
		_ = os.Remove(staged)
		return outputErr
	}
	if runtime.GOOS != "windows" {
		if err := os.Rename(staged, current); err != nil {
			_ = os.Remove(staged)
			return fmt.Errorf("replace executable: %w", err)
		}
		return nil
	}
	if err := os.Rename(current, backup); err != nil {
		_ = os.Remove(staged)
		return fmt.Errorf("stage current Windows executable: %w", err)
	}
	if err := os.Rename(staged, current); err != nil {
		_ = os.Rename(backup, current)
		_ = os.Remove(staged)
		return fmt.Errorf("install Windows executable: %w", err)
	}
	return nil
}
