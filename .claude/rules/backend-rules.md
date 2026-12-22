# Backend Rules (PART 9, 10, 11, 31)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never leak internal errors, credentials, personal data, or cryptographic material.
- Never use unbounded request bodies, unsafe SQL construction, or unvalidated external input.
- Never enable I2P outside an application container by default; never disable required Tor behavior or bypass its documented controls.

## CRITICAL - ALWAYS DO
- Return the required status, response envelope, cache behavior, and safe client-facing error.
- Use parameterized queries, transactions, idempotent startup schema setup, and the specified connection limits.
- Apply security headers, structured logging, secret redaction, audit events, rate limits, and credential protections.
- Apply GeoIP as a risk signal under its specified privacy and failure rules; expose internal metrics only through their configured protections.
- Follow PART 31: Tor is enabled by default and requires the Tor binary; I2P defaults off outside an application container.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| May internal errors reach clients? | No; log safely and return a sanitized response. | PART 9, 11 |
| Are Tor and I2P defaults the same? | No; follow each service's separate defaults and controls. | PART 31 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Secret | A credential or key that must be redacted from output. | PART 11 |

## QUICK REFERENCE
Validate inputs, persist safely, sanitize errors and logs, and follow each integration's own defaults.

---
For complete details, see AI.md PART 9, 10, 11, 31
