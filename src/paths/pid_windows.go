//go:build windows

package paths

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func processMatches(pid int, expected string) (bool, bool) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false, false
	}
	defer windows.CloseHandle(handle)
	buffer := make([]uint16, 32768)
	size := uint32(len(buffer))
	if err := windows.QueryFullProcessImageName(handle, 0, &buffer[0], &size); err != nil {
		return false, false
	}
	name := strings.TrimSuffix(filepath.Base(windows.UTF16ToString(buffer[:size])), ".exe")
	return true, strings.EqualFold(name, expected)
}
