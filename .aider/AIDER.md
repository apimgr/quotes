# Aider project memory

`AI.md` is the read-only source of implementation requirements. Read its applicable PART before changing code, pages, workflows, configuration, or documentation. `IDEA.md` defines product behavior and project variables but does not override `AI.md`.

Keep the quote corpus project-owned and public-domain as specified in `IDEA.md`; do not import third-party corpora or invent provenance. Keep the API public and read-only, and keep server-rendered pages functional without JavaScript. Do not add accounts, community submissions, stubs, or unfinished TODOs.

Before editing, read the existing file, matching `.claude/rules/*.md`, and relevant project TODO instructions. Preserve user changes and search for reusable implementations. After changes, synchronize affected browser, API, CLI, and documentation behavior. Run the required project checks through the documented Docker or Incus workflows; never build, test, or run Go binaries directly on the host. Follow the required commit workflow and document all changed files in `.git/COMMIT_MESS`.
