//go:build !windows

package paths

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func processMatches(pid int, expected string) (bool, bool) {
	err := syscall.Kill(pid, 0)
	if err != nil && err != syscall.EPERM {
		return false, false
	}
	link := "/proc/" + strconv.Itoa(pid) + "/exe"
	if target, readErr := os.Readlink(link); readErr == nil {
		return true, strings.TrimSuffix(filepath.Base(target), " (deleted)") == expected
	}
	output, psErr := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if psErr != nil {
		return false, false
	}
	return true, filepath.Base(strings.TrimSpace(string(output))) == expected
}
