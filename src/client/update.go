package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

type discoveredCLI struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type discoveryDocument struct {
	Version       string                   `json:"version"`
	CLIVersions   map[string]discoveredCLI `json:"cli_versions"`
	CLIMinVersion string                   `json:"cli_min_version"`
}

type minimumVersionError struct {
	minimum string
}

func (updateErr minimumVersionError) Error() string {
	return clientTextFormat("cli.update.minimum_required", map[string]string{"minimum": updateErr.minimum})
}

// checkForCLIUpdate checks the server's advertised version and enforces its minimum.
func checkForCLIUpdate(auto bool, command string) error {
	if serverURL == "" || !validServerURL(serverURL) {
		if command == "" {
			return nil
		}
		return errors.New(clientText("cli.update.server_required"))
	}
	request, err := http.NewRequest(http.MethodGet, strings.TrimRight(serverURL, "/")+"/api/autodiscover", nil)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_create_discovery"), err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", resolvedClientLanguage())
	request.Header.Set("User-Agent", "quotes-cli/"+Version)
	if apiToken != "" {
		request.Header.Set("Authorization", "Bearer "+apiToken)
	}
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_discover"), err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New(clientTextFormat("cli.update.error_discovery_status", map[string]string{"status": response.Status}))
	}
	var wrapper struct {
		OK   bool              `json:"ok"`
		Data discoveryDocument `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&wrapper); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_decode_discovery"), err)
	}
	if !wrapper.OK {
		return errors.New(clientText("cli.update.error_discovery_unsuccessful"))
	}
	if isSemanticVersion(Version) && isSemanticVersion(wrapper.Data.Version) {
		currentMajor, _, _ := parseSemanticVersion(Version)
		serverMajor, _, _ := parseSemanticVersion(wrapper.Data.Version)
		if currentMajor[0] != serverMajor[0] {
			_, _ = fmt.Fprintln(os.Stderr, clientTextFormat("cli.update.major_version_mismatch", map[string]string{
				"client": Version, "server": wrapper.Data.Version,
			}))
		}
	}
	remote := wrapper.Data.CLIVersions[runtime.GOOS+"-"+runtime.GOARCH]
	if remote.Version != "" && !isSemanticVersion(remote.Version) {
		return errors.New(clientText("cli.update.error_invalid_version"))
	}
	if remote.SHA256 != "" {
		if decoded, err := hex.DecodeString(remote.SHA256); err != nil || len(decoded) != sha256.Size {
			return errors.New(clientText("cli.update.error_invalid_checksum"))
		}
	}
	belowMinimum := wrapper.Data.CLIMinVersion != "" && compareVersions(Version, wrapper.Data.CLIMinVersion) < 0
	if belowMinimum && command != "yes" {
		auditCLIEvent("cli.update_forced", map[string]string{"current": Version, "minimum": wrapper.Data.CLIMinVersion})
		return minimumVersionError{minimum: wrapper.Data.CLIMinVersion}
	}
	if belowMinimum && (remote.Version == "" || remote.SHA256 == "" || compareVersions(remote.Version, wrapper.Data.CLIMinVersion) < 0) {
		return errors.New(clientTextFormat("cli.update.error_no_compatible_update", map[string]string{"minimum": wrapper.Data.CLIMinVersion}))
	}
	if remote.Version == "" || remote.SHA256 == "" {
		if command == "check" {
			_, err := fmt.Fprintln(os.Stdout, clientText("cli.update.none_available"))
			return err
		}
		return nil
	}
	if compareVersions(Version, remote.Version) >= 0 {
		if command == "check" {
			_, err := fmt.Fprintln(os.Stdout, clientTextFormat("cli.update.up_to_date", map[string]string{"version": Version}))
			return err
		}
		return nil
	}
	interactive := isInteractive()
	install := command == "yes" || (auto && !interactive)
	if command == "" && interactive {
		var answer string
		if _, err := fmt.Fprint(os.Stderr, clientTextFormat("cli.update.prompt", map[string]string{"available": remote.Version, "current": Version})); err != nil {
			return err
		}
		if _, err := fmt.Fscanln(os.Stdin, &answer); err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("%s: %w", clientText("cli.update.error_read_choice"), err)
		}
		install = strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
	}
	if !install {
		if command == "check" {
			_, err := fmt.Fprintln(os.Stdout, clientTextFormat("cli.update.available", map[string]string{"version": remote.Version}))
			return err
		}
		return nil
	}
	return downloadAndReplaceCLI(remote)
}

func downloadAndReplaceCLI(remote discoveredCLI) error {
	platform := runtime.GOOS + "-" + runtime.GOARCH
	if !validServerURL(serverURL) || !strings.HasPrefix(strings.ToLower(serverURL), "https://") || len(remote.SHA256) != 64 {
		return errors.New(clientText("cli.update.error_invalid_metadata"))
	}
	tempBase := filepath.Join(os.TempDir(), "apimgr")
	if err := os.MkdirAll(tempBase, 0700); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_create_temp_root"), err)
	}
	if err := os.Chmod(tempBase, 0700); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_secure_temp_root"), err)
	}
	tempDir, err := os.MkdirTemp(tempBase, "quotes-")
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_create_temp_dir"), err)
	}
	defer os.RemoveAll(tempDir)
	tempPath := filepath.Join(tempDir, "cli.update.tmp")
	name := "quotes-cli-" + platform
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	request, err := http.NewRequest(http.MethodGet, strings.TrimRight(serverURL, "/")+"/cli/binaries/"+name, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_create_download_request"), err)
	}
	request.Header.Set("User-Agent", "quotes-cli/"+Version)
	if apiToken != "" {
		request.Header.Set("Authorization", "Bearer "+apiToken)
	}
	response, err := (&http.Client{Timeout: 2 * time.Minute}).Do(request)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_download"), err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New(clientTextFormat("cli.update.error_download_status", map[string]string{"status": response.Status}))
	}
	file, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_create_update_file"), err)
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(response.Body, 512<<20))
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_save_update"), copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_close_update_file"), closeErr)
	}
	if !strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), remote.SHA256) {
		auditCLIEvent("cli.update_checksum_invalid", map[string]string{"version": remote.Version, "platform": platform})
		return errors.New(clientText("cli.update.error_checksum_mismatch"))
	}
	if err := replaceCLIExecutablePlatform(tempPath); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_replace_executable"), err)
	}
	auditCLIEvent("cli.update_completed", map[string]string{"old_version": Version, "new_version": remote.Version, "platform": platform})
	return reexecCLI()
}

func isInteractive() bool {
	return os.Getenv("TERM") != "dumb" && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func compareVersions(left, right string) int {
	aCore, aPre, aValid := parseSemanticVersion(left)
	bCore, bPre, bValid := parseSemanticVersion(right)
	if aValid != bValid {
		if aValid {
			return 1
		}
		return -1
	}
	for index := range aCore {
		if aCore[index] < bCore[index] {
			return -1
		}
		if aCore[index] > bCore[index] {
			return 1
		}
	}
	return comparePrerelease(aPre, bPre)
}

func isSemanticVersion(value string) bool {
	_, _, valid := parseSemanticVersion(value)
	return valid
}

func parseSemanticVersion(value string) ([3]int, string, bool) {
	var core [3]int
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "v")
	partsWithBuild := strings.SplitN(value, "+", 2)
	value = partsWithBuild[0]
	if len(partsWithBuild) == 2 && !validSemverIdentifiers(partsWithBuild[1], false) {
		return core, "", false
	}
	parts := strings.SplitN(value, "-", 2)
	segments := strings.Split(parts[0], ".")
	if len(segments) != len(core) {
		return core, "", false
	}
	for index, segment := range segments {
		if segment == "" || len(segment) > 1 && segment[0] == '0' {
			return core, "", false
		}
		for _, digit := range segment {
			if digit < '0' || digit > '9' {
				return core, "", false
			}
		}
		parsed, err := strconv.Atoi(segment)
		if err != nil {
			return core, "", false
		}
		core[index] = parsed
	}
	pre := ""
	if len(parts) == 2 {
		pre = parts[1]
		if !validSemverIdentifiers(pre, true) {
			return core, "", false
		}
	}
	return core, pre, true
}

func validSemverIdentifiers(value string, prerelease bool) bool {
	if value == "" {
		return false
	}
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return false
		}
		numeric := true
		for _, char := range identifier {
			if char < '0' || char > '9' {
				numeric = false
				if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || char == '-') {
					return false
				}
			}
		}
		if prerelease && numeric && len(identifier) > 1 && identifier[0] == '0' {
			return false
		}
	}
	return true
}

func comparePrerelease(left, right string) int {
	if left == right {
		return 0
	}
	if left == "" {
		return 1
	}
	if right == "" {
		return -1
	}
	leftIDs, rightIDs := strings.Split(left, "."), strings.Split(right, ".")
	limit := len(leftIDs)
	if len(rightIDs) < limit {
		limit = len(rightIDs)
	}
	for index := 0; index < limit; index++ {
		leftNumber, leftErr := strconv.Atoi(leftIDs[index])
		rightNumber, rightErr := strconv.Atoi(rightIDs[index])
		switch {
		case leftErr == nil && rightErr == nil && leftNumber < rightNumber:
			return -1
		case leftErr == nil && rightErr == nil && leftNumber > rightNumber:
			return 1
		case leftErr == nil && rightErr != nil:
			return -1
		case leftErr != nil && rightErr == nil:
			return 1
		case leftIDs[index] < rightIDs[index]:
			return -1
		case leftIDs[index] > rightIDs[index]:
			return 1
		}
	}
	if len(leftIDs) < len(rightIDs) {
		return -1
	}
	return 1
}

func auditCLIEvent(event string, fields map[string]string) {
	path, err := cliLogPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.update.audit_log"), err)
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.update.audit_log"), err)
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.update.audit_log"), err)
		return
	}
	line := map[string]interface{}{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "event": event, "fields": fields}
	encoded, marshalErr := json.Marshal(line)
	if marshalErr == nil {
		_, err = fmt.Fprintln(file, string(encoded))
	}
	closeErr := file.Close()
	if marshalErr != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.update.audit_log"), marshalErr)
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.update.audit_log"), err)
	} else if closeErr != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.update.audit_log"), closeErr)
	}
	if encoded != nil {
		fmt.Fprintln(os.Stderr, string(encoded))
	}
}
