# Makefile Rules (PART 25)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never call Makefile targets from CI/CD workflows.
- Never build Go binaries with a host toolchain.
- Never leave generated build or test output in source-controlled directories.

## CRITICAL - ALWAYS DO
- Keep Makefile targets for local development, tests, debug/release builds, and cleanup only.
- Run Go project toolchains through the documented Docker targets and keep output in the project-scoped OS temp directory.
- Make clean operations target only known project artifacts.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Should CI call `make test`? | No; CI runs explicit provider steps. | PART 25, 27 |
| Where does temporary output belong? | A project-scoped OS temp directory. | PART 25 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Local target | A developer-facing Makefile command, not a CI abstraction. | PART 25 |

## QUICK REFERENCE
Docker-backed local targets, explicit CI commands, scoped output, and safe cleanup.

---
For complete details, see AI.md PART 25
