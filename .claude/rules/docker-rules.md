# Docker Rules (PART 26)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never place Dockerfiles or Compose files at the project root.
- Never use a single-stage build or depend on a prebuilt host binary.
- Never leave containers or other task-created runtime artifacts behind.

## CRITICAL - ALWAYS DO
- Keep Docker files under `docker/` and build-time overlay files under `docker/rootfs/`.
- Use a multi-stage build and the required `entrypoint.sh` for container startup.
- Upgrade Alpine packages in every runtime stage before package installation, and pass a fresh `BUILD_EPOCH` so the upgrade layer cannot reuse stale cache.
- Use required project-prefixed names, resource bounds, health behavior, startup defaults, and cleanup. Runtime data must remain in declared mounts, not the image or checkout.

## KEY DECISIONS
| Question | Answer | Spec Reference |
|----------|--------|----------------|
| Where do Dockerfiles live? | `docker/` | PART 26 |
| How does a container start? | Through `entrypoint.sh` | PART 26 |

## TERMINOLOGY
| Term | Meaning |
|------|---------|
| Build-time overlay | Files under `docker/rootfs/` copied into the image during its build |

## QUICK REFERENCE
Keep the shipped image, local integration image, runtime filesystem, and health checks aligned with PART 26. Upgrade Alpine packages before installation with a fresh build epoch. This summary was rechecked against the current spec on 2026-12-30.

---
For complete details, see AI.md PART 26.
