# Career Agent Setup & Upgrade Guide

`career-agent` runs locally for one applicant per isolated data root. It needs **no** separate inference API key, embedding engine, Ollama server, paid search key, mailbox, background dashboard, or sibling repository. Your current interactive coding agent handles research, judgment, and drafting; `career-agent` handles deterministic screening, state, validation, approvals, and bounded visible-browser prefill.

## Requirements

- Go `1.26+` (to build from source) or the prebuilt `career-agent` binary
- Optional: `pdftotext` (`poppler-utils`) for higher-fidelity PDF text extraction (falls back to pure-Go PDF extraction)
- Optional: Playwright Chromium for visible-browser prefill (`browser_mode: visible`); packet assembly still works with `browser_mode: disabled`

## Build & Verify Contract

```sh
go build -o career-agent ./cmd/career-agent
./career-agent interop
```

## First Run (Clean Single-Applicant Setup)

Data is stored outside the repository checkout by default at:
`$XDG_DATA_HOME/career-agent/applicants/<id>/` (or `~/.local/share/career-agent/applicants/<id>/`, overridable via `--data-root` or `CAREER_AGENT_DATA_ROOT`) with owner-only permissions (`0700` directories, `0600` files).

1. Create your applicant workspace from an ordinary PDF or plain-text résumé (no GitHub/portfolio required):
   ```sh
   career-agent init --applicant your-id --resume /path/to/resume.pdf --campaign default --json
   ```
2. Inspect the extracted facts, fill in campaign rules in the generated `config.yaml` (or start from `config.example.yaml`), and set `applicant.confirmed: true`. Explicitly distinguish unset fields from intentionally unrestricted choices (`no_minimum: true`, `regions_no_preference: true`, `employment.no_preference: true`).
3. Validate and inspect your masked configuration:
   ```sh
   career-agent config validate --applicant your-id --json
   career-agent config show --applicant your-id --json
   ```

## Batch Preparation, Review & Resume

```sh
# 1. Resume unfinished work first (resumed items count against batch_size)
career-agent status --applicant your-id --json
career-agent resume --applicant your-id --json

# 2. Discover public ATS boards or import postings manually
career-agent discover --applicant your-id --boards greenhouse:acme,lever:beta,ashby:gamma --json
career-agent import --applicant your-id --file postings.json --json

# 3. Hand bounded work items to your interactive agent
career-agent work next --applicant your-id --stage draft_answers --json
career-agent work submit --applicant your-id --item <id> --response response.json --json

# 4. Build and validate an application packet
career-agent packet build --applicant your-id --job <job_id> --fields fields.json --drafts drafts.json --json

# 5. Review the bound batch before transmitting personal data
career-agent approve batch --applicant your-id --jobs <job_id> --json
# Only after explicitly authorizing that exact batch:
career-agent approve batch --applicant your-id --jobs <job_id> --grant --json

# 6. Prefill in a visible browser (never submits) and record final outcome
career-agent prefill --applicant your-id --approval <approval_id> --job <job_id> --json
career-agent confirm --applicant your-id --job <job_id> --outcome CONFIRMED --note "<ref>" --json
```

## Multi-Applicant Isolation & Shared Computers

Each applicant gets a separate directory containing its own `config.yaml`, `applications.db`, `artifacts/`, `staging/`, `approvals/`, `browser-profile/`, `cache/`, `logs/`, `backups/`, `secrets.env`, and `session.lock`. Deduplication operates strictly within one applicant ID; mismatched IDs are rejected, and `session.lock` prevents parallel runs from mixing state. On shared computers, use **separate OS accounts** for OS-level isolation.

## Legacy Migration, Redacted Export & Deletion

```sh
# Preview legacy checkout files without modifying anything
career-agent migrate-legacy --from /path/to/old-checkout --applicant your-id --json
# Copy non-destructively after backing up target state (originals untouched)
career-agent migrate-legacy --from /path/to/old-checkout --applicant your-id --confirm --json

# Export PII-free funnel/config summary
career-agent export --applicant your-id --out summary-redacted.json --json

# Permanently remove one applicant's isolated data root
career-agent delete-applicant --applicant your-id --confirm --json
```

## Optional Integrations

The core workflow requires no external integrations. If `howlwriter`, `howlproof`, or `howlplane` are installed and explicitly opted in, they remain optional and degrade to `unavailable` when absent. `career-agent` never enables automatic submission, verification-code retrieval, or experimental auto-apply, even if legacy configuration flags are present.

## Short Daily Prompt

> "Resume my active campaign and prepare up to ten qualified applications. Use my verified evidence and strongest appropriate résumé. Continue past blockers. Show one batch for prefill approval, grouped exceptions, and any live forms ready for review. Never submit."
