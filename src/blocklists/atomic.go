package blocklists

import (
	"errors"
	"os"
	"path/filepath"
)

func atomicWrite(path string, contents []byte) error {
	directory := filepath.Dir(path)
	file, err := os.CreateTemp(directory, ".blocklist-update-*")
	if err != nil {
		return errors.New("create temporary blocklist file")
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return errors.New("secure temporary blocklist file")
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		return errors.New("write temporary blocklist file")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return errors.New("sync temporary blocklist file")
	}
	if err := file.Close(); err != nil {
		return errors.New("close temporary blocklist file")
	}
	if err := atomicReplace(temporary, path); err != nil {
		return errors.New("replace blocklist file")
	}
	if dir, err := os.Open(directory); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}
