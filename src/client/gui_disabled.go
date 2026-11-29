//go:build !gui || !(linux || darwin || windows)

package main

func runNativeGUI(configPath string) error {
	config, err := loadCLIConfig(configPath)
	if err != nil {
		return err
	}
	if config.Display.Mode == "auto" {
		return runTUI(configPath)
	}
	return clientUsageError{message: "gui_unavailable: rebuild with -tags gui on Linux, macOS, or Windows"}
}
