# Service Rules (PART 23, 24)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never prompt for privilege escalation when the user cannot actually escalate.
- Never run service installation or host-mutating operations outside the specified privilege-escalation policy.
- Never assume only systemd is available.

## CRITICAL - ALWAYS DO
- Detect escalation capability before prompting; use a user service when system escalation is unavailable and supported.
- Support systemd, OpenRC, runit, s6, SysVinit, launchd, rc.d, and Windows Service as specified.
- Follow the documented service account, privilege-drop, init detection, and lifecycle behavior; OpenRC and SysV use the supervisor PID path distinct from the server PID file.
- For runit, use the active `runsvdir` scan directory (documented fallbacks only) and wait up to 10 seconds for `supervise/ok` after linking.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| Should the program always ask for sudo? | No; ask only when escalation is possible and needed | PART 23 |
| Is service support systemd-only? | No; implement every manager required by PART 24 | PART 24 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Privilege escalation | A documented request to perform an operation requiring elevated permissions |

## QUICK REFERENCE
Test install, start, stop, restart, enablement, and persistence under the required init systems. This summary was rechecked against the current spec on 2026-12-30.

---
For complete details, see AI.md PART 23 and PART 24.
