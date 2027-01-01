# Configuration

The server reads `server.yml`, ordered `server.d/*.yml` drop-ins, and `secrets.yml` into one validated configuration. Drop-ins merge by dotted key; later files replace earlier scalar and list values. The server reads only the current file names, key names, paths, and formats; it does not rename or convert older configuration. Every setting may be placed in `server.yml` or any drop-in; filenames shown below are examples. Symlinks on app paths such as `server.yml` are followed during normal configuration loading, and writes update the target while preserving the link. An individual drop-in symlink may target any location and is read through the link, but its target must already be mode `0600`; the server never changes or replaces a nested drop-in symlink target. During reset, symlinks are removed without following them. Unknown keys are removed from their source files under the rule below. Use `--config DIR`, `--data DIR`, `--cache DIR`, `--log DIR`, `--backup DIR`, and `--pid FILE` to override paths. The matching environment overrides are `CONFIG_DIR`, `DATA_DIR`, `CACHE_DIR`, `LOG_DIR`, and `BACKUP_DIR`; `DATABASE_DIR` selects the SQLite directory.

`secrets.yml` overrides other file sources only for the credential keys listed in this reference. Non-credential keys in it are ignored with one warning and left in the file so the operator can move them. The DNS credential path `DNSUPDATE_TSIG_FILE` stays in `server.yml` or a drop-in; it is never stored as a credential.

Unknown keys are removed from the file that contains them when it is loaded. Before an edit, the server writes a byte-for-byte `.bak` beside the file (`0600`, replaced by the next change, and never loaded), then atomically rewrites the file while keeping comments. Unknown keys do not produce warnings. A file that cannot be parsed is never rewritten; in a directory that cannot be written, unknown keys are ignored. There are no compatibility aliases or automatic upgrades for older settings or file layouts.

The reset cutoff is `202701010051`, and this project enables reset through its specification-owned `SPEC.md` opt-in. On startup, an install with a missing or older version record loses every application database table and all contents of its config, data, database, cache, log, and backup directories. Configured data, database, cache, log, and backup paths outside the app-owned directory tree are left untouched and named in one warning. The reset keeps only current database connection settings in `server.yml` and `secrets.yml`, `{config_dir}/ssl/`, the `tor/` and `i2p/` directories under the config and data paths, and the audit log files and directory. It removes symlinks without following them. Backups are deleted; there is no backup to restore afterwards. The operator must configure the remaining installation again. The server records the effective specification version (the later of the AI.md title and the reached SPEC.md reset cutoff) as `server.spec_version` in `server.yml` and under the `server.spec_version` key in `server_state` in SQLite `server.db` or `srv_server_state` in a remote database.

Only the scheduler keys listed below are configurable. Retry behavior, deadlines, and lock leases are fixed by the built-in task definitions. Unknown keys are removed under the same unknown-key rule. Backup retention belongs to `backup.retention`, not a scheduler task. Newly created files list sections and keys in specification order; edited files retain their existing order.

## Server settings

| YAML key | Default | Purpose |
|---|---|---|
| `server.port` | First-run native: random available `64000`–`64999`; container: `80` | Listener port, or an HTTP,HTTPS pair such as `80,443`. `PORT` seeds first-run config; `--port` overrides the listener for that invocation. |
| `server.address` | `[::]` | Dual-stack listener address; `--address` and `LISTEN` override it. IPv4-only machines fall back to `0.0.0.0`. |
| `server.fqdn` | Loopback name recorded during first run | Detected name retained for operator reference. Public links use request origin resolution or the `DOMAIN` environment variable; this setting does not supply the public name. |
| `server.mode` | `production` | Application mode when neither `--mode` nor `MODE` is set. |
| `debug.pprof` | `true` | Allow pprof endpoints when the per-run debug flag is enabled. |
| `debug.log_queries` | `true` | Log SQL queries only while the per-run debug flag is enabled. |
| `debug.log_cache` | `true` | Log asset-cache hits and misses only while the per-run debug flag is enabled. |
| `debug.log_bodies` | `false` | Capture and redact request and response bodies in debug logs. |
| `debug.max_body_log_size` | `10KB` | Maximum captured request or response body size. |
| `debug.block_profile_rate` | `1` | Block profiling rate while debug is enabled; zero disables block profiling. |
| `debug.mutex_profile_fraction` | `1` | Mutex profiling fraction while debug is enabled; zero disables mutex profiling. |
| `debug.runtime_endpoints` | `true` | Allow `/debug/vars`, `/debug/memory`, and `/debug/goroutines` when debug is enabled. |
| `db.driver` | `sqlite` | `sqlite`, `libsql`, `postgres`, `mysql`/`mariadb`, or `mssql`. |
| `db.url` | empty | Full connection URL; when set it takes precedence over separate connection fields. Empty uses `{data_dir}/db/server.db` for SQLite. |
| `db.host` | `localhost` | Hostname, IP address, or supported Unix socket for a remote database. |
| `db.port` | driver default | Optional remote database port. |
| `db.name` | `countries` | Remote database name. |
| `db.user` | `countries` | Remote database username. |
| `db.password` | empty | Remote database password stored in `secrets.yml`; unused for libSQL. |
| `db.token` | empty | libSQL authentication token stored in `secrets.yml`. |
| `db.tls.mode` | empty | TLS mode for remote drivers (`disable`, `prefer`, `require`, `verify-ca`, or `verify-full`). |
| `db.tls.ca` | empty | Private CA bundle path under `config_dir/ssl/`. |
| `db.tls.cert` / `db.tls.key` | empty | Client certificate and private key paths under `config_dir/ssl/`; configure both together. |
| `db.pool.{max_open,max_idle,max_lifetime,max_idle_time}` | `25`, `5`, `5m`, `1m` | Connection-pool limits and connection lifetimes for the active database driver. |
| `db.cache.type` | `memory` | Cache backend: `memory`, `valkey`, `redis`, or `none`. |
| `db.cache.url` | empty | Cache connection string; takes precedence over separate connection fields. |
| `db.cache.host` / `db.cache.port` | `localhost` / `6379` | Cache server address. |
| `db.cache.user` / `db.cache.password` | empty | Cache ACL credentials; password is stored in `secrets.yml`. |
| `db.cache.db` | `0` | Numbered database on the cache server. |
| `db.cache.tls.mode` / `.ca` / `.cert` / `.key` | empty | Cache TLS settings and certificate paths under `config_dir/ssl/`. |
| `db.cache.pool_size` / `db.cache.timeout` | `10` / `5s` | Cache connection pool and operation timeout. |
| `db.cache.key_prefix` | `countries:` | Prefix used for cache keys. |
| `token.max_linked` | `25` | Maximum active linked tokens per owner. |
| `token.cookie_max_age` | `1y` | Sliding lifetime of the primary owner token cookie. |
| `token.idle_purge_days` | `0` | Days before purging an owner with no resources and no token use; zero disables idle purge. |
| `update.branch` | `stable` | Update channel (`stable`, `beta`, or `devel`; `daily` is normalized to `devel`). |
| `update.auto_install` | `false` | Allows scheduled checks to stage a checksum-verified update when the server started elevated on Unix. The supervisor applies it on restart. User-mode and Windows services receive a manual update command instead. |
| `update.defer_days` | `0` | Scheduled stable/beta update notices ignore releases newer than this many days; devel ignores the setting. Manual update commands are never deferred. |
| `update.cli_min_version` | empty | Minimum companion CLI version. It must match the published artifact's version format (stable SemVer, beta timestamp or SemVer, or devel commit ID); invalid or mismatched values are omitted from autodiscovery and not enforced. A CLI below a valid minimum refuses further API requests and prints the update command. |
| `proxy.trusted` | `[]` | Additional trusted proxy IP addresses or CIDRs; DNS names are rejected. |
| `contact.dpo.name` | empty | Optional public name shown on `/server/dpo`. |
| `contact.dpo.email` | empty | Optional DPO email shown on `/server/dpo`; falls back to `contact.general.email`. |
| `contact.general.email` | empty | General public contact email used as the DPO fallback. |
| `contact.abuse.email` | `abuse@{fqdn}` | Public RFC 2142 role mailbox for abuse and DMCA reports; `""` opts out and falls back to general, then admin for delivery. |
| `contact.admin.email` | `webmaster@{fqdn}` | Private fallback recipient for report delivery. It is never shown on public pages; `""` uses the default. |
| `contact.security.email` | `security@{fqdn}` | Security report recipient; an explicit `""` falls back internally to admin and is omitted from public pages. |
| `contact.postmaster.email` | `postmaster@{fqdn}` | Private RFC 2142/RFC 5321 mail-system recipient; `""` falls back to admin. |
| `contact.{role}.webhooks.{transport}` | empty | Role-specific HTTPS webhook destination. Supported transports and fallback rules follow the current AI.md contact webhook rules. URLs and generated signing secrets are stored in `secrets.yml`; payloads exclude report bodies and sender contact details. |
| `notify.database_error.enabled` | `true` | Enable email alerts for sustained database probe failures; the connection check still runs when alerts are disabled. |
| `notify.database_error.failures` | `3` | Consecutive failed probes before the first alert. |
| `notify.database_error.check_interval` | `1m` | Database connection probe interval. |
| `notify.database_error.repeat` | `24h` | Repeat alert interval while a failure continues. |
| `page.contact.enabled` | `true` | Enable the report form and its security.txt contact entry. Disabled forms return 404. |
| `page.contact.captcha` | `simple` | `simple`, `recaptcha`, or `hcaptcha`; external providers retain a simple no-JavaScript fallback. Onion and I2P requests always use `simple`. |
| `page.contact.captcha_site_key` | empty | Public site key rendered for reCAPTCHA or hCaptcha; not needed for `simple`. |
| `page.contact.captcha_secret_key` | empty | Private provider key stored in `secrets.yml`; never returned by the API or written to logs. |
| `page.contact.success_message` | `Thank you for your report.` | Confirmation text shown after report submission. |
| `page.help.content` | built-in help | Markdown string for all languages or language map; maps resolve by request language, then `default`, then built-in localized help. |
| `page.help.mcp` | empty | Project-specific Markdown appended after the generated MCP help sections. |
| `page.contact.antispam.honeypot` | `true` | Enable the hidden website field trap. |
| `page.contact.antispam.min_fill_seconds` | `3` | Minimum form-open time before accepting a submission. |
| `page.contact.antispam.max_age_seconds` | `43200` | Maximum age of a rendered form. |
| `page.contact.antispam.per_ip` | `5` | Accepted submissions per IP and window. |
| `page.contact.antispam.per_email` | `3` | Accepted submissions per sender email and window. |
| `page.contact.antispam.global` | `60` | Accepted submissions across all senders and window. |
| `page.contact.antispam.window` | `1h` | Rate-limit window. |
| `page.contact.antispam.max_links` | `10` | Maximum same-site links allowed in free-text fields. |
| `page.contact.antispam.reject_markup` | `true` | Reject HTML, encoded angle brackets, and BBCode in text fields. |
| `page.contact.antispam.blocked_words` | `[]` | Case-insensitive blocked substrings. |
| `page.contact.antispam.blocked_email_domains` | `[]` | Sender email domains to reject. |
| `page.contact.antispam.strikes` | `3` | Rejections from one IP before a form ban; zero disables strike bans. |
| `page.contact.antispam.ban_hours` | `24` | Duration of a strike-based form ban. |
| `page.contact.antispam.review_min_seconds` | `2` | Minimum time the review step must be shown before confirmation. |
| `page.contact.antispam.review_max_seconds` | `900` | Review token lifetime. |
| `page.contact.antispam.duplicate_window_hours` | `24` | Window for dropping duplicate messages from the same email. |
| `notify.email.smtp.host` | empty | SMTP host; empty probes for a local relay. `SMTP_HOST` seeds the initial configuration. |
| `notify.email.smtp.port` | `587` | SMTP port; `SMTP_PORT` seeds first-run configuration only. |
| `notify.email.smtp.user` | empty | SMTP authentication username; `SMTP_USERNAME` seeds first-run configuration only. |
| `notify.email.smtp.password` | empty | SMTP authentication password stored only in `secrets.yml`; `SMTP_PASSWORD` seeds first-run configuration only. |
| `notify.email.smtp.tls.mode` | `auto` | SMTP TLS mode: `auto`, `starttls`, `tls`, or `none`; `SMTP_TLS` seeds first-run configuration only. |
| `notify.email.from.name` | app title | Sender display name; `SMTP_FROM_NAME` seeds first-run configuration only. |
| `notify.email.from.address` | `no-reply@{fqdn}` | Sender address; `SMTP_FROM_EMAIL` seeds first-run configuration only. |

### Node, TLS, cache, and request settings

| YAML key | Default | Purpose |
|---|---|---|
| `server.api_version` | `v1` | API version path segment. |
| `server.base_path` | `/` | URL path prefix for all routes; trusted proxy prefix headers take precedence. |
| `server.daemonize` | `false` | Detach from the terminal at startup. |
| `server.pid_file` | `true` | Write the server PID file; `--pid FILE` selects its path. Native system mode defaults to `/var/run/apimgr/countries/countries.pid`, user mode to `{data_dir}/countries.pid`, and application containers and Windows skip it. Incus/LXC system containers running systemd or OpenRC use native system mode. Stale or corrupt files are removed at startup, and the PID file is removed at shutdown. |
| `ssl.enabled` | `false` | Enable TLS for the configured listener. |
| `ssl.cert` | empty | Optional manual certificate path; otherwise use certificate auto-detection. |
| `ssl.key` | empty | Optional manual private-key path; otherwise use certificate auto-detection. |
| `ssl.min_version` | `TLS1.2` | Minimum TLS version (`TLS1.2` or `TLS1.3`). |
| `ssl.letsencrypt.enabled` | `false` | Enable automatic certificate management. |
| `ssl.letsencrypt.email` | `admin@{fqdn}` | ACME account email. |
| `ssl.letsencrypt.challenge` | `http-01` | ACME challenge: `http-01`, `tls-alpn-01`, or `dns-01`. |
| `ssl.letsencrypt.staging` | `false` | Use the ACME staging service. |
| `ssl.letsencrypt.dns.provider` | empty | lego DNS provider name when using DNS-01. |
| `ssl.letsencrypt.dns.credentials` | `{}` | Flat map of lego provider environment-variable names to secret values; entries are stored encrypted in `secrets.yml`. `DNSUPDATE_TSIG_FILE` is a path, so it stays in `server.yml` or a drop-in and is never stored in `secrets.yml`. |
| `cache.type` | `memory` | Cache backend: `none`, `memory`, `valkey`, or `redis`. |
| `cache.url` | empty | Full Valkey/Redis connection URL; takes precedence over separate connection fields. |
| `cache.host` | Loopback address | Cache host when no URL is configured. |
| `cache.port` | `6379` | Cache port when no URL is configured. |
| `cache.username` | empty | Optional Redis ACL username. |
| `cache.password` | empty | Cache password; secret values belong in `secrets.yml`. |
| `cache.db` | `0` | Cache database number. |
| `cache.tls` | `false` | Request TLS for field-based cache connections. |
| `cache.tls_skip_verify` | `true` | Skip certificate verification when TLS is enabled. |
| `cache.tls_ca` | empty | Private CA filename under `{config_dir}/ssl/`. |
| `cache.tls_cert` | empty | Client certificate filename under `{config_dir}/ssl/`. |
| `cache.tls_key` | empty | Client private-key filename under `{config_dir}/ssl/`. |
| `cache.pool_size` | `10` | Connection-pool size. |
| `cache.min_idle` | `2` | Minimum idle cache connections. |
| `cache.timeout` | `5s` | Cache operation timeout. |
| `cache.prefix` | `{project_name}:` | Prefix for cache keys. |
| `cache.ttl` | `1h` | Default cache entry lifetime. |
| `limit.max_body_size` | `10MB` | Maximum HTTP request body size. |
| `limit.read_timeout` | `30s` | Read deadline for ordinary requests. |
| `limit.write_timeout` | `30s` | Write deadline for ordinary responses. |
| `limit.idle_timeout` | `120s` | HTTP idle-connection timeout. |
| `compression.enabled` | `true` | Enable compressed responses. |
| `compression.level` | `5` | Compression level, from 1 through 9. |
| `compression.types` | HTML, CSS, JavaScript, JSON, XML | MIME types eligible for compression. |
| `proxy.trusted` | `[]` | Additional trusted proxy IP addresses or CIDRs; DNS names are rejected. Private and loopback ranges are trusted by default. |
| `proxy.ip_header` | `auto` | Header that carries the client IP, or one pinned header name. |
| `healthz.root.enabled` | `false` | Add `/healthz` as an alias to `/server/healthz`. |
| `i18n.default_language` | `en` | Language used where no request language applies. |
| `i18n.available_languages` | All embedded locales (`en`, `es`, `fr`, `de`, `it`, `ar`, `zh`, `ja`) | Languages available for server-rendered pages and notifications; operators may narrow the list but cannot remove any of the six required minimum languages. |

The `server.yml` node-specific keys include `debug.*` diagnostic settings, but the runtime debug flag itself has no configuration key. Debug diagnostics require `--debug`, a truthy `DEBUG` value, or `MODE=debug` with `DEBUG` unset; the nested settings only control which diagnostics run after that explicit opt-in.

The server allows 10 seconds to receive request headers, 60 seconds between transfer bytes, and eight concurrent transfers per client; these are fixed project values. Ordinary requests use the configured read and write deadlines and `limit.max_body_size`; the CLI binary download endpoint uses the transfer stall limit instead of a total deadline and counts toward the per-client transfer limit. `limit.max_active_requests` bounds executing handlers; when full, a new request receives `503 Service Unavailable` with `Retry-After: 1`.

### Database connection strings and TLS

`db.url` selects the driver from its form and takes precedence over `db.driver`, `host`, `port`, `name`, `user`, `password`, and TLS fields. Accepted forms include SQLite paths and `file:` URLs; `libsql://`, `https://`, and restricted private-network `http://` URLs; PostgreSQL `postgres://` or `postgresql://` URLs and libpq key-value strings; MySQL/MariaDB URLs; and SQL Server `sqlserver://` or `mssql://` URLs and ADO.NET strings. For example, PostgreSQL accepts `host=db.example port=5432 dbname=countries user=app password=secret`; SQL Server accepts `Server=db.example,1433;Database=countries;User Id=app;Password=secret;Encrypt=True`.

`DATABASE_URL` seeds `db.url` on the first run and wins over the `DB_*` variables. Without `DATABASE_URL`, the `DB_TYPE`, `DB_HOST`, `DB_PORT`, `DB_NAME`, `DB_USER`, `DB_PASSWORD`, and `DB_TOKEN` variables seed their matching fields on the first run. These variables are ignored after the connection is saved; change the files to change the connection. A connection string carrying a password or token is stored in `secrets.yml` and is redacted in configuration output and logs. Native connection strings with a `Password` or `password` value are treated as credentials too. `db.token` is the separate libSQL token field.

TLS is configured with `db.tls.mode` and the `db.tls.ca`, `db.tls.cert`, and `db.tls.key` files. The cache uses the matching `db.cache.tls.*` keys. `disable` turns TLS off; `prefer` uses TLS when offered without verifying the certificate; `require` uses TLS without certificate verification; `verify-ca` checks the certificate chain; and `verify-full` checks the chain and host name. URL TLS options take precedence over the mode field. With no explicit mode, a CA file selects `verify-full`; client certificate and key must be supplied together. Relative certificate paths resolve under `{config_dir}/ssl/`; these paths are configuration values, not secrets. libSQL always verifies TLS using system roots and does not use these three file settings. Invalid connection settings leave the server running with the database in maintenance mode.

## Security IP settings

| YAML key | Default | Purpose |
|---|---|---|
| `security.allowlist` | `[]` | IPs and CIDRs that bypass blocklists, rate limits, GeoIP country blocking, and automatic IP blocking. Each item uses `cidr` plus optional `description`; bare addresses are normalized to `/32` or `/128`. Invalid and overly broad entries are skipped with one warning. |
| `security.blocked_ips` | `[]` | Permanent IP/CIDR blocks. Each item uses `cidr` plus optional `description`; allowlist matches take precedence. Invalid entries are skipped with one warning. |

Automatic request-flood blocks are stored in the database for one hour and removed by the built-in `ip_block_cleanup` scheduler task. Adding a blocked IP to the allowlist releases its automatic block.

## Overlay network settings

Tor settings live in `server.d/tor.yml`. `tor.enabled` defaults to `true`; the managed Tor hidden service starts when enabled and a Tor binary is found. Set it to `false` to disable the managed service.

| YAML key | Default | Purpose |
|---|---|---|
| `tor.enabled` | `true` | Start the managed hidden service when a Tor binary is available. |
| `tor.binary` | auto-detected | Tor executable path. |
| `tor.expose` | `false` | Advertise the onion address in API autodiscovery. |
| `tor.contact_email` | empty | Email shown only in Tor responses; unset means no email is shown over Tor. |
| `tor.use_network` | `false` | Use the managed Tor network for app-owned outbound connections. |
| `tor.max_circuits` | `32` | Maximum concurrent circuits being built. |
| `tor.startup_timeout` | `60` | Seconds to wait for the control-port file. |
| `tor.circuit_timeout` | `60` | Circuit build timeout in seconds. |
| `tor.bootstrap_timeout` | `180` | Seconds to wait for Tor network bootstrap. |
| `tor.safe_logging` | `true` | Scrub sensitive information from Tor logs. |
| `tor.max_streams_per_circuit` | `100` | Maximum concurrent streams per circuit. |
| `tor.close_circuit_on_stream_limit` | `true` | Close a circuit when its stream limit is exceeded. |
| `tor.bandwidth_rate` | `1 MB` | Maximum bandwidth rate. |
| `tor.bandwidth_burst` | `2 MB` | Maximum bandwidth burst. |
| `tor.max_monthly_bandwidth` | `100 GB` | Monthly bandwidth budget and warning thresholds. |
| `tor.num_intro_points` | `3` | Number of hidden-service introduction points. |
| `tor.virtual_port` | `80` | Virtual port exposed by the hidden service. |
| `i2p.enabled` | `true` in containers; `false` elsewhere | The only switch for the I2P eepsite. |
| `i2p.expose` | `false` | Advertise the I2P address in API autodiscovery. |
| `i2p.binary` | auto-detected | Optional `i2pd` executable; if absent, use the configured external SAM bridge. |
| `i2p.sam_address` | empty | Optional external I2P SAMv3 bridge address; no external bridge is contacted unless configured. |
| `i2p.virtual_port` | `80` | Virtual port exposed by the eepsite. |
| `i2p.inbound_length` | `3` | Number of inbound tunnel hops (0–7). |
| `i2p.outbound_length` | `3` | Number of outbound tunnel hops (0–7). |
| `i2p.inbound_quantity` | `5` | Number of parallel inbound tunnels (1–16). |
| `i2p.outbound_quantity` | `5` | Number of parallel outbound tunnels (1–16). |
| `i2p.signature_type` | `7` | SAM destination signature type (EdDSA-SHA512-Ed25519). |

Tor data/configuration and I2P config/data directories are derived from the standard config/data directories; they are not individually configurable.

### Configuration file layout

| Example file | Commonly grouped settings |
|---|---|
| `server.yml` | Base configuration; any supported setting may be placed here. |
| `server.d/branding.yml` | `branding`, `seo`, `web.ui.theme`, and `web.ui.accent`. |
| `server.d/web.yml` | `web.*` except `web.ui`, plus `web.cors`, `url_detection`, `compression`, `healthz`, and `i18n`. |
| `server.d/pages.yml` | `page`. |
| `server.d/contact.yml` | `contact`. |
| `server.d/privacy.yml` | `privacy`, `compliance`, and `tracking`. |
| `server.d/security.yml` | `security`, `limit`, `geoip`, `token`, and `data.*`. |
| `server.d/logs.yml` | `log`. |
| `server.d/metric.yml` | `metric`. |
| `server.d/notifications.yml` | `notify`. |
| `server.d/tor.yml` | `tor`. |
| `server.d/i2p.yml` | `i2p`. |
| `server.d/maintenance.yml` | `maintenance`, `scheduler`, `update`, `backup`, and `restore`. |
| `server.d/app.yml` | Example filename for project-specific settings. |
| `secrets.yml` | Credentials and generated secrets only. |

The server does not move settings between `server.yml` and drop-ins. Drop-ins merge in filename byte order after `server.yml`; `secrets.yml` merges last. Maps merge recursively, while a later scalar or list replaces the earlier value. A setting changed by a server command is written to the file that currently supplies it; if only the built-in default supplies it, the command writes to `server.yml`. Credentials always go to `secrets.yml`. The command changes only the requested key, preserves the other file content and comments, and atomically replaces the file with mode `0600`. If the supplying file cannot be written, the command reports that file and does not write the value elsewhere. The server never creates files in `server.d/`; drop-ins are operator-provided. Configuration files are mode `0600`, and `server.d/` is mode `0700`.

## Web pages and discovery

### Help and contact pages

The help page uses built-in, localized Countries guidance when `page.help.content` is empty or a language map has no exact or `default` entry. Set it to a Markdown string to replace that content in every language, or provide a language-to-Markdown map. Map lookup uses the resolved request language, then `default`, then built-in guidance; it never selects an arbitrary map entry. The API returns the selected Markdown source. `page.help.mcp` adds project-specific Markdown after the generated MCP connection and tool documentation. Both settings belong in `server.d/pages.yml`.

The contact form is enabled by default. It is reached from the security-reporting page and is not linked from the site's general navigation. `page.contact.enabled: false` disables both the form and its form entry in `security.txt`. Contact page settings belong in `server.d/pages.yml`:

| YAML key | Default | Purpose |
|---|---|---|
| `page.contact.enabled` | `true` | Enable the report form. Disabled form GET and POST requests return 404. |
| `page.contact.captcha` | `simple` | CAPTCHA provider: `simple`, `recaptcha`, or `hcaptcha`. Requests over Tor and I2P always use the simple challenge. |
| `page.contact.captcha_site_key` | empty | Public site key for reCAPTCHA or hCaptcha. |
| `page.contact.captcha_secret_key` | empty | Private provider key stored only in `secrets.yml`. |
| `page.contact.success_message` | `Thank you for your report.` | Confirmation shown after a report is accepted. |
| `page.help.content` | built-in help | A Markdown string shared by all languages or a language-to-Markdown map for `/server/help`; maps resolve by request language, then `default`, then built-in localized guidance. |
| `page.help.mcp` | empty | Optional project-specific Markdown appended to `/server/help/mcp`. |

The simple CAPTCHA works without JavaScript and does not contact a third party. reCAPTCHA and hCaptcha require both site and secret keys; the secret is never exposed in responses or logs. Those providers retain a simple no-JavaScript fallback, and a provider verification failure rejects the submission.

### Announcements

Announcements are configured under `web.announcements` in `server.d/web.yml`. Active notices render as server-side banners in configuration order. Visitors can dismiss a dismissible notice without JavaScript; dismissal is kept in the `dismissed_announcements` cookie and is keyed by the announcement ID.

```yaml
web:
  announcements:
    enabled: true
    messages:
      - id: maintenance-2026-11
        type: warning
        title: Scheduled maintenance
        message: Service will be unavailable during the maintenance window.
        start: "2026-11-25T01:00:00Z"
        end: "2026-11-25T02:00:00Z"
        dismissible: true
```

Each message requires a unique `id`, non-empty `title` and `message`, and uses `type` `info`, `warning`, `error`, or `success` (`info` by default). Optional `start` and `end` values are RFC 3339 timestamps; when both are set, `end` must be later than `start`. `enabled` defaults to `true`, and an empty `messages` list shows no banner.

### AI discovery (`llms.txt`)

The generated plain-text AI discovery index is always served at `/llms.txt` and `/.well-known/llms.txt`; there is no enable/disable switch. It is generated for each request so absolute URLs match the request origin. Configure these settings in `server.d/web.yml`:

| YAML key | Default | Purpose |
|---|---|---|
| `web.llms.include_endpoints` | `true` | Include endpoint entries discovered from API route registrations. Public and authenticated API operations are included; metrics and debug routes are omitted. |
| `web.llms.include_schemas` | `false` | Include operation parameters, request and response schemas, and the API schema definitions. This makes the text output larger. |
| `web.llms.custom_sections` | `[]` | Additional Markdown sections appended to the generated capabilities section. |
| `web.api_contact` | empty | Public contact text for API questions. |
| `web.security.contact` | empty | Public security contact text for the generated index. |

The generated index uses the configured branding title and description, lists the REST and MCP base URLs and bearer-auth requirements, and describes the Countries dataset and lookup capabilities. Do not put private recipient addresses or secrets in public contact fields.

```yaml
web:
  api_contact: "API support: https://github.com/apimgr/countries/issues"
  security:
    contact: "Security reports: https://github.com/apimgr/countries/security/advisories/new"
  llms:
    include_endpoints: true
    include_schemas: false
    custom_sections: []
```

### Branding and SEO settings

| YAML key | Default | Purpose |
|---|---|---|
| `branding.title` | `{project_name}` | Display name. |
| `branding.tagline` | empty | Short slogan. |
| `branding.description` | empty | Longer description for SEO and about content. |
| `branding.favicon` | embedded image | HTTPS URL, `data:` URI, or asset filename. |
| `branding.logo` | embedded image | HTTPS URL, `data:` URI, or asset filename. |
| `branding.content.header` | absent | Optional HTML appended at the end of the public header. |
| `branding.content.about` | built-in content | Optional content appended to the About page. |
| `branding.content.privacy` | built-in content | Optional content appended to the built-in privacy sections. |
| `branding.content.footer` | built-in block | Optional HTML replacing the custom branding block above the application footer. |
| `branding.content.terms` | built-in terms | Optional content replacing the built-in Terms of Service. |
| `seo.keywords` | `[]` | Project keywords. |
| `seo.author` | empty | Author or organization name. |
| `seo.og_image` | empty | Open Graph image URL. |
| `seo.twitter_handle` | empty | Twitter creator handle. |
| `seo.title_separator` | ` - ` | Separator between title and tagline (maximum 8 characters). |
| `seo.meta_tags` | `{}` | Additional meta tags, limited to 20 entries. |
| `seo.canonical` | request origin | Absolute HTTPS canonical origin. |
| `seo.noindex` | `false` | Mark all pages `noindex,nofollow`. |
| `seo.opengraph.enabled` | `true` | Enable Open Graph tags. |
| `seo.opengraph.type` | `website` | Open Graph type. |
| `seo.opengraph.site_name` | branding title | Open Graph site name. |
| `seo.twitter.enabled` | `true` | Enable Twitter card tags. |
| `seo.twitter.card` | `summary_large_image` | Twitter card type. |
| `seo.twitter.creator` | empty | Content creator handle. |
| `seo.verification.google` | empty | Google Search Console verification value. |
| `seo.verification.bing` | empty | Bing Webmaster verification value. |
| `seo.verification.yandex` | empty | Yandex Webmaster verification value. |
| `seo.verification.baidu` | empty | Baidu Webmaster verification value. |
| `seo.verification.pinterest` | empty | Pinterest verification value. |
| `seo.verification.facebook` | empty | Facebook domain verification value. |
| `seo.verification.custom` | `{}` | Additional verification meta tags. |

Branding content entries accept a `format` (`md` by default, `html`, or `txt`) and a `body`; `header` and `footer` are HTML-only. The body may be a single string or a map by language with an optional `default` entry. Every body is sanitized before rendering; data URLs are kept only for approved raster image types on images, and SVG/XML previews and data links are removed.

### Web security and browser settings

| YAML key | Default | Purpose |
|---|---|---|
| `web.cors` | `*` | `*`, `fqdn`, `remote`, a comma-separated origin list, or a mix; empty disables CORS. Credentials are enabled only for matched list origins; preflight max age is 86400 seconds. |
| `web.hsts.enabled` | `true` | Emit HSTS; disable only for HTTP-only deployments. |
| `web.hsts.max_age_seconds` | `63072000` | HSTS max age in seconds. |
| `web.hsts.include_subdomains` | `true` | Include subdomains in HSTS policy. |
| `web.hsts.preload` | `true` | Include the preload directive. |
| `web.csp.enabled` | `true` | Enable Content Security Policy. |
| `web.csp.mode` | `enforce` | CSP mode: `enforce` or `report-only`. |
| `web.csp.script_src_extra`, `style_src_extra`, `img_src_extra`, `font_src_extra`, `connect_src_extra`, `frame_src_extra`, `form_action_extra` | empty | Append allowed sources to the corresponding policy directives. |
| `web.csp.script_src_override` | empty | Replace the default script source directive. Other directive overrides follow the same naming pattern. |
| `web.csp.reports_enabled` | `true` | Send CSP violation reports to the server reports endpoint. |
| `web.reports.rate_limit_per_minute` | `60` | Maximum public report submissions per IP per minute. |
| `web.reports.rate_limit_per_ip_burst` | `10` | Short burst allowance for public reports. |
| `web.headers.coop` | `unsafe-none` | Cross-Origin-Opener-Policy value. |
| `web.headers.coep` | `unsafe-none` | Cross-Origin-Embedder-Policy value. |
| `web.headers.corp` | `cross-origin` | Cross-Origin-Resource-Policy value. |
| `web.headers.origin_agent_cluster` | `true` | Emit `Origin-Agent-Cluster: ?1`. |
| `web.headers.cross_domain_policies` | `none` | X-Permitted-Cross-Domain-Policies value. |
| `web.headers.dns_prefetch_control` | empty | Omit the header when empty; `off` disables DNS prefetching. |
| `web.headers.honor_sec_gpc` | `true` | Honor `Sec-GPC: 1` as an opt-out signal. |
| `web.headers.honor_dnt` | `false` | Honor the legacy Do Not Track signal. |
| `web.headers.sec_fetch_validation` | `true` | Reject cross-site state-changing requests to frontend routes. |
| `web.headers.server_timing_in_debug_only` | `true` | Restrict Server-Timing to debug mode. |
| `web.headers.clear_site_data_on_token_revocation` | `true` | Clear site data after linked-token revocation. |
| `web.headers.clear_site_data_on_consent_withdrawal` | `true` | Clear site data after consent withdrawal. |
| `web.headers.clear_site_data_execution_contexts` | `false` | Also reload browser execution contexts on token revocation. |
| `web.headers.nel.enabled` | `true` | Enable Network Error Logging. |
| `web.headers.nel.max_age_seconds` | `2592000` | NEL policy lifetime (30 days). |
| `web.headers.nel.include_subdomains` | `true` | Apply NEL to subdomains. |
| `web.headers.nel.sample_rate` | `1.0` | Failure sampling rate from 0 to 1. |
| `web.robots.allow` | project defaults | Public paths allowed for crawlers and sitemap inclusion. |
| `web.robots.deny` | project defaults | Paths disallowed for crawlers and omitted from the sitemap. |
| `web.security.policy` | built-in policy | Markdown security disclosure policy. |
| `web.security.report_url` | GitHub private reporting URL | Primary security reporting destination. |
| `web.security.keyservers` | `[]` | OpenPGP keyserver addresses for key publication. |
| `web.security.publish_pgp_key` | `true` | Publish the configured PGP public key in security.txt. |

CORS preflights advertise only the methods registered for the requested route, plus `OPTIONS`. A preflight to an unknown path returns `404` without CORS headers.

`web.cors` and the other top-level web controls belong in `server.d/web.yml`; `web.ui.*` belongs in `server.d/branding.yml`.

The server generates `security.encryption_key` into `secrets.yml` for researcher contact details and as the AES-256-GCM fallback for security report bodies when no valid OpenPGP public key exists at `config/security/pgp.pub.asc`. When that key exists, report bodies and maintainer notifications use OpenPGP. Secret values are not written to `server.yml` or returned by APIs.

## External security data

The server stores downloaded blocklists and vulnerability data under `{data_dir}/security`. This path is fixed by the specification and has no configuration key. Downloads that fail leave the last valid copy in place and do not prevent startup.

| YAML key | Default | Purpose |
|---|---|---|
| `data.cve.source` | `https://nvd.nist.gov/feeds/json/cve/2.0` | Base URL for the shared NVD JSON 2.0 data feeds. |
| `data.trivy.enabled` | `false` | Enable the Trivy OCI database pull as part of `cve_update`. |
| `data.trivy.source` | `ghcr.io/aquasecurity/trivy-db:2` | OCI reference for the Trivy database. |
| `security.blocklists.enabled` | `true` | Enables configured extra sources. The built-in FireHOL IP list remains active. |
| `security.blocklists.extra_sources[]` | `[]` | Additional HTTPS IP or domain lists with a unique lowercase ID. |
| `security.reports.retention_days` | `365` | Days after closure before a security report is removed by `security_cleanup`; open reports are retained. |
| `geoip.deny_countries` | `[]` | ISO 3166-1 alpha-2 country codes to block. |
| `geoip.allow_countries` | `[]` | ISO 3166-1 alpha-2 country codes to allow exclusively; takes precedence if both lists are set. |
| `geoip.presets` | `{}` | Named operator-authored country lists for reuse. |

NVD data is fetched from its JSON 2.0 feeds without an API key. Blocklist updates run daily. NVD and optional Trivy updates run through the daily `cve_update` task; missing data is also fetched on first startup.

## Backup and restore

| YAML key | Default | Purpose |
|---|---|---|
| `backup.encryption.enabled` | Derived from secret presence | Indicates whether new backups use AES-256-GCM encryption. |
| `backup.retention.max_backups` | `1` | Number of daily full backups retained. |
| `backup.retention.keep_weekly` | `0` | Sunday full backups to retain. |
| `backup.retention.keep_monthly` | `0` | First-of-month full backups to retain. |
| `backup.retention.keep_yearly` | `0` | January 1 full backups to retain. |
| `backup.retention.max_total_size` | `10%` | Maximum backup volume usage, as a percentage or byte size; zero disables the cap. |
| `restore.max_archive_size` | `20GB` | Maximum compressed archive size accepted. |
| `restore.max_expanded_size` | `50GB` | Maximum total expanded archive size. |
| `restore.max_files` | `1000000` | Maximum entries accepted from an archive. |
| `restore.max_path_length` | `4096` | Maximum path length in bytes for an archive entry. |

Set the unattended backup password in `secrets.yml` as `backup.encryption.password`. Compliance mode blocks backup creation until this secret is set. The password is not stored in `server.yml`, the database, the archive manifest, or logs. Restore prompts for the archive password when the selected archive is encrypted and requires a new scheduled-backup password, supplied with `COUNTRIES_BACKUP_PASSWORD_NEW` or entered and confirmed interactively. The restored password is encrypted at rest in `secrets.yml`.

Scheduled full and incremental backups run daily at 02:00; hourly incrementals are disabled by default. Manual backups support optional `--include-ssl` and `--include-data` flags. The default backup directory is selected by the operating system path resolver. See the [server CLI reference](cli.md#server-maintenance-commands) for commands.

## Scheduler settings

The built-in scheduler is always running and has no global enable/disable setting. Only the listed task switches and schedules are configurable. Fixed tasks always run on their built-in schedules; retry behavior, deadlines, and lock leases are internal.

| YAML key | Default | Purpose |
|---|---|---|
| `scheduler.timezone` | `America/New_York` | IANA timezone used for scheduled tasks. |
| `scheduler.geoip_update.enabled` | `true` | Enable weekly GeoIP database updates. |
| `scheduler.geoip_update.schedule` | Random minute Sunday, 03:00–05:59 | Weekly GeoIP database update time; saved on first run. |
| `scheduler.blocklist_update.enabled` | `true` | Enable daily blocklist updates. |
| `scheduler.blocklist_update.schedule` | Random minute, 03:00–05:59 | Daily blocklist update time; saved on first run. |
| `scheduler.cve_update.enabled` | `true` | Enable vulnerability database updates. |
| `scheduler.cve_update.schedule` | Random minute, 03:00–05:59 | Daily vulnerability database update time; saved on first run. |
| `scheduler.update_check.enabled` | `true` | Enable scheduled release checks. |
| `scheduler.update_check.schedule` | Random minute, 03:00–05:59 | Daily update check time; saved on first run. |
| `scheduler.public_ip_refresh.enabled` | `true` | Enable public IP refresh for generated links. |
| `scheduler.backup_daily.enabled` | `true` | Enable daily backups. |
| `scheduler.backup_daily.schedule` | `0 2 * * *` | Daily backup time. |
| `scheduler.backup_hourly.enabled` | `false` | Enable hourly incremental backups. |
| `scheduler.backup_hourly.schedule` | `@hourly` | Hourly incremental backup schedule. |

Backup retention is configured under `backup.retention.*`, documented in [Backup and restore](#backup-and-restore).
## Privacy, tracking, and web settings

| YAML key | Default | Purpose |
|---|---|---|
| `privacy.data.sold` | `false` | Controls sold/not-sold privacy text and availability of the CCPA opt-out control. |
| `privacy.data.stored_on_server` | configured default | States whether user data is stored on the deployment. |
| `privacy.data.sharing[]` | project defaults | Conditions, purposes, and data categories for sharing. |
| `privacy.consent.show_until_acknowledged` | `true` | Keep the banner visible until the visitor acts. |
| `privacy.consent.message` | configured default | Consent banner message when data is not sold. |
| `privacy.consent.message_if_sold` | configured default | Consent banner message when data is sold. |
| `privacy.consent.policy_url` | configured default | Privacy-policy link URL. |
| `privacy.consent.policy_text` | configured default | Privacy-policy link label. |
| `privacy.consent.policy_version` | `1` | Version recorded with each consent event. |
| `privacy.consent.buttons_decline` | configured default | Decline button label. |
| `privacy.consent.buttons_accept` | configured default | Accept button label. |
| `privacy.consent.show_preferences` | `true` | Show the Manage Preferences link. |
| `privacy.consent.preferences_text` | configured default | Preferences control label. |
| `privacy.cookies.preferences_enabled` | `true` | Whether its consent control is offered. When disabled, the control is hidden, submitted choices are ignored, existing stored consent is retained, and preference cookies are treated as off. |
| `privacy.cookies.analytics_enabled` | `true` | Whether its consent control is offered. When disabled, the control is hidden, submitted choices are ignored, existing stored consent is retained, and analytics cookies are treated as off. |
| `privacy.retention.period` | configured default | Data-retention period description. |
| `privacy.retention.export_available` | configured default | Whether data export is available. |
| `privacy.retention.deletion_available` | configured default | Whether data deletion is available. |
| `privacy.third_party.services[]` | `[]` | Third-party service entries with `name`, `purpose`, `data_sent`, and `policy_url`. |
| `tracking.type` | empty | Optional analytics provider: `google`, `matomo`, `piwik`, `owa`, `fathom`, `plausible`, `umami`, `simple`, or `cloudflare`; empty or `none` disables tracking. |
| `tracking.id` | empty | Provider-specific tracking/site identifier. |
| `tracking.url` | empty | Self-managed provider URL where required; optional for self-managed Fathom and Plausible. |
| `metric.enabled` | `true` | Serve the `/server/metrics` endpoint. |
| `metric.root_alias` | `true` | Also serve metrics at `/metrics`. |
| `metric.allow_unauthenticated` | `false` | Serve metrics without a token; firewalled networks only. |
| `metric.prometheus.token` / `metric.grafana.token` | generated secret | Bearer tokens for Prometheus and Grafana. |
| `metric.loki.url` | empty | Loki push URL ending in `/loki/api/v1/push`; setting it enables forwarding. |
| `metric.loki.user` / `metric.loki.password` | empty | Loki Basic credentials; password is stored in `secrets.yml`. |
| `metric.loki.push_token` | empty | Bearer token sent to Loki, stored in `secrets.yml`; takes precedence over Basic credentials. |
| `metric.loki.status_token` | generated secret | Token protecting the Loki delivery-status endpoint. |
| `metric.loki.tenant` / `metric.loki.environment` | empty | Loki tenant ID and environment label. |
| `metric.loki.debug` | `false` | Send debug lines when debug mode produces them. |
| `log.level` | empty (mode-derived) | Global log level: `debug`, `info`, `warn`, or `error`. |
| `log.custom` | empty | Custom format string used by log kinds configured with `format: custom`. |
| `log.rotate` | `weekly,50MB` | Default rotation policy inherited by each log kind. |
| `log.keep` | `none` | Default retention policy; `none`, a count, or a duration-based policy. |
| `log.access.type` | `apache` | Access log format: `apache`, `nginx`, `json`, or `custom`. |
| `log.access.file` | `access.log` | Access log file name within the log directory. |
| `log.access.rotate` | `monthly` | Access log rotation policy. |
| `log.access.keep` | `none` | Number or age policy for rotated access logs. |
| `log.server.type` | `text` | Server log format: `text` or `json`. |
| `log.server.file` | `server.log` | Application event log file name within the log directory. |
| `log.server.rotate` | inherited | Server log rotation policy; inherits `log.rotate`. |
| `log.server.keep` | inherited | Server log retention policy; inherits `log.keep`. |
| `log.error.type` | `text` | Error log format: `text` or `json`. |
| `log.error.file` | `error.log` | Error log file name within the log directory. |
| `log.error.rotate` | inherited | Error log rotation policy; inherits `log.rotate`. |
| `log.error.keep` | inherited | Error log retention policy; inherits `log.keep`. |
| `log.audit.enabled` | `true` | Enable the append-only audit log. |
| `log.audit.file` | `audit.log` | Audit file name within the log directory. |
| `log.audit.type` | `json` | Audit log format; JSON is required. |
| `log.audit.rotate` | `daily` | Audit log rotation policy. |
| `log.audit.keep` | `none` | Retention policy for rotated audit logs. |
| `log.audit.compress` | `false` | Compress retained audit logs. |
| `log.audit.group` | empty | Existing Unix group allowed to read audit files in system mode; the service never creates groups, unknown names warn once and are ignored, and user mode always ignores this setting. |
| `log.audit.token_usage` | `false` | Include individual token usage events in the audit log. |
| `log.audit.events.configuration` | `true` | Include configuration audit events. |
| `log.audit.events.security` | `true` | Include security audit events. |
| `log.audit.events.backup` | `true` | Include backup and restore audit events. |
| `log.audit.events.server` | `true` | Include server lifecycle and maintenance audit events. |
| `log.audit.include_user_agent` | `true` | Include a sanitized user agent in network audit events. |
| `log.security.type` | `fail2ban` | Security log format: `fail2ban`, `syslog`, `cef`, `json`, or `text`. |
| `log.security.file` | `security.log` | Security event log file name within the log directory. |
| `log.security.rotate` | inherited | Security log rotation policy; inherits `log.rotate`. |
| `log.security.keep` | inherited | Security log retention policy; inherits `log.keep`. |
| `log.debug.enabled` | `false` | Enable the troubleshooting debug log. |
| `log.debug.type` | `text` | Debug log format: `text` or `json`. |
| `log.debug.file` | `debug.log` | Debug log file name within the log directory. |
| `log.debug.rotate` | inherited | Debug log rotation policy; inherits `log.rotate`. |
| `log.debug.keep` | inherited | Debug log retention policy; inherits `log.keep`. |
| `limit.read.requests` | `120` | Read requests per client in the configured window. |
| `limit.read.window` | `60` | Read-request window in seconds. |
| `limit.write.requests` | `10` | Non-read requests per client in the configured window. |
| `limit.write.window` | `60` | Write-request window in seconds. |
| `limit.health.requests` | `120` | Health requests per client in the configured window. |
| `limit.health.window` | `60` | Health-request window in seconds. |
| `limit.strict.requests` | `10` | Sensitive token-operation attempts per client/owner. Limits are always on; there is no `enabled` switch. |
| `limit.strict.window` | `900` | Strict-operation window in seconds. |
| `limit.auth_failures.requests` | `5` | Failed authentication attempts per IP before lockout; valid credentials from a locked IP remain blocked until the window falls below the limit. |
| `limit.auth_failures.window` | `900` | Shared sliding window in seconds for the per-IP, token-prefix, and global failed-authentication budgets. |
| `limit.auth_failures.prefix_requests` | `20` | Failed comparisons sharing the first eight characters of one existing owner-token prefix, across all IPs. Valid tokens are never blocked by this budget. |
| `limit.auth_failures.global_requests` | `1000` | Failed authentication attempts server-wide in the same window. Valid tokens are never blocked by this budget. |
| `limit.global_burst` | `240` | Total requests per client per minute across classes. |
| `log.access.type` | `apache` | Access-log format (`apache`, `nginx`, `json`, or `custom`). |
| `log.level` | mode-derived | Application log level; an explicit value overrides the mode default. |
| `web.cors` | `*` | CORS policy string; explicit origins are additive with `DOMAIN` hosts and trusted-proxy-learned origins. |
| `web.ui.theme` | `dark` | Default page theme, configured in `server.d/branding.yml`. |
| `web.ui.accent` | built-in accent | Accent color, configured in `server.d/branding.yml`; must be a six-digit hex value. |
| `web.headers.clear_site_data_on_token_revocation` | `true` | Send `Clear-Site-Data` when a linked owner token is revoked. |
| `web.headers.clear_site_data_on_consent_withdrawal` | `true` | Send `Clear-Site-Data` when a visitor withdraws stored preferences or analytics consent. |
| `web.headers.clear_site_data_execution_contexts` | `false` | Also reload browser execution contexts when a token is revoked. |

Rate limiting is always enabled. Anonymous requests are limited per client IP, valid bearer-token requests are limited per token, and failed authentication is counted per IP. Boolean configuration accepts the truthy and falsy values defined by the project parser, including `yes/no`, `enable/disable`, `on/off`, and `1/0`.

Runtime mode precedence is `--mode`, then `MODE`, then `server.mode`, then `production`. Accepted values are `production` (`prod`), `development` (`dev`, `devel`), and `debug`. The selected mode is process-local; `--mode` does not rewrite configuration. Debug endpoint enablement is separate: explicit `--debug` wins over non-empty `DEBUG`, which wins over the default enabled by `debug` mode. When enabled, every `/debug/*` route requires the operator bearer token. `debug.pprof` and `debug.runtime_endpoints` gate their endpoint groups; body logging, query logging, cache logging, and profiling use their corresponding nested settings. Logging level and security-header behavior follow the selected mode and their `log` and `web.*` settings.

### Analytics tracking

Tracking scripts load only when a provider is configured, the visitor has consented to analytics cookies, and the request is not served through Tor or I2P. Provider tags and generated script are omitted otherwise; `/server/tracking.js` returns 404 when tracking is disabled, consent is missing, or the request uses an onion or I2P address. Tracking scripts are served from the same origin where possible, and the configured provider domains are added to the Content Security Policy. Analytics consent can be withdrawn from the preferences page.

```yaml
tracking:
  type: plausible
  id: your-site-domain
  url: "" # Optional self-managed endpoint; empty uses plausible.io
```

Use `tracking.url` for Matomo, Piwik, Open Web Analytics, and Umami. It is optional for Fathom and Plausible when self-managed. Google, Simple Analytics, and Cloudflare use their provider endpoints and do not use this URL field. IDs are validated for the selected provider. Analytics is included in the privacy page and third-party service details when configured.

## CLI settings

The client reads `cli.yml` under the operating system's user config directory at `apimgr/countries/cli.yml`. It creates a missing file on the first normal run with owner-only permissions and sane defaults. The supported keys are `server.primary`, `server.api_version`, `server.timeout`, `server.retry`, `server.retry_delay`, `auth.token`, `auth.token_file`, `output.format`, `output.color`, `output.emoji`, `output.pager`, `output.quiet`, `output.verbose`, `tui.enabled`, `tui.mouse`, `tui.unicode`, `tui.theme`, `display.mode`, `log.level`, `log.file`, `log.rotate`, `log.keep`, `cache.enabled`, `cache.ttl`, `cache.max_size`, `update.auto`, `debug`, and `defaults.lang` plus project-specific `defaults.*` flag values. There is no `update.channel` or top-level `lang` key. Server candidates are tried in this order: `--server`, `COUNTRIES_SERVER_PRIMARY`, `DOMAIN` with optional `PORT`, `server.primary`, then the embedded official site. Every candidate must return this project's identity from `GET /api/autodiscover`; a failing explicit flag or environment value is an error, while an invalid configured or official-site candidate is skipped. A checked `--server` value is saved only when `server.primary` is empty or invalid. `COUNTRIES_SERVER_TIMEOUT` overrides `server.timeout`; `COUNTRIES_OUTPUT_FORMAT`, `COUNTRIES_OUTPUT_COLOR`, `COUNTRIES_OUTPUT_EMOJI`, `COUNTRIES_TOKEN`, `TOKEN`, and `COUNTRIES_DEBUG` provide the documented environment overrides. Output language precedence is `--lang`, `defaults.lang`, `LC_ALL`/`LANG`, then English. The first-run setup can save to a file selected by `--config`; “Set as default server” also saves to the default file.

`output.pager` controls terminal paging (`auto`, `always`, or `never`); `auto` pages long table/plain output only with terminal stdin and stdout, and never pages JSON. `cache.enabled` controls the private RFC 9111 response cache under `{cache_dir}/http/`; `cache.ttl` is the fallback freshness lifetime when a response supplies none, and `cache.max_size` is the disk cap with least-recently-used eviction. The cache is token-isolated, revalidates expired entries, never serves stale data on network failure, and clears the server/token entries after successful mutating requests. See the [CLI reference](cli.md) for pager and cache details.

The server's companion CLI release files are provisioned under `{data_dir}/cli/`. Configure the directory and optional download authentication in `server.d/maintenance.yml` (the server never downloads or builds these files):

```yaml
cli:
  binary_download:
    dir: "{data_dir}/cli"
    require_auth: false
```

The directory must include `version.txt`, `sha256.txt`, and static release files named `countries-cli-{os}-{arch}[.exe]`. The server publishes only binaries whose checksum matches both the manifest and file contents. Windows download URLs omit `.exe`; the server serves the matching executable.

## Additional canonical settings

These settings complete the PART 5 reference above. Their defaults and behavior follow the canonical configuration key reference in AI.md.

| YAML key | Default | Purpose |
|---|---|---|
| `server.token` | `(generated)` | Operator token (secret): generated at first run when empty, kept in `secrets.yml` |
| `config.dir` | `{config_dir}` | Configuration directory (`--config`, then `CONFIG_DIR`, then the platform default; the file locates itself through these, so the app never writes this key to the file, and a value an operator writes here is accepted but informational and never used to find the file) |
| `data.dir` | `{data_dir}` | Data directory (`--data`, then `DATA_DIR`, then this key) |
| `cache.dir` | `{cache_dir}` | Cache directory (`--cache`, then `CACHE_DIR`, then this key) |
| `db.pool.max_open` | `25` | Max open connections |
| `db.pool.max_idle` | `5` | Max idle connections |
| `db.pool.max_lifetime` | `5m` | Max connection lifetime |
| `db.pool.max_idle_time` | `1m` | Max idle time before close |
| `log.dir` | `{log_dir}` | Log directory (`--log`, then `LOG_DIR`, then this key) |
| `log.access.custom` | `""` | The access log's own format string, used when `log.access.type` is `custom`; it wins over `log.custom`; an empty value falls back to `log.custom`, and when both are empty the access log uses `apache` with ONE warning |
| `log.compress` | `false` | Compress rotated files of every log kind with gzip (only useful when `log.keep` is not `none`); `log.audit.compress` is the only per-kind override (when it is `true` or `false` it wins for the audit log; the other kinds always follow `log.compress`) |
| `log.syslog.enabled` | `false` | requires a valid address when enabled |
| `log.syslog.forward_debug` | `false` | true also forwards the debug stream to this sink only |
| `log.syslog.address` | `""` | Syslog target: `host`, `host:port` (an IPv6 literal in brackets, `[::1]:514`) or an absolute Unix socket path; a missing port takes the default of `log.syslog.transport` (UDP and TCP 514, TLS 6514); empty = no syslog |
| `log.syslog.transport` | `udp` | `udp`, `tcp` or `tls` |
| `log.syslog.app_name` | `"{project_name}"` | Syslog APP-NAME |
| `log.syslog.facility` | `user` | Syslog facility |
| `log.syslog.tls_verify_peer` | `true` | Verify the syslog server certificate (TLS only) |
| `log.syslog.tls_ca_file` | `""` | CA bundle for the syslog server |
| `log.syslog.tls_client_cert_file` | `""` | Client certificate for mutual TLS to syslog |
| `log.syslog.tls_client_key_file` | `""` | Client key for mutual TLS to syslog |
| `output.color` | `auto` | Color of the server's own terminal output: `auto`, or any truthy or falsey value (`--color`, `{PROJECT_NAME}_OUTPUT_COLOR`); a non-empty `NO_COLOR` overrides it (PART 8) |
| `output.emoji` | unset | Truthy or falsey forces emojis on or off; unset is automatic (`{PROJECT_NAME}_OUTPUT_EMOJI`); a non-empty `NO_COLOR` overrides it (PART 8) |
| `ssl.letsencrypt.domains` | `[]` | Certificate domains |
| `limit.max_active_requests` | `CPU-scaled` | Optional override; omitted, it is `max(32, min(4096, logical CPUs × 64))` |
| `web.headers.clear_site_data_on_consent_withdrawal` | `true` | Send `Clear-Site-Data` when consent is withdrawn |
| `web.headers.clear_site_data_execution_contexts` | `false` | `true`: token-revocation responses also send `executionContexts`, which reloads open SPA tabs (Forget, which revokes nothing, never does) |
| `web.headers.nel_enabled` | `true` | Send Network Error Logging headers |
| `web.headers.nel_max_age_seconds` | `2592000` | NEL `max_age` in seconds (30 days) |
| `web.headers.nel_include_subdomains` | `true` | NEL covers subdomains |
| `web.headers.nel_sample_rate` | `1.0` | 0.0..1.0 — sample failures to control volume |
| `web.csp.reports_sample_rate` | `1.0` | Share of CSP violation reports that are stored, `0.0` to `1.0` |
| `web.security.expires` | `"{1year}"` | Auto-calculated 1 year from generation |
| `web.announcements.enabled` | `true` | Show announcement banners |
| `web.announcements.messages` | `[]` | List of announcement messages |
| `web.headers.clear_site_data_on_token_revocation` | `true` | Send `Clear-Site-Data` when a token is revoked |
| `security.encryption_key_version` | `1` | Version of the at-rest key, raised by each rotation; kept in `secrets.yml` next to the key (not a secret itself) |
| `import.max_archive_size` | `1G` | Largest archive accepted by a user-facing import (only when IDEA.md declares one) |
| `import.max_expanded_size` | `4G` | Largest total expanded size of an import |
| `import.max_files` | `10000` | Most files in an import archive |
| `import.max_file_size` | `512M` | Largest single extracted file |
| `import.max_ratio` | `100` | Largest expanded-to-compressed ratio (100 = 100:1) |
| `proxy.trusted` | `[]` | Additional IPs/CIDRs to trust (the always-trusted ranges are never listed here) |
| `proxy.ip_header` | `auto` | Header that carries the client IP |
| `url_detection.learning` | `true` | Enable smart domain learning |
| `url_detection.min_samples` | `3` | Trusted-proxy requests before a learned host counts (an integer from 1 to 1000; an invalid value is handled like every invalid configuration value, "Unset, empty and invalid values") |
| `url_detection.sample_window` | `5m` | Time window for pattern analysis (a duration from `1m` to `24h`; an invalid value is handled like every invalid configuration value, "Unset, empty and invalid values") |
| `url_detection.log_changes` | `true` | Log domain changes to application log |
| `url_detection.live_reload` | `true` | Allow live reload without restart |
| `notify.email.reply_to` | `""` | Reply-To address of outgoing e-mail; empty = none |
| `notify.disk_low.enabled` | `true` | Notify when free disk space is low |
| `notify.disk_low.threshold_percent` | `85` | Used-space percent that triggers it |
| `notify.disk_low.repeat` | `24h` | Minimum time between repeats |
| `notify.webui.position` | `top-right` | Toast position |
| `notify.webui.duration` | `3` | Success and info toast seconds (0 = manual) |
| `notify.webui.warning_duration` | `5` | Warning toast seconds (0 = manual) |
| `notify.email.events_startup` | `false` | E-mail on startup |
| `notify.email.events_shutdown` | `false` | E-mail on shutdown |
| `notify.email.events_backup_complete` | `false` | E-mail on backup complete |
| `notify.email.events_backup_failed` | `true` | E-mail on backup failed |
| `notify.email.events_ssl_expiring` | `true` | E-mail on ssl expiring |
| `notify.email.events_ssl_renewed` | `false` | E-mail on ssl renewed |
| `notify.email.events_ssl_renewal_failed` | `true` | E-mail on ssl renewal failed |
| `notify.email.events_security_alert` | `true` | E-mail on security alert |
| `notify.email.events_scheduler_error` | `true` | E-mail on scheduler error |
| `notify.email.events_update_available` | `false` | E-mail on update available |
| `notify.email.events_update_installed` | `true` | E-mail on update installed |
| `notify.email.events_update_failed` | `true` | E-mail on update failed |
| `notify.email.events_update_staged` | `true` | E-mail on update staged |
| `notify.email.events_ip_blocked` | `false` | E-mail on an IP block other than the abuse-detection block, which always emails (through the `security_alert` template) |
| `contact.{role}.webhooks.{transport}` | empty | Role-specific webhook URL, stored in `secrets.yml`; transports and fallback behavior follow the current specification. |
| `contact.postmaster.email` | `"postmaster@{fqdn}"` | Private recipient for mail-system problems; never public |
| `scheduler.public_ip_refresh.enabled` | `true` | Run the public ip refresh task |
| `maintenance.self_healing.retry_interval` | `30s` | Time between recovery attempts |
| `maintenance.self_healing.max_attempts` | `0` | Attempts before giving up; 0 = unlimited |
| `maintenance.cleanup.disk_threshold` | `90` | Start cleanup above this used-disk percent |
| `maintenance.cleanup.log_retention_days` | `7` | Days of logs kept by cleanup |
| `maintenance.notify.on_enter` | `true` | Email when maintenance mode starts (the `maintenance_entered` template, to `contact.admin.email`; needs email configured) |
| `maintenance.notify.on_exit` | `true` | The one switch of the `maintenance_recovered` email, sent to `contact.admin.email` when the server leaves maintenance mode (needs email configured); it gates no other notification, and the `server.maintenance_exited` audit event is written either way |
| `backup.dir` | `{backup_dir}` | Backup directory (`--backup`, then `BACKUP_DIR`, then this key) |
| `cli.binary_download.dir` | `{data_dir}/cli` | Directory holding the release files the server distributes (a directory: a change needs a restart) |
| `cli.binary_download.require_auth` | `false` | `true`: the CLI binary download needs an `Authorization: Bearer` token; `false`: it is public |
| `tor.enabled` | `true` | Truthy or falsy: start the hidden service when the `tor` binary exists; false never starts Tor |
| `geoip.unknown_behavior` | `allow` | `allow` or `block` for a request whose successful lookup finds no country (`UNKNOWN`); independent of the country allowlist, so `allow` keeps those requests unrestricted even when an allowlist is set |
| `geoip.tor_behavior` | `allow` | `allow` or `block` for Tor requests: the requests classified by "Tor Request Detection" (the `Host` matches `tor.onion_address`); no exit-node list is used |
| `geoip.content_restrictions` | `{}` | Map of ISO country code to restricted content IDs |
| `compliance.gdpr` | `false` | All disabled by default - enable individually |
| `compliance.ccpa` | `false` | Declare CCPA compliance |
| `compliance.hipaa` | `false` | Declare HIPAA compliance |
| `compliance.soc2` | `false` | Declare SOC2 compliance |
| `compliance.pci_dss` | `false` | Declare PCI_DSS compliance |
| `compliance.iso27001` | `false` | Declare ISO27001 compliance |
| `compliance.fedramp` | `false` | Declare FEDRAMP compliance |
| `compliance.lgpd` | `false` | Declare LGPD compliance |
| `compliance.pipeda` | `false` | Declare PIPEDA compliance |
| `compliance.appi` | `false` | Declare APPI compliance |
| `compliance.pdpa` | `false` | Declare PDPA compliance |
| `third_party.maps.enabled` | `false` | The project's source sets the default |
| `third_party.maps.provider` | `openstreetmap` | openstreetmap or custom |
| `third_party.maps.tile_url` | `"https://tile.openstreetmap.org/{z}/{x}/{y}.png"` | Map tile URL template |
| `third_party.maps.attribution` | `"© OpenStreetMap contributors"` | Map attribution text |
| `third_party.maps.proxy` | `false` | `true`: the server fetches the tiles and no browser contacts the provider (required for Tor and I2P visitors) |
| `third_party.maps.geocoder_url` | `"https://nominatim.openstreetmap.org"` | Geocoder URL |
| `branding.content.{name}.format` | `md` | `md` (default), `html` or `txt`; `header` and `footer` are `html` only. `{name}` is `header`, `about`, `privacy`, `terms` or `footer` ("Page Content") |
| `branding.content.{name}.body` | (empty) | One string for every language, or a map from language code to string with an optional `default` key (`{ default: ..., fr: ... }`); empty or absent means no entry: the built-in content alone |
| `seo.sitemap.max_urls` | `50000` | Sitemap protocol limit |
| `seo.sitemap.include_images` | `false` | Add <image:image> entries for each page's images (see "Sitemap images") |
| `seo.feed.max_items` | `50` | Entries per feed |
| `seo.feed.title` | `""` | Channel/feed title |
