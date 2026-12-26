
# Remaining AI.md compliance work

- [ ] Audit remaining authentication, authorization, CSRF, rate limits, persistence, and database migrations against the relevant AI.md parts.
- [ ] Recheck scheduler and IP block slice after primary review; required tasks, flood detection, temporary blocks, permanent CIDR blocks, and allowlist release have implementations and regression tests.
- [ ] Audit scheduler, remaining backup/restore behavior, updater, Tor/I2P, service/container behavior, and CLI against the relevant AI.md parts.
- [ ] Audit frontend accessibility, API/GraphQL/OpenAPI contracts, and localization against the relevant AI.md parts.
- [ ] Finish PART10 remote database validation: the integration harness covers PostgreSQL, MySQL/MariaDB, and MSSQL schema, CRUD, restore seeding, and outage journal/replay; an explicit-endpoint libSQL integration path now covers the same contract. PostgreSQL/MySQL/MSSQL TLS mapping and validation have unit coverage; the integration harness exercises MySQL TLS only. Run the cross-driver container gate, including libSQL when a test endpoint is supplied.
- [ ] Complete PART22 staged self-update trust and rollback lifecycle: no-follow/owner validation, protected copy, pending/attempt/readiness state, 60-second watchdog, and platform-specific finalize/rollback.
- [ ] Trace configuration and secret flows through validation, storage, and responses; remove AUDIT.AI.md when all audit issues are resolved.
