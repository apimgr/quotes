//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
		return fmt.Errorf("%s: %w", clientText("cli.update.error_stage"), copyErr)
	}
	if syncErr != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_sync"), syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_close"), closeErr)
	}
	if err := os.Chmod(stagePath, currentInfo.Mode().Perm()); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_set_permissions"), err)
	}
	backupPath := currentPath + ".old"
	if err := os.Rename(currentPath, backupPath); err != nil {
		return fmt.Errorf("%s: %w", clientTextFormat("cli.update.error_permission", map[string]string{"path": currentPath}), err)
	}
	if err := os.Rename(stagePath, currentPath); err != nil {
		if restoreErr := os.Rename(backupPath, currentPath); restoreErr != nil {
			return fmt.Errorf("%s: %w", clientTextFormat("cli.update.error_restore_executable", map[string]string{"path": currentPath, "error": err.Error()}), restoreErr)
		}
		return fmt.Errorf("%s: %w", clientTextFormat("cli.update.error_replace_executable", map[string]string{"path": currentPath}), err)
	}
	if err := os.Remove(backupPath); err != nil {
		fmt.Fprintln(os.Stderr, clientTextFormat("cli.update.warning.remove_old_executable", map[string]string{"path": backupPath, "error": err.Error()}))
	}
	return nil
}

func reexecCLI() error {
	currentPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.update.error_locate_updated"), err)
	}
	process := exec.Command(currentPath, os.Args[1:]...)
	process.Stdin, process.Stdout, process.Stderr = os.Stdin, os.Stdout, os.Stderr
	return process.Run()
}
