package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// AcquirePIDFile rejects a live Quotes process and replaces malformed or stale files.
func AcquirePIDFile(path string) error {
	if path == "" {
		return fmt.Errorf("PID file path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("create PID directory: %w", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			if _, writeErr := file.WriteString(strconv.Itoa(os.Getpid()) + "\n"); writeErr != nil {
				_ = file.Close()
				_ = os.Remove(path)
				return fmt.Errorf("write PID file: %w", writeErr)
			}
			if closeErr := file.Close(); closeErr != nil {
				_ = os.Remove(path)
				return fmt.Errorf("close PID file: %w", closeErr)
			}
			return nil
		}
		if !os.IsExist(err) {
			return fmt.Errorf("create PID file: %w", err)
		}
		live, _, checkErr := CheckPIDFile(path)
		if checkErr != nil {
			return checkErr
		}
		if live {
			return fmt.Errorf("quotes is already running")
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove stale PID file: %w", err)
		}
	}
	return fmt.Errorf("could not claim PID file %s", path)
}

// CheckPIDFile removes corrupt, stale, and PID-reused files.
func CheckPIDFile(path string) (bool, int, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read PID file: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid < 1 {
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return false, 0, fmt.Errorf("remove corrupt PID file: %w", removeErr)
		}
		return false, 0, nil
	}
	live, matches := processMatches(pid, "quotes")
	if !live || !matches {
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			return false, 0, fmt.Errorf("remove stale PID file: %w", removeErr)
		}
		return false, 0, nil
	}
	return true, pid, nil
}

func RemovePIDFile(path string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read PID file before removal: %w", err)
	}
	if strings.TrimSpace(string(data)) != strconv.Itoa(os.Getpid()) {
		return fmt.Errorf("PID file no longer belongs to this process")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove PID file: %w", err)
	}
	return nil
}
