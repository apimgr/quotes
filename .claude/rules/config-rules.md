# Configuration Rules (PART 5, 6, 12)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never expose secrets through configuration output, diagnostics, logs, or examples.
- Never invent configuration keys or precedence; use the exact documented names and file-only reload model.
- Never let debug mode bypass operator authentication or mount debug routes in another mode.

## CRITICAL - ALWAYS DO
- Apply CLI > environment > file > defaults where the setting permits those sources; `server.yml`, `server.d/`, and `secrets.yml` remain the operator configuration surfaces.
- Use shared boolean parsing: configuration input defaults safely with one warning; request input is validated and errors.
- Keep paths, privileged ports, escalation, runtime modes, allowlists, blocklists, and route mount conditions aligned with their documented behavior.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| What happens to invalid configuration booleans? | Warn once and use the configured default. | PART 5 |
| Does debug mode bypass debug authentication? | No; debug endpoints require the operator token. | PART 6 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Configuration input | A documented environment, file, or startup value. | PART 5 |
| Request input | User-provided API, form, or JSON value. | PART 5 |

## QUICK REFERENCE
Use documented keys, precedence, safe defaults, hot reload, and secret redaction.

---
For complete details, see AI.md PART 5, 6, 12
