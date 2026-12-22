# Project Audit

Started: 2026-12-22

## Pass 1: Security
- [x] Backup manifest: duplicate checksum fields and incorrect canonical SHA-256 input — fixed in `src/backup/backup.go`.

## Pass 2: Code Quality
- [ ] Configuration migration: complete and verify the full legacy-key table and serialization path.

## Pass 3: Logic
- [x] SMTP auto-detection: detected runtime endpoint was persisted into operator config — fixed in `src/app/runtime.go`.
- [x] SMTP environment: init-only SMTP variables overrode configured values at every startup — fixed in `src/config/config.go`.
- [ ] Configuration secrets: finish canonical secret read/write fallback and verify key-by-key migration behavior.

## Pass 4: Documentation
- [ ] Canonical configuration paths: sync all docs after the configuration conversion is complete.

## Pass 5: Spec Compliance
- [ ] Canonical config layout: generated output, accepted sources, scheduler layout, direct writers, and all PART 5 legacy rows need a complete review.
- [ ] App areas still to inspect: authentication/authorization, persistence and migrations, scheduled tasks, backup/restore behavior, updater, privacy/consent, frontend/accessibility, Tor/I2P, service/container, CLI, and API/GraphQL/OpenAPI documentation.

## Pass 6: Code Flow Trace
- [ ] Trace configuration and secret data from file/environment through validation, persistence, and API/UI exposure after conversion.

## Completed
- Backup manifest now writes and verifies only the canonical `sha256` index digest.
- SMTP runtime auto-detection stays in memory and SMTP init-only variables seed only first-run configuration.
- Security-data storage is fixed to `{data_dir}/security`; the non-spec `data.security_dir` setting was removed.
