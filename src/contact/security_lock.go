package contact

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func acquireSecurityRotationLock(path string) (*os.File, error) {
	path = filepath.Clean(path)
	if path == "." || path == string(filepath.Separator) {
		return nil, errors.New("security rotation lock path is invalid")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create security rotation lock directory: %w", err)
	}
	directoryInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("security rotation lock directory must be a real directory")
	}
	if err := os.Chmod(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("secure security rotation lock directory: %w", err)
	}
	info, err := os.Lstat(path)
	if err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return nil, errors.New("security rotation lock must be a regular file")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect security rotation lock: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open security rotation lock: %w", err)
	}
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure security rotation lock: %w", err)
	}
	if err := lockSecurityRotationFile(file); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("acquire security rotation lock: %w", err)
	}
	return file, nil
}

func releaseSecurityRotationLock(file *os.File) error {
	if file == nil {
		return nil
	}
	unlockErr := unlockSecurityRotationFile(file)
	closeErr := file.Close()
	return errors.Join(unlockErr, closeErr)
}
