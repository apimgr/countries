# AI Rules (PART 0, 1, 33)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never guess, skip reading, or claim completion without completing the applicable verification.
- Never modify `AI.md`; it is the authoritative, read-only specification.
- Never add features outside the specification or leave placeholders in user-facing pages.
- Never let code, existing docs, audit reports, or TODO files override `AI.md`.

## CRITICAL - ALWAYS DO
- Read the relevant `AI.md` PART and the current file before changing it.
- Keep `README.md`, `docs/`, REST, GraphQL, OpenAPI, and server pages in sync.
- Preserve user changes and report actual validation results.
- Search and read every project reference to a changed topic before editing, then search again and account for remaining matches.
- Track unfinished project implementation work only in `TODO.AI.md`; use `AUDIT.AI.md` only for an explicit audit with more than five findings, and delete it when all findings are resolved.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| What defines implementation behavior? | `AI.md`; project-specific values come from `IDEA.md` where requested | PART 0, PART 1 |
| What if a requirement is unclear? | Read the relevant section; ask rather than guess | PART 0 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Authoritative spec | The project's read-only `AI.md` |

## IDEA.md REFERENCE
`IDEA.md` provides project values and business logic where AI.md requests them. It does not override AI.md implementation requirements.

## QUICK REFERENCE
Do not claim done until requirements are implemented and applicable checks pass. Keep each rule file at 200 lines or fewer; regenerate all rule files when AI.md is newer. This summary was rechecked against the current spec on 2026-12-30.

---
For complete details, see AI.md PART 0, PART 1, and PART 33.
