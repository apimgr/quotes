# Binary Rules (PART 7, 8, 32)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never build or run Go project binaries directly on the host.
- Never omit `{project_name}-cli` or skip an OS/architecture in the required eight-platform matrix.
- Never print credentials, uncontrolled diagnostics, or inconsistent machine output.

## CRITICAL - ALWAYS DO
- Build static Go binaries with CGO disabled and the prescribed naming, linker, version, and strip settings.
- Keep server and client CLI flags, help, completions, translations, color behavior, and output modes synchronized.
- Follow PART 32 for the required companion client, first-run behavior, context detection, and token presentation.
- Build and validate in the Docker-backed toolchain or the explicitly required isolated environment.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Where are Go binaries built? | In the Docker-backed toolchain. | PART 7, 25 |
| Which client ships? | `{project_name}-cli`, with the specified CLI/TUI/GUI behavior. | PART 32 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Server binary | `{project_name}`, the service. | PART 7, 8 |
| Client binary | `{project_name}-cli`, the companion client. | PART 32 |

## QUICK REFERENCE
Use the prescribed binary names, eight-platform matrix, flags, output modes, and isolated build targets.

---
For complete details, see AI.md PART 7, 8, 32
