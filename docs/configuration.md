# Configuration

Configuration is file-backed. The merged files are the only source of operator-editable settings. Database records hold application state, not configuration. There is no web administration panel or runtime configuration mutation API.

Human-readable timestamps on clearnet pages use the process `TZ` IANA timezone (default `America/New_York`); Tor pages always use UTC to avoid disclosing the operator's timezone. Machine-readable API and feed timestamps remain UTC. The scheduler uses `scheduler.timezone` for cron tasks except log rotation, which always runs at 00:00 UTC.

## Files and precedence

`server.yml` is the base file and may contain any setting. Optional `server.d/*.yml` and `server.d/*.yaml` drop-ins override it in byte-wise filename order. Operators can split drop-ins however they prefer; there are no canonical per-area files and the server never automatically splits or moves settings between files. `secrets.yml` is the credentials layer. Merge order is built-in defaults, `server.yml`, ordered drop-ins, then `secrets.yml`; maps merge recursively, while scalars and lists replace earlier values. Environment variables and command-line flags follow the per-setting precedence documented below.

The old `{config_dir}/yaml.d/` layout is supported only as a one-time migration: if `server.d/` is absent and `yaml.d/` exists, startup renames the directory to `server.d/` without changing its files. If both exist, `server.d/` is used and `yaml.d/` is ignored with one warning. On a read-only configuration directory, `yaml.d/` is read as `server.d/` with one warning.

Startup also migrates the legacy setting names supported by the current release in place; it does not split area files. Canonical keys win when both names are present. Explicitly retired keys are removed after the backup is made; unlisted keys in defined sections are retained for the normal unknown-key warning. This includes the old logging, scheduler, web, database, branding, SEO, page content, contact, admin, SSL, and security names. The HTTPS port is folded into a single numeric `server.port` as a dual-port value; an already dual port is preserved. Legacy scheduler task rows retain only `enabled`, `schedule`, `retry_on_fail`, and `retry_delay`.

Legacy installation and previous-key values are first moved from `server.yml` and drop-ins into owner-only `secrets.yml`. On startup, they are imported into `app_secrets` only when the canonical database row is missing; the legacy file keys are removed only after the database import succeeds. A database failure leaves the legacy values available for the next startup.

Any configuration file can configure the generated AI discovery document and conditional PGP public-key publication. For example, place this in `server.yml` or a drop-in of your choice:

```yaml
web:
  llms:
    include_endpoints: true
    include_schemas: false
    custom_sections: []
  security:
    report_url: https://github.com/apimgr/quotes/security/advisories/new
    publish_pgp_key: false
    expires: ""
    policy: ""
```

`/.well-known/llms.txt` and `/llms.txt` are always available. An operator may add up to ten Markdown sections; unsafe links are reduced to plain link text and HTML tags are escaped. `web.security.report_url` sets the primary private vulnerability-reporting URL, `web.security.policy` replaces the built-in coordinated disclosure policy with operator-supplied Markdown, and `web.security.expires` sets the RFC 9116 expiry (RFC 3339 or date; blank calculates one year ahead). `web.security.publish_pgp_key` only publishes an existing security keypair. `quotes --maintenance pgp generate` creates a keypair after operator authorization and enables publication; `quotes --maintenance pgp export public [path]` exports its public key; `quotes --maintenance pgp delete` requires a typed confirmation and disables publication.

## Database maintenance recovery

Self-healing retries database connection and schema migration failures while the HTTP listener and health endpoints remain available. A failed database leaves the server in maintenance status; writes and routes that need the database return `503`, while health endpoints report the reason and retry state. Responses include `Retry-After`, `X-Maintenance-Mode`, and `X-Maintenance-Reason` headers. The retry count resets when the process restarts.

Configure retry policy in `server.yml` or any `server.d/` drop-in:

```yaml
server:
  maintenance:
    self_healing:
      retry_interval: 30s
      max_attempts: 0
    cleanup:
      disk_threshold: 90
      log_retention_days: 7
    notify:
      on_enter: true
      on_exit: true
```

`max_attempts: 0` retries indefinitely. A positive value stops retrying when that many attempts fail; health then reports `exhausted: true` and an operator must fix the underlying issue and restart the service. The health object includes the failure reason, safe operator guidance, maintenance start time, attempt count, and last and next retry timestamps.

`notify.on_enter` and `notify.on_exit` control the corresponding email notices. Notices go to `contact.admin.email` only when SMTP is enabled. Reaching the retry limit sends one operator-action notice when SMTP is enabled, regardless of those two toggles.

`cleanup.disk_threshold` defaults to `90`; scheduled backups skip when the disk exceeds it or has less than twice the newest full archive's size available. The `disk_check` task uses `notify.disk_low.threshold_percent` (default `85`) for low-space notices. Backup startup verifies the selected directory is writable and removes only temporary or explicitly incomplete files left by a failed run.

## Backup and restore

The scheduler creates a verified full backup and a cumulative daily incremental at 02:00; the first run creates only the full. The optional hourly incremental task is disabled by default. Rolling incrementals use `quotes-daily.tar.gz[.enc]` and `quotes-hourly.tar.gz[.enc]`, each based directly on a full archive. Retention protects each incremental and its full base, and the size cap never removes a protected restore set.

Run `quotes --maintenance backup [file]` for a manual full backup, `quotes --maintenance backup test [file]` to verify a named archive or the newest full plus the active incrementals, and `quotes --maintenance restore [backup-file]` to restore a selected archive or the newest full. Restoring an incremental applies its named full base, changed files, and deletions. Restore is operator-only and requires the confirmation prompt.

Set `backup.encryption_password` in `secrets.yml` to encrypt archives. Encryption uses the `BKUP1` authenticated header and AES-256-GCM; with a password, archive files use `.tar.gz.enc`. Restore and backup testing read `QUOTES_BACKUP_PASSWORD` when set, otherwise they prompt on a terminal. The password is never stored in the backup. Compliance mode blocks backup creation until the password is configured.

Restore limits default to a 20 GB archive, 50 GB combined expanded content, 1,000,000 files, and 4,096 bytes per path. Configure them under `restore` in `server.yml` or any `server.d/` drop-in.

Only `*.yml` and `*.yaml` regular files are loaded from `server.d/` (internal symlinks are allowed). Hidden files, backups, other extensions, and subdirectories are ignored. `server.yml`, `secrets.yml`, and every drop-in use mode `0600`; `server.d/` uses `0700`. The server corrects modes at startup. A drop-in with a mode that cannot be made private is rejected. The watcher reloads `server.yml`, `server.d/`, `secrets.yml`, and `assets/`; invalid values fall back to lower layers, and an unparseable file keeps its last good copy.

## Secrets and validation

`secrets.yml` is the at-rest home for credentials, including database credentials, operator and encryption keys, SMTP passwords, and metrics credentials. Credentials belong in `secrets.yml`; the server moves a credential found outside it into that file as the documented exception to the no-movement rule. Avoid placing new credentials in other files. The server creates missing operator and encryption keys securely. Keep `secrets.yml` private, include it in protected backups, and never commit it. Secret values are never logged; the newly generated operator token is disclosed once at creation.

Every setting is validated. An invalid value is replaced by its documented default with one warning naming the file, line, and key; configuration errors do not stop startup. A YAML file that cannot be parsed is ignored, retaining its last good copy or built-in defaults. Duplicate scalar keys and explicit `null` values are invalid. Unknown keys in defined sections are warned about and ignored.

`secrets.yml` follows the same per-key fallback rule. A malformed secrets document retains the last good secret values for that configuration path (or defaults when no last-good state exists), and warnings identify only the file and key; secret contents are never included in diagnostics.

YAML comments go above the setting, never inline. For example:

```yaml
server:
  # Listen on all supported interfaces.
  address: "[::]"
```

Booleans accept case-insensitive true/false forms including `1`/`0`, `yes`/`no`, `on`/`off`, `enable`/`disable`, `y`/`n`, and the documented aliases `enabled`/`disabled`. Empty values use the setting default; invalid values warn and use the default.

## Node settings and database

```yaml
server:
  address: "[::]"
  port: 64000
  fqdn: ""
  mode: production
  baseurl: /
  pidfile: true
  daemonize: false
  database:
    driver: sqlite
    url: "{data_dir}/db/server.db"
  cache:
    type: memory
  ssl:
    enabled: false
```

The server chooses and persists an available port in the 64000–64999 range when no port is configured or supplied at runtime; application containers default to port 80. At every startup, `--port` overrides `PORT`, which overrides the saved `server.port`; `--address` overrides `LISTEN`, which overrides the saved `server.address`. These runtime listener values are not written to `server.yml`. `server.address` is the bind address; `server.fqdn` is the public hostname. `server.baseurl` is the URL path prefix, default `/`. Trusted reverse-proxy headers are honored only from trusted peers. Configure additional proxy IPs/CIDRs under `proxy.trusted`; do not trust forwarded headers from arbitrary clients.

SQLite is local and creates its database under the data directory. For remote Turso/libsql, configure `db.driver: libsql` and the connection URL; put its auth token in `secrets.yml` as `db.token`. Cache supports the configured local or remote backend. Rate limits use `server.db` by default; Valkey or Redis moves active counters to the shared cache while mirroring a recovery snapshot to `server.db`. If the shared cache becomes unavailable, the process uses memory counters seeded from that snapshot and flushes them every 30 seconds and at shutdown. Database and cache connection environment variables seed first-run configuration only; later changes belong in files.

TLS listener settings are `ssl.enabled`, `ssl.cert`, `ssl.key`, and `ssl.min_version`; certificate and key paths refer to operator-managed files. A single `server.port` with SSL enabled serves HTTPS on that port, port `443` automatically enables HTTPS, and a quoted pair such as `"80,443"` starts HTTP and HTTPS listeners. Let's Encrypt supports HTTP-01, TLS-ALPN-01, and DNS-01 challenges; `staging: true` selects the staging directory. Set the host in `server.fqdn` or `DOMAIN`. For DNS-01, set `ssl.letsencrypt.dns_provider` to any lego DNS provider name and configure `dns_credentials` as one flat map from lego environment variable names to values. Values are moved to `secrets.yml`, encrypted at rest, and removed from input YAML. The credentials are validated at startup and before ACME requests; `server.db` stores the time of the last successful issuance or renewal and clears it when provider credentials change. The client checks managed certificates in its daily `ssl_renewal` task. Request limits and response compression may be configured in `server.yml` or any `server.d/` drop-in. The settings index below lists every supported key and built-in default. Proxy trust applies only to explicitly trusted peers; changes to listener settings require a restart, while reloadable settings are watched.

## Environment and command-line overrides

Directory options are available as flags and environment variables. A flag wins over its environment variable, which wins over the platform default. Directory paths preserve absolute paths; relative paths resolve against the startup working directory. Paths containing control characters or a `..` segment are rejected.

| Environment | Flag | Purpose |
|---|---|---|
| `CONFIG_DIR` | `--config` | Configuration directory |
| `DATA_DIR` | `--data` | Data directory |
| `LOG_DIR` | `--log` | Log directory |
| `DATABASE_DIR` | — | SQLite database directory |
| `BACKUP_DIR` | `--backup` | Backup directory |

`APPLICATION_NAME` and `APPLICATION_TAGLINE` seed `branding` once on first run. `DATABASE_DRIVER`, `DATABASE_URL`, and `CACHE_URL` seed the initial database and cache connections only; later changes belong in files. Credential-bearing connection URLs are stored in `secrets.yml`. `PORT` and `LISTEN` are runtime variables read on every startup, with their corresponding CLI flags taking precedence; neither variable is first-run-only.

Other filesystem overrides include `--cache`, `--log`, and `--pid`. Listener and URL overrides include `--address`, `--port`, and `--baseurl`. `DOMAIN` overrides hostname discovery. `MODE` selects `production`, `development`, or `debug`; `DEBUG` independently enables debug behavior. SMTP environment variables are `SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `SMTP_FROM_NAME`, `SMTP_FROM_EMAIL`, and `SMTP_TLS`. Flags take precedence over environment variables, and runtime variables are read on every startup; first-run variables seed configuration only.

Debug endpoints exist only when `--debug` or a truthy `DEBUG` value enables them. `MODE=debug` enables them by default, while an explicit `DEBUG` value or `--debug` flag can turn them off. Every `/debug/*` request still requires the operator token as a Bearer credential. Diagnostics live only at root paths such as `/debug/pprof` and `/debug/memory`; they have no versioned API aliases. The pprof command-line endpoint and expvar output redact process arguments.

## Area configuration

The following examples show the area-file shape; omit settings that should use their defaults. The key, type, and built-in default index follows the examples.

### Languages

`i18n.*` keys may be stored in `server.yml` or any `server.d/` drop-in. `default_language` selects the server's language when a request has no supported `?lang=`, language cookie, or `Accept-Language` preference. `available_languages` is the allowlist used for request negotiation and the language selector; it must include the six bundled languages. Unsupported languages and missing translation keys fall back to English.

```yaml
i18n:
  default_language: en
  available_languages: [en, es, fr, ar, de, it]
```

### Logging

Log files are created in the selected log directory. The configurable file kinds are `access.log`, `server.log`, `error.log`, `audit.log`, `security.log`, and `debug.log`; the logging subsystem also writes `app.log` and `auth.log` using their built-in formats. Audit records use JSON Lines and a hash chain. Files use mode `0640`, and rotated files follow each kind's retention setting.

```yaml
log:
  level: info
  access:
    type: apache
    rotate: monthly
  error:
    type: text
  audit:
    type: json
    rotate: daily
  security:
    type: fail2ban
  debug:
    enabled: false
    type: text
```

Formats depend on the log kind: general logs support `text` or `json`, access logs support `apache`, `nginx`, `json`, or a custom format, audit logs require `json`, and security logs use `fail2ban`. Rotation supports daily, weekly, monthly, or size limits (the default is weekly or 50 MB, whichever comes first). Retention accepts `none`, a count, or a duration in days, weeks, or months, or `forever`. Secret values and raw owner tokens are never written to logs. Successful health probes are omitted from the access log; failed probes remain visible.

### Analytics tracking

Analytics is disabled by default. Configure a supported provider under `tracking.*`; the server validates its ID and HTTPS URL requirements at load time and disables an invalid provider. Browser scripts load only after analytics consent. They are omitted on onion and I2P requests, and the same-origin `/server/tracking.js` endpoint returns `404` without consent or when tracking is disabled. CSP adds only the configured provider's sources.

```yaml
tracking:
  # google, matomo, piwik, owa, fathom, plausible, umami, simple, cloudflare
  type: ""
  id: ""
  url: ""
```

Self-hosted Matomo, Piwik, OWA, and Umami require an HTTPS `url`. Fathom and Plausible accept an optional HTTPS URL for self-hosting. Google, Simple Analytics, and Cloudflare do not use `url`. Use the provider-issued site or measurement identifier for `id`; invalid identifiers disable the provider during configuration validation.

```yaml
# Example drop-in (for example, server.d/20-limits.yml)
limit:
  read:
    requests: 120
    window: 60
  write:
    requests: 10
    window: 60
  health:
    requests: 120
    window: 60
  strict:
    requests: 10
    window: 900
  auth_failures:
    requests: 5
    window: 900
  global_burst: 240
```

```yaml
# Example drop-in (for example, server.d/30-contact.yml)
contact:
  general:
    email: "reports@<your-domain>"
```

```yaml
# Example drop-in (for example, server.d/40-notifications.yml)
notify:
  webui:
    position: top-right
    duration: 3
    warning_duration: 5
  email:
    smtp_host: "<your-smtp-host>"
    smtp_port: 587
    smtp_tls: auto
```

Place report page, branding, privacy, metrics, overlay networking, scheduling, backup, restore, and update settings in `server.yml` or any drop-in you choose under `server.d/`. There are no required filenames or per-area assignments. Contact reports do not create accounts or accept quote contributions. Owner tokens are anonymous credentials; they are not user accounts.

Email behavior and templates, scheduler tasks, GeoIP filtering, metrics endpoints, backup and restore safeguards, and update channels are covered in their respective sections of this guide and the [installation](installation.md), [security](security.md), and [integrations](integrations.md) guides. Backups include `server.yml` and `server.d/` drop-ins and `secrets.yml` when present. Treat backup files as sensitive.

## Platform paths and operations

Use the platform configuration, data, cache, log, and backup directories selected by the application. On Linux, privileged configuration is under `/etc/apimgr/quotes/` and user configuration under `~/.config/apimgr/quotes/`; on macOS, use `/Library/Application Support/apimgr/quotes/` or `~/Library/Application Support/apimgr/quotes/`; on Windows, privileged configuration is under `%ProgramData%\apimgr\quotes\config\` and user configuration under `%AppData%\apimgr\quotes\`; on BSD, use `/usr/local/etc/apimgr/quotes/` or `~/.config/apimgr/quotes/`. Container deployments use persistent mounts at `/config/quotes/` and `/data/quotes/`, with SQLite stored under `/data/db/sqlite/`; do not assume container paths exist on a native system.

The built-in scheduler persists state in the configured database; do not use cron or an external scheduler. Maintenance commands require operator authorization where specified. The server has no web panel for changing configuration: edit the files and let the watcher reload supported settings. Listener address, port, daemonization, and PID-file changes require a restart.

## Related guides

- [Installation](installation.md) — platform paths, services, and container setup.
- [Security](security.md) — reporting, public endpoints, and credential handling.
- [Integrations](integrations.md) — API discovery and external services.

## Complete settings index

This index covers configuration keys, their YAML value types, and built-in defaults. `empty` means unset; secret values are intentionally omitted. Structured map and list defaults are summarized by item count. Platform-dependent paths are described by name rather than expanded for a particular machine. Use the canonical flat section names for new configuration. For configuration examples and behavior, see the sections above.

Metrics require per-service bearer tokens by default. Setting `metrics.auth.allow_unauthenticated: true` disables those checks for all metrics services and is permitted only when a network firewall restricts access to a trusted internal network; never use it on a publicly reachable server.

| Setting | Type | Built-in default |
|---|---|---|
| `server.port` | `string` | `empty` |
| `server.fqdn` | `string` | `empty` |
| `server.address` | `string` | `::` |
| `server.baseurl` | `string` | `empty` |
| `server.pid` | `bool` | `true` |
| `server.daemonize` | `bool` | `false` |
| `server.mode` | `string` | `production` |
| `update.branch` | `string` | `stable` |
| `update.auto_install` | `bool` | `false` |
| `update.defer_days` | `int` | `0` |
| `update.cli_min_version` | `string` | `empty` |
| `tokens.max_linked` | `int` | `25` |
| `tokens.cookie_max_age` | `string` | `1y` |
| `tokens.idle_purge_days` | `int` | `0` |
| `proxy.trusted` | `[]string` | `empty` |
| `trusted_proxies.client_ip_header` | `string` | `auto` |
| `backup.encryption.enabled` | `bool` | `false` |
| `backup.encryption_password` | `string` | `empty` |
| `backup.retention.max_backups` | `int` | `1` |
| `backup.retention.keep_weekly` | `int` | `0` |
| `backup.retention.keep_monthly` | `int` | `0` |
| `backup.retention.keep_yearly` | `int` | `0` |
| `backup.retention.max_total_size` | `string` | `10%` |
| `maintenance.cleanup.disk_threshold` | `int` | `90` |
| `maintenance.cleanup.log_retention_days` | `int` | `7` |
| `notify.disk_low.threshold_percent` | `int` | `85` |
| `restore.max_archive_size` | `string` | `20GB` |
| `restore.max_expanded_size` | `string` | `50GB` |
| `restore.max_files` | `int` | `1000000` |
| `restore.max_path_length` | `int` | `4096` |
| `compliance.gdpr` | `bool` | `false` |
| `compliance.ccpa` | `bool` | `false` |
| `compliance.hipaa` | `bool` | `false` |
| `compliance.soc2` | `bool` | `false` |
| `compliance.pci_dss` | `bool` | `false` |
| `compliance.iso27001` | `bool` | `false` |
| `compliance.fedramp` | `bool` | `false` |
| `compliance.lgpd` | `bool` | `false` |
| `compliance.pipeda` | `bool` | `false` |
| `compliance.appi` | `bool` | `false` |
| `compliance.pdpa` | `bool` | `false` |
| `privacy.data.sold` | `bool` | `false` |
| `privacy.data.stored_on_server` | `bool` | `true` |
| `privacy.data.sharing` | `[]config.PrivacySharingConfig` | `1 item(s)` |
| `privacy.retention.export_available` | `bool` | `false` |
| `privacy.retention.deletion_available` | `bool` | `false` |
| `privacy.consent.show_until_acknowledged` | `bool` | `true` |
| `privacy.consent.message` | `string` | `built-in text` |
| `privacy.consent.message_if_sold` | `string` | `built-in text` |
| `privacy.consent.policy.text` | `string` | `Privacy Policy` |
| `privacy.consent.policy.url` | `string` | `/server/privacy` |
| `privacy.consent.policy.version` | `string` | `1` |
| `privacy.consent.buttons.decline` | `string` | `Decline` |
| `privacy.consent.buttons.accept` | `string` | `Allow preferences` |
| `privacy.consent.show_preferences` | `bool` | `true` |
| `privacy.consent.preferences_text` | `string` | `Manage Preferences` |
| `privacy.cookies.essential.enabled` | `bool` | `true` |
| `privacy.cookies.essential.description` | `string` | `built-in text` |
| `privacy.cookies.preferences.enabled` | `bool` | `true` |
| `privacy.cookies.preferences.description` | `string` | `Remember this browser's theme and language choices after you accept the preferences category.` |
| `privacy.cookies.analytics.enabled` | `bool` | `true` |
| `privacy.cookies.analytics.description` | `string` | `No analytics cookies are set unless an analytics provider is configured and separately accepted.` |
| `privacy.cookies.analytics.description_suffix_not_sold` | `string` | `Analytics data is not sold.` |
| `privacy.cookies.analytics.description_suffix_sold` | `string` | `Analytics data may be shared or sold as described in this policy.` |
| `privacy.third_party.services` | `[]config.PrivacyThirdPartyServiceConfig` | `empty` |
| `tracking.type` | `string` | `empty` |
| `tracking.id` | `string` | `empty` |
| `tracking.url` | `string` | `empty` |
| `branding.title` | `string` | `empty` |
| `branding.tagline` | `string` | `empty` |
| `branding.description` | `string` | `empty` |
| `branding.content.header` | `*config.PageContentConfig` | `unset` |
| `branding.content.about` | `*config.PageContentConfig` | `unset` |
| `branding.content.privacy` | `*config.PageContentConfig` | `unset` |
| `branding.content.footer` | `*config.PageContentConfig` | `unset` |
| `branding.content.terms` | `*config.PageContentConfig` | `unset` |
| `page.help.content` | `string` | `built-in text` |
| `page.help.mcp` | `string` | `built-in text` |
| `page.contact.captcha_secret_key` | `string` | `empty` |
| `ssl.cert` | `string` | `empty` |
| `ssl.key` | `string` | `empty` |
| `ssl.letsencrypt.dns_provider` | `string` | `empty` |
| `ssl.letsencrypt.dns_credentials` | `map[string]string` | `empty` |
| `metrics.enabled` | `bool` | `true` |
| `metrics.root.enabled` | `bool` | `true` |
| `metrics.auth.allow_unauthenticated` | `bool` | `false` |
| `metrics.auth.tokens` | `map[string]string` | `empty` |
| `metrics.include_system` | `bool` | `true` |
| `metrics.include_runtime` | `bool` | `true` |
| `metrics.loki.max_entries` | `int` | `1000` |
| `metrics.loki.max_age` | `string` | `1h` |
| `metrics.duration_buckets` | `[]float64` | `empty` |
| `metrics.size_buckets` | `[]float64` | `empty` |
| `notify.webui.position` | `string` | `top-right` |
| `notify.webui.duration` | `int` | `3` |
| `notify.webui.warning_duration` | `int` | `5` |
| `notify.email.smtp.host` | `string` | `empty` |
| `notify.email.smtp.port` | `string` | `587` |
| `notify.email.smtp.username` | `string` | `empty` |
| `notify.email.smtp.password` | `string` | `empty` |
| `notify.email.smtp.tls` | `string` | `auto` |
| `notify.email.from.name` | `string` | `empty` |
| `notify.email.from.email` | `string` | `empty` |
| `notify.email.reply_to` | `string` | `empty` |
| `contact.admin.email` | `string` | `empty` |
| `contact.admin.name` | `string` | `empty` |
| `contact.admin.webhooks` | `map[string]string` | `empty` |
| `contact.security.email` | `string` | `empty` |
| `contact.security.name` | `string` | `empty` |
| `contact.security.webhooks` | `map[string]string` | `empty` |
| `contact.abuse.email` | `string` | `empty` |
| `contact.abuse.name` | `string` | `empty` |
| `contact.abuse.webhooks` | `map[string]string` | `empty` |
| `contact.general.email` | `string` | `empty` |
| `contact.general.name` | `string` | `empty` |
| `contact.general.webhooks` | `map[string]string` | `empty` |
| `contact.dpo.email` | `string` | `empty` |
| `contact.dpo.name` | `string` | `empty` |
| `contact.dpo.webhooks` | `map[string]string` | `empty` |
| `i18n.default_language` | `string` | `en` |
| `i18n.available_languages` | `[]string` | `6 item(s)` |
| `healthz.root.enabled` | `bool` | `false` |
| `geoip.enabled` | `bool` | `true` |
| `geoip.deny_countries` | `[]string` | `empty` |
| `geoip.allow_countries` | `[]string` | `empty` |
| `geoip.presets` | `map[string][]string` | `empty` |
| `tor.binary` | `string` | `empty` |
| `tor.expose` | `bool` | `false` |
| `tor.use_network` | `bool` | `false` |
| `tor.max_circuits` | `int` | `32` |
| `tor.startup_timeout` | `int` | `60` |
| `tor.circuit_timeout` | `int` | `60` |
| `tor.bootstrap_timeout` | `int` | `180` |
| `tor.safe_logging` | `bool` | `true` |
| `tor.max_streams_per_circuit` | `int` | `100` |
| `tor.close_circuit_on_stream_limit` | `bool` | `true` |
| `tor.bandwidth_rate` | `string` | `1 MB` |
| `tor.bandwidth_burst` | `string` | `2 MB` |
| `tor.max_monthly_bandwidth` | `string` | `100 GB` |
| `tor.num_intro_points` | `int` | `3` |
| `tor.virtual_port` | `int` | `80` |
| `i2p.enabled` | `bool` | `true` |
| `i2p.expose` | `bool` | `false` |
| `i2p.binary` | `string` | `empty` |
| `i2p.sam_address` | `string` | `(loopback SAM service)` |
| `i2p.virtual_port` | `int` | `80` |
| `i2p.inbound_length` | `int` | `3` |
| `i2p.outbound_length` | `int` | `3` |
| `i2p.inbound_quantity` | `int` | `5` |
| `i2p.outbound_quantity` | `int` | `5` |
| `i2p.signature_type` | `int` | `7` |
| `i2p.bootstrap_timeout` | `int` | `300` |
| `scheduler.timezone` | `string` | `America/New_York` |
| `scheduler.catch_up_window` | `string` | `1h` |
| `scheduler.ssl_renewal.enabled` | `bool` | `true` |
| `scheduler.ssl_renewal.schedule` | `string` | `0 3 * * *` |
| `scheduler.geoip_update.enabled` | `bool` | `true` |
| `scheduler.geoip_update.schedule` | `string` | `0 3 * * 0` |
| `scheduler.geoip_update.retry_on_fail` | `bool` | `true` |
| `scheduler.geoip_update.retry_delay` | `string` | `1h` |
| `scheduler.blocklist_update.enabled` | `bool` | `true` |
| `scheduler.blocklist_update.schedule` | `string` | `0 4 * * *` |
| `scheduler.blocklist_update.retry_on_fail` | `bool` | `true` |
| `scheduler.blocklist_update.retry_delay` | `string` | `1h` |
| `scheduler.cve_update.enabled` | `bool` | `true` |
| `scheduler.cve_update.schedule` | `string` | `0 5 * * *` |
| `scheduler.cve_update.retry_on_fail` | `bool` | `true` |
| `scheduler.cve_update.retry_delay` | `string` | `5m` |
| `scheduler.cookie_key_rotation.enabled` | `bool` | `true` |
| `scheduler.cookie_key_rotation.schedule` | `string` | `20 3 * * *` |
| `scheduler.update_check.enabled` | `bool` | `true` |
| `scheduler.update_check.schedule` | `string` | `0 6 * * *` |
| `scheduler.token_cleanup.enabled` | `bool` | `true` |
| `scheduler.token_cleanup.schedule` | `string` | `@every 15m` |
| `scheduler.public_ip_refresh.enabled` | `bool` | `true` |
| `scheduler.public_ip_refresh.schedule` | `string` | `@every 12h` |
| `scheduler.keyserver_retry.enabled` | `bool` | `true` |
| `scheduler.keyserver_retry.schedule` | `string` | `@every 15m` |
| `scheduler.log_rotation.enabled` | `bool` | `true` |
| `scheduler.log_rotation.schedule` | `string` | `0 0 * * *` |
| `scheduler.backup_daily.enabled` | `bool` | `true` |
| `scheduler.backup_daily.schedule` | `string` | `0 2 * * *` |
| `scheduler.backup_hourly.enabled` | `bool` | `false` |
| `scheduler.backup_hourly.schedule` | `string` | `@hourly` |
| `scheduler.disk_check.enabled` | `bool` | `true` |
| `scheduler.disk_check.schedule` | `string` | `@every 5m` |
| `scheduler.database_check.enabled` | `bool` | `true` |
| `scheduler.database_check.schedule` | `string` | `@every 1m` |
| `scheduler.security_cleanup.enabled` | `bool` | `true` |
| `scheduler.security_cleanup.schedule` | `string` | `30 3 * * *` |
| `scheduler.ip_block_cleanup.enabled` | `bool` | `true` |
| `scheduler.ip_block_cleanup.schedule` | `string` | `@every 1m` |
| `scheduler.healthcheck_self.enabled` | `bool` | `true` |
| `scheduler.healthcheck_self.schedule` | `string` | `@every 5m` |
| `scheduler.health_probe.enabled` | `bool` | `true` |
| `scheduler.health_probe.schedule` | `string` | `@every 30s` |
| `scheduler.tor_health.enabled` | `bool` | `true` |
| `scheduler.tor_health.schedule` | `string` | `@every 10m` |
| `scheduler.i2p_health.enabled` | `bool` | `true` |
| `scheduler.i2p_health.schedule` | `string` | `@every 10m` |
| `logs.level` | `string` | `empty` |
| `logs.defaults.custom` | `string` | `empty` |
| `logs.defaults.rotate` | `string` | `weekly,50MB` |
| `logs.defaults.keep` | `string` | `none` |
| `logs.access.enabled` | `bool` | `true` |
| `logs.access.format` | `string` | `apache` |
| `logs.access.custom` | `string` | `empty` |
| `logs.access.filename` | `string` | `empty` |
| `logs.access.rotate` | `string` | `monthly` |
| `logs.access.keep` | `string` | `empty` |
| `logs.access.compress` | `bool` | `false` |
| `logs.server.enabled` | `bool` | `true` |
| `logs.server.format` | `string` | `text` |
| `logs.server.custom` | `string` | `empty` |
| `logs.server.filename` | `string` | `empty` |
| `logs.server.rotate` | `string` | `empty` |
| `logs.server.keep` | `string` | `empty` |
| `logs.server.compress` | `bool` | `false` |
| `logs.error.enabled` | `bool` | `true` |
| `logs.error.format` | `string` | `text` |
| `logs.error.custom` | `string` | `empty` |
| `logs.error.filename` | `string` | `empty` |
| `logs.error.rotate` | `string` | `empty` |
| `logs.error.keep` | `string` | `empty` |
| `logs.error.compress` | `bool` | `false` |
| `logs.audit.enabled` | `bool` | `true` |
| `logs.audit.format` | `string` | `json` |
| `logs.audit.custom` | `string` | `empty` |
| `logs.audit.filename` | `string` | `empty` |
| `logs.audit.rotate` | `string` | `daily` |
| `logs.audit.keep` | `string` | `empty` |
| `logs.audit.compress` | `bool` | `false` |
| `logs.security.enabled` | `bool` | `true` |
| `logs.security.format` | `string` | `fail2ban` |
| `logs.security.custom` | `string` | `empty` |
| `logs.security.filename` | `string` | `empty` |
| `logs.security.rotate` | `string` | `empty` |
| `logs.security.keep` | `string` | `empty` |
| `logs.security.compress` | `bool` | `false` |
| `logs.debug.enabled` | `bool` | `false` |
| `logs.debug.format` | `string` | `text` |
| `logs.debug.custom` | `string` | `empty` |
| `logs.debug.filename` | `string` | `empty` |
| `logs.debug.rotate` | `string` | `empty` |
| `logs.debug.keep` | `string` | `empty` |
| `logs.debug.compress` | `bool` | `false` |
| `rate_limit.read.requests` | `int` | `120` |
| `rate_limit.read.window` | `int` | `60` seconds |
| `rate_limit.write.requests` | `int` | `10` |
| `rate_limit.write.window` | `int` | `60` seconds |
| `rate_limit.health.requests` | `int` | `120` |
| `rate_limit.health.window` | `int` | `60` seconds |
| `rate_limit.strict.requests` | `int` | `10` |
| `rate_limit.strict.window` | `int` | `900` seconds |
| `rate_limit.auth_failures.requests` | `int` | `5` |
| `rate_limit.auth_failures.window` | `int` | `900` seconds |
| `rate_limit.global_burst` | `int` | `240` per minute |
| `db.driver` | `string` | `sqlite` |
| `db.url` | `string` | `platform-specific SQLite path` |
| `db.token` | `string` | `empty` |
| `cache.type` | `string` | `memory` |
| `cache.url` | `string` | `empty` |
| `cache.host` | `string` | `(local cache host)` |
| `cache.port` | `int` | `6379` |
| `cache.username` | `string` | `empty` |
| `cache.password` | `string` | `empty` |
| `cache.db` | `int` | `0` |
| `cache.tls` | `bool` | `false` |
| `cache.tls_skip_verify` | `bool` | `true` |
| `cache.tls_ca` | `string` | `empty` |
| `cache.tls_cert` | `string` | `empty` |
| `cache.tls_key` | `string` | `empty` |
| `cache.pool_size` | `int` | `10` |
| `cache.min_idle` | `int` | `2` |
| `cache.timeout` | `string` | `5s` |
| `cache.prefix` | `string` | `quotes:` |
| `cache.ttl` | `string` | `1h` |
| `security.encryption_key` | `string` | `empty` |
| `security.encryption_key_version` | `int` | `0` |
| `server.token` | `string` | `empty` |
| `cli.binary_download.dir` | `string` | `{data_dir}/cli` |
| `cli.binary_download.require_auth` | `bool` | `false` |
| `data.cve.source` | `string` | `https://nvd.nist.gov/feeds/json/cve/2.0` |
| `web.llms.include_endpoints` | `bool` | `true` |
| `web.llms.include_schemas` | `bool` | `false` |
| `web.llms.custom_sections` | `[]config.LLMSCustomSection` | `empty` |
| `web.security.admin` | `string` | `empty` |
| `web.cors` | `string` | `*` |
| `web.security.cors` | `string` | `empty` |
| `web.security.report_url` | `string` | `https://github.com/apimgr/quotes/security/advisories/new` |
| `web.security.publish_pgp_key` | `bool` | `false` |
| `web.security.expires` | `string` | `empty` |
| `web.security.policy` | `string` | `empty` |
| `web.sitemap.max_urls` | `int` | `50000` |
| `web.sitemap.include_images` | `bool` | `false` |
| `web-ui.theme` | `string` | `dark` |
| `web-ui.logo` | `string` | `empty` |
| `web-ui.favicon` | `string` | `empty` |
| `web-ui.notifications.enabled` | `bool` | `true` |
| `web-ui.notifications.announcements` | `[]string` | `empty` |
| `web-robots.allow` | `[]string` | `2 item(s)` |
| `web-robots.deny` | `[]string` | `empty` |
| `web-security.admin` | `string` | `empty` |
| `web-security.cors` | `string` | `*` |
| `web-security.report_url` | `string` | `empty` |
| `web-security.publish_pgp_key` | `bool` | `false` |
| `web-security.expires` | `string` | `empty` |
| `web-security.policy` | `string` | `empty` |

The enabled `scheduler.public_ip_refresh` task runs at startup and every 12 hours by default. It tries the configured external address services for IPv4 and IPv6; when external IPv6 lookup fails, the first global unicast IPv6 interface address is used. Scheduler task settings are direct keys under `scheduler`, such as `scheduler.public_ip_refresh.schedule`.

`web.cors` is the canonical CORS setting for the one policy used by pages and API routes; `web.security.cors` and `web-security.cors` are accepted aliases. The default `*` allows every origin without credentials. An empty value disables CORS headers. A comma-separated list may contain explicit HTTP(S) origins and the `fqdn` or `remote` keywords; list policies also add every `DOMAIN` host as an HTTPS origin and every host learned through a trusted proxy. Credentials are enabled only for a matching listed origin. For preflight requests, the server returns the methods registered for that route plus `OPTIONS`, allows the browser request headers documented in the server CORS policy, and returns `404` when the path has no route.
