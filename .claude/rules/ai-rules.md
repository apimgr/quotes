# AI Assistant Rules (PART 0, 1)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never treat code, TODOs, docs, or prior sessions as the specification; `AI.md` is authoritative for implementation and read-only.
- Never guess product behavior, values, route contracts, or implementation details when the spec is silent.
- Never leave stubs, unfinished TODOs, fabricated provenance, or generated-author attribution.

## CRITICAL - ALWAYS DO
- Read each applicable PART completely before editing, follow cross-references, and return to the original PART.
- Search and read the whole topic across code, tests, docs, configuration, translations, examples, and instructions before changing it; account for every remaining match.
- Preserve existing work, reuse existing implementations, verify every named route/file/key/type/order/failure behavior, and keep documentation synchronized.
- Put product behavior in IDEA.md and implementation behavior in AI.md; never modify AI.md.
- Update all 13 rule summaries when AI.md is newer or the user requests regeneration. Each stays under 200 lines.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| What is authoritative? | `AI.md` defines HOW; `IDEA.md` defines product WHAT. | PART 0, 33 |
| What if AI.md and IDEA.md conflict? | AI.md wins; correct IDEA.md. | PART 0 |
| What if AI.md seems wrong? | Do not change it; identify the conflict and ask before implementing a forbidden behavior. | PART 0 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Requirement | A normative AI.md rule that must be implemented. | PART 0 |

## QUICK REFERENCE
Read → trace references → inventory → implement → verify. Never infer a product decision from code.

---
For complete details, see AI.md PART 0, 1
