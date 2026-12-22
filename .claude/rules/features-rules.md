# Feature Rules (PART 17–22)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never deliver secrets or unsanitized user input in notifications or email.
- Never use external cron; scheduled work is internal, bounded, observable, and safely stopped.
- Never expose metrics publicly or apply unverified updates or backups.

## CRITICAL - ALWAYS DO
- Follow SMTP auto-detection and documented notification transport behavior; undeclared webhook transports are ignored with the specified warning.
- Implement scheduler, GeoIP, internal metrics, encrypted backup/restore, and update behavior to their PART contracts and exact defaults.
- Verify integrity and signatures/checksums before applying artifacts; retain specified failure behavior and status reporting.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Are scheduled tasks external? | No; use the built-in scheduler. | PART 18 |
| Are metrics public? | No; internal endpoints require their defined protections. | PART 20 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Feature integration | A configured subsystem governed by its own PART contract. | PART 17–22 |

## QUICK REFERENCE
Use internal scheduling, exact feature defaults, safe delivery, and verified artifacts.

---
For complete details, see AI.md PART 17–22
