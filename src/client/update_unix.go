//go:build !windows

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func replaceCLIExecutablePlatform(tempPath string) error {
	currentPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_locate_executable"), err)
	}
	currentInfo, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_inspect_executable"), err)
	}
	source, err := os.Open(tempPath)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_open_download"), err)
	}
	defer source.Close()
	stage, err := os.CreateTemp(filepath.Dir(currentPath), ".quotes-cli-update-*")
	if err != nil {
		return fmt.Errorf("%s: %w", clientTextFormat("cli.update.error_permission", map[string]string{"path": currentPath}), err)
	}
	stagePath := stage.Name()
	defer func() {
		if removeErr := os.Remove(stagePath); removeErr != nil && !os.IsNotExist(removeErr) {
			fmt.Fprintln(os.Stderr, clientTextFormat("cli.update.warning.remove_staged", map[string]string{"path": stagePath, "error": removeErr.Error()}))
		}
	}()
	_, copyErr := io.Copy(stage, source)
	syncErr := stage.Sync()
	closeErr := stage.Close()
	if copyErr != nil {
		os.Remove(stagePath)
		return fmt.Errorf("%s: %w", clientText("cli.update.error_stage"), copyErr)
	}
	if syncErr != nil {
		os.Remove(stagePath)
		return fmt.Errorf("%s: %w", clientText("cli.update.error_sync"), syncErr)
	}
	if closeErr != nil {
		os.Remove(stagePath)
		return fmt.Errorf("%s: %w", clientText("cli.update.error_close"), closeErr)
	}
	if err := os.Chmod(stagePath, currentInfo.Mode().Perm()); err != nil {
		os.Remove(stagePath)
		return fmt.Errorf("%s: %w", clientText("cli.update.error_set_permissions"), err)
	}
	if err := os.Rename(stagePath, currentPath); err != nil {
		os.Remove(stagePath)
		return fmt.Errorf("%s: %w", clientTextFormat("cli.update.error_replace_executable", map[string]string{"path": currentPath}), err)
	}
	return nil
}

func reexecCLI() error {
	currentPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_locate_updated"), err)
	}
	return syscall.Exec(currentPath, append([]string{currentPath}, os.Args[1:]...), os.Environ())
}
