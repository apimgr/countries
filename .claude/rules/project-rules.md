# Project Rules (PART 2, 3, 4)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never hardcode project identity when it can be resolved from the canonical `IDEA.md` variables.
- Never omit dependency license attribution; do not add a dependency with a prohibited license.
- Never put runtime data, build output, test artifacts, or reports in the repository tree.

## CRITICAL - ALWAYS DO
- Use the MIT license in root `LICENSE.md`; attribute third-party dependencies there.
- Follow the required project layout and OS-specific configuration, data, and log paths.
- Resolve project name and organization from `IDEA.md`, then remote, then path. Keep `internal_name` and `internal_org` stable after first setup except for an explicit coordinated rename or fork reset.
- Keep `site.txt` absent unless the user supplies an official hosted site; never invent public-site metadata.
- Keep team AI configuration committed and personal/runtime state out of version control.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| Where is project license information? | Root `LICENSE.md`, with required third-party attribution | PART 2 |
| Where do runtime artifacts go? | Project-scoped OS temporary directories | PART 3, PART 4 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Project identity | Names and organization resolved using the documented source order |

## QUICK REFERENCE
Check root inventory, naming, ownership, and platform paths against the spec before adding files. This summary was rechecked against the current spec on 2026-12-29.

---
For complete details, see AI.md PART 2, PART 3, and PART 4.
