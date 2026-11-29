package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/apimgr/quotes/src/common/display"
	commonformat "github.com/apimgr/quotes/src/common/format"
	"github.com/apimgr/quotes/src/common/i18n"
	appconfig "github.com/apimgr/quotes/src/config"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	Version                = "dev"
	CommitID               = "unknown"
	BuildDate              = "N/A"
	BuildEpoch             = "0"
	OfficialSite           = ""
	serverURL              string
	clientLanguage         string
	clientLanguageResolved bool
	outputFormat           string
	colorMode              string
	colorEnabled           bool
	pagerMode              string
	quietMode              bool
	verboseMode            bool
	debugMode              bool
	defaultLimit           = 20
	apiToken               string
	tokenFile              string
	configPath             string
	updateCommand          string
)

type quote struct {
	ID       int    `json:"id"`
	Quote    string `json:"quote"`
	Author   string `json:"author"`
	Category string `json:"category"`
}

type apiResponse struct {
	OK      bool            `json:"ok"`
	Data    json.RawMessage `json:"data"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
}

type clientUsageError struct{ message string }

func (usageErr clientUsageError) Error() string { return usageErr.message }

func supportedLanguageCodes() string {
	codes := make([]string, 0, len(i18n.Languages()))
	for _, language := range i18n.Languages() {
		codes = append(codes, language.Code)
	}
	return strings.Join(codes, ", ")
}

func clientCategory(code string) string {
	if code == "" {
		return ""
	}
	return clientText("category." + code)
}

func main() {
	root := &cobra.Command{
		Use:           filepath.Base(os.Args[0]),
		Short:         clientText("cli.help.root_short"),
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if err := ensureClientDirectories(); err != nil {
				return err
			}
			config, err := loadCLIConfig(configPath)
			if err != nil {
				return err
			}
			if err := applyCLIDefaults(cmd, config); err != nil {
				return err
			}
			if !outputFlagChanged(cmd) {
				if envOutput := os.Getenv("QUOTES_OUTPUT_FORMAT"); envOutput != "" {
					outputFormat = envOutput
				} else if config.Output.Format != "" {
					outputFormat = config.Output.Format
				} else if config.Defaults.Output != "" {
					outputFormat = config.Defaults.Output
				} else {
					outputFormat = "table"
				}
			}
			if !validOutputFormat(outputFormat) {
				return clientUsageError{message: clientText("cli.error.invalid_output")}
			}
			if err := configureOutputOptions(cmd, config); err != nil {
				return err
			}
			serverChanged := cmd.Flags().Changed("server") || cmd.InheritedFlags().Changed("server")
			environmentURL := os.Getenv("QUOTES_SERVER_PRIMARY")
			if serverChanged {
				if !validServerURL(serverURL) {
					if validServerURL(config.Server.Primary) {
						if !quietMode {
							if _, err := fmt.Fprintln(cmd.ErrOrStderr(), clientText("cli.warning.invalid_server_using_config")); err != nil {
								return fmt.Errorf("%s: %w", clientText("cli.error.write_server_warning"), err)
							}
						}
						serverURL = config.Server.Primary
					} else {
						return errors.New(clientText("cli.error.absolute_server_url"))
					}
				}
				if config.Server.Primary == "" || !validServerURL(config.Server.Primary) {
					if err := saveServerURLTo(configPath, serverURL); err != nil {
						return err
					}
				}
			} else if environmentURL != "" {
				serverURL = environmentURL
			} else if serverURL == "" {
				serverURL = config.Server.Primary
			}
			if serverURL == "" {
				serverURL = OfficialSite
			}
			if serverURL == "" && (cmd.Name() != filepath.Base(os.Args[0]) || len(args) > 0) {
				return errors.New(clientText("cli.error.no_server_configured"))
			}
			if serverURL != "" && !validServerURL(serverURL) {
				return errors.New(clientText("cli.error.absolute_server_url"))
			}
			if apiToken == "" && tokenFile != "" {
				content, err := readCLITokenFile(tokenFile)
				if err != nil {
					return err
				}
				apiToken = content
			}
			if apiToken == "" {
				apiToken = os.Getenv("QUOTES_TOKEN")
			}
			if apiToken == "" {
				apiToken = config.Auth.Token
			}
			if updateCommand != "" {
				if updateCommand != "check" && updateCommand != "yes" {
					return errors.New(clientText("cli.error.invalid_update_option"))
				}
				return checkForCLIUpdate(false, updateCommand)
			}
			if serverURL != "" {
				if err := checkForCLIUpdate(config.Update.Auto, ""); err != nil {
					var required minimumVersionError
					if config.Update.Auto || errors.As(err, &required) {
						return err
					}
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if updateCommand != "" {
				return nil
			}
			if len(args) != 0 {
				return cmd.Help()
			}
			return launchClientInterface(configPath)
		},
	}
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return clientUsageError{message: clientTextFormat("cli.error.flag_parse", map[string]string{"error": err.Error()})}
	})
	root.Version = Version
	root.SetVersionTemplate(fmt.Sprintf("{{.Name}} %s (%s)\n%s: %s\n%s: %s\n%s: %s/%s\n", Version, CommitID, clientText("cli.version.built"), BuildDate, clientText("cli.version.go"), runtime.Version(), clientText("cli.version.os_arch"), runtime.GOOS, runtime.GOARCH))
	root.Flags().BoolP("version", "v", false, clientText("cli.help.flag_version"))
	root.PersistentFlags().StringVar(&serverURL, "server", "", clientText("cli.help.flag_server"))
	root.PersistentFlags().StringVar(&apiToken, "token", "", clientText("cli.help.flag_token"))
	root.PersistentFlags().StringVar(&tokenFile, "token-file", "", clientText("cli.help.flag_token_file"))
	root.PersistentFlags().StringVar(&configPath, "config", "", clientText("cli.help.flag_config"))
	root.PersistentFlags().StringVar(&clientLanguage, "lang", "en", clientTextFormat("cli.help.flag_language", map[string]string{"languages": supportedLanguageCodes()}))
	root.PersistentFlags().StringVar(&outputFormat, "output", "table", clientText("cli.help.flag_output"))
	root.PersistentFlags().StringVar(&colorMode, "color", "auto", clientText("cli.help.flag_color"))
	root.PersistentFlags().StringVar(&pagerMode, "pager", "auto", clientText("cli.help.flag_pager"))
	root.PersistentFlags().BoolVar(&debugMode, "debug", false, clientText("cli.help.flag_debug"))
	quietFlag := root.PersistentFlags().VarPF(&configBoolFlag{target: &quietMode}, "quiet", "", clientText("cli.help.flag_quiet"))
	quietFlag.NoOptDefVal = "true"
	verboseFlag := root.PersistentFlags().VarPF(&configBoolFlag{target: &verboseMode}, "verbose", "", clientText("cli.help.flag_verbose"))
	verboseFlag.NoOptDefVal = "true"
	root.Flags().StringVar(&updateCommand, "update", "", clientText("cli.help.flag_update"))
	root.AddCommand(randomCommand(), categoriesCommand(), quoteCommand(), listCommand())
	root.SetHelpFunc(func(cmd *cobra.Command, _ []string) { printClientHelp(cmd) })
	if _, ok := clientCommandHelp(os.Args[1:], "shell"); ok {
		printClientShellHelp(os.Stdout, filepath.Base(os.Args[0]))
		return
	}
	if handled, err := handleClientShell(root, os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.error.label"), err)
			var usageErr clientUsageError
			if errors.As(err, &usageErr) {
				os.Exit(2)
			}
			os.Exit(1)
		}
		return
	}
	if clientVersionRequested(os.Args[1:]) {
		resolveClientHelpLanguage(os.Args[1:])
		printClientVersion(os.Stdout)
		return
	}
	resolveClientHelpLanguage(os.Args[1:])
	if err := root.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.error.label"), err)
		var usageErr clientUsageError
		if errors.As(err, &usageErr) {
			fmt.Fprintln(os.Stderr, clientTextFormat("cli.error.help_hint", map[string]string{"binary": filepath.Base(os.Args[0])}))
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func clientVersionRequested(args []string) bool {
	for _, argument := range args {
		if argument == "-v" || argument == "--version" {
			return true
		}
		value, found := strings.CutPrefix(argument, "--version=")
		if !found {
			value, found = strings.CutPrefix(argument, "-v=")
		}
		if found {
			requested, err := strconv.ParseBool(value)
			return err == nil && requested
		}
	}
	return false
}

func printClientVersion(writer io.Writer) {
	built := BuildDate
	if built == "N/A" {
		built = clientText("cli.version.not_available")
	}
	fmt.Fprintf(writer, "%s %s (%s)\n%s: %s\n%s: %s\n%s: %s/%s\n",
		filepath.Base(os.Args[0]), Version, CommitID,
		clientText("cli.version.built"), built,
		clientText("cli.version.go"), runtime.Version(),
		clientText("cli.version.os_arch"), runtime.GOOS, runtime.GOARCH)
}

func launchClientInterface(path string) error {
	config, err := loadCLIConfig(path)
	if err != nil {
		return err
	}
	env := display.DetectDisplayEnv()
	mode := config.Display.Mode
	if mode != "auto" && mode != "gui" && mode != "tui" {
		return clientUsageError{message: clientText("cli.gui.error_invalid_mode")}
	}
	if mode == "gui" {
		if env.IsSSH || env.IsMosh {
			return clientUsageError{message: clientText("cli.error.gui_remote_unavailable")}
		}
		if !env.HasDisplay || env.IsDumbTerminal() {
			return clientUsageError{message: clientText("cli.error.gui_display_unavailable")}
		}
		return runNativeGUI(path)
	}
	if mode == "auto" && env.IsAutoDetectDisplayModeGUI() {
		return runNativeGUI(path)
	}
	return runTUI(path)
}

type configBoolFlag struct{ target *bool }

func (flag *configBoolFlag) Set(value string) error {
	parsed, err := appconfig.ParseBool(value, *flag.target)
	if err != nil {
		return errors.New(clientTextFormat("cli.error.invalid_boolean", map[string]string{"error": err.Error()}))
	}
	*flag.target = parsed
	return nil
}

func (flag *configBoolFlag) String() string   { return fmt.Sprint(*flag.target) }
func (flag *configBoolFlag) Type() string     { return "bool" }
func (flag *configBoolFlag) IsBoolFlag() bool { return true }

func validOutputFormat(format string) bool {
	switch format {
	case "table", "json", "plain":
		return true
	default:
		return false
	}
}

func noClientArgs(_ *cobra.Command, args []string) error {
	if len(args) != 0 {
		return clientUsageError{message: clientText("cli.error.no_arguments")}
	}
	return nil
}

func oneClientArg(_ *cobra.Command, args []string) error {
	if len(args) != 1 {
		return clientUsageError{message: clientTextFormat("cli.error.exact_arguments", map[string]string{"expected": "1", "received": commonformat.Count(int64(len(args)), clientLanguage)})}
	}
	return nil
}

func applyCLIDefaults(cmd *cobra.Command, config cliConfig) error {
	if cmd.Flags().Changed("lang") || cmd.InheritedFlags().Changed("lang") {
		if strings.EqualFold(strings.TrimSpace(clientLanguage), "auto") {
			clientLanguage = clientLanguageFromEnvironment()
		} else if normalized := i18n.Normalize(clientLanguage); normalized != "" {
			clientLanguage = normalized
		} else {
			clientLanguage = "en"
		}
	} else {
		language := config.Defaults.Lang
		if language == "" || language == "auto" {
			language = clientLanguageFromEnvironment()
		}
		if normalized := i18n.Normalize(language); normalized != "" {
			clientLanguage = normalized
		} else {
			clientLanguage = "en"
		}
	}
	clientLanguageResolved = true
	if !cmd.Flags().Changed("limit") {
		defaultLimit = config.Defaults.Limit
	}
	if defaultLimit < 1 || defaultLimit > 1000 {
		defaultLimit = 20
	}
	if !cmd.Flags().Changed("debug") && !cmd.InheritedFlags().Changed("debug") {
		if value := os.Getenv("DEBUG"); value != "" {
			parsed, err := appconfig.ParseBool(value, bool(config.Debug))
			if err != nil {
				return fmt.Errorf("%s: %w", clientText("cli.error.invalid_debug"), err)
			}
			debugMode = parsed
		} else if strings.EqualFold(os.Getenv("MODE"), "debug") {
			debugMode = true
		} else {
			debugMode = bool(config.Debug)
		}
	}
	return nil
}

func configureOutputOptions(cmd *cobra.Command, config cliConfig) error {
	if !cmd.Flags().Changed("color") && !cmd.InheritedFlags().Changed("color") {
		if config.Output.Color != "" {
			colorMode = config.Output.Color
		} else {
			colorMode = "auto"
		}
	}
	if colorMode != "auto" && colorMode != "yes" && colorMode != "no" {
		return clientUsageError{message: clientText("cli.error.invalid_color")}
	}
	var forcedColor *bool
	switch colorMode {
	case "yes":
		force := true
		forcedColor = &force
	case "no":
		force := false
		forcedColor = &force
	}
	colorEnabled = display.ColorEnabled(forcedColor)
	display.SetEmojiPreference(config.Output.Emoji)
	if !cmd.Flags().Changed("pager") && !cmd.InheritedFlags().Changed("pager") {
		if envPager := os.Getenv("QUOTES_OUTPUT_PAGER"); envPager != "" {
			pagerMode = envPager
		} else if config.Output.Pager != "" {
			pagerMode = config.Output.Pager
		} else {
			pagerMode = "auto"
		}
	}
	if pagerMode != "auto" && pagerMode != "always" && pagerMode != "never" {
		return clientUsageError{message: clientText("cli.error.invalid_pager")}
	}
	if !cmd.Flags().Changed("quiet") && !cmd.InheritedFlags().Changed("quiet") {
		var err error
		quietMode, err = configuredBool("QUOTES_OUTPUT_QUIET", config.Output.Quiet)
		if err != nil {
			return err
		}
	}
	if !cmd.Flags().Changed("verbose") && !cmd.InheritedFlags().Changed("verbose") {
		var err error
		verboseMode, err = configuredBool("QUOTES_OUTPUT_VERBOSE", config.Output.Verbose)
		if err != nil {
			return err
		}
	}
	return nil
}

func configuredBool(environment string, configured cliBool) (bool, error) {
	value := os.Getenv(environment)
	if value == "" {
		return bool(configured), nil
	}
	parsed, err := appconfig.ParseBool(value, bool(configured))
	if err != nil {
		return false, clientUsageError{message: clientTextFormat("cli.error.invalid_environment_boolean", map[string]string{"environment": environment, "error": err.Error()})}
	}
	return parsed, nil
}

func outputFlagChanged(cmd *cobra.Command) bool {
	return cmd.Flags().Changed("output") || cmd.InheritedFlags().Changed("output")
}

func randomCommand() *cobra.Command {
	var category string
	command := &cobra.Command{
		Use:   "random",
		Short: clientText("cli.help.random_short"),
		Args:  noClientArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			query := url.Values{}
			if category != "" {
				query.Set("category", category)
			}
			var result quote
			if err := getJSON("/api/v1/quotes/random?"+query.Encode(), &result); err != nil {
				return err
			}
			return writeCommandOutput(cmd.OutOrStdout(), func(writer io.Writer) error { return printQuote(writer, result, outputFormat) })
		},
	}
	command.Flags().StringVar(&category, "category", "", clientText("cli.help.flag_category"))
	return command
}

func categoriesCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "categories",
		Short: clientText("cli.help.categories_short"),
		Args:  noClientArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var counts map[string]int
			if err := getJSON("/api/v1/categories", &counts); err != nil {
				return err
			}
			return writeCommandOutput(cmd.OutOrStdout(), func(writer io.Writer) error { return printCategories(writer, counts, outputFormat) })
		},
	}
}

func printCategories(writer io.Writer, counts map[string]int, format string) error {
	if format == "json" {
		return writeJSON(writer, counts)
	}
	names := []string{"quotes", "anime", "chucknorris", "dadjokes", "programming"}
	if format == "table" {
		rows := make([][]string, 0, len(names))
		for _, name := range names {
			rows = append(rows, []string{clientCategory(name), commonformat.Count(int64(counts[name]), clientLanguage)})
		}
		return writeTable(writer, []string{clientText("cli.output.category"), clientText("cli.output.count")}, rows)
	}
	if format != "plain" {
		return errors.New(clientTextFormat("cli.error.unsupported_output_format", map[string]string{"format": format}))
	}
	for _, name := range names {
		if _, err := fmt.Fprintf(writer, "%s\t%s\n", clientCategory(name), commonformat.Count(int64(counts[name]), clientLanguage)); err != nil {
			return fmt.Errorf("%s: %w", clientText("cli.error.write_category_count"), err)
		}
	}
	return nil
}

func quoteCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "quote ID",
		Short: clientText("cli.help.quote_short"),
		Args:  oneClientArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := url.PathUnescape(args[0])
			if err != nil || strings.Contains(id, "/") {
				return errors.New(clientText("cli.error.quote_id_segment"))
			}
			var result quote
			if err := getJSON("/api/v1/quotes/"+url.PathEscape(id), &result); err != nil {
				return err
			}
			return writeCommandOutput(cmd.OutOrStdout(), func(writer io.Writer) error { return printQuote(writer, result, outputFormat) })
		},
	}
}

func listCommand() *cobra.Command {
	var category, author string
	var page, limit int
	command := &cobra.Command{
		Use:   "list",
		Short: clientText("cli.help.list_short"),
		Args:  noClientArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			query := url.Values{}
			if category != "" {
				query.Set("category", category)
			}
			if author != "" {
				query.Set("author", author)
			}
			if page > 0 {
				query.Set("page", fmt.Sprint(page))
			}
			if !cmd.Flags().Changed("limit") {
				limit = defaultLimit
			}
			if limit > 0 {
				query.Set("limit", fmt.Sprint(limit))
			}
			var result []quote
			if err := getJSON("/api/v1/quotes?"+query.Encode(), &result); err != nil {
				return err
			}
			return writeCommandOutput(cmd.OutOrStdout(), func(writer io.Writer) error { return printQuotes(writer, result, outputFormat) })
		},
	}
	command.Flags().StringVar(&category, "category", "", clientText("cli.help.flag_category"))
	command.Flags().StringVar(&author, "author", "", clientText("cli.help.flag_author"))
	command.Flags().IntVar(&page, "page", 0, clientText("cli.help.flag_page"))
	command.Flags().IntVar(&limit, "limit", defaultLimit, clientText("cli.help.flag_limit"))
	return command
}

func getJSON(path string, output interface{}) (resultErr error) {
	if verboseMode && !quietMode {
		endpoint := strings.SplitN(path, "?", 2)[0]
		if _, err := fmt.Fprintln(os.Stderr, clientTextFormat("cli.output.verbose_get", map[string]string{"path": endpoint})); err != nil {
			return fmt.Errorf("%s: %w", clientText("cli.error.write_verbose_details"), err)
		}
	}
	requestURL := strings.TrimRight(serverURL, "/") + path
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.create_request"), err)
	}
	request.Header.Set("Accept", "application/json")
	lang := i18n.Normalize(clientLanguage)
	if lang == "" {
		lang = "en"
	}
	request.Header.Set("Accept-Language", lang)
	request.Header.Set("User-Agent", "quotes-cli/"+Version)
	if apiToken != "" {
		request.Header.Set("Authorization", "Bearer "+apiToken)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		if debugMode && !quietMode {
			_, _ = fmt.Fprintln(os.Stderr, clientTextFormat("cli.output.debug_request_failed", map[string]string{"duration": time.Since(started).Round(time.Millisecond).String(), "error": err.Error()}))
		}
		return fmt.Errorf("%s: %w", clientText("cli.error.connect_api"), err)
	}
	if debugMode && !quietMode {
		endpoint := strings.SplitN(path, "?", 2)[0]
		if _, writeErr := fmt.Fprintln(os.Stderr, clientTextFormat("cli.output.debug_get", map[string]string{"path": endpoint, "status": response.Status, "duration": time.Since(started).Round(time.Millisecond).String()})); writeErr != nil {
			_ = response.Body.Close()
			return fmt.Errorf("%s: %w", clientText("cli.error.write_debug_details"), writeErr)
		}
	}
	defer func() {
		if err := response.Body.Close(); err != nil && resultErr == nil {
			resultErr = fmt.Errorf("%s: %w", clientText("cli.error.close_api_response"), err)
		}
	}()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var apiErr apiResponse
		decodeErr := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&apiErr)
		if decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
			return errors.New(clientTextFormat("cli.error.api_invalid_error_response", map[string]string{"status": response.Status}))
		}
		if apiErr.Message != "" {
			return errors.New(clientTextFormat("cli.error.api_response_message", map[string]string{"status": response.Status, "message": apiErr.Message}))
		}
		return errors.New(clientTextFormat("cli.error.api_status", map[string]string{"status": response.Status}))
	}
	var envelope apiResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&envelope); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.decode_api_response"), err)
	}
	if !envelope.OK {
		return errors.New(clientTextFormat("cli.error.api_unsuccessful", map[string]string{"message": envelope.Message}))
	}
	if err := json.Unmarshal(envelope.Data, output); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.decode_quote_data"), err)
	}
	return nil
}

func printQuote(writer io.Writer, item quote, format string) error {
	switch format {
	case "plain":
		if item.Author == "" {
			_, err := fmt.Fprintf(writer, "%s\n", item.Quote)
			return err
		}
		_, err := fmt.Fprintf(writer, "\"%s\" - %s\n", item.Quote, item.Author)
		return err
	case "json":
		return writeJSON(writer, item)
	case "table":
		return writeTable(writer, []string{clientText("cli.output.id"), clientText("cli.output.category"), clientText("cli.output.author"), clientText("cli.output.quote")}, [][]string{{fmt.Sprint(item.ID), clientCategory(item.Category), item.Author, item.Quote}})
	default:
		return errors.New(clientTextFormat("cli.error.unsupported_output_format", map[string]string{"format": format}))
	}
}

func printQuotes(writer io.Writer, items []quote, format string) error {
	if format == "json" {
		return writeJSON(writer, items)
	}
	rows := make([][]string, 0, len(items))
	for _, item := range items {
		rows = append(rows, []string{fmt.Sprint(item.ID), clientCategory(item.Category), item.Author, item.Quote})
	}
	if format == "table" {
		return writeTable(writer, []string{clientText("cli.output.id"), clientText("cli.output.category"), clientText("cli.output.author"), clientText("cli.output.quote")}, rows)
	}
	if format != "plain" {
		return errors.New(clientTextFormat("cli.error.unsupported_output_format", map[string]string{"format": format}))
	}
	for _, item := range items {
		if err := printQuote(writer, item, format); err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(writer io.Writer, value interface{}) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func writeTable(writer io.Writer, header []string, rows [][]string) error {
	var buffer bytes.Buffer
	encoder := tabwriter.NewWriter(&buffer, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(encoder, strings.Join(header, "\t")); err != nil {
		return err
	}
	for _, row := range rows {
		if _, err := fmt.Fprintln(encoder, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	if err := encoder.Flush(); err != nil {
		return err
	}
	output := buffer.String()
	if colorEnabled {
		if lineEnd := strings.IndexByte(output, '\n'); lineEnd >= 0 {
			output = "\x1b[1;36m" + output[:lineEnd] + "\x1b[0m" + output[lineEnd:]
		}
	}
	_, err := io.WriteString(writer, output)
	return err
}

func writeCommandOutput(writer io.Writer, render func(io.Writer) error) error {
	var buffer bytes.Buffer
	if err := render(&buffer); err != nil {
		return err
	}
	return writeOutputWithPager(writer, buffer.Bytes())
}

func writeOutputWithPager(writer io.Writer, output []byte) error {
	usePager := pagerMode == "always"
	if pagerMode == "auto" {
		env := display.DetectDisplayEnv()
		lineCount := strings.Count(string(output), "\n")
		usePager = env.IsTerminal && env.Rows > 1 && lineCount >= env.Rows
	}
	if !usePager || pagerMode == "never" {
		if _, err := writer.Write(output); err != nil {
			return fmt.Errorf("%s: %w", clientText("cli.error.write_output"), err)
		}
		return nil
	}
	for _, name := range []string{"less", "more"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		args := []string{}
		if name == "less" {
			args = append(args, "-R")
		}
		command := exec.Command(path, args...)
		command.Stdin = bytes.NewReader(output)
		command.Stdout = writer
		command.Stderr = os.Stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("%s: %w", clientTextFormat("cli.error.run_pager", map[string]string{"pager": name}), err)
		}
		return nil
	}
	return errors.New(clientText("cli.error.pager_unavailable"))
}

func configFilePath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		userConfig, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		base = userConfig
	}
	return filepath.Join(base, "apimgr", "quotes", "cli.yml"), nil
}

func resolveConfigPath(value string) (string, error) {
	if value == "" {
		return configFilePath()
	}
	if strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		value = filepath.Join(home, value[2:])
	}
	if !filepath.IsAbs(value) {
		base, err := configFilePath()
		if err != nil {
			return "", err
		}
		value = filepath.Join(filepath.Dir(base), value)
	}
	if filepath.Ext(value) != "" {
		return value, nil
	}
	if _, err := os.Stat(value + ".yml"); err == nil {
		return value + ".yml", nil
	}
	if _, err := os.Stat(value + ".yaml"); err == nil {
		return value + ".yaml", nil
	}
	return value + ".yml", nil
}

func validServerURL(value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	return err == nil && parsed.Host != "" && (parsed.Scheme == "https" || parsed.Scheme == "http")
}

type cliConfig struct {
	Debug    cliBool `yaml:"debug"`
	Defaults struct {
		Lang   string `yaml:"lang"`
		Limit  int    `yaml:"limit"`
		Output string `yaml:"output"`
	} `yaml:"defaults"`
	Output struct {
		Format  string  `yaml:"format"`
		Color   string  `yaml:"color"`
		Pager   string  `yaml:"pager"`
		Emoji   *bool   `yaml:"emoji"`
		Quiet   cliBool `yaml:"quiet"`
		Verbose cliBool `yaml:"verbose"`
	} `yaml:"output"`
	Server struct {
		Primary string `yaml:"primary"`
	} `yaml:"server"`
	Auth struct {
		Token string `yaml:"token"`
	} `yaml:"auth"`
	Update struct {
		Auto bool `yaml:"auto"`
	} `yaml:"update"`
	Display struct {
		Mode string `yaml:"mode"`
	} `yaml:"display"`
	TUI struct {
		Enabled *bool  `yaml:"enabled"`
		Theme   string `yaml:"theme"`
		Mouse   *bool  `yaml:"mouse"`
		Unicode *bool  `yaml:"unicode"`
	} `yaml:"tui"`
	Theme struct {
		Mode string `yaml:"mode"`
	} `yaml:"theme"`
}

type cliBool bool

func (value *cliBool) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New(clientTextFormat("cli.error.boolean_scalar", map[string]string{"type": node.ShortTag()}))
	}
	parsed, err := appconfig.ParseBool(node.Value, bool(*value))
	if err != nil {
		return errors.New(clientTextFormat("cli.error.invalid_boolean", map[string]string{"error": err.Error()}))
	}
	*value = cliBool(parsed)
	return nil
}

func loadServerURL() (string, error) {
	return loadServerURLFrom("")
}

func loadServerURLFrom(configPath string) (string, error) {
	config, err := loadCLIConfig(configPath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(config.Server.Primary), nil
}

func loadCLIConfig(configPath string) (cliConfig, error) {
	path, err := resolveConfigPath(configPath)
	if err != nil {
		return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.locate_config"), err)
	}
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if configPath != "" {
			return cliConfig{}, errors.New(clientTextFormat("cli.error.config_file_missing", map[string]string{"path": path}))
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.create_config_directory"), err)
		}
		if err := os.WriteFile(path, []byte("server:\n  primary: \"\"\nauth:\n  token: \"\"\ndebug: false\ndefaults:\n  lang: auto\n  limit: 20\n  output: table\noutput:\n  format: table\n  color: auto\n  pager: auto\n  quiet: false\n  verbose: false\nupdate:\n  auto: false\n  check_interval: per_invocation\n  channel: stable\ndisplay:\n  mode: auto\ntheme:\n  mode: auto\ntui:\n  enabled: true\n  theme: dark\n  mouse: true\n  unicode: true\n"), 0600); err != nil {
			return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.create_config"), err)
		}
		if err := os.Chmod(path, 0600); err != nil {
			return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.secure_config"), err)
		}
		return defaultCLIConfig(), nil
	}
	if err != nil {
		return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.read_config"), err)
	}
	if configPath == "" || !filepath.IsAbs(configPath) {
		if err := os.Chmod(filepath.Dir(path), 0700); err != nil {
			return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.secure_config_directory"), err)
		}
	}
	if err := os.Chmod(path, 0600); err != nil {
		return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.secure_config"), err)
	}
	var config cliConfig
	if err := yaml.Unmarshal(content, &config); err != nil {
		return cliConfig{}, fmt.Errorf("%s: %w", clientText("cli.error.parse_config"), err)
	}
	applyCLIConfigDefaults(&config)
	return config, nil
}

func defaultCLIConfig() cliConfig {
	config := cliConfig{}
	applyCLIConfigDefaults(&config)
	return config
}

func applyCLIConfigDefaults(config *cliConfig) {
	if config.Display.Mode == "" {
		config.Display.Mode = "auto"
	}
	if config.Defaults.Output == "" {
		config.Defaults.Output = "table"
	}
	if config.Output.Format == "" {
		config.Output.Format = config.Defaults.Output
	}
	if config.Output.Color == "" {
		config.Output.Color = "auto"
	}
	if config.Output.Pager == "" {
		config.Output.Pager = "auto"
	}
	if config.Theme.Mode == "" {
		config.Theme.Mode = "auto"
	}
	if config.Defaults.Lang == "" {
		config.Defaults.Lang = "auto"
	}
	if config.Defaults.Limit == 0 {
		config.Defaults.Limit = 20
	}
	if config.TUI.Enabled == nil {
		enabled := true
		config.TUI.Enabled = &enabled
	}
	if config.TUI.Mouse == nil {
		enabled := true
		config.TUI.Mouse = &enabled
	}
	if config.TUI.Unicode == nil {
		enabled := true
		config.TUI.Unicode = &enabled
	}
	if config.TUI.Theme == "" {
		config.TUI.Theme = "dark"
	}
}

func ensureClientDirectories() error {
	config, err := configFilePath()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.resolve_config_directory"), err)
	}
	base, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.resolve_user_home"), err)
	}
	configDir := filepath.Dir(config)
	dataBase := os.Getenv("XDG_DATA_HOME")
	if dataBase == "" {
		dataBase = filepath.Join(base, ".local", "share")
	}
	cacheBase := os.Getenv("XDG_CACHE_HOME")
	if cacheBase == "" {
		cacheBase = filepath.Join(base, ".cache")
	}
	dataDir := filepath.Join(dataBase, "apimgr", "quotes")
	cacheDir := filepath.Join(cacheBase, "apimgr", "quotes")
	logDir := filepath.Join(base, ".local", "log", "apimgr", "quotes")
	if os.PathSeparator == '\\' {
		local, localErr := os.UserCacheDir()
		if localErr != nil {
			return fmt.Errorf("%s: %w", clientText("cli.error.resolve_local_data"), localErr)
		}
		dataDir, cacheDir, logDir = filepath.Join(local, "apimgr", "quotes", "data"), filepath.Join(local, "apimgr", "quotes", "cache"), filepath.Join(local, "apimgr", "quotes", "log")
	}
	for _, dir := range []string{configDir, dataDir, cacheDir, logDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("%s: %w", clientTextFormat("cli.error.create_cli_directory", map[string]string{"path": dir}), err)
		}
		if err := os.Chmod(dir, 0700); err != nil && os.PathSeparator != '\\' {
			return fmt.Errorf("%s: %w", clientTextFormat("cli.error.secure_cli_directory", map[string]string{"path": dir}), err)
		}
	}
	return nil
}

func cliLogPath() (string, error) {
	if os.PathSeparator == '\\' {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(base, "apimgr", "quotes", "log", "cli.log"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "log", "apimgr", "quotes", "cli.log"), nil
}

func saveServerURL(server string) error {
	return saveServerURLTo("", server)
}

func saveServerURLTo(configPath, server string) error {
	path, err := resolveConfigPath(configPath)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.locate_config"), err)
	}
	current, err := loadCLIConfigForSave(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.create_config_directory"), err)
	}
	current.Server.Primary = server
	content, err := yaml.Marshal(current)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.encode_config"), err)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.write_config"), err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.secure_config"), err)
	}
	return nil
}

func saveCLIConnectionTo(configPath, server, token string) error {
	path, err := resolveConfigPath(configPath)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.locate_config"), err)
	}
	current, err := loadCLIConfigForSave(path)
	if err != nil {
		return err
	}
	current.Server.Primary = server
	current.Auth.Token = token
	content, err := yaml.Marshal(current)
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.encode_config"), err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.create_config_directory"), err)
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.write_config"), err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.error.secure_config"), err)
	}
	return nil
}

func loadCLIConfigForSave(path string) (cliConfig, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return defaultCLIConfig(), nil
	} else if err != nil {
		return cliConfig{}, fmt.Errorf("%s: %w", clientTextFormat("cli.error.inspect_config", map[string]string{"path": path}), err)
	}
	return loadCLIConfig(path)
}
