# Backend Rules (PART 9, 10, 11, 31)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never expose secrets, credentials, private paths, stack traces, or internal diagnostics on public surfaces.
- Never make schema changes destructive, non-idempotent, or dependent on an operator command.
- Never use GeoIP as the sole access-control signal.
- Never silently weaken authentication or security behavior in debug mode.

## CRITICAL - ALWAYS DO
- Return the canonical error contract and log actionable internal context without exposing it to clients.
- Run database startup changes in order: create tables, add allowed post-reset-cutoff columns, then create indexes, views, and triggers. Keep each phase idempotent and automatic at startup; do not add conversion, rename, or backfill migrations.
- Keep public output limited to public-safe data; health checks read cached results and never trigger probes or network work.
- Leave Go TLS hybrid `X25519MLKEM768` enabled by default on listeners and outbound clients; never set `CurvePreferences` or `GODEBUG=tlsmlkem=0`.
- Implement app-scoped Tor support with its own process; include I2P in code, image, and tests with its distinct runtime defaults.
- Keep resource paths normalized and checked against their base directory. This project enables the destructive install reset through `SPEC.md`; it deletes application data below the cutoff and requires operator setup again.
- Run database compatibility checks only against disposable local databases in isolated test environments; never require or handle user, production, project, or managed-service credentials.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| Can debug mode bypass auth? | No; all security checks remain enforced | PART 6, PART 11 |
| Can GeoIP grant access? | No; it is a deny-only risk signal | PART 19 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Public-safe data | Information explicitly allowed on unauthenticated surfaces |

## QUICK REFERENCE
Treat logs, errors, caches, configuration resets, and overlay-network data as security-sensitive. This summary was rechecked against the current spec on 2026-12-31.

---
For complete details, see AI.md PART 9, PART 10, PART 11, and PART 31.
