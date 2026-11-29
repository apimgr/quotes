//go:build gui && linux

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
	content := "[Desktop Entry]\nType=Application\nName=" + clientText("cli.gui.client_subtitle") + "\nExec=" + desktopQuote(executable) + "\nTerminal=true\nX-GNOME-Autostart-enabled=true\n"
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
	return filepath.Join(home, ".config", "autostart", "quotes-cli.desktop"), nil
}

func desktopQuote(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\"", "\\\"")
	return "\"" + value + "\""
}
