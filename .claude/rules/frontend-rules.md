# Frontend Rules (PART 16)

⚠️ **These rules are NON-NEGOTIABLE. Violations are bugs.** ⚠️

## CRITICAL - NEVER DO
- Never create independent page shells or duplicate shared layout markup.
- Never put business logic in templates or render configured Markdown as trusted HTML.
- Never make core page behavior depend on JavaScript or add JS for an HTML/CSS-native capability.

## CRITICAL - ALWAYS DO
- Use the shared public layout and partials, registered route templates, accessible semantic markup, and shared design tokens.
- Keep pages server-rendered, localized, mobile-first, usable without JavaScript, and aligned with their paired APIs.
- Render Markdown with Goldmark and bluemonday; raw HTML stays disabled.
- Follow the homepage data contract and markup, page registries, URL normalization, CSRF, theme, SEO, and accessibility requirements.

## KEY DECISIONS (pre-answered)
| Question | Answer | Spec Reference |
|---|---|---|
| Where does page structure live? | Shared layouts and partials; page templates contain route content. | PART 16 |
| Is raw HTML allowed in configured Markdown? | No. | PART 16 |

## TERMINOLOGY
| Term | Meaning |
|---|---|
| Page template | Route-specific content rendered inside the shared shell. | PART 16 |

## QUICK REFERENCE
Use the shared shell, safe Markdown pipeline, catalog components, and accessible no-JS behavior.

---
For complete details, see AI.md PART 16
