
# Remaining AI.md compliance work

- [x] Audited authentication, authorization, CSRF, rate limits, persistence, and database migrations against the relevant AI.md parts; no further high-confidence mismatch remains.
- [x] Rechecked scheduler and IP block behavior: required tasks, flood detection, temporary blocks, permanent CIDR blocks, and allowlist release have implementations and regression tests.
- [x] Audited scheduler, backup/restore, updater, Tor/I2P, service/container behavior, and CLI against the relevant AI.md parts; no further high-confidence mismatch remains.
- [x] API localization: OpenAPI endpoint summaries/descriptions and GraphQL type/field descriptions are localized across all shipped locales and covered by localization tests.
- [x] PART10 remote database validation: `tests/database-integration-test.sh` passed for PostgreSQL, MySQL, MariaDB, and SQL Server, covering schema, CRUD, restore seeding, outage journaling, and replay. The optional libSQL path requires `COUNTRIES_LIBSQL_TEST_URL` and `COUNTRIES_LIBSQL_TEST_TOKEN`; neither is configured in this environment, so that conditional integration run was unavailable. PostgreSQL/MySQL/MSSQL TLS mapping and validation have unit coverage; the integration harness exercises MySQL TLS.
- [ ] Complete PART22 staged self-update trust and rollback lifecycle: no-follow/owner validation, protected copy, pending/attempt/readiness state, 60-second watchdog, and platform-specific finalize/rollback.
- [x] Traced configuration and secret flows through validation, storage, config display, and API/UI responses; config redaction and canonical backup-key findings are fixed.
