# Service Rules (PART 23, 24)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never escalate privileges for ordinary requests or beyond one narrowly authorized operation.
- Never claim support for a service manager or platform without implementing the specified behavior.
- Never leave service state ambiguous after install, upgrade, or removal.

## CRITICAL - ALWAYS DO
- Validate privileged operations, minimize their scope, and report failures accurately.
- Implement specified service lifecycle behavior and supported managers exactly as defined.
- Keep service operations safe and idempotent where the PART requires it.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| May the app elevate arbitrary commands? | No; only the narrowly defined service operations. | PART 23 |
| Which managers are supported? | Only the explicitly listed managers. | PART 24 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Privileged operation | A narrowly scoped action requiring elevated OS permissions. | PART 23 |

## QUICK REFERENCE
Minimize privilege, implement the specified lifecycle, and verify service outcomes.

---
For complete details, see AI.md PART 23, 24
