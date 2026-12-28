## Project description

Countries is a full-stack Go web application providing detailed information about all 249 countries worldwide. It exposes country data — names, ISO codes, capital, region, currencies, languages, population, area, flags, borders, and timezones — through a versioned REST API, GraphQL endpoint, and a server-side rendered web UI. All data is embedded in the binary at build time. Deployed as a single self-contained static binary.

## Project variables

project_name: countries
project_org: apimgr
internal_name: countries
internal_org: apimgr
app_name: Countries API
repo: https://github.com/apimgr/countries
license: MIT
binary: countries
client_binary: countries-cli
owner_token: countries_owner_token_gId2fHet

## Business logic

### Product scope & non-goals

**In scope:**
- 249 countries with comprehensive per-country data (names, ISO codes, capital, region, currencies, languages, population, area, flag, borders, timezones, TLDs)
- Search/filter by name, code, region, currency, or language
- Full mobile-first browser interface with server-rendered country search, coordinate lookup, service information, preferences, documentation explorers, privacy, and security reporting pages; pages work without JavaScript for core navigation and forms
- CLI client (`countries-cli`) for queries from the terminal
- OpenAPI reference and interactive REST explorer
- Read-only GraphQL API and interactive query explorer
- Optional remote libSQL/Turso storage with a separate synchronized SQLite read cache for eligible reads during remote outages
- Optional authenticated MCP access with anonymous owner-token management, plus guest preference and consent controls, public privacy requests, contact delivery, and encrypted security-report handling

**Non-goals:**
- No user accounts, registration, or login of any kind
- No admin web panel (server configured via `server.yml` only)
- No write or mutation API for country records; the embedded country dataset is read-only. Separate server endpoints support preferences, anonymous owner-token management, report submission, and CSP/reporting intake.
- No real-time data (exchange rates, political events, population census updates)
- No paid tiers or key-based usage plans; owner tokens only identify resource ownership and authorize the mandatory MCP and token-management flows

### Roles & permissions

There are no user accounts or login roles. Public country reads and server information do not require authentication. Anonymous owners may obtain a primary token to bind resources to an owner identity; the primary manages linked tokens, linked tokens access the same owner's resources without token-management rights, and each linked token has `read` or `read-write` scope and may have an expiry. The operator token authorizes global management actions. MCP requires a bearer token.

| Actor | Access |
|-------|--------|
| **Anonymous visitor (browser)** | Full read access to all web pages and API endpoints |
| **Anonymous API client (curl/CLI)** | Full read access to public country and information endpoints; owner token routes require a primary token, and MCP requires a bearer token |
| **Owner token holder** | Accesses resources associated with its owner; the primary token manages linked tokens, while linked tokens cannot manage tokens |
| **Operator** | Global management access using `server.token`; no operator account or web administration panel |
| **Server operator** | Configures server via `server.yml` only; no web management interface |

### Data model & sensitivity

**Country record** (embedded at build time, no PII):

| Field | Type | Sensitivity |
|-------|------|-------------|
| `name.common` / `name.official` | string | Public |
| `cca2` / `cca3` | string — ISO codes | Public |
| `capital` | string[] | Public |
| `region` / `subregion` | string | Public |
| `currencies` | map[code]{ name, symbol } | Public |
| `languages` | map[code]name | Public |
| `population` | integer | Public |
| `area` | float — km² | Public |
| `flag` | string — emoji + SVG URL | Public |
| `latlng` | float[2] | Public |
| `borders` | string[] — cca3 codes | Public |
| `timezones` | string[] — IANA identifiers | Public |
| `tld` | string[] | Public |

Country records contain no PII. Ordinary contact requests are sent through configured SMTP without being stored in the country dataset or database. Security reports are retained in the database as encrypted content with separate metadata, according to the security-report retention rules in AI.md.

### Trust boundaries & external services

| Boundary | Trust level | Notes |
|----------|-------------|-------|
| Country dataset (embedded at build) | Fully trusted | Static, compiled into binary |
| Incoming HTTP requests | **Untrusted** | All query parameters validated |
| Configured SMTP server | Configured by operator | Receives only visitor-submitted contact messages |
| Configured HTTPS notification webhooks | Configured by operator | Receive signed operational notices and report summaries only; failures are retried then dropped without affecting country reads or stored reports |
| Configured reCAPTCHA or hCaptcha service | Configured by operator | Receives contact-form challenge verification data; the self-hosted challenge is used by default |

Core country lookups make no external runtime calls. Contact delivery and third-party challenge verification make network calls only when a visitor submits the contact form and the operator has configured those providers. Webhook calls occur only for configured notification events and report submissions.

### Threat model & abuse cases

**Primary assets:** service availability.

**Attacker/abuser goals:**
- DoS via high-rate requests or expensive fuzzy name searches
- Bulk scraping of the full dataset
- Spam or abuse the public contact form, including attempts to inject headers or submit oversized messages
- Disrupt contact delivery by causing SMTP or challenge-verification failures

**Defenses:**
- Rate limiting on all endpoints
- Request size limits on all inputs
- Validate and bound contact fields, use the configured fixed recipient, and reject invalid challenge responses; if SMTP is unavailable or unconfigured, report that contact delivery is unavailable without affecting country lookup
- No user accounts eliminates credential stuffing and privilege escalation entirely

### Security decisions & exceptions

- **No user accounts or login**: intentional. Anonymous owner and linked bearer tokens are credentials for resource ownership, token management and MCP only.
- **Public country data is cross-origin by default**: the default policy allows `*` without credentials; operators may configure an explicit origin list, which is required for credentialed browser requests.
- **Public contact form**: intentional; it has no accounts. Ordinary contact requests are not stored by the service; security reports are retained as encrypted content. Submissions are bounded, protected by the configured challenge, and delivered only to configured recipients when SMTP is configured.

### API routes

Country-data and public information routes below require no authentication. Owner-token API operations require the owner bearer token; browser mutations require the owner cookie and CSRF token except initial token issue/restore, which use the one-time browser flow. Contact and CCPA forms are public and antispam-protected. API responses use the documented JSON envelope unless marked plain text. The `{api_version}` placeholder currently resolves to `v1`; the versioned API root returns the discovery envelope and permanently redirects a trailing-slash request to the canonical path. Every API route has one method and one path per row. `GraphQL field` is the operationId-derived field, or `-` with the applicable exclusion reason; write operations use `-`.

| Method | Path | Auth | GraphQL field | Purpose and request/response summary |
|---|---|---|---|---|
| GET | `/api/{api_version}/homepage` | Public | `homepage` | Return localized homepage data. |
| GET | `/api/{api_version}/countries` | Public | `countries` | List countries with pagination and optional search, code, region, currency, and language filters. |
| GET | `/api/{api_version}/countries/{code}` | Public | `countriesCode` | Read a country by alpha-2, alpha-3, or numeric code. |
| GET | `/api/{api_version}/countries/search` | Public | `countriesSearch` | Search country names and fields using `q` and optional code, region, currency, or language filters. |
| GET | `/api/{api_version}/coordinates` | Public | `coordinates` | Find the nearest country using `lat` and `lon` query parameters. |
| POST | `/api/{api_version}/coordinates` | Public | `-` | Find the nearest country using a JSON body containing `lat` and `lon`. |
| GET | `/api/{api_version}/nearby` | Public | `nearby` | Find country centroids within a radius using `lat`, `lon`, and `radius` query parameters. |
| GET | `/api/{api_version}/stats` | Public | `stats` | Return dataset count, version, and data source metadata. |
| GET | `/api/{api_version}/stats.txt` | Public | `statsText` | Return dataset statistics as plain text. |
| GET | `/api/{api_version}/count` | Public | `count` | Return the dataset count in the JSON envelope. |
| GET | `/api/{api_version}/count.txt` | Public | `countText` | Return the dataset count as plain text. |
| GET | `/api/{api_version}/server/healthz` | Public | `health` | Return service health as negotiated JSON. |
| GET | `/api/{api_version}/server/healthz.txt` | Public | `health` | Return service health as flattened plain text. |
| GET | `/api/{api_version}/server/about` | Public | `about` | Return service information. |
| GET | `/api/{api_version}/server/help` | Public | `help` | Return API usage help. |
| GET | `/api/{api_version}/server/help/mcp` | Public | `helpMcp` | Return MCP endpoint and tool documentation. |
| GET | `/api/{api_version}/server/privacy` | Public | `- Personalized` | Return the privacy notice and the caller's CCPA opt-out state. |
| GET | `/api/{api_version}/server/terms` | Public | `terms` | Return the service terms. |
| GET | `/api/{api_version}/server/security` | Public | `security` | Return security reporting information. |
| GET | `/api/{api_version}/server/security/policy` | Public | `securityPolicy` | Return the disclosure policy. |
| GET | `/api/{api_version}/server/security/thanks` | Public | `securityThanks` | Return disclosed researcher acknowledgments. |
| GET | `/api/{api_version}/server/contact` | Public | `- Stateful` | Return contact form fields, CAPTCHA challenge, and a single-use form token. |
| POST | `/api/{api_version}/server/contact` | Public, antispam | `-` | Submit a two-step contact request or security report. |
| POST | `/api/{api_version}/server/reports/{name}` | Public, rate-limited | `-` | Receive browser CSP, NEL, or default reports. |
| GET | `/api/{api_version}/server/dpo` | Public | `dpo` | Return configured DPO contact details and the absolute privacy URL. |
| GET | `/api/{api_version}/server/preferences` | Public | `- Personalized` | Read effective guest theme and language preferences. |
| POST | `/api/{api_version}/server/preferences` | Public, CSRF | `-` | Save the caller's guest theme and language preferences. |
| GET | `/api/{api_version}/server/preferences/sync` | Public | `- Personalized` | Export guest preferences as a share URL and short code. |
| POST | `/api/{api_version}/server/preferences/sync` | Public, CSRF | `-` | Save selected guest preferences for synchronization. |
| GET | `/api/{api_version}/server/preferences/sync/import` | Public | `- Cookie write` | Apply supported preferences from query values or a share code. |
| GET | `/api/{api_version}/server/preferences/tokens` | Primary owner token (`global` scope) | `- Authenticated` | List primary and linked token metadata without exposing raw tokens. |
| POST | `/api/{api_version}/server/preferences/tokens/primary` | Public one-time issue flow | `-` | Create the owner and primary token once. |
| POST | `/api/{api_version}/server/preferences/tokens/primary/reveal` | Owner token | `-` | Reveal the primary token through the protected one-time display flow. |
| POST | `/api/{api_version}/server/preferences/tokens/primary/rotate` | Owner token | `-` | Rotate the primary token while preserving linked tokens. |
| DELETE | `/api/{api_version}/server/preferences/tokens/primary` | Owner token | `-` | Revoke the primary owner and its linked tokens and resources. |
| POST | `/api/{api_version}/server/preferences/tokens` | Primary owner token (`global` scope) | `-` | Create a linked token with a name, scope, and optional expiry. |
| POST | `/api/{api_version}/server/preferences/tokens/{id}/reveal` | Owner token | `-` | Reveal a linked token through the protected one-time display flow. |
| POST | `/api/{api_version}/server/preferences/tokens/{id}/rotate` | Owner token | `-` | Rotate one linked token. |
| PATCH | `/api/{api_version}/server/preferences/tokens/{id}` | Owner token | `-` | Rename or change the expiry of one linked token. |
| DELETE | `/api/{api_version}/server/preferences/tokens/{id}` | Owner token | `-` | Revoke one linked token. |
| GET | `/api/{api_version}/server/graphql` | Public | `- Transport` | Execute GraphQL read queries; this route is the GraphQL transport itself. |
| POST | `/api/{api_version}/server/graphql` | Public | `-` | Execute read-only GraphQL queries against the country dataset. |
| POST | `/api/{api_version}/server/mcp` | Owner token | `- Authenticated` | Handle MCP initialize, discovery, and tool calls scoped to the owner token. |
| GET | `/api/{api_version}/server/swagger` | Public | `- Document` | Return the OpenAPI document. |
| GET | `/api/{api_version}` | Public | `get` | Return the API and CLI discovery envelope. |
| GET | `/api/autodiscover` | Public | `autodiscover` | Return server, API, overlay-address, and CLI version discovery data. |
| GET | `/api/{api_version}/server/auth/check` | Owner token | `- Authenticated` | Check the bearer token's validity and scopes. |
| GET | `/api/{api_version}/cli/binaries/{filename}` | Public | `- Binary` | Download a verified static CLI binary. |
| GET | `/api/healthz` | Public | `health` | Stable unversioned health alias. |
| GET | `/api/swagger` | Public | `- Document` | Stable unversioned OpenAPI discovery alias. |
| GET | `/api/graphql` | Public | `- Transport` | Stable unversioned GraphQL GET transport alias. |
| POST | `/api/graphql` | Public | `-` | Stable unversioned GraphQL POST transport alias. |
| POST | `/api/mcp` | Owner token | `- Authenticated` | Handle MCP protocol requests using the stable unversioned API alias. |
| POST | `/mcp` | Owner token | `- Authenticated` | Handle MCP protocol requests using the compatibility endpoint alias. |

### Page routes

| Path | Method | Page or action | Auth | Purpose | Form fields | Paired API route |
|---|---|---|---|---|---|---|
| `/` | GET | Home page | Public | Render the country-service home page. | N/A | `/api/{api_version}/homepage` |
| `/search` | GET | Search page | Public | Render country search results and search form. | `q`, `code`, `region`, `currency`, `language`, `page`, `limit` | `/api/{api_version}/countries/search` |
| `/coordinates` | GET | Coordinate page | Public | Render the nearest-country lookup form and result. | `lat`, `lon` | `/api/{api_version}/coordinates` |
| `/server` | GET | Redirect | Public | Redirect to `/server/about`. | N/A | N/A |
| `/server/healthz` | GET | Health page | Public | Render the service health page. | N/A | `/api/{api_version}/server/healthz` |
| `/healthz` | GET | Health alias | Public when `server.healthz.root.enabled` is true | Render the service health page. | N/A | `/api/{api_version}/server/healthz` |
| `/server/about` | GET | About page | Public | Render service information. | N/A | `/api/{api_version}/server/about` |
| `/server/help` | GET | Help page | Public | Render API usage help. | N/A | `/api/{api_version}/server/help` |
| `/server/help/mcp` | GET | MCP help page | Public | Render MCP connection help. | N/A | `/api/{api_version}/server/help/mcp` |
| `/server/privacy` | GET | Privacy page | Public | Render the privacy notice. | N/A | `/api/{api_version}/server/privacy` |
| `/server/terms` | GET | Terms page | Public | Render service terms. | N/A | `/api/{api_version}/server/terms` |
| `/server/security` | GET | Security page | Public | Render security reporting information. | N/A | `/api/{api_version}/server/security` |
| `/server/security/policy` | GET | Security policy page | Public | Render the disclosure policy. | N/A | `/api/{api_version}/server/security/policy` |
| `/server/security/thanks` | GET | Security acknowledgments | Public | Render disclosed researcher acknowledgments. | N/A | `/api/{api_version}/server/security/thanks` |
| `/server/contact` | GET | Contact form | Public | Render the contact or security-report form. | N/A | `/api/{api_version}/server/contact` |
| `/server/contact` | POST | Contact submission | Public, CSRF and antispam | Submit a contact request or security report. | Contact fields and challenge proof | `/api/{api_version}/server/contact` |
| `/server/ccpa` | POST | CCPA opt-out action | Public, CSRF | Record a Global Privacy Control opt-out request. | Consent form token | N/A |
| `/server/security/report/{tracking_id}` | GET | Report status page | Public with report status token | Render limited triage state for the matching tracking ID. | `token` query parameter | N/A |
| `/server/dpo` | GET | DPO page | Public | Render configured DPO contact details. | N/A | `/api/{api_version}/server/dpo` |
| `/server/preferences` | GET | Preferences page | Public | Render language, appearance, and consent preferences. | N/A | `/api/{api_version}/server/preferences` |
| `/server/preferences` | POST | Save preferences | Public, CSRF | Save guest language, appearance, and consent preferences. | Theme, language, consent | `/api/{api_version}/server/preferences` |
| `/server/preferences/sync` | GET | Preference export page | Public | Render preference synchronization. | N/A | `/api/{api_version}/server/preferences/sync` |
| `/server/preferences/sync/import` | GET | Preference import action | Public | Apply guest preferences from a share link. | `code`, `theme`, `lang` | `/api/{api_version}/server/preferences/sync/import` |
| `/server/preferences/sync` | POST | Save preferences for sync | Public, CSRF | Save selected guest preferences for synchronization. | `code`, `theme`, `lang` | `/api/{api_version}/server/preferences/sync` |
| `/server/preferences/tokens` | GET | Token management page | Owner cookie | Render primary and linked owner-token management. | N/A | `/api/{api_version}/server/preferences/tokens` |
| `/server/preferences/token/create` | POST | Create owner token | Public one-time issue flow | Create the primary owner token once. | One-time issue flow fields | `/api/{api_version}/server/preferences/tokens/primary` |
| `/server/preferences/token/restore` | POST | Restore owner session | Public one-time restore flow | Restore an owner session by pasting its primary token. | Primary token | N/A |
| `/server/preferences/token/forget` | POST | Forget owner session | Owner cookie, CSRF | Clear the current browser's owner-token session. | CSRF token | N/A |
| `/server/preferences/token/reveal` | POST | Reveal primary token | Owner cookie, CSRF | Reveal the primary token once. | CSRF token | `/api/{api_version}/server/preferences/tokens/primary/reveal` |
| `/server/preferences/token/rotate` | POST | Rotate primary token | Owner cookie, CSRF | Rotate the primary token. | CSRF token | `/api/{api_version}/server/preferences/tokens/primary/rotate` |
| `/server/preferences/tokens` | POST | Create linked token | Owner cookie, CSRF | Create a linked owner token. | Name, scope, expiry, CSRF token | `/api/{api_version}/server/preferences/tokens` |
| `/server/preferences/tokens/{id}/reveal` | POST | Reveal linked token | Owner cookie, CSRF | Reveal a linked token once. | CSRF token | `/api/{api_version}/server/preferences/tokens/{id}/reveal` |
| `/server/preferences/tokens/{id}/rotate` | POST | Rotate linked token | Owner cookie, CSRF | Rotate a linked token. | CSRF token | `/api/{api_version}/server/preferences/tokens/{id}/rotate` |
| `/server/preferences/tokens/{id}/update` | POST | Update linked token | Owner cookie, CSRF | Rename or change linked-token expiry. | Name, expiry, CSRF token | `/api/{api_version}/server/preferences/tokens/{id}` |
| `/server/preferences/tokens/{id}/revoke` | POST | Revoke linked token | Owner cookie, CSRF | Revoke a linked token. | CSRF token | `/api/{api_version}/server/preferences/tokens/{id}` |
| `/server/consent` | POST | Save consent | Public, CSRF | Save or withdraw consent choices. | Consent choices, CSRF token | N/A |
| `/server/announcements/dismiss` | POST | Dismiss announcement | Public, CSRF | Dismiss a visible announcement for the browser. | Announcement ID, CSRF token | N/A |
| `/server/docs/swagger` | GET | Swagger page | Public | Render REST API documentation. | N/A | `/api/{api_version}/server/swagger` |
| `/server/docs/graphql` | GET | GraphiQL page | Public | Render GraphiQL and its no-JavaScript fallback. | N/A | `/api/{api_version}/server/graphql` |
| `/manifest.json` | GET | PWA manifest | Public | Serve PWA metadata. | N/A | N/A |
| `/sw.js` | GET | Service worker | Public | Serve the service worker. | N/A | N/A |
| `/robots.txt` | GET | Crawler policy | Public | Serve crawler policy. | N/A | N/A |
| `/sitemap.xml` | GET | Sitemap | Public | Serve the sitemap. | N/A | N/A |
| `/.well-known/security.txt` | GET | Security contact | Public | Serve security contact information. | N/A | N/A |
| `/.well-known/pgp-key.asc` | GET | PGP public key | Public when a key is configured | Serve the configured public key. | N/A | N/A |
| `/.well-known/llms.txt` | GET | Agent discovery | Public | Serve generated agent-discovery text. | N/A | N/A |
| `/llms.txt` | GET | Agent discovery alias | Public | Serve generated agent-discovery text. | N/A | N/A |
| `/server/tracking.js` | GET | Tracking bootstrap | Public | Serve the consent-aware tracking bootstrap script. | N/A | N/A |

### UI components

| Component | Block and elements | Variants | States |
|---|---|---|---|
| Landing hero | `.hero`, `.hero-content`, `.hero-badge`, `.hero-badge-dot`, `.hero-title`, `.hero-title-gradient`, `.hero-description`, `.hero-actions`, `.hero-stats`, `.hero-stat*` | none | `:hover`, `:focus-visible` |
| Feature cards | `.features`, `.features-grid`, `.feature-card`, `.feature-icon`, `.feature-title`, `.feature-description`, `.section-header`, `.section-title`, `.section-description` | none | `:hover`, `:focus-visible` |
| Country search | `.search-section`, `.search-container`, `.search-box`, `.search-form`, `.search-input`, `.search-icon`, `.search-btn` | none | `:focus-visible`, `[aria-invalid]`, `:disabled` |
| Country results | `.results-section`, `.results-header`, `.results-title`, `.results-count`, `.results-grid`, `.result-card*`, `.result-header`, `.result-title`, `.result-meta*`, `.result-badge` | `.result-card-featured` | `:hover`, `:focus-visible` |
| API documentation | `.api-*`, `.endpoint*`, `.api-method*`, `.api-section*`, `.api-overview*`, `.api-params*`, `.api-response-*` | `.api-method-get`, `.api-method-post`, `.api-method-put`, `.api-method-delete`, `.get`, `.post`, `.put`, `.delete` | none |
| Public shell | `.header`, `.header-actions`, `.header-link`, `.nav`, `.nav-brand*`, `.nav-links`, `.nav-link`, `.footer*` | none | `[aria-current="page"]`, `[aria-expanded]`, `.is-nav-collapsed`, `:focus-visible` |
| Forms | `.form-*`, `.form-group`, `.form-input`, `.form-select`, `.form-actions`, `.search-form`, `.btn-group` | `.form-input-lg`, `.full-width` | `:focus-visible`, `[aria-invalid]`, `:disabled`, `:read-only` |
| Contact review | `.contact-review-*`, `.contact-trap` | none | `[open]`, `:focus-visible` |
| Code and copy | `.code-*`, `.copy-*` | none | `[aria-live]`, `.is-copied`, `:focus-visible` |
| Token management | `.token-*`, `.token-browser-card`, `.token-create-card`, `.token-linked-card`, `.token-revoke-card`, `.token-management-layout` | none | `:focus-visible`, `[aria-invalid]`, `:disabled` |
| Empty, loading, and status | `.empty-*`, `.loading`, `.loading-*`, `.status`, `.status-*`, `.status-banner`, `.status-icon`, `.status-text`, `.status-info`, `.status-neutral`, `.feature-list`, `.feature-enabled`, `.feature-disabled`, `.stats-grid`, `.notification-flash`, `.offline-indicator` | `.alert-*`, `.toast-*`, `.badge-production`, `.badge-development`, `.badge-debug` | `.toast-removing`, `[role="status"]`, `[role="alert"]` |
| GraphQL form | `.graphql-query`, `.graphql-result` | none | `[aria-live]`, `:focus-visible` |
| Preference sharing | `.preference-export` | none | `[aria-invalid]`, `:disabled` |
| Responsive controls | `.pwa-*`, `.cookie-*`, `.theme-*`, `.theme-form`, `.language-form`, `.theme-preview` | none | `[open]`, `[aria-expanded]`, `:focus-visible` |

### Homepage

- Title: `World Countries Database`.
- Description: `Browse country data, search by name, and compare representative coordinates.`
- Badge: label `API is live`, status `ok` while the server is responding.
- Actions: `search` (`Start Searching`) → `/search` (primary); `api-docs` (`View API Docs`) → `/server/docs/swagger`.
- Stats: `country-count` (`Countries`), with the live country dataset count as its value.
- Sections, in order:
  - `features` (`Explore country data`; `Search, locate, and integrate country information.`): `search` (`Country search`; `Search countries by name, code, region, or capital.`) → `/search`, `coordinates` (`Find by coordinates`; `Find the country nearest to any coordinates.`) → `/coordinates`, and `rest-api` (`REST API`; `Browse and try the REST API.`) → `/server/docs/swagger`.
  - `quick-start` (`Quick start`; `Use these examples to get started with the Countries API.`): code examples for listing countries, searching countries, and looking up `US`; command URLs use the request's resolved origin and API base path.
- Each action, stat, section, and item ID is stable and lower-case kebab-case. All visible labels and descriptions use the `homepage.*` locale keys defined by AI.md PART 14.
