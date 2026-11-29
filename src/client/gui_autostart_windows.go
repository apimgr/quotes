//go:build gui && windows

package main

import (
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/windows/registry"
)

const windowsRunKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func guiAutostartSupported() bool { return true }

func guiAutostartEnabled() bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, windowsRunKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer key.Close()
	_, _, err = key.GetStringValue("quotes-cli")
	return err == nil
}

func setGUIAutostart(enabled bool) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, windowsRunKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_open_login_settings"), err)
	}
	defer key.Close()
	if !enabled {
		if err := key.DeleteValue("quotes-cli"); err != nil && err != registry.ErrNotExist {
			return fmt.Errorf("%s: %w", clientText("cli.gui.error_remove_login_setting"), err)
		}
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_resolve_executable"), err)
	}
	if err := key.SetStringValue("quotes-cli", strconv.Quote(executable)); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.gui.error_save_login_setting"), err)
	}
	return nil
}
