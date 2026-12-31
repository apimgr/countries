# CLI reference

The `countries-cli` client queries a Countries server. The default build is fully static and includes the TUI but not the GUI. An optional GUI build opens the native interface when a local display is available; otherwise an interactive terminal uses the TUI. SSH and Mosh sessions always use the terminal UI. In headless or scripted use, provide a command and a server URL.

```text
countries-cli [flags] COMMAND [arguments]
countries-cli [flags] QUERY
```

## Commands

| Command | Purpose |
|---|---|
| `list` | List country records. |
| `get CODE` | Read one record by alpha-2, alpha-3, or numeric country code. |
| `search QUERY` | Search country names and supported country fields. |
| `nearest LAT LON` | Find the nearest representative coordinate. |
| `nearby LAT LON RADIUS_KM` | Find country centroids within a radius. |
| `stats` | Read dataset statistics. |
| `request METHOD /api/v1/PATH [JSON_BODY]` | Send a supported native API request to the configured server. Absolute URLs, redirects, and machine-only/server-binary endpoints are rejected. |

The interactive menu and GUI expose these same seven commands in this order. For screen readers, use the CLI commands; every TUI and GUI action is also available as a command. The `request` command accepts a versioned `/api/v1/` path and an optional JSON body; it uses the configured server origin and does not follow redirects. Any positional arguments that do not start with a recognized command are treated as a search query. For example, `countries-cli --server "$SERVER_URL" "South Korea"` is equivalent to `countries-cli --server "$SERVER_URL" search "South Korea"`, where `SERVER_URL` is the URL of your deployment.

## Flags

| Flag | Purpose |
|---|---|
| `--server URL` | Server base URL. |
| `--token TOKEN` | Optional bearer token for servers that require one. |
| `--token-file PATH` | Read a bearer token from a file. Used when `--token` is not provided. |
| `--config PATH` | Select a config profile or YAML file. |
| `--lang CODE` | Select output language. |
| `--format table\|plain\|json` | Choose output format. |
| `--color auto\|on\|off` | Choose color behavior. `NO_COLOR` disables color and emojis even when `on` is selected. |
| `--update check` | Check whether the configured server offers a newer CLI. |
| `--update yes` | Install a verified update without prompting in any run. |
| `--debug` | Write request diagnostics to stderr. |
| `--help`, `-h` | Show help and exit. |
| `--version`, `-v` | Show build version and exit. |
| `--shell completions [SHELL]` | Print shell completion code for bash, zsh, fish, sh, dash, ksh, powershell, or pwsh. If omitted, the shell is inferred from `$SHELL` (bash is the fallback). |
| `--shell init [SHELL]` | Print the command that loads completions in the selected shell. |
| `--shell --help` | Show shell integration help. |

Completion setup examples:

```sh
eval "$(countries-cli --shell init bash)"
countries-cli --shell completions zsh > ~/.zsh/completions/_countries-cli
```

## Interactive interfaces

On first run, the setup flow asks for a server URL and optional token, validates the connection and token, and shows the server name and version. The GUI and TUI expose the same options: save to the selected configuration file and set that server as the default. A GUI build also offers a per-user autostart entry on Linux, macOS, and Windows. On `TERM=dumb` terminals or terminals narrower than 40 columns, setup uses inline prompts with hidden token input. Without terminals on stdin and stdout, setup exits with status 2 and tells you to set `server.primary` in `cli.yml` or pass `--config`.

`--config PATH` names the selected configuration file. Saving writes its `server.primary` and `auth.token` values; “Set as default server” also writes them to the default `cli.yml`. If saving is unchecked, the connection applies only to the current run. The TUI and GUI each provide one screen for every command above. TUI controls include Up/Down or `j`/`k` to move, `/` to filter, Enter to select or submit, Tab and Shift+Tab to move between fields, `?` for help, Esc to return, and `q` or Ctrl+C to exit. Results remain visible on the result screen; TUI errors appear in its status area and GUI errors open a dismissible dialog that shows the server message.

The GUI is implemented with the pure-Go `gogpu/ui` and `gogpu/gogpu` toolkits and follows the detected operating system light or dark theme. It is an optional, separately named `countries-cli-gui` artifact built with the `gui` Go build tag; Linux, macOS, and Windows GUI artifacts use the `-cli-gui-{os}-{arch}` suffix. These binaries require the dynamic loader from their Go build toolchain. BSD builds have no GUI support and use the TUI when a terminal is available. A forced `display.mode: gui` requires a local display and GUI-enabled binary. Forced `display.mode: tui` requires a terminal.

## Server and configuration

The server URL is selected in this order: `--server`, `COUNTRIES_SERVER_PRIMARY`, `DOMAIN` with `PORT`, `server.primary` in `cli.yml`, then the embedded `OfficialSite`. Each candidate is checked through `/api/autodiscover`; a failed explicit `--server` is reported without falling back. The first-run wizard runs when no candidate passes. The default config directory is the invoking user's OS config directory under `apimgr/countries/`. Config files are written with owner-only permissions.

The client stores preferences in `cli.yml`. `server.api_version`, `server.timeout`, `server.retry`, and `server.retry_delay` control API paths, ordinary call deadlines, and transient retry behavior. `server.timeout` bounds connecting and waiting for an ordinary call; a transfer uses the server's stall timeout instead of a total deadline. `auth.token_file` and `--token-file` read a token for one run; tokens are sent only in the `Authorization: Bearer` header. Output language uses `--lang`, then `defaults.lang`, then `LC_ALL` or `LANG`, with English as the fallback. Supported language codes are `en`, `es`, `fr`, `de`, `it`, `ar`, `zh`, and `ja`. Response bodies larger than 16 MiB are rejected. `--version` and `--help` print the invoked binary's filename, so those labels remain accurate if the binary is renamed.

Other client settings include `output.format`, `output.color`, `output.emoji`, `output.quiet`, and `output.verbose`; TUI settings `tui.enabled`, `tui.mouse`, `tui.unicode`, and `tui.theme`; `display.mode`; log level, path, rotation, and retention; and `update.auto`. `output.verbose` adds the resolved server and request timing/ID to stderr; there is no `--verbose` flag. `output.quiet` suppresses diagnostics. The client initializes a user-only rotating log file on startup.

`output.pager` accepts `auto`, `always`, or `never`. It uses `PAGER` (split on spaces, without a shell), then `less`, then `more`. `auto` pages table or plain output taller than the terminal only when stdin and stdout are terminals and `TERM` is not `dumb`; `always` pages command output sent to a terminal. JSON is not paged in `auto`. Missing or unstartable pagers fall back to direct output, and quitting a pager early does not change the command exit code.

The CLI response cache follows RFC 9111. It stores successful `GET` responses except `Cache-Control: no-store`; response freshness takes precedence, with `cache.ttl` as the fallback lifetime. Expired entries are revalidated with ETag or Last-Modified validators and are never served stale after a network failure. Cache keys include method, full URL, `Accept`, `Accept-Language`, and the SHA-256 of the active token. A successful non-`GET`/`HEAD` request invalidates entries for that server and token. Files live under `{cache_dir}/http/` with mode `0600` in a `0700` directory; `cache.max_size` evicts least recently used entries first. Setting `cache.enabled` false disables reads and writes.

`display.mode` in `cli.yml` accepts `auto` (default), `gui`, or `tui`. With no command, auto mode chooses a local GUI when the optional GUI build is available, then an interactive TUI; in a headless environment it prints the usage error and exits with status 2. Any explicit command runs in CLI mode, printing plain output when headless. Help, version, and shell integration options exit without opening an interface.

## Updates

The CLI checks `/api/autodiscover` on startup when it has a server URL and warns on stderr if the server and CLI major versions differ. An interactive update always prompts before download. With `update.auto: true`, a non-interactive run installs a verified update silently; the default is false. `--update yes` explicitly installs without a prompt in any run. Downloads require HTTPS, are checked against the published SHA-256, and replace the current executable using a platform-specific staged replacement. If the server publishes a valid `cli_min_version` that the installed client does not meet, the client refuses API requests and instructs the user to run `countries-cli --update yes`.

An unmatched first word is treated as a search term. Use `countries-cli -- <term>` to search explicitly when the term is also a command name, such as `countries-cli -- list`.

See the [installation guide](installation.md) for release assets and the [API reference](api.md) for route and response details.

## Server maintenance commands

The `countries` server binary has separate maintenance commands. These commands do not belong to the `countries-cli` client:

```sh
countries --maintenance backup [filename] [--include-ssl] [--include-data]
countries --maintenance backup test [BACKUP_FILE]
countries --maintenance restore [BACKUP_FILE]
countries --maintenance update [check|yes|branch {stable|beta|devel}]
countries --maintenance mode
countries --maintenance setup
countries --maintenance pgp generate
countries --maintenance pgp rotate
countries --maintenance pgp publish
countries --maintenance pgp export public [path]
countries --maintenance pgp export private PATH
countries --maintenance pgp import FILE
countries --maintenance pgp delete
countries --maintenance secret rotate installation_secret
countries --maintenance secret rotate encryption_key
countries --maintenance token list
countries --maintenance token revoke PREFIX [--yes]
countries --maintenance data export --owner PREFIX [--output FILE]
countries --maintenance data delete --owner PREFIX [--yes]
countries --maintenance security list [--status STATUS]
countries --maintenance security show TRACKING_ID
countries --maintenance security update TRACKING_ID [--status STATUS] [--comment TEXT] [--disclosure-date YYYY-MM-DD] [--severity LEVEL]
countries --maintenance compliance report
countries --maintenance scheduler list
countries --maintenance scheduler show TASK_ID
countries --maintenance scheduler run TASK_ID
countries --maintenance scheduler enable TASK_ID
countries --maintenance scheduler disable TASK_ID
countries --maintenance scheduler history TASK_ID
countries --maintenance tor status
countries --maintenance tor validate
countries --maintenance tor restart
countries --maintenance tor regenerate [--yes]
countries --maintenance tor vanity start --prefix PREFIX [--workers COUNT]
countries --maintenance tor vanity stop
countries --maintenance tor vanity apply [ADDRESS_PREFIX] [--yes]
countries --maintenance tor import-keys ABSOLUTE_PATH [--yes]
```

Tor maintenance commands require root or the operator token and contact the running server over loopback. An HTTPS-only listener is contacted with loopback TLS and certificate verification disabled. `status` and `validate` can read local Tor state when the server is stopped. `restart`, `regenerate`, vanity operations, and key import require a running server. Regeneration, vanity apply, and key import prompt before replacing the current onion address; `--yes` accepts that confirmation. Vanity searches accept lowercase base32 prefixes of 1–6 characters, and found key candidates remain under the configured data directory until applied. Tor control endpoints are internal and are not part of the public API.

When `BACKUP_FILE` is omitted, `backup test` selects the newest full backup by UTC date in its filename, breaking same-date ties by modification time, and also verifies each present daily and hourly incremental with its base. The test run uses one password for all encrypted archives; archives that need another password fail individually while the remaining archives are still checked. Name one archive to test a pair with a different password. `restore` selects the newest full backup using the same date and tie-breaking rules. Restore requires typed confirmation before proceeding.

Scheduler commands require the operator token or root. `list`, `show`, and `history` are read-only. `run` executes the task in the maintenance process while taking its shared database lock; `enable` and `disable` write the task's enabled setting to `server.d/maintenance.yml` for the running server to apply on its next configuration reload. Runs and task-state changes are audited.

`mode` prints the current application mode. `setup` loads the selected server configuration and prints its setup summary.

Without a filename, `backup` creates a timestamped archive in the resolved backup directory. Directory precedence is `--backup`, `BACKUP_DIR`, `backup.dir`, then the platform default. It always includes `server.yml` and the server database; configuration drop-ins, secrets, assets, and custom templates are included when present. SSL certificate files and the full data directory are optional. If `backup.encryption.password` is configured in `secrets.yml`, the archive is encrypted. Compliance mode refuses to create a backup without that secret.

The archive is verified before it is installed. Restore verifies the selected archive and its incremental base, applies configured size and expansion limits, stages the files, and then replaces the configured files. An encrypted restore needs its archive password and a new scheduled-backup password. Set `COUNTRIES_BACKUP_PASSWORD` and `COUNTRIES_BACKUP_PASSWORD_NEW` for a non-interactive restore; otherwise the CLI prompts for the archive password, then the new password and its confirmation. The new password is encrypted in restored `secrets.yml`. Passwords are never accepted as command-line arguments. Restore is destructive and should be run by the deployment operator with the service stopped.

Scheduled backups run daily at 02:00. Daily full backups and the daily incremental are enabled by default; hourly incremental backups are disabled. Retention and disk-pressure checks use `backup.retention.*`. When the configured backup volume is unavailable, scheduled backups use the data directory’s `backup/` fallback and sync it back when the primary volume becomes available. Restore and backup test selection include both locations. Use `countries --maintenance scheduler list` to review task state and `countries --maintenance scheduler history TASK_ID` to inspect task runs. See [configuration](configuration.md#backup-and-restore).

PGP key management is operator-only and requires the operator token or root. Private-key export, import, and deletion also require an interactive confirmation. Generate stores the encrypted private key and public key under `security/` in the configuration directory and publishes the public key to configured keyservers. Public export writes to standard output unless a path is supplied. Private export requires a destination path, an operator-supplied reason, writes mode `0600`, and is limited to one export per hour per operator. Import validates the key and warns before accepting a key whose identity differs from the configured security identity. Delete warns that PGP-encrypted security reports will become unreadable. See [security](security.md#gpg-keypair-management) for the full workflow.

All maintenance commands require the configured operator token or root. Secret rotation and token revocation also require typed confirmation. Secret rotation re-encrypts dependent values, stores the previous key for its grace period, resumes interrupted work before server startup, and retires expired keys during daily security cleanup. Rotate only `installation_secret` or `encryption_key`.

The `token list` command shows token metadata and prefixes, never token values. Revoking a linked token requires typing its prefix; revoking a primary token deletes that owner's tokens and resources and requires typing the owner ID. `--yes` skips that typed confirmation for scripted use.

Data subject commands use the token prefix to identify an owner. Export writes a mode `0600` JSON file (or stdout with `--output -`) containing owner metadata and token metadata, never token values. Delete requires typing the owner ID unless `--yes` is supplied. Compliance reporting prints configured standards, retention settings, aggregate counts, recent compliance events, last backup time, and audit-log integrity without personal data.

Security report listing and updates never print the encrypted report body. `show` displays metadata and the researcher's comment; `update` can advance status, update severity, set a disclosure date, or add a researcher-visible comment. A successful update is recorded in the security and audit logs, and a status notice is sent when email is configured and contact data is available. See [security and privacy](security.md#operator-maintenance) for the data-handling details.
