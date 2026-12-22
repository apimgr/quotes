# Project Rules (PART 2, 3, 4)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never include third-party data or assets without verified redistribution rights and required attribution.
- Never commit runtime data, generated output, secrets, caches, or host-specific workarounds.
- Never create root `pkg/`, `internal/`, or `cmd/`; Go application source belongs under the prescribed `src/` layout.

## CRITICAL - ALWAYS DO
- Preserve the project license and provenance for all bundled quote content.
- Use the required source tree, package purpose, and platform-aware OS paths under stable `{internal_org}/{internal_name}` identifiers.
- Keep documentation in `docs/` to ReadTheDocs content and keep project-specific product rules in IDEA.md.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| May bundled material have unknown rights? | No; verify ownership and redistribution terms first. | PART 2 |
| Where do runtime files belong? | In OS-appropriate application directories, not the repository. | PART 4 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Project file | Source-controlled code, configuration, or documentation. | PART 3 |
| Runtime data | Mutable data created or consumed while the application runs. | PART 4 |

## QUICK REFERENCE
Keep layout exact, data original and attributable, and runtime paths platform-specific.

---
For complete details, see AI.md PART 2, 3, 4
