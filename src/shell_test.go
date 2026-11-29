package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func TestServerShellIntegration(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish", "powershell", "pwsh"} {
		var output bytes.Buffer
		if err := serverShellOutput("completions", []string{shell}, "quotes", []string{"help", "status"}, &output); err != nil {
			t.Errorf("completion for %s: %v", shell, err)
		}
		if output.Len() == 0 {
			t.Errorf("completion for %s was empty", shell)
		}
	}
	for _, test := range []struct {
		shell string
		want  string
	}{
		{"bash", "source <(quotes --shell completions bash)"},
		{"fish", "quotes --shell completions fish | source"},
		{"dash", "no programmable completion"},
		{"pwsh", "Invoke-Expression"},
	} {
		got, err := serverShellInit(test.shell, "quotes")
		if err != nil || !strings.Contains(got, test.want) {
			t.Errorf("serverShellInit(%q) = %q, %v; want substring %q", test.shell, got, err, test.want)
		}
	}
	if detectShellFromPath("") != "bash" || detectShellFromPath("/usr/bin/fish") != "fish" {
		t.Fatal("shell detection did not select the shell name or bash fallback")
	}
}

func TestServerShellUsageErrors(t *testing.T) {
	var output bytes.Buffer
	err := serverShellOutput("completions", []string{"dash"}, "quotes", nil, &output)
	var exitErr interface{ ExitCode() int }
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("unsupported completion shell error = %v, want exit 2", err)
	}
	err = serverShellOutput("unknown", nil, "quotes", nil, &output)
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
		t.Fatalf("unknown shell action error = %v, want exit 2", err)
	}
	if _, err := serverShellInit("unsupported", "quotes"); err == nil {
		t.Fatal("serverShellInit accepted an unsupported shell")
	}
}

func TestServerGroupedHelpIncludesShellIntegration(t *testing.T) {
	var output bytes.Buffer
	writeServerHelp(&output, "quotes")
	for _, want := range []string{"Information:", "Shell Integration:", "--shell completions [SHELL]", "Server Configuration:", "Service Management:"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("server help is missing %q", want)
		}
	}
}

func TestRunServerHelpAndShellInit(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--help"}, "Shell Integration:"},
		{[]string{"--shell", "--help"}, "Shell integration for"},
		{[]string{"--shell", "init", "bash"}, "source <("},
	} {
		output := captureServerStdout(t, func() error { return run(test.args) })
		if !strings.Contains(output, test.want) {
			t.Errorf("run(%v) output %q does not contain %q", test.args, output, test.want)
		}
	}
	if err := run([]string{"--shell", "completions", "dash"}); err == nil {
		t.Fatal("run accepted completions for a shell without programmable completions")
	} else {
		var exitErr interface{ ExitCode() int }
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("run unsupported completion error = %v, want exit 2", err)
		}
	}
}

func captureServerStdout(t *testing.T, action func() error) string {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	callErr := action()
	os.Stdout = original
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if callErr != nil {
		t.Fatal(callErr)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return string(output)
}
