package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

func clientCommandHelp(args []string, commands ...string) (string, bool) {
	for index := 0; index+1 < len(args); index++ {
		if args[index+1] != "--help" && args[index+1] != "-h" && args[index+1] != "help" {
			continue
		}
		for _, command := range commands {
			if args[index] == "--"+command {
				return command, true
			}
		}
	}
	return "", false
}

func handleClientShell(command *cobra.Command, args []string) (bool, error) {
	resolveClientHelpLanguage(os.Args[1:])
	localizeClientCommandTree(command.Root())
	for index, argument := range args {
		value, hasValue := strings.CutPrefix(argument, "--shell=")
		if argument != "--shell" && !hasValue {
			continue
		}
		if argument == "--shell" {
			if index+1 >= len(args) {
				return true, clientUsageError{message: clientText("cli.shell.usage")}
			}
			value = args[index+1]
			if value == "--help" || value == "-h" || value == "help" {
				printClientShellHelp(os.Stdout, filepath.Base(os.Args[0]))
				return true, nil
			}
		}
		if value == "help" {
			printClientShellHelp(os.Stdout, filepath.Base(os.Args[0]))
			return true, nil
		}
		if value != "completions" && value != "init" {
			return true, clientUsageError{message: clientText("cli.shell.usage")}
		}
		shell := ""
		if argument == "--shell" && index+2 < len(args) {
			shell = args[index+2]
		} else if hasValue && index+1 < len(args) {
			shell = args[index+1]
		}
		if shell == "" {
			shell = detectClientShell()
		}
		if argument == "--shell" && index+3 < len(args) || hasValue && index+2 < len(args) {
			return true, clientUsageError{message: clientText("cli.shell.usage")}
		}
		if value == "init" {
			line, err := clientShellInit(shell, filepath.Base(os.Args[0]))
			if err != nil {
				return true, err
			}
			_, err = fmt.Fprintln(os.Stdout, line)
			return true, err
		}
		if shell == "sh" || shell == "dash" || shell == "ksh" {
			return true, clientUsageError{message: clientTextFormat("cli.shell.completions_unsupported", map[string]string{"shell": shell})}
		}
		if err := writeClientCompletions(command, shell, os.Stdout); err != nil {
			return true, err
		}
		return true, nil
	}
	return false, nil
}

func printClientShellHelp(writer io.Writer, binaryName string) {
	resolveClientHelpLanguage(os.Args[1:])
	fmt.Fprintln(writer, clientTextFormat("cli.shell.help", map[string]string{"binary": binaryName}))
	fmt.Fprintf(writer, "  --shell completions [SHELL]  %s\n", clientText("cli.shell.flag_completions"))
	fmt.Fprintf(writer, "  --shell init [SHELL]         %s\n", clientText("cli.shell.flag_init"))
	fmt.Fprintf(writer, "  --shell --help               %s\n", clientText("cli.shell.flag_help"))
	fmt.Fprintln(writer, clientText("cli.shell.supported_shells"))
}

func readCLITokenFile(path string) (string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.error.read_token_file"), err)
	}
	return string(content), nil
}

func detectClientShell() string {
	if shell := filepath.Base(os.Getenv("SHELL")); shell != "." && shell != string(filepath.Separator) && shell != "" {
		return shell
	}
	return "bash"
}

func clientShellInit(shell, binaryName string) (string, error) {
	switch shell {
	case "bash", "zsh":
		return fmt.Sprintf("source <(%s --shell completions %s)", binaryName, shell), nil
	case "fish":
		return fmt.Sprintf("%s --shell completions fish | source", binaryName), nil
	case "sh", "dash", "ksh":
		return clientTextFormat("cli.shell.no_completions_comment", map[string]string{"binary": binaryName, "shell": shell}), nil
	case "powershell", "pwsh":
		return fmt.Sprintf("Invoke-Expression (& %s --shell completions powershell)", binaryName), nil
	default:
		return "", errors.New(clientTextFormat("cli.shell.unsupported_shell", map[string]string{"shell": shell}))
	}
}

func writeClientCompletions(command *cobra.Command, shell string, writer io.Writer) error {
	localizeClientCommandTree(command.Root())
	switch shell {
	case "bash":
		return command.GenBashCompletionV2(writer, true)
	case "zsh":
		return command.GenZshCompletion(writer)
	case "fish":
		return command.GenFishCompletion(writer, true)
	case "powershell", "pwsh":
		return command.GenPowerShellCompletionWithDesc(writer)
	default:
		return errors.New(clientTextFormat("cli.shell.unsupported_shell", map[string]string{"shell": shell}))
	}
}

func printClientHelp(command *cobra.Command) {
	resolveClientHelpLanguage(os.Args[1:])
	localizeClientCommandTree(command.Root())
	name := filepath.Base(os.Args[0])
	if command.Name() != name {
		fmt.Fprintf(command.OutOrStdout(), "%s\n\n%s %s\n", command.Short, clientText("cli.help.usage"), command.UseLine())
		usages := strings.TrimPrefix(command.Flags().FlagUsages(), "Flags:\n")
		fmt.Fprintf(command.OutOrStdout(), "\n%s:\n%s", clientText("cli.help.flags"), usages)
		return
	}
	output := command.OutOrStdout()
	fmt.Fprintln(output, clientTextFormat("cli.help.root_header", map[string]string{"binary": name, "version": Version}))
	fmt.Fprintf(output, "\n%s:\n  %s [args] [flags]\n  %s\n\n%s:\n", clientText("cli.help.usage"), name, name, clientText("cli.help.flags"))
	printRootFlagHelp(output)
	fmt.Fprintln(output, clientText("cli.help.commands"))
	fmt.Fprintln(output, clientText("cli.help.shells"))
	fmt.Fprintln(output, clientTextFormat("cli.help.footer", map[string]string{"binary": name}))
}

func resolveClientHelpLanguage(args []string) {
	if clientLanguageResolved {
		return
	}
	language := ""
	for index, argument := range args {
		if value, found := strings.CutPrefix(argument, "--lang="); found {
			language = value
			break
		}
		if argument == "--lang" && index+1 < len(args) {
			language = args[index+1]
			break
		}
	}
	if language == "" {
		language = configuredClientHelpLanguage(args)
	}
	if language == "" || strings.EqualFold(strings.TrimSpace(language), "auto") {
		language = clientLanguageFromEnvironment()
	}
	if language == "" {
		language = "en"
	}
	language = strings.TrimSpace(strings.SplitN(strings.SplitN(language, ".", 2)[0], "@", 2)[0])
	language = strings.ReplaceAll(language, "_", "-")
	if normalized := i18n.Normalize(language); normalized != "" {
		clientLanguage = normalized
	} else {
		clientLanguage = "en"
	}
}

func clientLanguageFromEnvironment() string {
	language := os.Getenv("LC_ALL")
	if language == "" {
		language = os.Getenv("LANG")
	}
	language = strings.TrimSpace(strings.SplitN(strings.SplitN(language, ".", 2)[0], "@", 2)[0])
	language = strings.ReplaceAll(language, "_", "-")
	if normalized := i18n.Normalize(language); normalized != "" {
		return normalized
	}
	return "en"
}

func configuredClientHelpLanguage(args []string) string {
	path := configPath
	for index, argument := range args {
		if value, found := strings.CutPrefix(argument, "--config="); found {
			path = value
			break
		}
		if argument == "--config" && index+1 < len(args) {
			path = args[index+1]
			break
		}
	}
	resolved, err := resolveConfigPath(path)
	if err != nil {
		return ""
	}
	content, err := os.ReadFile(resolved)
	if err != nil {
		return ""
	}
	var config struct {
		Defaults struct {
			Lang string `yaml:"lang"`
		} `yaml:"defaults"`
	}
	if err := yaml.Unmarshal(content, &config); err != nil {
		return ""
	}
	if strings.EqualFold(strings.TrimSpace(config.Defaults.Lang), "auto") {
		return ""
	}
	if language := i18n.Normalize(config.Defaults.Lang); language != "" {
		return language
	}
	if strings.TrimSpace(config.Defaults.Lang) != "" {
		return "en"
	}
	return ""
}

func localizeClientCommandTree(root *cobra.Command) {
	if root == nil {
		return
	}
	root.Short = clientText("cli.help.root_short")
	setUsage := func(flags interface{ Lookup(string) *pflag.Flag }, name, usage string) {
		if flag := flags.Lookup(name); flag != nil {
			flag.Usage = usage
		}
	}
	setUsage(root.Flags(), "version", clientText("cli.help.flag_version"))
	setUsage(root.PersistentFlags(), "server", clientText("cli.help.flag_server"))
	setUsage(root.PersistentFlags(), "token", clientText("cli.help.flag_token"))
	setUsage(root.PersistentFlags(), "token-file", clientText("cli.help.flag_token_file"))
	setUsage(root.PersistentFlags(), "config", clientText("cli.help.flag_config"))
	setUsage(root.PersistentFlags(), "lang", clientTextFormat("cli.help.flag_language", map[string]string{"languages": supportedLanguageCodes()}))
	setUsage(root.PersistentFlags(), "output", clientText("cli.help.flag_output"))
	setUsage(root.PersistentFlags(), "color", clientText("cli.help.flag_color"))
	setUsage(root.PersistentFlags(), "pager", clientText("cli.help.flag_pager"))
	setUsage(root.PersistentFlags(), "debug", clientText("cli.help.flag_debug"))
	setUsage(root.PersistentFlags(), "quiet", clientText("cli.help.flag_quiet"))
	setUsage(root.PersistentFlags(), "verbose", clientText("cli.help.flag_verbose"))
	setUsage(root.Flags(), "update", clientText("cli.help.flag_update"))
	for _, command := range root.Commands() {
		var shortKey string
		switch command.Name() {
		case "random":
			shortKey = "cli.help.random_short"
			setUsage(command.Flags(), "category", clientText("cli.help.flag_category"))
		case "categories":
			shortKey = "cli.help.categories_short"
		case "quote":
			shortKey = "cli.help.quote_short"
		case "list":
			shortKey = "cli.help.list_short"
			setUsage(command.Flags(), "category", clientText("cli.help.flag_category"))
			setUsage(command.Flags(), "author", clientText("cli.help.flag_author"))
			setUsage(command.Flags(), "page", clientText("cli.help.flag_page"))
			setUsage(command.Flags(), "limit", clientText("cli.help.flag_limit"))
		}
		if shortKey != "" {
			command.Short = clientText(shortKey)
		}
	}
}

func printRootFlagHelp(writer io.Writer) {
	flags := []struct{ syntax, key string }{
		{"-h, --help", "cli.help.flag_help"}, {"-v, --version", "cli.help.flag_version"},
		{"--shell completions [SHELL]", "cli.shell.flag_completions"}, {"--shell init [SHELL]", "cli.shell.flag_init"},
		{"--shell --help", "cli.shell.flag_help"}, {"--server URL", "cli.help.flag_server"},
		{"--token TOKEN", "cli.help.flag_token"}, {"--token-file FILE", "cli.help.flag_token_file"},
		{"--config NAME", "cli.help.flag_config"}, {"--debug", "cli.help.flag_debug"},
		{"--color {auto|yes|no}", "cli.help.flag_color"}, {"--lang CODE", "cli.help.flag_language"},
		{"--output {json|table|plain}", "cli.help.flag_output"}, {"--pager {auto|always|never}", "cli.help.flag_pager"},
		{"--quiet", "cli.help.flag_quiet"}, {"--verbose", "cli.help.flag_verbose"}, {"--update [check|yes]", "cli.help.flag_update"},
	}
	for _, flag := range flags {
		var description string
		if flag.key == "cli.help.flag_language" {
			description = clientTextFormat(flag.key, map[string]string{"languages": supportedLanguageCodes()})
		} else {
			description = clientText(flag.key)
		}
		fmt.Fprintf(writer, "%s - %s\n", flag.syntax, description)
	}
}
