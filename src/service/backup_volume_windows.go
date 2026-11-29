//go:build windows

package service

import (
	"os"
	"os/user"

	"golang.org/x/sys/windows"
)

func volumeStats(path string) (total, available int64, err error) {
	var availableBytes, totalBytes, free uint64
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(name, &availableBytes, &totalBytes, &free); err != nil {
		return 0, 0, err
	}
	return int64(totalBytes), int64(availableBytes), nil
}

func volumeCapacity(path string) (int64, error) {
	total, _, err := volumeStats(path)
	return total, err
}

func directoryOwnerName(info os.FileInfo) string {
	if owner, err := user.Current(); err == nil {
		return owner.Username
	}
	return "unknown"
}
