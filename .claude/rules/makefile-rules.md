# Makefile Rules (PART 25)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never add Makefile targets beyond `build`, `test`, `release`, `docker`, `clean`, and `help`.
- Never use Makefile targets from CI/CD workflows; CI runs explicit commands.
- Never let local-only version metadata override an explicitly supplied version.

## CRITICAL - ALWAYS DO
- Keep build, test, and Docker compilation inside the specified containers.
- Put local build and release outputs under the project-scoped temporary root outside the checkout.
- Make `make test` follow PART 25's exact required phases and invoke the basic binary tier through `./tests/run_tests.sh`.
- Keep all ordinary Go builds and tests in Docker; use the specified project temp root and canonical Go caches.
- Keep local development and CI/CD responsibilities separate.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| May CI call `make test`? | No; workflow jobs run explicit commands | PART 25, PART 27 |
| What are the six targets? | `build`, `test`, `release`, `docker`, `clean`, `help` | PART 25 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Local target | A Makefile command for developer use, not invoked from CI/CD |

## QUICK REFERENCE
Preserve target names, container limits, project-scoped temporary output paths, and cleanup behavior. This summary was rechecked against the current spec on 2026-12-30.

---
For complete details, see AI.md PART 25.
