# API Rules (PART 13, 14, 15)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never add an unversioned API route outside the exhaustive exceptions in PART 14.
- Never duplicate route metadata or expose internal, service-authenticated, or private routes in public discovery.
- Never retain legacy project endpoints or let TLS errors and invalid request values succeed.

## CRITICAL - ALWAYS DO
- Define routes once in the central registry; derive OpenAPI, llms.txt, GraphQL, and text output from route metadata.
- Keep route methods, auth, request/response models, status, cache, API versions, and page/API pairs consistent with AI.md and IDEA.md.
- Support HEAD for every GET without a body or state change; keep aliases on the same handler with parity tests.
- Follow the prescribed TLS, certificate, health, and version contracts.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Where does route metadata come from? | One shared `Route` registry entry. | PART 14 |
| What does health report? | The specified health contract, including checks and status. | PART 13 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Internal route | A mounted route excluded from public discovery surfaces. | PART 14 |

## QUICK REFERENCE
Register once; derive public descriptions; verify route inventory, OpenAPI, GraphQL, auth, and TLS contracts.

---
For complete details, see AI.md PART 13, 14, 15
