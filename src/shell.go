package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type shellCommandError struct {
	message string
	code    int
}

func (commandErr shellCommandError) Error() string { return commandErr.message }
func (commandErr shellCommandError) ExitCode() int { return commandErr.code }

func serverShellOutput(action string, args []string, binaryName string, flags []string, writer io.Writer) error {
	if action == "help" || action == "--help" {
		_, err := fmt.Fprintln(writer, serverCLIText("cli.server.shell_help", map[string]string{"binary": binaryName}))
		return err
	}
	if action != "completions" && action != "init" {
		return shellCommandError{message: "usage: --shell {completions,init} [SHELL]", code: 2}
	}
	if len(args) > 1 {
		return shellCommandError{message: "usage: --shell {completions,init} [SHELL]", code: 2}
	}
	shell := ""
	if len(args) == 1 {
		shell = args[0]
	}
	if shell == "" {
		shell = detectServerShell()
	}
	if action == "init" {
		line, err := serverShellInit(shell, binaryName)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(writer, line)
		return err
	}
	if shell == "sh" || shell == "dash" || shell == "ksh" {
		return shellCommandError{message: fmt.Sprintf("shell %q does not support programmable completions", shell), code: 2}
	}
	return writeServerCompletions(writer, shell, binaryName, flags)
}

func detectServerShell() string {
	return detectShellFromPath(os.Getenv("SHELL"))
}

func serverShellInit(shell, binaryName string) (string, error) {
	switch shell {
	case "bash", "zsh":
		return fmt.Sprintf("source <(%s --shell completions %s)", binaryName, shell), nil
	case "fish":
		return fmt.Sprintf("%s --shell completions fish | source", binaryName), nil
	case "sh", "dash", "ksh":
		return fmt.Sprintf("# %s: %s has no programmable completion, nothing to load", binaryName, shell), nil
	case "powershell", "pwsh":
		return fmt.Sprintf("Invoke-Expression (& %s --shell completions powershell)", binaryName), nil
	default:
		return "", serverCLIError("unsupported_shell", map[string]string{"shell": shell}, nil)
	}
}

func writeServerCompletions(writer io.Writer, shell, binaryName string, flags []string) error {
	name := filepath.Base(binaryName)
	if !regexp.MustCompile(`^[A-Za-z0-9_.+-]+$`).MatchString(name) {
		return serverCLIError("completion_binary_unsafe", map[string]string{"binary": name}, nil)
	}
	words := make([]string, 0, len(flags))
	for _, flag := range flags {
		words = append(words, "--"+flag)
	}
	flagList := strings.Join(words, " ")
	identifier := regexp.MustCompile(`[^A-Za-z0-9_]`).ReplaceAllString(name, "_")
	switch shell {
	case "bash":
		_, err := fmt.Fprintf(writer, "_%s_completion() {\n  local current=\"${COMP_WORDS[COMP_CWORD]}\"\n  COMPREPLY=( $(compgen -W %q -- \"$current\") )\n}\ncomplete -F _%s_completion %q\n", identifier, flagList, identifier, name)
		return err
	case "zsh":
		_, err := fmt.Fprintf(writer, "#compdef %s\n_arguments '*: :((%s))'\n", name, flagList)
		return err
	case "fish":
		_, err := fmt.Fprintf(writer, "complete -c %s -f -a %q\n", name, flagList)
		return err
	case "powershell", "pwsh":
		_, err := fmt.Fprintf(writer, "Register-ArgumentCompleter -Native -CommandName '%s' -ScriptBlock {\n  param($wordToComplete, $commandAst, $cursorPosition)\n  '%s'.Split(' ') | Where-Object { $_.StartsWith($wordToComplete) }\n}\n", strings.ReplaceAll(name, "'", "''"), strings.ReplaceAll(flagList, "'", "''"))
		return err
	default:
		return serverCLIError("unsupported_shell", map[string]string{"shell": shell}, nil)
	}
}

func printServerHelp(binaryName string) {
	writeServerHelp(os.Stdout, binaryName)
}

func writeServerHelp(writer io.Writer, binaryName string) {
	description := serverCLIText("health.project_description", nil)
	_, _ = fmt.Fprintln(writer, serverCLIText("cli.server.help", map[string]string{
		"binary": binaryName, "version": Version, "description": description,
	}))
	fmt.Fprintf(writer, "\n%s\n", serverCLIText("cli.server.help_sections.information", nil))
	writeServerHelpEntry(writer, "-h, --help", "cli.server.flag.help")
	writeServerHelpEntry(writer, "-v, --version", "cli.server.flag.version")
	writeServerHelpEntry(writer, "--status", "cli.server.flag.status")
	fmt.Fprintf(writer, "\n%s\n", serverCLIText("cli.server.help_sections.shell", nil))
	writeServerHelpEntry(writer, "--shell completions [SHELL]", "cli.server.flag.shell")
	writeServerHelpEntry(writer, "--shell init [SHELL]", "cli.server.flag.shell")
	writeServerHelpEntry(writer, "--shell --help", "cli.server.flag.help")
	fmt.Fprintf(writer, "\n%s\n", serverCLIText("cli.server.help_sections.configuration", nil))
	for _, item := range []struct{ syntax, key string }{
		{"--mode {production|development|debug}", "mode"}, {"--config DIR", "config"}, {"--data DIR", "data"},
		{"--cache DIR", "cache"}, {"--log DIR", "log"}, {"--backup DIR", "backup"}, {"--pid FILE", "pid"},
		{"--address ADDR", "address"}, {"--port PORT", "port"}, {"--baseurl PATH", "baseurl"},
		{"--daemon", "daemon"}, {"--debug", "debug"}, {"--i2p", "i2p"}, {"--color {auto|yes|no}", "color"}, {"--lang CODE", "language"},
	} {
		writeServerHelpEntry(writer, item.syntax, "cli.server.flag."+item.key)
	}
	fmt.Fprintf(writer, "\n%s\n", serverCLIText("cli.server.help_sections.service", nil))
	writeServerHelpEntry(writer, "--service CMD", "cli.server.flag.service")
	writeServerHelpEntry(writer, "--maintenance CMD", "cli.server.flag.maintenance")
	writeServerHelpEntry(writer, "--update [CMD]", "cli.server.flag.update")
	fmt.Fprintf(writer, "\n%s\n", serverCLIText("cli.server.help_footer", map[string]string{"binary": binaryName}))
}

func writeServerHelpEntry(writer io.Writer, syntax, descriptionKey string) {
	fmt.Fprintf(writer, "%-38s - %s\n", syntax, serverCLIText(descriptionKey, nil))
}

func detectShellFromPath(shellPath string) string {
	shell := filepath.Base(shellPath)
	if shell == "" || shell == "." || shell == string(filepath.Separator) {
		return "bash"
	}
	return shell
}
