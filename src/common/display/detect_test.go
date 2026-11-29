package display

import "testing"

func TestAutoDetectDisplayMode(t *testing.T) {
	tests := []struct {
		name string
		env  DisplayEnv
		want DisplayMode
	}{
		{"headless", DisplayEnv{}, DisplayModeHeadless},
		{"dumb terminal", DisplayEnv{IsTerminal: true, TerminalType: "dumb"}, DisplayModeCLI},
		{"local display", DisplayEnv{IsTerminal: true, HasDisplay: true}, DisplayModeGUI},
		{"remote terminal", DisplayEnv{IsTerminal: true, HasDisplay: true, IsSSH: true}, DisplayModeTUI},
		{"terminal", DisplayEnv{IsTerminal: true}, DisplayModeTUI},
		{"display without terminal", DisplayEnv{HasDisplay: true}, DisplayModeGUI},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.env.autoDetectDisplayMode(); got != test.want {
				t.Fatalf("mode = %v, want %v", got, test.want)
			}
		})
	}
}

func TestDisplayEnvironmentPredicates(t *testing.T) {
	env := DisplayEnv{Mode: DisplayModeGUI, TerminalType: "dumb"}
	if !env.IsDumbTerminal() || !env.IsAutoDetectDisplayModeGUI() {
		t.Fatal("display environment predicates did not match the detected values")
	}
	env.Mode = DisplayModeTUI
	if !env.IsAutoDetectDisplayModeTUI() || env.IsAutoDetectDisplayModeCLI() || env.IsAutoDetectDisplayModeHeadless() {
		t.Fatal("display environment mode predicates are inconsistent")
	}
}
