# Configuration Rules (PART 5, 6, 12)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never use inline comments in YAML; comments go above the setting.
- Never use `SafePath` for resource filenames or `SafeResourcePath` for configured identifiers; they enforce different contracts.
- Never accept unvalidated paths or identifiers derived from input.
- Never let invalid configuration crash startup or disable security checks.

## CRITICAL - ALWAYS DO
- Keep `server.yml` canonical; follow PART 5's file ownership, precedence, `server.d/`, and `secrets.yml` rules.
- Normalize and validate paths before use, including containment checks for user-supplied paths.
- Preserve middleware ordering and the original TCP peer when resolving trusted proxy addresses.
- Preserve config source and hot-reload boundaries; invalid settings warn and use the setting's documented default.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| What is the main config filename? | `server.yml` | PART 5 |
| What happens to invalid config values? | Warn and replace with the specified default | PART 12 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Safe path | A validated path that stays within its configured bounds |

## QUICK REFERENCE
Read the setting's schema, defaults, file-only/hot-reload behavior, and validation contract before editing configuration. This summary was rechecked against the current spec on 2026-12-29.

---
For complete details, see AI.md PART 5, PART 6, and PART 12.
