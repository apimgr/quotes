//go:build windows

package service

import (
	"golang.org/x/sys/windows"
)

func volumeCapacity(path string) (int64, error) {
	var available, total, free uint64
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(name, &available, &total, &free); err != nil {
		return 0, err
	}
	return int64(total), nil
}
