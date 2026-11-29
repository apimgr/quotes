//go:build windows

package display

import "golang.org/x/sys/windows"

func (env *DisplayEnv) detectPlatformDisplay() {
	var sessionID uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sessionID); err != nil || sessionID == 0 {
		env.HasDisplay, env.DisplayType = false, "none"
		return
	}
	// Interactive user sessions have a desktop even when launched without a console.
	env.HasDisplay, env.DisplayType = true, "windows"
}
