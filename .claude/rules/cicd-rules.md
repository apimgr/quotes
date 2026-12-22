# CI/CD Rules (PART 27)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never call Makefile targets from CI workflows.
- Never expose secrets in workflow output or grant broader permissions than a job needs.
- Never use floating third-party action references where immutable SHA pins are required.

## CRITICAL - ALWAYS DO
- Keep required provider workflows aligned for build, tests, lint, security, release, and artifact integrity.
- Use least privilege, pinned actions, exact toolchain and eight-platform build matrix requirements.
- Validate workflows and verify release checksums/signatures; after pushing, inspect CI and resolve failures.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| How does CI build/test? | Explicit provider commands, never Makefile targets. | PART 27 |
| How are actions referenced? | Immutable full commit SHAs with required update annotations. | PART 27 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Workflow gate | A required check that must pass before release or merge. | PART 27 |

## QUICK REFERENCE
Use least privilege, SHA-pinned actions, provider parity, explicit commands, and verified artifacts.

---
For complete details, see AI.md PART 27
