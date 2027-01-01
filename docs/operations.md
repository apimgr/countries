# Operations

This guide covers the background services and operational workflows that are not part of ordinary country lookups. Runtime state lives in the configured OS-specific config, data, log, cache, and backup directories; it does not belong in the source checkout. See the [configuration reference](configuration.md) for directory resolution and setting defaults.

## Scheduler

The built-in scheduler runs in the server process and uses `scheduler.timezone` for scheduled task times. Only the task switches and schedules listed in the [configuration reference](configuration.md#scheduler-settings) can be changed. Other tasks use their built-in schedules, retry behavior, deadlines, and lock leases. Do not run a second external scheduler for these tasks.

The default task set includes certificate renewal, weekly GeoIP data refresh, daily blocklist and vulnerability-data refresh, security and token cleanup, update checks, log rotation, daily backups, disk, database, and health checks, and Tor/I2P health checks. The database check runs every minute by default and reports sustained connection failures after the configured consecutive-failure threshold; it clears the alert after a successful probe. Hourly incremental backups are disabled by default. Task status and scheduler health are visible through the health endpoints; failed scheduled tasks are written to the application logs and configured notifications.

Configure supported task switches, schedules, and the timezone at `scheduler.*` in `server.yml` or a `server.d/` drop-in. Server commands update the source file that currently supplies each setting and never create a drop-in. The server validates schedules and timezone values at startup. See the [configuration reference](configuration.md#external-security-data) for data refresh behavior and [backup and restore settings](configuration.md#backup-and-restore).

## Maintenance mode and recovery

If the database cannot open, connect, or apply its schema at startup, the listener starts in maintenance mode and the health endpoint stays available. The server retries initialization using `server.maintenance.self_healing.retry_interval` (30 seconds by default); after recovery it completes startup and serves the full API. During startup recovery, health, static assets, and database-independent country lookups and information pages remain available; other routes return `503 Service Unavailable`. During a database failure after startup, reads continue where their handlers can operate and writes receive `503` with `Retry-After` and maintenance headers. `/server/healthz` reports the reason, attempt count, and next retry. `server.maintenance.self_healing.max_attempts: 0` retries without a limit; a positive limit stops retries and leaves the service in maintenance mode until an operator fixes the cause and restarts it. Exhaustion is audited and sends one `self_healing_exhausted` email to `contact.admin.email` when email is configured; the message includes the reason, failed-attempt count, and maintenance start time.

For any remote database (libSQL/Turso, PostgreSQL, MySQL/MariaDB, or MSSQL), the server maintains an always-on local SQLite mirror; there is no `enabled` or `offline_mode` switch. A previously synchronized mirror serves eligible reads while the remote is unavailable, and mirrored `app_secrets` values are encrypted with `security.encryption_key`. During an outage, supported writes update the local mirror and append durable journal entries in the same transaction; the server replays those entries after the remote recovers and reports replay conflicts without replacing remote values. A mirror without a successful sync cannot serve offline traffic. See the [configuration reference](configuration.md) for the mirror settings and recovery contract.

Run manual remote database integration checks with `bash tests/database-integration-test.sh [libsql|postgres|mysql|mariadb|sqlserver]`. Omitting the driver runs PostgreSQL, MySQL, MariaDB, and MSSQL sequentially using local images. The libSQL case uses the explicitly supplied `COUNTRIES_LIBSQL_TEST_URL` and `COUNTRIES_LIBSQL_TEST_TOKEN` endpoint, so it never assumes or creates a remote service. The script requires `casjaysdev/go:latest` and the selected SQL database image to be available locally; it never pulls images. Each SQL run uses an isolated Docker network, generated credentials, and disposable containers, then removes its containers, network, and private temp files. The libSQL case stores its supplied credential in a private temporary env file and removes it after the run.

Run the separate year 2038 and database type compatibility suite with `bash tests/database_compatibility.sh [sqlite|libsql|postgres|mysql|mariadb|sqlserver]`. Omitting a driver checks every supported disposable local database. It checks signed 64-bit Unix seconds and UTC date/time round trips on SQLite, a local self-hosted libSQL server, PostgreSQL, MySQL, MariaDB, and SQL Server. It does not connect to managed services or require user-provided credentials. PostgreSQL, MySQL, MariaDB, and SQL Server use disposable per-run credentials; local libSQL uses no authentication. This suite is intentionally separate from `make test` and ordinary pull request checks.

The current recovery loop checks database connectivity. It does not yet detect filesystem write failures or apply automatic disk-pressure cleanup. For filesystem or disk-space problems, check the service logs, filesystem permissions, free space, and backup retention manually; do not rely on automatic cleanup.

## Backups and restore

Use the server maintenance commands, not `countries-cli`:

```sh
countries --maintenance backup
countries --maintenance backup /path/to/backup.tar.gz --include-ssl --include-data
countries --maintenance restore [/path/to/backup.tar.gz]
```

If no archive is named, restore selects the newest full backup by its UTC filename date (later modification time breaks ties) and requires typed confirmation. `countries --maintenance backup test` verifies that newest full and each present daily and hourly incremental with its base, without changing live data. One password is used for every encrypted archive in a test run; an archive it cannot open is reported as failed while the other archives are still checked. Name a single archive to test a pair that uses a different password. Encrypted restore also requires a new scheduled-backup password, read from `COUNTRIES_BACKUP_PASSWORD_NEW` or entered and confirmed interactively; it is stored encrypted in `secrets.yml`.

Backups contain `server.yml`, any `server.d/` drop-ins, `secrets.yml`, custom templates, referenced connection TLS files, and the database-managed application secrets. The local SQLite database is included when it exists; a remote database is never archived, and its derived `cache.db` is excluded. Branding files under `data/assets/` and referenced external TLS files are included even without flags. `--include-data` adds other regular data files, and `--include-ssl` adds the whole configured SSL directory. New backups use AES-256-GCM when the backup encryption password is configured in `secrets.yml`. Compliance mode requires that password before creating a backup. The password is not accepted as a command-line argument.

Backups also include every database-managed application secret, including previous-key values and their grace-period expiry timestamps. With SQLite, restore replaces the local application secret rows. With a remote database, the archive omits both the remote database and its derived `cache.db`; its `app_secrets.json` is applied only when the remote application-secrets table is empty. An archive made with SQLite can seed an empty remote database from `server.db`; an existing remote database is left unchanged.

Scheduled full and incremental backups run daily at 02:00 in the configured scheduler timezone. Hourly incrementals are disabled by default. Retention settings control the number of daily full backups, weekly/monthly/yearly checkpoints, and the total backup-volume size cap. The server verifies archives after creation. Restore checks archive limits and integrity before staging replacement files. Stop the service before restoring; the CLI does not invoke a service manager. After a successful restore, it prints a detected service start command when supported, and otherwise reports that no service manager was detected.

See the [server CLI reference](cli.md#server-maintenance-commands) and [backup configuration](configuration.md#backup-and-restore) for all options and defaults.

## GeoIP and security data

GeoIP country data is downloaded into the runtime security-data directory. Country blocking is disabled when both `server.geoip.deny_countries` and `server.geoip.allow_countries` are empty. A deny list blocks only listed ISO alpha-2 codes; an allow list permits only listed codes and takes precedence if both are set. Allowlisted IPs and private/internal addresses bypass country checks. If the country database is unavailable, country blocking fails open and the server logs the condition.

GeoIP refreshes run weekly by default. Built-in and configured IP/domain blocklists and vulnerability databases have their own scheduled updates. Failed refreshes retain the last valid data; missing or stale security data is reported through health status. NVD updates use the shared JSON 2.0 data feeds and need no API key; optional Trivy data is configured in `server.yml`. The application does not bundle jurisdiction-specific country presets.

See [external security-data configuration](configuration.md#external-security-data), [security policy](security.md), and the public `/server/healthz` page for current status and attribution.

## Metrics and monitoring

Successful health probes are omitted from access logs and console request lines, including probes made by `countries --status`; failed probes are logged. The status command reports health through its exit status (0 healthy, 1 unhealthy), and does not require authentication. It also prints the last successful server update check from local persisted state; this is `unknown` when the check is older than 48 hours or belongs to a different running version, and a failed latest scheduled check is reported without replacing the last successful result. Update status does not affect the health exit code.

Metrics are internal operational endpoints. Keep them off public reverse-proxy routes and restrict access at the firewall or network-policy layer. Configure a separate bearer token for each service in `server.yml` and keep those credentials out of URLs, source control, and logs.

| Endpoint | Purpose |
|---|---|
| `/server/metrics/prometheus` | Prometheus text exposition for all exported metrics. |
| `/server/metrics/grafana` | Importable Grafana dashboard JSON. |
| `/server/metrics/loki` | Bounded recent log entries in Loki-compatible stream format. |
| `/server/metrics` | Prometheus-compatible alias. |

Versioned and unversioned API aliases are also available. Root `/metrics` is controlled by `metric.root_alias`. A failed authorization is not a reason to expose these endpoints publicly; configure the appropriate service token and restrict network access. Health endpoints are separate and provide deployment health rather than detailed monitoring data.

## Tor and I2P

When a Tor binary is available and `tor.enabled` is true (the default), the server manages its own hidden service and dedicated loopback HTTP backend. It does not operate as an exit relay. Tor configuration and key material stay in the configured runtime directories. A missing binary is logged at INFO and disables Tor. A bootstrap timeout leaves Tor unavailable until the next restart trigger; an unexpected exit or lost control connection retries after 5, 15, and 45 seconds, then waits for another trigger. `tor.expose` defaults to `false`, so the public autodiscovery response withholds the onion address unless the operator enables it. Local `countries --status` includes the operator-visible Tor state and address.

I2P is enabled by the computed container-aware default or explicit `i2p.enabled` configuration. The server manages a dedicated i2pd process when its binary is available; otherwise it can use a configured external SAM bridge without reconfiguring that router. Persistent destination keys preserve the address across restarts. The public `.b32.i2p` address is written to `{data_dir}/i2p/site/hostname` with mode `0644`; the private destination key remains in `site-keys.dat` with mode `0600`. The I2P destination address and provider state are shown in `/server/help` and health output when the service is enabled and running.

Neither overlay is required for ordinary clearnet operation. If an overlay reports unavailable, check its feature status and the project-owned logs in the configured log directory. Do not expose the Tor control port or I2P SAM listener to the network.

Tor settings are changed through the configuration file; the maintenance commands manage the running service and its keys. These commands use an internal loopback control channel protected by the operator token and are not public API routes. The command sends the configured `server.token`; root reads it from `secrets.yml`, and a non-root operator supplies the token through the selected configuration.

```sh
countries --maintenance tor status
countries --maintenance tor validate
countries --maintenance tor restart
countries --maintenance tor regenerate [--yes]
countries --maintenance tor vanity start --prefix <prefix> [--workers <count>]
countries --maintenance tor vanity stop
countries --maintenance tor vanity apply [address-prefix] [--yes]
countries --maintenance tor import-keys <absolute-path> [--yes]
```

Regenerating or importing keys changes the onion identity; applying a vanity result also changes it. The commands prompt for confirmation unless `--yes` is supplied. A successful `--status` shows the local `.onion` and `.b32.i2p` addresses even when `tor.expose` or `i2p.expose` keeps them out of public autodiscovery. See the [configuration reference](configuration.md#overlay-network-settings) for overlay settings and defaults.

Tor `status` and `validate` can read local state when the server is stopped. Restart, regeneration, vanity search, and key import require the running server because it owns the Tor process.

## TLS certificates

The server can use operator-provided certificates or automatic ACME/Let's Encrypt issuance and renewal. Automatic issuance is configured under `server.ssl.letsencrypt`; choose HTTP-01 or a supported DNS-01 provider and store provider credentials in the documented secrets file. DNS-01 TSIG key files must remain inside the SSL runtime directory. Certificate and account keys are stored with restricted permissions outside the source tree. HTTP-01 and TLS-ALPN-01 are served by the existing HTTP and HTTPS listeners; the server does not open separate challenge ports. Direct validation requires ports 80 and/or 443 to reach those listeners. Configure `server.port: "80,443"` as needed or forward those ports through a reverse proxy or port mapping; use DNS-01 when that routing is unavailable.

Renewal is performed by the built-in scheduler. Renewal failures leave the existing certificate in place and are reported to logs and configured notifications. Review the effective listener and certificate paths in the [configuration reference](configuration.md) before enabling HTTPS.

## Updates

The server checks its configured release branch on the scheduled update task. Automatic updates, when enabled, download and verify a release, stage it in the runtime data directory, and apply it at startup with the required privileges. Manual maintenance commands are:

```sh
countries --update check
countries --update yes              # user-owned installation
sudo countries --update yes         # system installation
countries --update branch stable
```

The accepted branch names are `stable`, `beta`, and `devel`. Updates are checksum-verified and require ownership of a user installation or elevated privileges for a system installation. The updater records a pending version, starts a 60-second readiness watchdog, and rolls back a replacement that fails its first readiness check. When a service manager starts the candidate, a one-shot `.attempt` file in the runtime update directory identifies that start; the server consumes it by renaming it to `.attempt.consumed`, so a later start cannot replay the attempt. A supervised per-user update waits up to 90 seconds for readiness and finalizes or rolls back itself. Without a supervisor, a per-user update remains pending until the next start consumes its marker. On Windows service installs, the elevated updater waits for readiness, performs finalization or rollback, and writes rollback notification data before restarting the service; the service sends the existing failure notification once and removes the marker. Update outcomes are recorded in the update audit log. The web page detects a new build and offers a user-approved reload; it does not perform a privileged server update.

Successful manual `countries --update check` and scheduled checks persist the channel, running version, latest eligible release, availability, and UTC check time. Failed checks leave that result unchanged. `countries --status` reads that stored result and does not query the release service.

See the [CLI reference](cli.md#updates) for client update behavior and [security documentation](security.md) for credential and audit-log handling.
