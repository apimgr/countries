# Project Audit

Started: 2026-12-22

## Pass 1: Security
- [x] Backup manifest: duplicate checksum fields and incorrect canonical SHA-256 input — fixed in `src/backup/backup.go`.
- [x] Remote restore key material: archived secrets and PGP files could overwrite live remote key material — restore now compares installation secret and PGP fingerprint, preserves live key material on mismatch, and records `restore.key_material_kept`.
- [x] Bearer token timing: `/server/auth/check` returned missing/invalid tokens without the PART 11 100 ms response floor — covered outcomes now sleep to the fixed floor.
- [x] Owner bearer hash comparison: database token checks relied on SQL string equality for the secret hash — candidates are selected by public token prefix and the stored SHA-256 digest is compared with `subtle.ConstantTimeCompare`.
- [x] API-abuse throttle: valid-token abuse was enforced only by the in-memory 60-second flood window — the hashed token now has a persisted 15-minute throttle and per-hour alert timestamp in rate-limit storage.

## Pass 2: Code Quality

## Pass 3: Logic
- [x] SMTP auto-detection: detected runtime endpoint was persisted into operator config — fixed in `src/app/runtime.go`.
- [x] SMTP environment: init-only SMTP variables overrode configured values at every startup — fixed in `src/config/config.go`.

## Pass 4: Documentation
- [x] API route reference: the homepage data and health text routes were registered but absent from docs/api.md; added both canonical route entries.

## Pass 5: Spec Compliance
- [x] Makefile cleanup: `clean` followed caller-overridable `BINDIR` and `RELDIR`; it now removes only `$PROJECT_TMP_DIR/go/bin/` and `$PROJECT_TMP_DIR/go/release/` as PART 25 requires.
- [x] Scheduler and IP block inventory: all listed core tasks are registered, including `cookie_key_rotation`, `public_ip_refresh`, `health_probe`, and `ip_block_cleanup`; request-flood counting/action, temporary `ip_blocks` persistence and expiry, permanent `security.blocked_ips`, allowlist precedence/release, audit events, and security alert dispatch are implemented.
- [x] Consent validation: optional tracking/preferences previously accepted malformed or incomplete cookie state; all consumers now require essential consent and a positive timestamp.
- [x] Consent and CSRF audit events: consent changes now record `compliance.consent_updated`; failed CSRF checks now record `security.csrf_failure` with endpoint and reason.
- [x] I2P control surface: removed `--i2p` and `I2P_ENABLED`; the setting is controlled by `server.i2p.enabled` only, as PART31 requires.
- [x] Backup manifest: remote detection previously recognized only libsql/turso and the manifest omitted `source_driver`; now all non-SQLite configured drivers are remote and normalized driver identity is recorded.
- [x] Operator restore ratio: PART21 restore limits do not include a compression-ratio guard, but the backup reader rejected high-ratio archives; removed that guard from operator backup verification/restoration and added regression coverage.
- [x] Restore limits: defaults and keys previously matched import limits (`1G`, `4G`, 10000, `max_file_size`, `max_ratio`) and omitted `max_path_length`; now use PART21 defaults (`20GB`, `50GB`, 1000000, `4096`) and enforce entry path length.
- [ ] Database support: PART10’s PostgreSQL, MySQL/MariaDB, and MSSQL drivers, URL/native DSNs, common SQL rewrites, and encrypted local mirror are in progress. Durable outage write journaling/replay, migration degraded-start behavior, full TLS coverage, and cross-driver validation remain open.
- [ ] Self-update: Unix staged startup now uses no-follow regular-file opens with owner checks, an independently fetched checksum, protected copy, pending/attempt/readiness state, watchdog, and rollback. Manual updates use pending state and target ownership checks; per-user Unix startup participates in recovery. Rollback audit events and one-shot failure notification markers are wired. Windows now has elevated manual target SID checks, service-owned one-shot `.attempt`→`.attempt.consumed` handoff, 60-second candidate watchdog, and manual SCM restart/readiness/finalize-or-rollback flow. Remaining items include Windows ACL/ownership and SCM failure-path verification, complete failure-stage reporting, and broader lifecycle regression coverage.
- [ ] Database connection mapping: canonical host/port/name/user/password/token/TLS fields now reach all three `OpenConfigured` call sites (`src/app/runtime.go` and `src/config/config.go`); root is implementing the required non-SQLite drivers. Review port/default/secret behavior with that implementation.
- [x] Database TLS paths: relative certificate paths now resolve under `config_dir/ssl`; traversal, external symlinks, non-regular files, and group/other-accessible Unix private keys are rejected into a safe invalid-path sentinel.
- [x] CORS contract: moved configuration from legacy `server.cors` mapping to canonical scalar `web.cors`, with legacy migration and fixed spec credentials/max-age behavior; trusted-proxy-learned origins now preserve `X-Forwarded-Proto` and host port.
- [x] CLI token file path: a configured relative `auth.token_file` was resolved beside a selected profile rather than under the documented CLI `{config_dir}`; configured relative paths now use the CLI config root, while an explicit `--token-file` remains a caller-supplied path.
- [x] CSRF error contract: frontend token failures returned `FORBIDDEN` / `Invalid CSRF token` — they now return `CSRF_FAILED` with the specified message in HTML, JSON, and plain-text representations.
- [ ] App areas still to inspect: remaining authentication/authorization, persistence and migrations, scheduled tasks, remaining backup/restore behavior, updater, frontend/accessibility, Tor/I2P implementation details, service/container, CLI, and GraphQL/OpenAPI documentation. REST route documentation and CORS parity were checked in this pass.

## Pass 6: Code Flow Trace
- [ ] Trace configuration and secret data from file/environment through validation, persistence, and API/UI exposure after conversion.
- [ ] Trace remaining app flows after config conversion, especially update staging/rollback, CLI version enforcement, and overlay state exposure.

## Completed
- Backup manifest now writes and verifies only the canonical `sha256` index digest.
- SMTP runtime auto-detection stays in memory and SMTP init-only variables seed only first-run configuration.
- Security-data storage is fixed to `{data_dir}/security`; the non-spec `data.security_dir` setting was removed.
