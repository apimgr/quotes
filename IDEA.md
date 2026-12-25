## Project description

Quotes is a public, read-only quote service with a server-rendered browser, versioned REST API, GraphQL endpoint, and companion CLI. Its embedded collections cover general quotes, anime, Chuck Norris facts, dad jokes, and programming. Operators distribute collection updates with application releases.

## Project variables

project_name: quotes
project_org: apimgr
internal_name: quotes
internal_org: apimgr
app_name: Quotes API
repo: https://github.com/apimgr/quotes
license: MIT
binary: quotes
client_binary: quotes-cli
owner_token: quotes_owner_token_qwhzkfta
coverage_minimum: 60

## Business logic

### Product scope & non-goals

**In scope:**
- Multi-category quote dataset: inspirational (quotes), anime, chucknorris, dadjokes, programming
- Random quote retrieval (any category or filtered by category)
- Category-filtered retrieval
- Quote lookup by ID
- Author-filtered retrieval
- List all available categories with quote counts
- Full web frontend (server-side Go templates, dark/light/auto theme, PWA, mobile-first)
- Standard server pages and preferences, help, security, privacy, contact, and integration surfaces required by AI.md PART 16
- CLI client (`quotes-cli`) for shell-pipeline use with table output by default and JSON or plain formats; CLI output also supports configurable color, paging, quiet, and verbose settings: `quotes-cli random --category programming`
- OpenAPI/Swagger docs at `/api/{api_version}/server/swagger`
- GraphQL queries at `GET` and `POST /api/graphql` (the canonical route is `/api/v1/server/graphql`; GET accepts query-only operations)

**Non-goals:**
- No user accounts, registration, or login. Template-required owner and linked credentials are non-account identities for token management and MCP access
- No admin web panel (server configured via `server.yml` only)
- No user-submitted or community quotes (curated dataset only, updated via releases)
- No paid tiers or customer API keys. Template-required abuse rate limiting and linked MCP credentials do not create access tiers
- No voting, favoriting, or social features

### Homepage

- `title`: Find a quote
- `description`: Browse original quotes and jokes from the Quotes collections.
- `lead_component`: `quote-browser`
- The quote browser is the functional lead component. It provides the existing category and author filters, paginated quote results, and random quote action.

### UI components

| Name | Block and elements | Variants and states |
|---|---|---|
| `quote-browser` | The homepage quote filter form, random quote link, result list, and pagination | Filtered and unfiltered results; empty results; first, middle, and last pages |

### JavaScript features

No project-defined JavaScript.

### Roles & permissions

There are no user accounts. Public browsing, REST, and GraphQL require no authentication. Template-required MCP and credential-management actions use revocable credentials without creating accounts.

| Actor | Access |
|-------|--------|
| **Anonymous visitor (browser)** | Public pages, quote content, and uncredentialed forms; token management, protected metrics, and security-report status require their route-specific credentials |
| **Anonymous API client (curl/CLI)** | Public read APIs; protected owner actions, MCP, and metrics require their route-specific credentials |
| **Credentialed client** | Access is scoped by the validated owner, linked, metrics, or report-status credential required by each route |
| **Server operator** | Configures server via `server.yml` only; no web management interface |

### Data model & sensitivity

**Quote record** (embedded at build time, no PII):

| Field | Type | Sensitivity |
|-------|------|-------------|
| `id` | integer — record identifier | Public |
| `quote` | string — quote text | Public |
| `author` | string — attributed author or character name | Public |
| `category` | string — category (anime, chucknorris, dadjokes, programming, quotes) | Public |
| `source` | string — embedded provenance key (`original`); not returned by the API | Internal |

Quote records contain no PII. The template-required contact reporting flow handles reporter-submitted PII under its configured retention and delivery rules. Browser preference cookies contain no PII.

The owner, apimgr, declares the five embedded collections theirs. AI writes original content at the owner's direction. The owner dedicates the collections to the public domain under CC0 1.0 Universal; where that dedication is not effective, the content is made available under CC0 1.0 Universal. No third-party quote corpus is imported. Each collection currently ships 30 records; every embedded record has `source: "original"`. Future collection updates must preserve this provenance and public-domain dedication.

### Trust boundaries & external services

| Boundary | Trust level | Notes |
|----------|-------------|-------|
| Quote dataset (embedded at build) | Fully trusted | Static, compiled into binary |
| Incoming HTTP requests | **Untrusted** | Query parameters, credentials, and report submissions are validated |
| Contact report submitters | **Untrusted** | Abuse, DMCA, privacy, and security reports can contain untrusted text and links |

The quote retrieval path uses only the embedded catalog. Template-required operator-configured subsystems may contact their explicitly configured mail, certificate, GeoIP, Tor, or I2P services; each integration must document its trust assumptions and failure behavior before it is enabled.

### Threat model & abuse cases

**Primary assets:** service availability, quote-content provenance, operator credentials and configuration secrets, and any personal information submitted through the required report workflow.

**Attacker/abuser goals:**
- DoS via high-rate requests
- Bulk scraping of the full dataset

**Defenses:**
- Rate limiting on all endpoints
- Request size limits on all inputs
- Paginated list endpoints limit per-request data volume
- No user accounts removes account registration and account-based privilege escalation; credential actions remain protected by token validation
- Report submissions use the template-defined anti-spam, content, origin, and rate-limit checks and never add quotes to the dataset

### Security decisions & exceptions

- **Public read-only REST and GraphQL**: intentional. MCP and token-management surfaces follow AI.md credential requirements.
- **The quote API is cross-origin readable**: intentional. It serves public data. Other routes follow the configured CORS policy and credential rules in AI.md.

### API routes

Project-defined quote routes are public and read-only. Template routes are defined by AI.md and are not repeated here.

| Method | Path | Auth | GraphQL field | Purpose and request/response summary |
|---|---|---|---|---|
| GET | `/api/v1/categories` | None | `apiV1Categories` | Category names and counts. |
| GET | `/api/v1/quotes` | None | `apiV1Quotes` | Paginated quotes; optional category, author, page, and limit. |
| GET | `/api/v1/categories/{category}/quotes` | None | `apiV1CategoriesByCategoryQuotes` | Paginated quotes within a category. |
| GET | `/api/v1/quotes/random` | None | `apiV1QuotesRandom` | One random quote, optionally filtered by category. |
| GET | `/api/v1/quotes/{id}` | None | `apiV1QuotesById` | One quote by global ID. |

### Page routes

Project-defined page routes are separate from API routes. Template pages and browser-form routes are defined by AI.md.

| Path | Method | Page or action | Auth | Purpose | Form fields | Paired API route |
|---|---|---|---|---|---|---|
| `/random` | GET | Random quote | None | Render a random project-owned quote. | N/A | N/A |
| `/quotes/{id}` | GET | Quote detail | None | Render one quote by global ID. | N/A | N/A |

The browser surface includes `/`, `/random`, `/quotes/{id}`, `/server/about`, `/server/privacy`, `/server/contact`, `/server/help`, `/server/help/mcp`, `/server/terms`, `/server/dpo`, `/server/security`, `/server/security/policy`, `/server/security/thanks`, `/server/security/report/{tracking_id}`, `/server/healthz`, `/server/preferences`, `/server/preferences/sync`, `/server/preferences/tokens`, `/server/docs/swagger`, and `/server/docs/graphql`. The security-report status page requires its status token. The debug-only `/debug/components` page is available only in debug mode. Optional pages disabled by configuration are not registered and return 404.
