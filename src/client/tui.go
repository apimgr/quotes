package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apimgr/quotes/src/common/display"
	"github.com/apimgr/quotes/src/common/format"
	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/common/terminal"
	"github.com/apimgr/quotes/src/common/theme"
	"github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"
)

type tuiModel struct {
	items        []quote
	categories   map[string]int
	serverText   string
	tokenText    string
	listCategory string
	listAuthor   string
	listPage     string
	listLimit    string
	quoteID      string
	message      string
	mode         string
	selection    int
	focus        int
	width        int
	busy         bool
	light        bool
	saveConfig   bool
	setDefault   bool
	unicode      bool
}

func clientText(key string) string {
	return i18n.Translate(resolvedClientLanguage(), key)
}

func clientTextFormat(key string, values map[string]string) string {
	return i18n.TranslateFormat(resolvedClientLanguage(), key, values)
}

func resolvedClientLanguage() string {
	language := i18n.Normalize(clientLanguage)
	if language == "" {
		language = "en"
	}
	return language
}

type tuiResult struct {
	quotes     []quote
	categories map[string]int
	err        error
	setup      bool
	server     string
	token      string
	save       bool
	setDefault bool
	tokenKind  string
}

func runTUI(path string) error {
	env := display.DetectDisplayEnv()
	config, err := loadCLIConfig(path)
	if err != nil {
		return err
	}
	mode := strings.ToLower(config.Display.Mode)
	interactive := term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
	if mode == "tui" && !interactive {
		return errorsNewTUIUnavailable(clientText("cli.tui.error_interactive_required"))
	}
	if mode == "gui" {
		return errorsNewTUIUnavailable(clientText("cli.tui.error_gui_unavailable"))
	}
	if config.TUI.Enabled != nil && !*config.TUI.Enabled {
		return errorsNewTUIUnavailable(clientText("cli.tui.error_disabled"))
	}
	if config.TUI.Theme != "dark" && config.TUI.Theme != "light" && config.TUI.Theme != "system" {
		return clientUsageError{message: clientText("cli.tui.error_invalid_theme")}
	}
	if mode != "" && mode != "auto" && mode != "tui" {
		return errorsNewTUIUnavailable(clientText("cli.tui.error_invalid_mode"))
	}
	if mode == "auto" && !interactive {
		return errorsNewTUIUnavailable(clientText("cli.tui.error_command_required"))
	}
	size := terminal.GetTerminalSize()
	if env.IsDumbTerminal() || size.Mode == terminal.SizeModeMicro {
		if !interactive {
			return errorsNewTUIUnavailable(clientText("cli.tui.error_command_required"))
		}
		if serverURL == "" && config.Server.Primary == "" {
			return runInlineSetup(path)
		}
		serverURL, apiToken = config.Server.Primary, config.Auth.Token
		return runInlineBrowser(bufio.NewReader(os.Stdin))
	}
	if serverURL == "" {
		serverURL = config.Server.Primary
	}
	themeMode := config.TUI.Theme
	if themeMode == "system" || themeMode == "" {
		themeMode = config.Theme.Mode
	}
	model := tuiModel{serverText: serverURL, tokenText: apiToken, mode: "setup", message: clientText("cli.tui.setup_intro"), light: terminalUsesLightTheme(themeMode), saveConfig: true, unicode: config.TUI.Unicode == nil || *config.TUI.Unicode}
	if validServerURL(serverURL) {
		model.mode = "menu"
		model.message = clientText("cli.tui.menu_intro")
	}
	options := []tea.ProgramOption{tea.WithAltScreen()}
	if config.TUI.Mouse != nil && *config.TUI.Mouse {
		options = append(options, tea.WithMouseCellMotion())
	}
	program := tea.NewProgram(model, options...)
	_, err = program.Run()
	if err != nil {
		return fmt.Errorf("%s: %w", clientText("cli.tui.error_run_tui"), err)
	}
	return nil
}

func terminalUsesLightTheme(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "light":
		return true
	case "dark":
		return false
	default:
		colors := strings.Split(os.Getenv("COLORFGBG"), ";")
		if len(colors) == 0 {
			return false
		}
		background, err := strconv.Atoi(colors[len(colors)-1])
		return err == nil && background >= 7
	}
}

func errorsNewTUIUnavailable(message string) error { return clientUsageError{message: message} }

func (model tuiModel) Init() tea.Cmd { return nil }

func (model tuiModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch event := message.(type) {
	case tea.WindowSizeMsg:
		model.width = event.Width
	case tuiResult:
		model.busy = false
		if event.err != nil {
			model.message = event.err.Error()
		} else if event.setup {
			serverURL, apiToken = event.server, event.token
			if event.save {
				if err := saveCLIConnectionTo(configPath, event.server, event.token); err != nil {
					model.message = clientTextFormat("cli.tui.error_save_configuration", map[string]string{"error": err.Error()})
					return model, nil
				}
			}
			if event.setDefault {
				if err := saveCLIConnectionTo("", event.server, event.token); err != nil {
					model.message = clientTextFormat("cli.tui.error_save_configuration", map[string]string{"error": err.Error()})
					return model, nil
				}
			}
			model.mode, model.message = "menu", clientText("cli.tui.connection_verified")
			if event.tokenKind != "" {
				model.message = clientTextFormat("cli.tui.connection_verified_token", map[string]string{"kind": event.tokenKind})
			}
		} else if event.quotes != nil {
			model.items, model.message, model.mode = event.quotes, clientText("cli.tui.quotes_loaded"), "results"
		} else {
			model.categories, model.message, model.mode, model.selection = event.categories, clientText("cli.tui.choose_category"), "categories", 0
		}
	case tea.KeyMsg:
		if event.String() == "ctrl+c" || event.String() == "q" && model.mode != "setup" {
			return model, tea.Quit
		}
		switch model.mode {
		case "setup":
			switch event.Type {
			case tea.KeyEnter:
				if model.focus < 2 {
					model.focus++
					return model, nil
				}
				if model.focus == 2 {
					model.saveConfig = !model.saveConfig
					return model, nil
				}
				if model.focus == 3 {
					model.setDefault = !model.setDefault
					return model, nil
				}
				if !validServerURL(model.serverText) {
					model.message = clientText("cli.tui.error_absolute_url")
					return model, nil
				}
				model.busy, model.message = true, clientText("cli.tui.testing_connection")
				return model, testConnectionCmd(model.serverText, model.tokenText, model.saveConfig, model.setDefault)
			case tea.KeyBackspace:
				if model.focus == 0 {
					model.serverText = trimLastRune(model.serverText)
				} else if model.focus == 1 {
					model.tokenText = trimLastRune(model.tokenText)
				}
			case tea.KeyRunes:
				if model.focus == 0 {
					model.serverText += string(event.Runes)
				} else if model.focus == 1 {
					model.tokenText += string(event.Runes)
				} else if event.String() == " " && model.focus == 2 {
					model.saveConfig = !model.saveConfig
				} else if event.String() == " " && model.focus == 3 {
					model.setDefault = !model.setDefault
				}
			case tea.KeyTab:
				model.focus = (model.focus + 1) % 5
			case tea.KeyShiftTab:
				model.focus = (model.focus + 4) % 5
			case tea.KeySpace:
				if model.focus == 2 {
					model.saveConfig = !model.saveConfig
				} else if model.focus == 3 {
					model.setDefault = !model.setDefault
				}
			}
		case "quote-id":
			switch event.Type {
			case tea.KeyEnter:
				id, err := strconv.Atoi(model.quoteID)
				if err != nil || id < 1 {
					model.message = clientText("cli.tui.error_positive_quote_id")
					return model, nil
				}
				model.busy, model.message = true, clientText("cli.tui.loading_quote")
				return model, fetchQuoteByIDCmd(model.quoteID)
			case tea.KeyBackspace:
				model.quoteID = trimLastRune(model.quoteID)
			case tea.KeyRunes:
				model.quoteID += string(event.Runes)
			case tea.KeyEsc:
				model.mode, model.message = "menu", clientText("cli.tui.choose_action")
			}
		case "list":
			switch event.Type {
			case tea.KeyTab:
				model.focus = (model.focus + 1) % 4
			case tea.KeyShiftTab:
				model.focus = (model.focus + 3) % 4
			case tea.KeyUp:
				model.focus = (model.focus + 3) % 4
			case tea.KeyDown:
				model.focus = (model.focus + 1) % 4
			case tea.KeyBackspace:
				model.updateListField(trimLastRune(model.listField(model.focus)))
			case tea.KeyRunes:
				model.updateListField(model.listField(model.focus) + string(event.Runes))
			case tea.KeyEnter:
				query := url.Values{}
				if model.listCategory != "" {
					query.Set("category", model.listCategory)
				}
				if model.listAuthor != "" {
					query.Set("author", model.listAuthor)
				}
				if model.listPage != "" {
					query.Set("page", model.listPage)
				}
				if model.listLimit != "" {
					query.Set("limit", model.listLimit)
				}
				model.busy, model.message = true, clientText("cli.tui.loading_quotes")
				return model, fetchQuotesCmd("/api/v1/quotes?" + query.Encode())
			case tea.KeyEsc:
				model.mode, model.message = "menu", clientText("cli.tui.choose_action")
			}
		case "menu":
			switch event.String() {
			case "up", "k":
				model.selection = (model.selection + 3) % 4
			case "down", "j":
				model.selection = (model.selection + 1) % 4
			case "enter":
				model.busy = true
				switch model.selection {
				case 0:
					model.message = clientText("cli.tui.loading_random_quote")
					return model, fetchQuotesCmd("/api/v1/quotes/random")
				case 1:
					model.message = clientText("cli.tui.loading_categories")
					return model, fetchCategoriesCmd()
				case 2:
					model.mode, model.quoteID, model.busy = "quote-id", "", false
					model.message = clientText("cli.tui.enter_quote_id")
				case 3:
					model.mode, model.focus, model.busy = "list", 0, false
					model.listCategory, model.listAuthor, model.listPage, model.listLimit = "", "", "1", "20"
					model.message = clientText("cli.tui.list_prompt")
				}
			}
		case "results", "categories":
			if model.mode == "categories" {
				switch event.String() {
				case "up", "k":
					model.selection = (model.selection + 4) % 5
				case "down", "j":
					model.selection = (model.selection + 1) % 5
				case "enter":
					names := []string{"quotes", "anime", "chucknorris", "dadjokes", "programming"}
					query := url.Values{"category": []string{names[model.selection]}, "limit": []string{"20"}}
					model.busy, model.message = true, clientText("cli.tui.loading_category_quotes")
					return model, fetchQuotesCmd("/api/v1/quotes?" + query.Encode())
				case "esc":
					model.mode, model.message = "menu", clientText("cli.tui.choose_action")
				}
			} else if event.Type == tea.KeyEnter || event.Type == tea.KeyEsc {
				model.mode, model.message = "menu", clientText("cli.tui.choose_action")
			}
		}
	}
	return model, nil
}

func (model *tuiModel) listField(index int) string {
	switch index {
	case 0:
		return model.listCategory
	case 1:
		return model.listAuthor
	case 2:
		return model.listPage
	default:
		return model.listLimit
	}
}

func (model *tuiModel) updateListField(value string) {
	switch model.focus {
	case 0:
		model.listCategory = value
	case 1:
		model.listAuthor = value
	case 2:
		model.listPage = value
	case 3:
		model.listLimit = value
	}
}

func (model tuiModel) View() string {
	palette := theme.TerminalPaletteDark
	if model.light {
		palette = theme.TerminalPaletteLight
	}
	titleText := "Quotes"
	if model.unicode && display.EmojiEnabled() {
		titleText = "✨ " + titleText
	}
	titleStyle := lipgloss.NewStyle().Bold(true)
	mutedStyle := lipgloss.NewStyle()
	selectedStyle := lipgloss.NewStyle().Bold(true)
	if colorEnabled {
		titleStyle = titleStyle.Foreground(lipgloss.Color(palette.Primary))
		mutedStyle = mutedStyle.Foreground(lipgloss.Color(palette.Muted))
		selectedStyle = selectedStyle.Foreground(lipgloss.Color(palette.Success))
	}
	title := titleStyle.Render(titleText)
	muted := mutedStyle
	selected := selectedStyle
	var body strings.Builder
	fmt.Fprintf(&body, "%s  %s\n\n", title, muted.Render(clientText("cli.tui.browser_title")))
	switch model.mode {
	case "setup":
		serverMark, tokenMark, saveMark, defaultMark, testMark := " ", " ", " ", " ", " "
		switch model.focus {
		case 0:
			serverMark = ">"
		case 1:
			tokenMark = ">"
		case 2:
			saveMark = ">"
		case 3:
			defaultMark = ">"
		case 4:
			testMark = ">"
		}
		cursor, mask := "▏", "•"
		if !model.unicode {
			cursor, mask = "|", "*"
		}
		fmt.Fprintf(&body, "%s %s: %s%s\n", serverMark, clientText("cli.tui.server_url"), model.serverText, cursor)
		fmt.Fprintf(&body, "%s %s:  %s\n", tokenMark, clientText("cli.tui.api_token"), strings.Repeat(mask, utf8.RuneCountInString(model.tokenText)))
		fmt.Fprintf(&body, "%s [%s] %s\n", saveMark, tuiCheckbox(model.saveConfig), clientText("cli.tui.save_configuration"))
		fmt.Fprintf(&body, "%s [%s] %s\n", defaultMark, tuiCheckbox(model.setDefault), clientText("cli.tui.set_default_server"))
		fmt.Fprintf(&body, "%s [%s]\n\n%s\n", testMark, clientText("cli.tui.test_connection"), tuiKeyHelp(model.unicode, clientText("cli.tui.key_tab_moves"), clientText("cli.tui.key_space_toggles"), clientText("cli.tui.key_enter_activates"), clientText("cli.tui.key_ctrl_c_exits")))
	case "menu":
		options := tuiCommandScreenNames()
		for index, option := range options {
			prefix := "  "
			if index == model.selection {
				prefix = "> "
				option = selected.Render(option)
			}
			fmt.Fprintf(&body, "%s%s\n", prefix, option)
		}
		body.WriteString("\n" + tuiKeyHelp(model.unicode, clientText("cli.tui.key_arrows_jk_select"), clientText("cli.tui.key_enter_open"), clientText("cli.tui.key_q_quit")) + "\n")
	case "quote-id":
		cursor := "▏"
		if !model.unicode {
			cursor = "|"
		}
		fmt.Fprintf(&body, "%s: %s%s\n\n%s\n", clientText("cli.tui.quote_id"), model.quoteID, cursor, tuiKeyHelp(model.unicode, clientText("cli.tui.key_enter_loads_quote"), clientText("cli.tui.key_escape_cancels")))
	case "list":
		fields := []string{
			clientText("cli.tui.category") + ": " + model.listCategory,
			clientText("cli.tui.author") + ": " + model.listAuthor,
			clientText("cli.tui.page") + ": " + model.listPage,
			clientText("cli.tui.limit") + ": " + model.listLimit,
		}
		for index, field := range fields {
			prefix := "  "
			if index == model.focus {
				prefix = "> "
			}
			fmt.Fprintf(&body, "%s%s\n", prefix, field)
		}
		body.WriteString("\n" + tuiKeyHelp(model.unicode, clientText("cli.tui.key_tab_arrows_select"), clientText("cli.tui.key_enter_lists_quotes"), clientText("cli.tui.key_escape_cancels")) + "\n")
	case "results":
		for _, item := range model.items {
			quoteText := item.Quote
			if model.unicode {
				quoteText = "“" + quoteText + "”"
			}
			fmt.Fprintf(&body, "%s\n", quoteText)
			if item.Author != "" {
				separator := " - "
				if model.unicode {
					separator = "  — "
				}
				fmt.Fprintf(&body, "%s%s", separator, item.Author)
			}
			if item.Category != "" {
				fmt.Fprintf(&body, "  [%s]", clientText("category."+item.Category))
			}
			body.WriteByte('\n')
		}
		body.WriteString("\n" + tuiKeyHelp(model.unicode, clientText("cli.tui.key_enter_escape_menu"), clientText("cli.tui.key_q_quit")) + "\n")
	case "categories":
		for index, name := range []string{"quotes", "anime", "chucknorris", "dadjokes", "programming"} {
			label := clientText("category." + name)
			prefix := "  "
			if index == model.selection {
				prefix = "> "
				label = selected.Render(label)
			}
			fmt.Fprintf(&body, "%s%s\t%s\n", prefix, label, format.Count(int64(model.categories[name]), clientLanguage))
		}
		body.WriteString("\n" + tuiKeyHelp(model.unicode, clientText("cli.tui.key_arrows_select"), clientText("cli.tui.key_enter_browse_category"), clientText("cli.tui.key_escape_menu"), clientText("cli.tui.key_q_quit")) + "\n")
	}
	if model.message != "" {
		status := model.message
		if model.busy {
			status = clientTextFormat("cli.tui.working", map[string]string{"message": status})
		}
		if !model.unicode {
			status = strings.ReplaceAll(status, "…", "...")
		}
		fmt.Fprintf(&body, "\n%s\n", muted.Render(status))
	}
	size := terminal.GetTerminalSize()
	if size.Mode == terminal.SizeModeMicro {
		return body.String()
	}
	maxWidth := model.width
	if maxWidth <= 0 || maxWidth > size.Cols {
		maxWidth = size.Cols
	}
	return lipgloss.NewStyle().Width(maxWidth).Render(body.String())
}

func tuiKeyHelp(unicode bool, parts ...string) string {
	separator := " | "
	if unicode {
		separator = " · "
	} else {
		for index, part := range parts {
			part = strings.ReplaceAll(part, "↑/↓", "Up/Down")
			part = strings.ReplaceAll(part, "↑", "Up")
			part = strings.ReplaceAll(part, "↓", "Down")
			parts[index] = part
		}
	}
	return strings.Join(parts, separator)
}

func tuiCommandScreenNames() []string {
	return []string{clientText("cli.tui.command_random"), clientText("cli.tui.command_categories"), clientText("cli.tui.command_quote_by_id"), clientText("cli.tui.command_list_quotes")}
}

func fetchQuotesCmd(path string) tea.Cmd {
	return func() tea.Msg {
		var items []quote
		if strings.Contains(path, "/random") {
			var item quote
			if err := getJSON(path, &item); err != nil {
				return tuiResult{err: err}
			}
			items = []quote{item}
		} else if err := getJSON(path, &items); err != nil {
			return tuiResult{err: err}
		}
		return tuiResult{quotes: items}
	}
}

func fetchCategoriesCmd() tea.Cmd {
	return func() tea.Msg {
		var counts map[string]int
		if err := getJSON("/api/v1/categories", &counts); err != nil {
			return tuiResult{err: err}
		}
		return tuiResult{categories: counts}
	}
}

func fetchQuoteByIDCmd(id string) tea.Cmd {
	return func() tea.Msg {
		var item quote
		if err := getJSON("/api/v1/quotes/"+url.PathEscape(id), &item); err != nil {
			return tuiResult{err: err}
		}
		return tuiResult{quotes: []quote{item}}
	}
}

func testConnectionCmd(server, token string, save, setDefault bool) tea.Cmd {
	return func() tea.Msg {
		tokenKind, err := probeServerDetails(server, token)
		if err != nil {
			return tuiResult{setup: true, err: err}
		}
		return tuiResult{setup: true, server: server, token: token, save: save, setDefault: setDefault, tokenKind: tokenKind}
	}
}

func probeServer(server, token string) error {
	_, err := probeServerDetails(server, token)
	return err
}

func probeServerDetails(server, token string) (tokenKind string, resultErr error) {
	request, err := http.NewRequest(http.MethodGet, strings.TrimRight(server, "/")+"/api/autodiscover", nil)
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_create_connection_test"), err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", resolvedClientLanguage())
	request.Header.Set("User-Agent", "quotes-cli/"+Version)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_connect_server"), err)
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil && resultErr == nil {
			resultErr = fmt.Errorf("%s: %w", clientText("cli.tui.error_close_connection_test"), closeErr)
		}
	}()
	var envelope apiResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&envelope); err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_decode_connection_test"), err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if envelope.Message != "" {
			return "", errors.New(clientTextFormat("cli.tui.error_server_status_message", map[string]string{"status": response.Status, "message": envelope.Message}))
		}
		return "", errors.New(clientTextFormat("cli.tui.error_server_status", map[string]string{"status": response.Status}))
	}
	if !envelope.OK {
		return "", errors.New(clientTextFormat("cli.tui.error_connection_rejected", map[string]string{"message": envelope.Message}))
	}
	if token != "" {
		tokenKind, err = probeTokenKind(server, token)
		if err != nil {
			return "", err
		}
	}
	return tokenKind, nil
}

func probeTokenKind(server, token string) (tokenKind string, resultErr error) {
	request, err := http.NewRequest(http.MethodGet, strings.TrimRight(server, "/")+"/api/v1/server/auth/check", nil)
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_create_token_request"), err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Accept-Language", resolvedClientLanguage())
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("User-Agent", "quotes-cli/"+Version)
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
	if err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_validate_token"), err)
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil && resultErr == nil {
			resultErr = fmt.Errorf("%s: %w", clientText("cli.tui.error_close_token_response"), closeErr)
		}
	}()
	var envelope apiResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&envelope); err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_decode_token_response"), err)
	}
	if response.StatusCode == http.StatusUnauthorized {
		return "", errors.New(clientText("cli.tui.error_invalid_token"))
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", errors.New(clientTextFormat("cli.tui.error_token_status", map[string]string{"status": response.Status}))
	}
	if !envelope.OK {
		return "", errors.New(clientTextFormat("cli.tui.error_token_rejected", map[string]string{"message": envelope.Message}))
	}
	var payload struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err != nil {
		return "", fmt.Errorf("%s: %w", clientText("cli.tui.error_decode_token_kind"), err)
	}
	if payload.Kind != "owner" && payload.Kind != "operator" {
		return "", errors.New(clientText("cli.tui.error_unsupported_token_kind"))
	}
	return payload.Kind, nil
}

func runInlineSetup(path string) error {
	reader := bufio.NewReader(os.Stdin)
	fmt.Fprintln(os.Stdout, clientText("cli.tui.inline_setup_title"))
	fmt.Fprint(os.Stdout, clientText("cli.tui.server_url")+": ")
	server, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return fmt.Errorf("%s: %w", clientText("cli.tui.error_read_server_url"), err)
	}
	server = strings.TrimSpace(server)
	if !validServerURL(server) {
		return clientUsageError{message: clientText("cli.tui.error_absolute_url")}
	}
	fmt.Fprint(os.Stdout, clientText("cli.tui.inline_token_prompt"))
	tokenBytes, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stdout)
	if err != nil && err != io.EOF {
		return fmt.Errorf("%s: %w", clientText("cli.tui.error_read_token"), err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	fmt.Fprint(os.Stdout, clientText("cli.tui.inline_save_prompt"))
	saveAnswer, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return fmt.Errorf("%s: %w", clientText("cli.tui.error_read_save_choice"), err)
	}
	save := !strings.EqualFold(strings.TrimSpace(saveAnswer), "n")
	fmt.Fprint(os.Stdout, clientText("cli.tui.inline_default_prompt"))
	defaultAnswer, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return fmt.Errorf("%s: %w", clientText("cli.tui.error_read_default_choice"), err)
	}
	setDefault := strings.EqualFold(strings.TrimSpace(defaultAnswer), "y") || strings.EqualFold(strings.TrimSpace(defaultAnswer), "yes")
	fmt.Fprintln(os.Stdout, clientText("cli.tui.testing_connection"))
	tokenKind, err := probeServerDetails(server, token)
	if err != nil {
		return err
	}
	if save {
		if err := saveCLIConnectionTo(path, server, token); err != nil {
			return errors.New(clientTextFormat("cli.tui.error_save_configuration", map[string]string{"error": err.Error()}))
		}
	}
	if setDefault {
		if err := saveCLIConnectionTo("", server, token); err != nil {
			return errors.New(clientTextFormat("cli.tui.error_save_configuration", map[string]string{"error": err.Error()}))
		}
	}
	serverURL, apiToken = server, token
	if tokenKind == "" {
		fmt.Fprintln(os.Stdout, clientText("cli.tui.connection_verified_short"))
	} else {
		fmt.Fprintln(os.Stdout, clientTextFormat("cli.tui.connection_verified_kind", map[string]string{"kind": tokenKind}))
	}
	return runInlineBrowser(reader)
}

func runInlineBrowser(reader *bufio.Reader) error {
	for {
		fmt.Fprintln(os.Stdout, "\n"+clientText("cli.tui.inline_app_title"))
		fmt.Fprintln(os.Stdout, clientText("cli.tui.inline_menu"))
		fmt.Fprint(os.Stdout, clientText("cli.tui.inline_prompt"))
		choice, err := reader.ReadString('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("%s: %w", clientText("cli.tui.error_read_menu_choice"), err)
		}
		switch strings.TrimSpace(choice) {
		case "q", "Q", "":
			return nil
		case "1":
			var item quote
			if err := getJSON("/api/v1/quotes/random", &item); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.tui.error_label"), err)
			} else if err := printQuote(os.Stdout, item, "plain"); err != nil {
				return err
			}
		case "2":
			var counts map[string]int
			if err := getJSON("/api/v1/categories", &counts); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.tui.error_label"), err)
			} else if err := printCategories(os.Stdout, counts, "plain"); err != nil {
				return err
			}
		case "3":
			fmt.Fprint(os.Stdout, clientText("cli.tui.quote_id")+": ")
			id, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				return fmt.Errorf("%s: %w", clientText("cli.tui.error_read_quote_id"), err)
			}
			id = strings.TrimSpace(id)
			if _, err := strconv.Atoi(id); err != nil {
				fmt.Fprintln(os.Stderr, clientText("cli.tui.error_quote_id_number"))
				continue
			}
			var item quote
			if err := getJSON("/api/v1/quotes/"+url.PathEscape(id), &item); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.tui.error_label"), err)
			} else if err := printQuote(os.Stdout, item, "plain"); err != nil {
				return err
			}
		case "4":
			filters := url.Values{}
			for _, field := range []struct{ name, prompt string }{{"category", clientText("cli.tui.category_optional")}, {"author", clientText("cli.tui.author_optional")}, {"page", clientText("cli.tui.page_default")}, {"limit", clientText("cli.tui.limit_default")}} {
				fmt.Fprintf(os.Stdout, "%s: ", field.prompt)
				value, err := reader.ReadString('\n')
				if err != nil && err != io.EOF {
					return fmt.Errorf("%s: %w", clientTextFormat("cli.tui.error_read_filter", map[string]string{"field": field.name}), err)
				}
				value = strings.TrimSpace(value)
				if value != "" {
					filters.Set(field.name, value)
				}
			}
			var items []quote
			if err := getJSON("/api/v1/quotes?"+filters.Encode(), &items); err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", clientText("cli.tui.error_label"), err)
			} else if err := printQuotes(os.Stdout, items, "plain"); err != nil {
				return err
			}
		default:
			fmt.Fprintln(os.Stderr, clientText("cli.tui.error_choose_menu"))
		}
	}
}

func tuiCheckbox(enabled bool) string {
	if enabled {
		return "x"
	}
	return " "
}

func trimLastRune(value string) string {
	_, width := utf8.DecodeLastRuneInString(value)
	if width == 0 {
		return value
	}
	return value[:len(value)-width]
}
