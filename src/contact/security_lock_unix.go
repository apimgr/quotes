//go:build !windows

package contact

import (
	"os"
	"syscall"
)

func lockSecurityRotationFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
}

func unlockSecurityRotationFile(file *os.File) error {
	return syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}
