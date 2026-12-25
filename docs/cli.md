# Command-line client

`quotes-cli` reads from the Quotes API. Public quote retrieval does not
require a token. It supports random quotes, category listing, quote lookup,
filtered listing, a terminal interface, and optional native GUI builds.

Replace `YOUR_SERVER` with the DNS name or address of a Quotes instance:

```sh
quotes-cli --server https://YOUR_SERVER random --category programming
quotes-cli --server https://YOUR_SERVER categories
quotes-cli --server https://YOUR_SERVER quote 42
quotes-cli --server https://YOUR_SERVER list --category programming --author "Ada Lovelace"
quotes-cli --server https://YOUR_SERVER --format json random
quotes-cli --update check
quotes-cli --update yes
```

Commands are `random [--category CATEGORY]`, `categories`, `quote ID`, and
`list [--category CATEGORY] [--author NAME] [--page N] [--limit N]`. The
canonical output flag is `--format`, with `table`, `json`, and `plain` values.
`--color` accepts `auto`, `on`, and `off`; `--debug` enables debug output;
`--lang` selects `en`, `es`, `fr`, `ar`, `de`, or `it`. Only `-h` and `-v`
have short forms.

`--token` supplies a Bearer token and `--token-file FILE` reads token bytes
verbatim. Public quote routes do not need either. A token from the environment
is never saved. API errors are written to stderr.

## Server selection and configuration

The client checks every server candidate with `GET /api/autodiscover` and
accepts it only when the response identifies Quotes. Candidate order is:

1. `--server URL`
2. `QUOTES_SERVER_PRIMARY`
3. `DOMAIN`, with optional `PORT`
4. `server.primary` in `cli.yml`
5. The embedded official site, when configured

An invalid explicit flag or environment candidate is an error. An invalid
configured or default candidate is skipped. The client saves a checked
`--server` value only when `server.primary` is empty or invalid. If no
candidate works, an interactive run opens setup; non-interactive use reports
setup instructions.

The default configuration path is
`~/.config/apimgr/quotes/cli.yml` on Unix and
`%APPDATA%\apimgr\quotes\cli.yml` on Windows. The file and its directory use
private permissions. `--config NAME` selects `NAME.yml` (or an existing
`.yaml`) under the same configuration directory. Absolute paths and `~/`
paths are also accepted. Relative `auth.token_file` paths are resolved under
the directory containing the selected config file.

```yaml
server:
  primary: ""
  api_version: v1
  timeout: 30s
  retry: 3
  retry_delay: 1s
auth:
  token: ""
  token_file: ""
output:
  format: table
  color: auto
  pager: auto
  quiet: false
  verbose: false
update:
  auto: false
display:
  mode: auto
tui:
  enabled: true
  theme: dark
  mouse: true
  unicode: true
debug: false
defaults:
  lang: auto
  limit: 20
```

`server.timeout` defaults to 30 seconds and can be overridden for one run by
`QUOTES_SERVER_TIMEOUT`. `server.retry` is the number of retries after the
first attempt (default 3), and `server.retry_delay` is the base delay
(default 1 second). Idempotent requests retry network errors and HTTP 408,
429, 502, 503, and 504. Delay doubles per retry, with jitter and a 30-second
cap; `Retry-After` takes precedence. Non-idempotent requests retry only when
the client can establish that the request did not reach the server.

Client environment overrides are `QUOTES_SERVER_PRIMARY`,
`QUOTES_SERVER_TIMEOUT`, `QUOTES_TOKEN`, `TOKEN`, `DOMAIN`, `PORT`,
`QUOTES_OUTPUT_FORMAT`, `QUOTES_OUTPUT_COLOR`, `QUOTES_OUTPUT_EMOJI`, and
`QUOTES_DEBUG`. `QUOTES_TOKEN` takes precedence over `TOKEN`; neither is
saved. `QUOTES_SERVER_PRIMARY` takes precedence over `DOMAIN` and `PORT`.
`DOMAIN` may be a host or full URL; `PORT` is ignored for a full URL, and
port 80 selects HTTP. Pager, quiet, and verbose have config settings only;
they have no flags or environment overrides.

`NO_COLOR` disables all color and emoji output and cannot be overridden.
Without `NO_COLOR`, color is automatic on a capable TTY; `--color=on` may
enable color under `TERM=dumb`, but does not enable emoji or terminal-control
sequences. `output.emoji` or `QUOTES_OUTPUT_EMOJI` can force emoji only when
`NO_COLOR` is unset and `TERM` is not `dumb`.

`defaults.lang` accepts `auto`, `en`, `es`, `fr`, `ar`, `de`, or `it`; `auto`
uses `LC_ALL`, then `LANG`. `defaults.limit` sets the list limit from 1 to
1000. `debug` is overridden by `QUOTES_DEBUG`, then `--debug`.

## Display modes and shell integration

Starting `quotes-cli` without a command chooses a display from `display.mode`:
`auto`, `gui`, or `tui`. `auto` selects a native GUI when available on a local
desktop, otherwise it selects the TUI for an interactive terminal. SSH and
Mosh sessions use the TUI. A forced GUI request on a static build reports that
the GUI is unavailable rather than silently starting the TUI. `tui.enabled`,
`tui.mouse`, and `tui.unicode` control TUI availability, mouse input, and
Unicode characters. `tui.theme` accepts `dark`, `light`, or `system`.

The TUI offers random quotes, category counts and browsing, quote lookup by
ID, and quote listing with category and author filters. Use arrows or `j`/`k`,
Enter, Tab, and `q` to navigate. First run asks for a server and optional
token, checks the connection, and offers to save the settings.

Use `quotes-cli --shell completions [bash|zsh|fish|powershell|pwsh]` to print
completion code, or `quotes-cli --shell init [SHELL]` to print an eval-ready
command. Omit the shell name to use `$SHELL`. `sh`, `dash`, and `ksh` have no
completion script; shell init prints a comment for them. `--shell --help`
shows shell-specific help.

## Updates

`--update check` checks the configured server for a compatible CLI release.
`--update yes` downloads the matching platform binary from the versioned
`/api/{api_version}/cli/binaries/{filename}` route, checks its SHA-256 against
`/api/autodiscover`, replaces the current executable, and restarts it. Updates
are downloaded only from HTTPS servers. Normal invocations check for updates;
interactive sessions ask before installing, while non-interactive sessions
install silently only when `update.auto` is true. A different server major
version produces a warning. The server can enforce a minimum CLI version; an
outdated client must run `--update yes` before making API requests.

## GUI builds

Static client artifacts omit GUI dependencies and work across distributions.
GUI-tagged artifacts use `github.com/gogpu/ui` and `github.com/gogpu/gogpu`,
require the platform system loader, and are not cross-distribution static
binaries. The static updater does not replace GUI artifacts.
