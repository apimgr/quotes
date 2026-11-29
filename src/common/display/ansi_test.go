package display

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestANSIOutputHelpers(t *testing.T) {
	originalStderr := os.Stderr
	file, err := os.CreateTemp(t.TempDir(), "stderr-")
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = file
	t.Cleanup(func() { os.Stderr = originalStderr; _ = file.Close() })

	if CanUseANSI(nil) || CanUseANSI(&DisplayEnv{}) {
		t.Fatal("ANSI output was enabled without a terminal")
	}
	env := &DisplayEnv{IsTerminal: true, TerminalType: "xterm"}
	if !CanUseANSI(env) {
		t.Fatal("ANSI output was disabled for a capable terminal")
	}
	t.Setenv("NO_COLOR", "1")
	if CanUseANSI(env) {
		t.Fatal("NO_COLOR did not disable ANSI output")
	}
	t.Setenv("NO_COLOR", "")

	plain := NewSpinner(nil, "loading")
	if err := plain.Start(); err != nil {
		t.Fatal(err)
	}
	plain.Update("ready")
	if err := plain.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := ShowProgress(nil, -10); err != nil {
		t.Fatal(err)
	}
	if err := ShowProgress(nil, 130); err != nil {
		t.Fatal(err)
	}

	spinner := &ansiSpinner{message: "loading", writer: file}
	if err := spinner.Stop(); err == nil {
		t.Fatal("stopping an unstarted spinner succeeded")
	}
	if err := spinner.Start(); err != nil {
		t.Fatal(err)
	}
	spinner.Update("ready")
	time.Sleep(120 * time.Millisecond)
	if err := spinner.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := ShowProgress(env, 35); err != nil {
		t.Fatal(err)
	}
	if err := ShowProgress(env, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "Done. ready") || !strings.Contains(string(output), "100%") {
		t.Fatalf("spinner and progress output = %q", output)
	}
}
