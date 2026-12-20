# Quotes AI Alignment Work

## Remaining AI Alignment Work

- [ ] Implement Part 5's configuration file model: load `server.yml`, ordered `server.d/` drop-ins, and `secrets.yml`; migrate `yaml.d/` only by directory rename; remove automatic area splitting and keep operator settings in their source file; align the flat key layout and `docs/configuration.md`.
- [ ] Resolve the full test gate's remaining AI.md route inventory failures: `POST /server/announcements/dismiss`, `GET /api/{api_version}/homepage`, and the token preference `PATCH`, `POST .../rotate`, `POST .../reveal`, and `DELETE` routes. These are specified outside Parts 0–6.
- [ ] Refresh the 13 `.claude/rules/*.md` files because they predate `AI.md`; Part 0's regeneration requirement references specification sections beyond Part 6, so read those sections before updating the rules.
