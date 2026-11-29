//go:build gui && (linux || darwin || windows)

package main

import (
	"errors"
	"net/url"
	"strings"

	"github.com/apimgr/quotes/src/common/format"
	"github.com/gogpu/gogpu"
	"github.com/gogpu/ui/app"
	"github.com/gogpu/ui/core/button"
	"github.com/gogpu/ui/core/checkbox"
	"github.com/gogpu/ui/core/dialog"
	"github.com/gogpu/ui/core/textfield"
	"github.com/gogpu/ui/desktop"
	"github.com/gogpu/ui/primitives"
	"github.com/gogpu/ui/state"
	"github.com/gogpu/ui/theme/material3"
	"github.com/gogpu/ui/widget"
)

type nativeClient struct {
	app           *app.App
	configPath    string
	server        string
	token         string
	message       string
	profile       bool
	theme         *material3.Theme
	saved         state.Signal[bool]
	defaultServer state.Signal[bool]
	autostart     state.Signal[bool]
}

func runNativeGUI(configPath string) error {
	config, err := loadCLIConfig(configPath)
	if err != nil {
		return err
	}
	if config.Display.Mode == "tui" {
		return runTUI(configPath)
	}
	if config.Display.Mode != "auto" && config.Display.Mode != "gui" {
		return clientUsageError{message: clientText("cli.gui.error_invalid_mode")}
	}
	if config.Theme.Mode != "auto" && config.Theme.Mode != "light" && config.Theme.Mode != "dark" {
		return clientUsageError{message: clientText("cli.gui.error_invalid_theme")}
	}
	if config.Server.Primary != "" {
		serverURL = config.Server.Primary
	}
	if config.Auth.Token != "" {
		apiToken = config.Auth.Token
	}
	appConfig := gogpu.DefaultConfig().WithTitle("Quotes").WithSize(900, 680)
	gpuApp := gogpu.NewApp(appConfig)
	guiTheme := nativeTheme(config.Theme.Mode == "dark")
	uiApp := app.New(
		app.WithWindowProvider(gpuApp),
		app.WithPlatformProvider(gpuApp),
		app.WithEventSource(gpuApp.EventSource()),
		app.WithTheme(guiTheme.AsTheme()),
	)
	if config.Theme.Mode == "auto" {
		gpuApp.OnSurfaceAvailable(func() {
			*guiTheme = *nativeTheme(gpuApp.DarkMode())
			uiApp.SetTheme(guiTheme.AsTheme())
		})
	}
	client := &nativeClient{
		app: uiApp, configPath: configPath, server: config.Server.Primary, token: config.Auth.Token, theme: guiTheme,
		profile: configPath != "", saved: state.NewSignal(true), defaultServer: state.NewSignal(false),
		autostart: state.NewSignal(guiAutostartEnabled()),
	}
	if strings.TrimSpace(client.server) == "" {
		client.showSetup()
	} else {
		client.showMenu()
	}
	return desktop.Run(gpuApp, uiApp)
}

func nativeTheme(dark bool) *material3.Theme {
	if dark {
		return material3.NewDark(widget.Hex(0x6750A4))
	}
	return material3.New(widget.Hex(0x6750A4))
}

func (c *nativeClient) setScreen(root *primitives.BoxWidget) {
	c.app.Window().SetRoot(root)
}

func (c *nativeClient) layout(title string, body ...widget.Widget) *primitives.BoxWidget {
	children := []widget.Widget{
		primitives.Text(title).FontSize(26).Bold(),
		primitives.Text(clientText("cli.gui.client_subtitle")).FontSize(13),
	}
	children = append(children, body...)
	return primitives.Box(children...).Padding(28).Gap(16)
}

func (c *nativeClient) textField(label, value string, changed func(string), password bool) widget.Widget {
	options := []textfield.Option{textfield.InitialValue(value), textfield.Placeholder(label), textfield.OnChange(changed), textfield.PainterOpt(material3.TextFieldPainter{Theme: c.theme})}
	if password {
		options = append(options, textfield.InputTypeOpt(textfield.TypePassword))
	}
	return primitives.Box(primitives.Text(label).FontSize(14), textfield.New(options...)).Gap(6)
}

func (c *nativeClient) action(label string, callback func()) widget.Widget {
	return button.New(button.Text(label), button.OnClick(callback), button.VariantOpt(button.Filled), button.PainterOpt(material3.ButtonPainter{Theme: c.theme}))
}

func (c *nativeClient) showSetup() {
	serverField := c.textField(clientText("cli.gui.server_url"), c.server, func(value string) { c.server = strings.TrimSpace(value) }, false)
	tokenField := c.textField(clientText("cli.gui.api_token_optional"), c.token, func(value string) { c.token = value }, true)
	saveOption := checkbox.New(checkbox.LabelOpt(clientText("cli.gui.save_configuration")), checkbox.CheckedSignal(c.saved), checkbox.PainterOpt(material3.CheckboxPainter{Theme: c.theme}))
	defaultOption := checkbox.New(checkbox.LabelOpt(clientText("cli.gui.set_default_server")), checkbox.CheckedSignal(c.defaultServer), checkbox.PainterOpt(material3.CheckboxPainter{Theme: c.theme}))
	children := []widget.Widget{
		primitives.Text(clientText("cli.gui.setup_intro")).FontSize(15), serverField, tokenField,
		saveOption, defaultOption,
	}
	if guiAutostartSupported() {
		children = append(children, checkbox.New(checkbox.LabelOpt(clientText("cli.gui.autostart")), checkbox.CheckedSignal(c.autostart), checkbox.PainterOpt(material3.CheckboxPainter{Theme: c.theme})))
	}
	children = append(children,
		c.action(clientText("cli.gui.test_connection"), func() { c.testSetup(false) }),
		c.action(clientText("cli.gui.connect"), func() { c.testSetup(true) }),
		c.action(clientText("common.cancel"), func() {
			c.message = clientText("cli.gui.setup_cancelled")
			c.setScreen(c.layout(clientText("cli.gui.setup_title"), primitives.Text(c.message)))
		}),
	)
	if c.message != "" {
		children = append(children, primitives.Text(c.message).FontSize(14))
	}
	c.setScreen(c.layout(clientText("cli.gui.setup_title"), children...))
}

func (c *nativeClient) testSetup(save bool) {
	if !validServerURL(c.server) {
		c.message = clientText("cli.gui.error_absolute_url")
		c.showSetup()
		return
	}
	if err := probeServer(c.server, c.token); err != nil {
		c.message = err.Error()
		c.showSetup()
		return
	}
	previousServer, previousToken := serverURL, apiToken
	serverURL, apiToken = c.server, c.token
	var details struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := getJSON("/api/autodiscover", &details); err != nil {
		serverURL, apiToken = previousServer, previousToken
		c.message = err.Error()
		c.showSetup()
		return
	}
	tokenInfo := ""
	if c.token != "" {
		var auth struct {
			Kind string `json:"kind"`
		}
		if err := getJSON("/api/v1/server/auth/check", &auth); err != nil {
			serverURL, apiToken = previousServer, previousToken
			c.message = err.Error()
			c.showSetup()
			return
		}
		if auth.Kind != "operator" && auth.Kind != "owner" {
			serverURL, apiToken = previousServer, previousToken
			c.message = clientText("cli.gui.error_token_kind")
			c.showSetup()
			return
		}
		tokenInfo = clientTextFormat("cli.gui.token_kind_suffix", map[string]string{"kind": auth.Kind})
	}
	serverURL, apiToken = previousServer, previousToken
	serverInfo := strings.TrimSpace(details.Name + " " + details.Version)
	if serverInfo == "" {
		serverInfo = clientText("cli.gui.server_name")
	}
	if !save {
		c.message = clientTextFormat("cli.gui.connection_success", map[string]string{"server": serverInfo, "token_info": tokenInfo})
		c.showSetup()
		return
	}
	if c.saved.Get() {
		if err := saveCLIConnectionTo(c.configPath, c.server, c.token); err != nil {
			c.message = clientTextFormat("cli.gui.save_configuration_error", map[string]string{"error": err.Error()})
			c.showSetup()
			return
		}
	}
	if c.profile && c.defaultServer.Get() {
		if err := saveCLIConnectionTo("", c.server, c.token); err != nil {
			c.message = clientTextFormat("cli.gui.save_configuration_error", map[string]string{"error": err.Error()})
			c.showSetup()
			return
		}
	}
	if guiAutostartSupported() {
		if err := setGUIAutostart(c.autostart.Get()); err != nil {
			c.autostart.Set(false)
			c.message = clientTextFormat("cli.gui.autostart_error", map[string]string{"error": err.Error()})
			c.showSetup()
			return
		}
	}
	serverURL, apiToken = c.server, c.token
	c.message = clientTextFormat("cli.gui.connected", map[string]string{"server": serverInfo, "token_info": tokenInfo})
	c.showMenu()
}

func (c *nativeClient) showMenu() {
	c.message = clientText("cli.gui.choose_command")
	c.setScreen(c.layout(clientText("home.title"),
		primitives.Text(c.message).FontSize(15),
		c.action(guiCommandScreenLabels()[0], func() { c.showRandom() }),
		c.action(guiCommandScreenLabels()[1], func() { c.showCategories() }),
		c.action(guiCommandScreenLabels()[2], func() { c.showQuoteLookup() }),
		c.action(guiCommandScreenLabels()[3], func() { c.showList() }),
		c.action(clientText("cli.gui.settings_connection"), func() { c.showSetup() }),
	))
}

func (c *nativeClient) showRandom() {
	category := ""
	field := textfield.New(textfield.Placeholder(clientText("cli.gui.optional_category")), textfield.OnChange(func(value string) { category = strings.TrimSpace(value) }), textfield.PainterOpt(material3.TextFieldPainter{Theme: c.theme}))
	c.setScreen(c.layout(clientText("cli.gui.random_quote"), primitives.Text(clientText("cli.gui.random_filter_help")), field,
		c.action(clientText("cli.gui.get_random_quote"), func() {
			query := url.Values{}
			if category != "" {
				query.Set("category", category)
			}
			var item quote
			if err := getJSON("/api/v1/quotes/random?"+query.Encode(), &item); err != nil {
				c.showError(err)
				return
			}
			c.showQuoteResult(clientText("cli.gui.random_quote"), []quote{item})
		}), c.action(clientText("cli.gui.back"), c.showMenu)))
}

func (c *nativeClient) showCategories() {
	var counts map[string]int
	if err := getJSON("/api/v1/categories", &counts); err != nil {
		c.showError(err)
		return
	}
	rows := []widget.Widget{primitives.Text(clientText("cli.gui.category_counts")).FontSize(17).Bold()}
	for _, name := range []string{"quotes", "anime", "chucknorris", "dadjokes", "programming"} {
		category := name
		rows = append(rows, c.action(clientTextFormat("cli.gui.category_count", map[string]string{"category": clientText("category." + name), "count": format.Count(int64(counts[name]), clientLanguage)}), func() { c.showListWithCategory(category) }))
	}
	rows = append(rows, c.action(clientText("cli.gui.back"), c.showMenu))
	c.setScreen(c.layout(clientText("cli.gui.categories"), rows...))
}

func (c *nativeClient) showQuoteLookup() {
	id := ""
	field := textfield.New(textfield.Placeholder(clientText("cli.tui.quote_id")), textfield.OnChange(func(value string) { id = strings.TrimSpace(value) }), textfield.PainterOpt(material3.TextFieldPainter{Theme: c.theme}))
	c.setScreen(c.layout(clientText("cli.gui.quote_by_id"), field,
		c.action(clientText("cli.gui.lookup_quote"), func() {
			if id == "" || strings.Contains(id, "/") {
				c.showError(errors.New(clientText("cli.gui.error_enter_quote_id")))
				return
			}
			var item quote
			if err := getJSON("/api/v1/quotes/"+url.PathEscape(id), &item); err != nil {
				c.showError(err)
				return
			}
			c.showQuoteResult(clientText("cli.gui.quote"), []quote{item})
		}), c.action(clientText("cli.gui.back"), c.showMenu)))
}

func (c *nativeClient) showList() { c.showListWithCategory("") }

func (c *nativeClient) showListWithCategory(category string) {
	author, pageText, limitText := "", "1", "20"
	categoryText := category
	queryFields := []widget.Widget{
		c.textField(clientText("cli.tui.category"), categoryText, func(value string) { categoryText = strings.TrimSpace(value) }, false),
		c.textField(clientText("cli.tui.author"), author, func(value string) { author = strings.TrimSpace(value) }, false),
		c.textField(clientText("cli.tui.page"), pageText, func(value string) { pageText = strings.TrimSpace(value) }, false),
		c.textField(clientText("cli.tui.limit"), limitText, func(value string) { limitText = strings.TrimSpace(value) }, false),
	}
	queryFields = append(queryFields, c.action(clientText("cli.gui.search_quotes"), func() {
		query := url.Values{}
		if categoryText != "" {
			query.Set("category", categoryText)
		}
		if author != "" {
			query.Set("author", author)
		}
		if pageText != "" {
			query.Set("page", pageText)
		}
		if limitText != "" {
			query.Set("limit", limitText)
		}
		var result []quote
		if err := getJSON("/api/v1/quotes?"+query.Encode(), &result); err != nil {
			c.showError(err)
			return
		}
		c.showQuoteResult(clientText("cli.gui.quote_results"), result)
	}), c.action(clientText("cli.gui.back"), c.showMenu))
	c.setScreen(c.layout(clientText("cli.gui.list_quotes"), queryFields...))
}

func (c *nativeClient) showQuoteResult(title string, items []quote) {
	rows := []widget.Widget{}
	if len(items) == 0 {
		rows = append(rows, primitives.Text(clientText("cli.gui.no_quotes")))
	}
	for _, item := range items {
		rows = append(rows, primitives.Box(
			primitives.Text(item.Quote).FontSize(18).Bold(),
			primitives.Text(clientTextFormat("cli.gui.quote_metadata", map[string]string{"author": item.Author, "category": clientText("category." + item.Category), "id": format.Count(int64(item.ID), clientLanguage)})).FontSize(13),
		).Padding(14).Gap(8))
	}
	rows = append(rows, c.action(clientText("cli.gui.back_to_menu"), c.showMenu))
	c.setScreen(c.layout(title, rows...))
}

func (c *nativeClient) showError(err error) {
	message := err.Error()
	if strings.HasPrefix(message, "API returned ") {
		if _, detail, ok := strings.Cut(message, ": "); ok {
			message = detail
		}
	}
	modal := dialog.New(
		dialog.Title(clientText("cli.gui.request_failed")),
		dialog.Content(primitives.Text(message)),
		dialog.Actions(dialog.Action{Label: clientText("cli.gui.ok"), Default: true}),
		dialog.PainterOpt(material3.DialogPainter{Theme: c.theme}),
	)
	modal.Show(c.app.Window().Context())
}

var guiCommandScreenNames = []string{"Random quote", "Categories", "Quote by ID", "List quotes"}

func guiCommandScreenLabels() []string {
	return []string{clientText("cli.tui.command_random"), clientText("cli.tui.command_categories"), clientText("cli.tui.command_quote_by_id"), clientText("cli.tui.command_list_quotes")}
}
