# Project Audit

Started: 2026-12-22

## Pass 1: Security
- [x] Backup manifest: duplicate checksum fields and incorrect canonical SHA-256 input — fixed in `src/backup/backup.go`.
- [x] Remote restore key material: archived secrets and PGP files could overwrite live remote key material — restore now compares installation secret and PGP fingerprint, preserves live key material on mismatch, and records `restore.key_material_kept`.
- [x] Bearer token timing: `/server/auth/check` returned missing/invalid tokens without the PART 11 100 ms response floor — covered outcomes now sleep to the fixed floor.
- [x] Owner bearer hash comparison: database token checks relied on SQL string equality for the secret hash — candidates are selected by public token prefix and the stored SHA-256 digest is compared with `subtle.ConstantTimeCompare`.

## Pass 2: Code Quality
- [ ] Configuration migration: complete and verify the full legacy-key table and serialization path; DNS provider conflict and encrypted DNS migration handlers plus health/i18n reporting are implemented, but still need primary review and full source-layer edge coverage.

## Pass 3: Logic
- [x] SMTP auto-detection: detected runtime endpoint was persisted into operator config — fixed in `src/app/runtime.go`.
- [x] SMTP environment: init-only SMTP variables overrode configured values at every startup — fixed in `src/config/config.go`.
- [ ] Configuration secrets: finish canonical secret read/write fallback and verify key-by-key migration behavior; encrypted DNS credentials are merged only after validation and are re-encrypted before persistence.

## Pass 4: Documentation
- [ ] Canonical configuration paths: docs/configuration.md was canonicalized at HEAD; verify every listed key against completed migration and runtime behavior.

## Pass 5: Spec Compliance
- [ ] Canonical config layout: generated output, accepted sources, scheduler layout, direct writers, and all PART 5 legacy rows need a complete review.
- [x] Scheduler and IP block inventory: all listed core tasks are registered, including `cookie_key_rotation`, `public_ip_refresh`, `health_probe`, and `ip_block_cleanup`; request-flood counting/action, temporary `ip_blocks` persistence and expiry, permanent `security.blocked_ips`, allowlist precedence/release, audit events, and security alert dispatch are implemented.
- [x] Consent validation: optional tracking/preferences previously accepted malformed or incomplete cookie state; all consumers now require essential consent and a positive timestamp.
- [x] Consent and CSRF audit events: consent changes now record `compliance.consent_updated`; failed CSRF checks now record `security.csrf_failure` with endpoint and reason.
- [x] I2P control surface: removed `--i2p` and `I2P_ENABLED`; the setting is controlled by `server.i2p.enabled` only, as PART31 requires.
- [x] Backup manifest: remote detection previously recognized only libsql/turso and the manifest omitted `source_driver`; now all non-SQLite configured drivers are remote and normalized driver identity is recorded.
- [x] Operator restore ratio: PART21 restore limits do not include a compression-ratio guard, but the backup reader rejected high-ratio archives; removed that guard from operator backup verification/restoration and added regression coverage.
- [x] Restore limits: defaults and keys previously matched import limits (`1G`, `4G`, 10000, `max_file_size`, `max_ratio`) and omitted `max_path_length`; now use PART21 defaults (`20GB`, `50GB`, 1000000, `4096`) and enforce entry path length.
- [ ] Database support: PART10 requires libsql, PostgreSQL, MySQL/MariaDB, and MSSQL for every project; `database.OpenConfigured` only supports SQLite/libSQL and rejects the other three drivers. IDEA.md selects libSQL as the product’s optional remote mode but does not override the explicit AI.md baseline.
- [ ] Self-update: PART22 requires protected staged-file opens, expected-owner checks, independently fetched checksum, protected same-filesystem copy, pending/attempt/readiness markers, watchdog, and rollback. Current startup uses ordinary `os.ReadFile` on untrusted staged paths; Windows cannot apply staged updates and schedules `.old` for reboot deletion; neither platform implements the pending/readiness rollback contract.
- [ ] App areas still to inspect: remaining authentication/authorization, persistence and migrations, scheduled tasks, remaining backup/restore behavior, updater, frontend/accessibility, Tor/I2P implementation details, service/container, CLI, and API/GraphQL/OpenAPI documentation.

## Pass 6: Code Flow Trace
- [ ] Trace configuration and secret data from file/environment through validation, persistence, and API/UI exposure after conversion.
- [ ] Trace remaining app flows after config conversion, especially update staging/rollback, CLI version enforcement, and overlay state exposure.

## Completed
- Backup manifest now writes and verifies only the canonical `sha256` index digest.
- SMTP runtime auto-detection stays in memory and SMTP init-only variables seed only first-run configuration.
- Security-data storage is fixed to `{data_dir}/security`; the non-spec `data.security_dir` setting was removed.
