# Testing Rules (PART 28, 29, 30)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never treat a successful build as proof that behavior is complete.
- Never place coverage or test artifacts in the repository.
- Never claim binary, browser, accessibility, localization, documentation, or provider checks that were not run.

## CRITICAL - ALWAYS DO
- Keep unit tests with source and integration scripts under `tests/`; test APIs, pages, errors, edge cases, and security behavior.
- Use the Docker-only basic test tier and the specified test/lint gates; coverage data uses `-test.gocoverdir` and `go tool covdata textfmt`, never `-coverprofile`.
- Keep docs buildable and strict; preserve translation parity across both binaries and test language fallback and accessibility.
- Distinguish automatic Phase 1 toolchain tests from manually requested Phase 2 binary validation scripts.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Does build success establish completion? | No; specified behavior must be implemented and verified. | PART 28 |
| How is coverage collected? | `-test.gocoverdir` followed by `go tool covdata textfmt`. | PART 28 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Phase 1 | Automatic toolchain test gate. | PART 28 |
| Phase 2 | Manually initiated binary validation. | PART 28 |

## QUICK REFERENCE
Test behavior, isolate output, verify docs and translations, and report actual commands and results.

---
For complete details, see AI.md PART 28, 29, 30
