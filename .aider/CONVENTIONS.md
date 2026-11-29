# Aider project conventions

`AI.md` is authoritative and read-only. `IDEA.md` defines product behavior without overriding it. Read the applicable PART and existing source before changing anything; read the matching `.claude/rules/*.md` and project TODO instructions. Never guess where the spec is silent. Preserve existing worktree edits, search for reusable code, and do not leave stubs, unfinished TODOs, or commented-out code.

## AI Behavior (PART 0, 1)

- Implement the complete applicable specification and preserve user work.
- Do not claim tests, builds, lint, or CI checks that were not run.
- Keep secrets out of source, logs, and commits.

## Project Structure (PART 2, 3, 4)

- Follow the project layout, license, attribution, and operating-system path rules in `AI.md`.
- Keep source and documentation inside this repository; use project-scoped temporary storage for execution artifacts.

## Configuration (PART 5, 6, 12)

- Preserve the documented configuration schema and defaults. Update examples and operator documentation with configuration changes.

## Binary Requirements (PART 7, 8, 32)

- Preserve the eight-platform static Go build matrix, CLI exit codes, output streams, and update behavior required by `AI.md`.
- Run Go validation only through Docker-backed Makefile targets or specified Docker/Incus scripts.

## Backend (PART 9, 10, 11, 31)

- Keep the public API read-only and follow the specified database, security, logging, Tor, and I2P behavior.
- Parameterize SQL values; never treat keyword scanning as SQL injection protection.

## API (PART 13, 14, 15)

- Keep API versioning, health checks, response schemas, TLS, and public documentation synchronized.

## Frontend (PART 16)

- Server-render every page so core behavior works without JavaScript. Follow accessibility, localization, theme, and responsive-layout requirements.

## Features (PART 17–22)

- Implement configured email, scheduling, GeoIP, metrics, backup, and update behavior fully, including failure paths.

## Services (PART 23, 24)

- Follow the documented privilege, service lifecycle, and platform-specific behavior.

## Makefile (PART 25)

- Makefile targets are for local development; CI workflows use explicit commands.

## Docker (PART 26)

- Follow the specified Docker build, image, entrypoint, health-check, and runtime rules.

## CI/CD (PART 27)

- Keep supported provider workflows aligned, secure, and compliant with current `AI.md`; never use Makefile targets in CI.

## Testing and Documentation (PART 28, 29, 30)

- Update tests and all affected server pages and documentation with behavior changes. Run required tests and linters using the project wrappers and prescribed container workflows.

## Quote content

- Use only original, project-owned content under the public-domain dedication in `IDEA.md`. Keep all records' provenance consistent; do not import third-party quote collections or claim unsupported attribution.
