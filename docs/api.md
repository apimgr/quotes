# API

Quote reads are public and read-only. MCP and owner-token management require the credentials described below. REST success responses use `{ "ok": true, "data": ... }`; list responses also include `pagination` (`page`, `limit`, `total`, `pages`). Errors use `{ "ok": false, "error": "CODE", "message": "..." }`. CORS allows all origins by default without credentials; pages and API routes share the operator-configurable `web.cors` policy.

## REST routes

| Method | Route | Purpose |
|---|---|---|
| GET | `/api/autodiscover` | Unversioned server identity, public origins, exposed overlay addresses, and verified CLI release metadata |
| GET | `/api/v1/cli/binaries/quotes-cli-{os}-{arch}[.exe]` | Download an operator-provisioned release binary after checksum verification |
| GET | `/api/v1` | Same discovery envelope as `/api/autodiscover` |
| GET | `/api/v1/categories` | Category-to-count map |
| GET | `/api/v1/homepage` | Localized homepage data contract |
| GET | `/api/v1/quotes` | Paginated list; optional `category`, `author`, `page`, `limit` |
| GET | `/api/v1/categories/{category}/quotes` | Paginated category list |
| GET | `/api/v1/quotes/random` | Random quote; optional `category` |
| GET | `/api/v1/quotes/{id}` | Retrieve by global integer ID |
| GET | `/api/v1/quotes.txt` | Plain-text list |
| GET | `/api/v1/quotes/random.txt` | Plain-text random quote |
| GET | `/api/v1/server/{about,help,privacy,terms}` | Machine-readable page information |
| GET | `/api/v1/server/healthz` | JSON health status |
| GET | `/api/v1/server/healthz.txt` | Plain-text health status |
| GET | `/api/v1/server/auth/check` | Machine-only Bearer validation; returns `data.kind` as `operator` or `owner`; invalid/missing credentials receive 401 |
| GET | `/api/v1/server/help/mcp` | MCP connection details and tools |
| GET | `/api/v1/server/dpo` | Data-protection contact details |
| GET | `/api/v1/server/security` | Security contact information and conditional PGP key fingerprint |
| GET | `/api/v1/server/security/policy` | Vulnerability disclosure policy |
| GET | `/api/v1/server/security/thanks` | Security acknowledgments |
| POST | `/api/v1/server/reports/{name}` | Public browser reports: `csp` accepts `application/csp-report`; `nel` and `default` accept `application/reports+json`. Malformed supported payloads are discarded with empty `204`; rate limits return empty `429` with `Retry-After`. |
| GET | `/api/v1/server/metrics[/{service}]` | Internal metrics; each service requires its own Bearer token by default. |
| GET | `/api/metrics[/{service}]` | Unversioned internal metrics aliases. |
| GET | `/metrics[/{service}]` | Root internal aliases when `metrics.root.enabled` is true. |
| GET, POST | `/api/v1/server/contact` | Contact report form definition and validated report submission |
| GET | `/api/v1/server/preferences/tokens` | List masked owner and linked token metadata (primary credential required) |
| POST | `/api/v1/server/preferences/tokens/primary` | Issue a primary owner token |
| POST | `/api/v1/server/preferences/tokens/primary/{reveal,rotate}` | Reveal or rotate the primary token |
| DELETE | `/api/v1/server/preferences/tokens/primary` | Revoke the primary token and its owner |
| POST | `/api/v1/server/preferences/tokens` | Create a linked token (`name`, optional `scope` of `read` or `read-write`, and optional `expires` or `expires_on`; scope defaults to `read-write`) |
| POST | `/api/v1/server/preferences/tokens/{token_id}/{reveal,rotate}` | Reveal or rotate a linked token |
| PATCH, DELETE | `/api/v1/server/preferences/tokens/{token_id}` | Update or revoke a linked token; `{token_id}` is the public UUIDv7 token ID |
| GET | `/api/v1/server/preferences` | Read the browser's theme and language preferences |
| POST | `/api/v1/server/preferences` | Apply valid theme or language preferences only after this device accepts preference cookies; otherwise return `consent_required` and list the values as ignored |
| GET | `/api/v1/server/preferences/sync` | Export preferences as a URL and base64url code |
| GET | `/api/v1/server/preferences/sync/import` | Import allowed preferences from direct parameters or a code |
| POST | `/api/v1/server/mcp` | MCP Streamable HTTP endpoint; operator, owner, or linked Bearer token required |
| POST | `/api/mcp`, `/mcp` | Direct MCP aliases |
| GET | `/api/v1/server/swagger` | OpenAPI document |
| GET | `/api/swagger` | OpenAPI compatibility alias |
| GET, POST | `/api/v1/server/graphql` | Read-only GraphQL query endpoint; GET accepts `query`, optional `variables`, and `operationName` |
| GET, POST | `/api/graphql` | GraphQL compatibility alias for the current version |
| GET | `/api/healthz` | Health compatibility route |

Linked-token list responses use `data.primary`, `data.linked`, and `data.max_linked`. Each token object has `id`, `name`, `kind`, `scope`, `token_masked`, `created_at`, `last_used_at`, `expires_at`, and `status`. Create, reveal, and rotate add `linked_token` to the token object; this is the only linked-token response that contains the raw credential. Revoke returns `{ "id": "<uuid>", "status": "revoked" }`. The API never accepts or exposes legacy integer database keys.

For create and update, `expires` accepts `never`, `7d`, `30d`, `90d`, or `1y`. Alternatively, `expires_on` accepts a `YYYY-MM-DD` UTC date; the token remains valid for that whole day and expires at midnight UTC the following day. A past date or sending both fields is rejected.

Lists default to 250 items and allow up to 1000. Invalid categories, IDs, and pagination values return an error. The server applies persistent sliding-window limits by request class: reads, writes, health checks, strict token-management actions, and authentication failures, with an additional global burst ceiling. Unauthenticated requests are keyed by normalized client IP; valid Bearer credentials are keyed by token ID. Limits are configured under `limit.*` in `server.yml` or any `server.d/` drop-in. Request-size limits apply separately. API routes return JSON to browser and API clients; `Accept: text/plain` requests readable text output across JSON endpoints. The health API also has an explicit `.txt` endpoint.

Health responses include core checks and overlay checks when enabled. They also include stable `data_*` checks for the bundled quote collections, `cve_nvd` for the NVD database, `trivy_db` when Trivy data is enabled, `blocklist_*` checks for active blocklist sources, and, when GeoIP is enabled, `geoip_*` checks for each database. Missing or stale security and GeoIP data reports `degraded`; it does not make the service unhealthy. Quote collection checks are critical and make the service unhealthy if their embedded data is unavailable.

The Help API includes current Tor and I2P runtime status alongside its configured content. The About API includes the same original-content attribution, version/build details, and DB-IP attribution shown on the About page. The Privacy API includes the current request's TLS disclosure, contact-reporting state, operator-supplied content, and GPC-aware CCPA opt-out state; `ccpa.cookie_opted_out` distinguishes the saved browser choice from `ccpa.gpc_signal`.

## Public feeds and discovery

`GET /feed.xml` returns an Atom 1.0 feed and `GET /rss.xml` returns an RSS 2.0 feed with the same most recent public quote items. Both include absolute links built from the request's validated public origin, XML-escaped content, and `ETag`, `Last-Modified`, and `Cache-Control: public, max-age=300` headers. Conditional requests may return `304 Not Modified`. `GET /robots.txt` and `GET /sitemap.xml` provide search crawler rules and the public-page sitemap; `/.well-known/llms.txt` and `/llms.txt` describe the public API for AI clients.

`GET /api/autodiscover` and `GET /api/v1` return the same JSON discovery envelope. Its `data` contains `name`, `version`, `api.current_version`, the request's public origin first in `urls` followed by configured `DOMAIN` origins and trusted reverse-proxy origins learned by the server, `cli_versions`, and `cli_min_version`. Each `cli_versions` entry is keyed by an OS/architecture pair such as `linux-amd64` and contains `version` and `sha256`. Exposed Tor and I2P addresses appear in their own `onion` and `i2p` fields and are never listed as public HTTP origins.

The server distributes operator-provisioned CLI releases at `GET /api/v1/cli/binaries/quotes-cli-{os}-{arch}[.exe]`. Release files live in `{data_dir}/cli` by default; `cli.binary_download.dir` in `server.yml` or any `server.d/` drop-in can override the directory, and `cli.binary_download.require_auth` can require a bearer credential. The server reads `version.txt` and `sha256.txt`, recomputes each binary's SHA-256, and advertises or serves only files whose published hash matches. The server never downloads or builds these release files. An empty release directory produces an empty `cli_versions` map and binary requests return `404`.

Metrics services are `prometheus`, `grafana`, and `loki`. `/server/metrics` is the Prometheus exposition handler; `/server/metrics/grafana` returns the importable dashboard and `/server/metrics/loki` returns bounded recent log streams. Their generated bearer tokens are stored separately under `metrics.auth.tokens` in `secrets.yml`. Query-string credentials are not accepted. Per-service bearer authentication is required by default. The only exception is explicitly setting `metrics.auth.allow_unauthenticated: true`, which disables token checks and is permitted only when a network firewall restricts access to a trusted internal network. Do not proxy these endpoints publicly.

## Examples

Replace `YOUR_SERVER` with the DNS name or address of your Quotes instance:

```sh
curl -q -LSsf 'https://YOUR_SERVER/api/v1/quotes/random?category=programming'
curl -q -LSsf 'https://YOUR_SERVER/api/v1/quotes?author=Quotes%20Project&page=1&limit=20'
curl -q -LSsf https://YOUR_SERVER/api/v1/server/swagger
```

GraphQL exposes the template discovery field `segmentApiByVersion` and the project route fields `apiV1Categories`, `apiV1Quotes`, `apiV1CategoriesByCategoryQuotes(category, author, page, limit)`, `apiV1QuotesRandom(category)`, and `apiV1QuotesById(id)`. POST accepts JSON with a `query` field; GET accepts the query and optional `variables` and `operationName` parameters. GraphQL failures include the REST-style `extensions.code` and HTTP `extensions.status` values. MCP uses JSON-RPC over POST and requires a valid Bearer token. The operator token (`server.token`) is accepted and exposes operator-only tools for the operator's own tooling; do not give it to another person or a shared client. For each standing MCP client, create a separate linked token with the minimum required scope. Linked tokens carry `read` or `read-write` scope (default `read-write`), while primary tokens are `global`; token lists include scope, and changing a linked token's scope requires revoking and recreating it. Its tools are `quotes_list`, `quotes_random`, `quote_get`, and `categories_list`; use `tools/list` before `tools/call`.

## Browser pages

The server-rendered catalog at `/` supports category and author filters and pagination. `/server/preferences` changes appearance and language; `/server/preferences/sync` exports or imports browser preferences. Theme and language cookies are stored only after the visitor accepts the preference-cookie category on that device; a save or import does not count as consent. When `privacy.data.sold` is enabled, `/server/privacy` and `/server/preferences` show the CCPA opt-out and `POST /server/ccpa` saves the device choice. `/server/preferences/tokens` issues, restores, and manages anonymous owner credentials without accounts. `/random` selects a random quote and `/quotes/{id}` shows a quote by ID. Standard pages include `/server/about`, `/server/help`, `/server/help/mcp`, `/server/healthz`, `/server/privacy`, `/server/terms`, `/server/dpo`, `/server/security`, `/server/security/policy`, `/server/security/thanks`, and `/server/contact`. The emailed `/server/security/report/{tracking_id}?token=...` link opens a one-use status page; it has no API mirror. The contact form accepts only abuse, DMCA, privacy, and security reports. It is linked from the security page and security.txt and is also available directly when enabled. Interactive references are at `/server/docs/swagger` and `/server/docs/graphql`.

Frontend routes return HTML for browser requests. `Accept: text/html` selects HTML, `Accept: text/plain` returns a readable text rendering, and `Accept: application/json` returns the paired API representation where one exists. HTTP tools such as curl receive readable text when they omit an explicit browser format. Text browsers such as Lynx and w3m receive server-rendered HTML with executable scripts removed. The preference and reporting pages remain standard server-rendered forms. `/server/docs/swagger` serves its version-pinned Swagger UI assets locally and includes an OpenAPI JSON fallback when JavaScript is unavailable; `/server/docs/graphql` serves its version-pinned GraphiQL assets locally and links directly to the GraphQL endpoint for no-JavaScript clients.
