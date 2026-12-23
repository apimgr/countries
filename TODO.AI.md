
# Remaining AI.md compliance work

- [ ] Complete PART 5 canonical config migration and secret read/write handling; cover every legacy-key row, layer precedence, direct writer, .bak behavior, and source-file precedence.
- [ ] Verify canonical configuration documentation against the completed PART 5 implementation.
- [ ] Audit remaining authentication, authorization, CSRF, rate limits, persistence, and database migrations against the relevant AI.md parts.
- [ ] Recheck scheduler and IP block slice after primary review; required tasks, flood detection, temporary blocks, permanent CIDR blocks, and allowlist release have implementations and regression tests.
- [ ] Audit scheduler, remaining backup/restore behavior, updater, Tor/I2P, service/container behavior, and CLI against the relevant AI.md parts.
- [ ] Audit frontend accessibility, API/GraphQL/OpenAPI contracts, and localization against the relevant AI.md parts.
- [ ] Finish PART10 remote database support: PostgreSQL, MySQL/MariaDB, MSSQL, dialect-aware schema/migrations and encrypted mirror are in progress; durable outage write journaling/replay, full cross-driver validation, migration degradation behavior, and TLS edge cases remain.
- [ ] Complete PART22 staged self-update trust and rollback lifecycle: no-follow/owner validation, protected copy, pending/attempt/readiness state, 60-second watchdog, and platform-specific finalize/rollback.
- [ ] Trace configuration and secret flows through validation, storage, and responses; remove AUDIT.AI.md when all audit issues are resolved.
