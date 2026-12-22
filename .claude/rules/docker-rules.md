# Docker Rules (PART 26)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never run containers privileged or expose unnecessary ports, mounts, or capabilities.
- Never bake credentials or mutable runtime data into an image.
- Never copy or symlink project binaries into images; build inside the prescribed image stages.

## CRITICAL - ALWAYS DO
- Use `docker/Dockerfile` and `docker/Dockerfile.dev`, specified base images, build/runtime separation, non-root behavior, and health checks.
- Keep image entrypoints and compose services aligned with server CLI and configuration.
- Use explicit persistent volumes and preserve documented safe defaults.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Are credentials part of the image? | No. | PART 26 |
| Where does persistent application state live? | In explicitly configured volumes. | PART 26 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Runtime volume | A mounted location for mutable application state. | PART 26 |

## QUICK REFERENCE
Use prescribed Dockerfiles, least privilege, explicit persistence, and no embedded secrets.

---
For complete details, see AI.md PART 26
