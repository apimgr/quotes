//go:build gui && darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func guiAutostartSupported() bool { return true }

func guiAutostartEnabled() bool {
	path, err := guiAutostartPath()
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

func setGUIAutostart(enabled bool) error {
	path, err := guiAutostartPath()
	if err != nil {
		return err
	}
	if !enabled {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("%s: %w", clientText("cli.gui.error_remove_login_entry"), err)
		}
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_resolve_executable"), err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_resolve_absolute_path"), err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_create_login_directory"), err)
	}
	content := "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\"><dict><key>Label</key><string>org.apimgr.quotes-cli</string><key>ProgramArguments</key><array><string>" + xmlEscape(executable) + "</string></array><key>RunAtLoad</key><true/></dict></plist>\n"
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, []byte(content), 0600); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_write_login_entry"), err)
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_install_login_entry"), err)
	}
	return nil
}

func guiAutostartPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.error.resolve_user_home"), err)
	}
	return filepath.Join(home, "Library", "LaunchAgents", "org.apimgr.quotes-cli.plist"), nil
}

func xmlEscape(value string) string {
	value = strings.ReplaceAll(value, "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	value = strings.ReplaceAll(value, ">", "&gt;")
	return value
}
