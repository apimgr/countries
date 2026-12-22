
# Remaining AI.md compliance work

- [ ] Complete PART 5 canonical config migration and secret read/write handling; cover every legacy-key row, layer precedence, and direct writer.
- [ ] Sync configuration documentation with the canonical layout after migration is complete.
- [ ] Audit authentication, authorization, CSRF, rate limits, persistence, and database migrations against the relevant AI.md parts.
- [ ] Audit scheduler, backup/restore, updater, privacy/consent, Tor/I2P, service/container behavior, and CLI against the relevant AI.md parts.
- [ ] Audit frontend accessibility, API/GraphQL/OpenAPI contracts, and localization against the relevant AI.md parts.
- [ ] Trace configuration and secret flows through validation, storage, and responses; remove AUDIT.AI.md when all audit issues are resolved.
