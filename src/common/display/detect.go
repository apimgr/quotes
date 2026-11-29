package display

import (
	"os"
	"strings"

	"golang.org/x/term"
)

// DisplayMode identifies the interface selected for the current environment.
type DisplayMode int

const (
	// DisplayModeHeadless means neither a terminal nor a graphical display is available.
	DisplayModeHeadless DisplayMode = iota
	// DisplayModeCLI selects line-oriented command output.
	DisplayModeCLI
	// DisplayModeTUI selects the interactive terminal interface.
	DisplayModeTUI
	// DisplayModeGUI selects a native graphical interface.
	DisplayModeGUI
)

// DisplayEnv describes the detected terminal, remote session, and display.
type DisplayEnv struct {
	Mode         DisplayMode
	HasDisplay   bool
	DisplayType  string
	IsTerminal   bool
	IsSSH        bool
	IsMosh       bool
	IsScreen     bool
	TerminalType string
	Cols         int
	Rows         int
}

// DetectDisplayEnv detects terminal, remote-session, and graphical-display state.
func DetectDisplayEnv() DisplayEnv {
	env := DisplayEnv{
		IsTerminal:   term.IsTerminal(int(os.Stdout.Fd())),
		IsSSH:        os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "",
		IsMosh:       os.Getenv("MOSH") != "" || strings.Contains(strings.ToLower(os.Getenv("TERM")), "mosh"),
		IsScreen:     os.Getenv("STY") != "" || os.Getenv("TMUX") != "",
		TerminalType: os.Getenv("TERM"),
	}
	if env.IsTerminal {
		env.Cols, env.Rows, _ = term.GetSize(int(os.Stdout.Fd()))
	}
	env.detectPlatformDisplay()
	env.Mode = env.autoDetectDisplayMode()
	return env
}

func (env DisplayEnv) autoDetectDisplayMode() DisplayMode {
	if !env.IsTerminal && !env.HasDisplay {
		return DisplayModeHeadless
	}
	if env.TerminalType == "dumb" {
		return DisplayModeCLI
	}
	if env.HasDisplay && !env.IsSSH && !env.IsMosh {
		return DisplayModeGUI
	}
	if env.IsTerminal {
		return DisplayModeTUI
	}
	return DisplayModeCLI
}

// IsDumbTerminal reports whether TERM disables terminal control sequences.
func (env DisplayEnv) IsDumbTerminal() bool { return env.TerminalType == "dumb" }

// IsAutoDetectDisplayModeGUI reports whether automatic detection selected GUI mode.
func (env DisplayEnv) IsAutoDetectDisplayModeGUI() bool { return env.Mode == DisplayModeGUI }

// IsAutoDetectDisplayModeTUI reports whether automatic detection selected TUI mode.
func (env DisplayEnv) IsAutoDetectDisplayModeTUI() bool { return env.Mode == DisplayModeTUI }

// IsAutoDetectDisplayModeCLI reports whether automatic detection selected CLI mode.
func (env DisplayEnv) IsAutoDetectDisplayModeCLI() bool { return env.Mode == DisplayModeCLI }

// IsAutoDetectDisplayModeHeadless reports whether automatic detection selected headless mode.
func (env DisplayEnv) IsAutoDetectDisplayModeHeadless() bool { return env.Mode == DisplayModeHeadless }
