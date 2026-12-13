# Changelog

All notable changes to this project are documented here.

## [Unreleased]

## [0.5.7] - 2026-12-12

### Fixed

- Honor the requested live switch target, protect credits keyed by account ID, and use the correct key path on macOS.
- Keep Codex edits isolated, validate CLI arguments, and preserve model errors.
- Preserve `max` and `xhigh` reasoning efforts for Codex models in the gateway.

### Changed

- Default `quotaswitch codex exec` and the gateway to `gpt-6.3-astra` with high reasoning effort.

## [0.5.6] - 2026-12-09

### Added

- Local gateway `GET /v1/metrics` endpoint exposing strictly local-only per-route request counts, HTTP 429 totals, failure rates, p50/p95 latencies, routing breakdown, and threshold alerts.

### Fixed

- Detect running `agy` processes on macOS via `pgrep -x agy` in `quotaswitch status` instead of returning unknown on non-Linux hosts.
- Isolate `quotaswitch dash` CLI tests from live local gateway traffic via configurable `App.GatewayListenAddr`.

### Changed

- Pruned redundant prose across `AGENTS.md` and architecture docs (`docs/adr/`, `docs/harness.md`, `docs/internals.md`) to keep documentation concise and legal/harness hygiene green.

## [0.5.5] - 2026-12-07

### Added

- `quotaswitch codex credits --set`: support `--expires` (`YYYY-MM-DD` or RFC3339) and `--alias` flags for setting promotional credit expiry dates and renaming API-key account aliases.
- Added `TRADEMARKS.md`, `NOTICE`, CI legal/SPDX header verification (`npm run check:legal`), CodeRabbit config, and the `verify-quotaswitch` project verification skill.

## [0.5.4] - 2026-12-05

### Added

- Zero-latency background auto-update across CLI invocations and the new `quotaswitch update` subcommand (`--check`, `--yes`, `--json`) supporting npm, Homebrew, and Go installs.

### Fixed

- Hardened local gateway audit findings, modularized gateway packages, enforced file-permission harness invariants with Windows test guards, and adopted the canonical zero-`pull_request_target` CLA workflow.

## [0.5.3] - 2026-12-03

### Added

- Task-aware smart model router in the local `:18455` gateway: classifies primary vs. background/subagent/batch/cheap requests via `X-Quotaswitch-Tier`, `X-Quotaswitch-Task`, and `quotaswitch/{auto,primary,background}` model profiles, emitting `X-Quotaswitch-{Provider,Account,Account-ID,Auth,Tier,Model}` response headers and exposing live routing telemetry on `/v1/routing` and `/healthz`.
- Credit-expiry autopilot for background traffic: drains soonest-expiring promotional OpenAI API credits first (`gpt-5.4-mini`, round-robined within a 24h expiry bucket) and falls back to secondary Flash/mini OAuth seats before touching active primary Opus/Pro/Carbon seats, while keeping interactive primary requests on the highest-headroom primary OAuth seat.
- Rolling 24h credit burn rates, earliest-deadline-first (EDF) depletion/at-risk forecasts, and active routing tier status in `quotaswitch dash` (`--watch` and `--json`) and `quotaswitch codex summary`.

## [0.5.2] - 2026-12-01

### Added

- Native Codex pooling in the local gateway, automatic reset-credit redemption for expiring/exhausted weekly windows, and `gpt-6.2-astra` fast mode defaults for gateway and `codex exec`.
- GitHub Actions OIDC Trusted Publishing for npm releases.

### Fixed

- Hardened Antigravity and Codex gateway bridges: preserved tool property names (`default`, `examples`, etc.) and resolved local `$ref` pointers in `sanitizeVertexSchema`, failed closed on truncated or malformed Antigravity SSE streams, preserved >53-bit integer precision, forwarded `max_tokens`/`max_completion_tokens` with `finish_reason: "length"` mapping, bounded the `thoughtSignatures` LRU cache, avoided synthetic `call_1` collisions, and keyed live Antigravity project caches by credential fingerprint.
- Returned HTTP 429 `credit_balance_exhausted` instead of generic 503 `no_api_key_accounts` when every candidate OpenAI API key account is exhausted in the credit ledger.
- Fixed Codex rollout recovery scanning: preserved active turns across `user_message`, skipped >4 MiB lines without aborting scans, and moved the 5-session cap after receipt filtering.
- Hardened gateway authentication, SSE exhaustion detection, cancellation handling, prompt cache headers, single-flight OAuth refresh, pooled Codex rotation, and truncated OpenAI org cost pagination detection.
- Fixed CLI JSON help envelope and unknown-topic error handling.

## [0.5.1] - 2026-11-25

### Added

- `quotaswitch dash`: expiring API credit warning banner and row-level highlight for active grants with `<5` days remaining (bold yellow within 5 days, bold red within 24 hours, plus `!` markers in plain text).
- `quotaswitch ignite` and `quotaswitch codex warmup`: proactive 5-hour/weekly quota window warmup across Antigravity and Codex pools (`--provider=agy|codex|all`, `--dry-run`, `--force`, and `rotate --ignite`).
- `quotaswitch codex billing [--all] [--no-sync]`: inspect ChatGPT workspace billing currency, renewal/cancellation dates, seat capacity changes, and promotional discounts.
- Gateway catalog entries for Gemini 4 Carbon and Gemini 4 Hydrogen models.

### Fixed

- Filtered gateway pool models out of Antigravity Hub auto-continue model detection and preserved active Gemini model selections during rotation.
- Evicted stale cached access tokens and retried once on HTTP 401 when fetching Antigravity quota groups.
- Preserved ANSI escape sequences when truncating styled table cells.

## [0.5.0] - 2026-11-23

### Added

- `quotaswitch dash [--watch] [--json]`: one-screen ANSI tables for Antigravity accounts, Codex OAuth seat headroom, API credit grant expiries, and local gateway health; `--watch` repaints in place every live refresh interval.
- `quotaswitch codex summary [--no-usage]`: machine-readable OAuth seat headroom (`oauth.seats_with_headroom`, `headroom_seats`, `next_reset_at`) and earliest non-expired API credit grant expiry (`api_credits.earliest_expiry`).
- Unified OpenAI Codex provider support (`codex` subcommands, seat storage, quota rotation, API-key credit grant fallback/return-to-OAuth, and native scope-enforced `codex exec` worker).
- Local LLM gateway (`quotaswitch gateway`) with Antigravity-to-Codex auto-fallback, OAuth LLM prioritization, Platform passthrough, and credit ledger tracking.
- Batch OAuth onboarding (`add --batch`), model waterfall rotation, and Antigravity Hub auto-continue support.
- `ATTRIBUTION.md`, `THIRD_PARTY_NOTICES.md`, and `CLA.md` bundled alongside `LICENSE` (`AGPL-3.0-only`).

### Changed

- Renamed project and primary CLI binary from `agy-auth` to `quotaswitch` (keeping `agy-auth` as a compatibility alias).
- Relicensed repository and npm package to `AGPL-3.0-only` with Section 7 attribution terms (`ATTRIBUTION.md`).

### Fixed

- Stripped inherited `GIT_*` repository-override environment variables in harness/CLI git subprocesses and test helpers so running tests inside a git worktree (such as via `pre-commit`) cannot leak commits or config into the parent repository.

## [0.3.0] - 2026-10-25

### Added

- Antigravity Desktop app support: multi-account profile switching for Electron config (`~/.config/Antigravity/`), session snapshot/restore (`Cookies`, `Local Storage`, `app_storage.json`, `Preferences`), safe process termination, and background relaunch.
- `--target=all|cli|desktop` flag for `agy-auth switch`, `rotate`, and `add` to target the CLI credential, Desktop profile, or both (default `all`).
- `--relaunch` flag to gracefully terminate and restart Antigravity Desktop after account switching.
- `--close-desktop` flag to safely close Antigravity Desktop before switching without reopening.
- Standalone `agy-auth rotate` command: automatically query 5-hour quota across stored accounts, check active account exhaustion, and switch to the healthiest account with remaining quota.
- `--force` flag on `rotate` to rotate even when the current active account still has remaining quota.
- Shared `switchAccount` execution logic unifying CLI credential swapping and Desktop profile management across `switch` and `rotate`.
- Interactive account selection cursor prefix (`>`) and colored highlight styling.
- Bundled `assets/` in npm package distribution for self-contained documentation rendering.

### Changed

- Documentation and user guides updated for unified CLI + Desktop switching and the `rotate` command.

## [0.2.0] - 2026-10-23

### Added

- Cached npm update checks after human-readable account commands, with an interactive `Update now?` prompt, npm/standalone updater paths, `agy-auth version --check`, and `AGY_AUTH_NO_UPDATE_CHECK=1` opt-out.
- Repository harness with custom Go AST lints, secret scanning, credential/registry contract fixtures, doctor, git hooks, and `fast`/`full`/`ci` verification profiles.
- Documentation index, engineering guides, execution-plan scaffold, and ADR process.
- Timestamped backups for the live credential and registry, keeping the newest 5 of each with `0600`/`0700` permissions.
- AES-256-GCM encryption for account snapshots and active-credential backups, with legacy plaintext migration and a separate `encryption.key`.
- Registry schema version 2 with ordered migrations, `config.snapshot_encryption`, and rejection of newer schema versions.
- `agy-auth clean [--dry-run]` to prune managed backups and orphan snapshots.
- Per-file import/export reports with `imported`/`updated`/`skipped` outcomes and a summary.
- `agy-auth import --purge` to rebuild `registry.json` from stored snapshots, carrying aliases and active/previous where possible.
- Shared active-first/email ordering and `01`-style row numbers across list, pickers, numeric queries, and JSON list output.
- Width-aware tables that truncate account names and drop lower-priority columns; same-email accounts are grouped under a header with indented, numbered children.
- Live views for `list`, `switch`, and `remove`: 1 Hz repaint, configurable background refresh, viewport paging, status/action lines, switch-on-Enter, and checkbox removal.
- Live input now handles arrows/SS3/CSI-u, modified keys, lone-Esc timeout, and `0-9` row jump type-ahead; frames repaint incrementally and reflow on resize.
- Plan and shared 5-hour/weekly quota columns in `list` and the live views, backed by the Antigravity Code Assist quota API with a 60-second cache (or the live interval) and stale-value fallback.
- `list --no-usage` to skip quota lookups.
- `switch --live` auto-switch now prefers fresh named quota groups (Gemini, Claude/GPT, and tier-specific groups), falling back to the shared summary/model detail only when groups are unavailable; stale data is ignored.
- List rows now include a `GROUP` column naming the limiting quota group; window JSON values may include `group`.
- Account tables now show quota reset times instead of expiry/auth-method/last-used columns; `usage --all` separates account blocks with a blank line.
- The `switch` picker now uses the same quota-enriched table as `list`, including plan, group, and reset columns.
- List JSON rows now include `plan`, `usage`, and `usage_error`.
- `agy-auth usage [<query>]` for Antigravity quota groups: Gemini Models, Claude and GPT models, and tier-specific groups such as Ultra.
- `agy-auth usage --all` to compare the same group rows across every stored account.
- A cached full quota fetch for live views, sharing the configured live interval.
- `agy-auth config live [--interval <seconds>]` with a 5–3600 second live refresh cadence stored in `registry.json`; `import --purge` preserves it.

### Changed

- CI and release now run the canonical `harness verify --profile ci` gate.
- Commit messages use Conventional Commits and reject bot co-author trailers.
- CLI help is generated from a single command specification.
- Usage errors print `error:`, `Usage:`, and a `hint:` and exit `2`.
- `--json` responses are versioned envelopes with `schema_version`, `command`, and `data` or `error`; warnings stay on stderr.
- Operation errors use stable codes and hints; raw Go errors and internal paths are no longer shown.
- Ambiguous query errors include candidate accounts.
- `switch --json` and `remove --json` reject interactive selection without a query or selector.
- Query resolution now prefers row number, exact account ID, exact alias, exact email, ID prefix, then substring.
- Ambiguous switches open a candidate picker in a terminal; non-interactive and JSON calls return `ambiguous_query` with candidates.
- Added `switch -` to return to the previously active account; `registry.json` now records `previous`.
- Ambiguous `alias`, `remove`, and `export` selectors now use the same candidate picker as `switch`.
- `remove` resolves and deduplicates all selectors before deleting; snapshot deletion failures return `state_uncertain` without saving registry changes.
- Alias messages distinguish set, already set, updated, and cleared.
- Credential and registry writes are write-if-changed and re-harden permissions.
- Expired access tokens are refreshed in memory for quota lookups through the discovered Antigravity OAuth client; snapshots are not rewritten.
- The live refresh interval and live usage-cache TTL are configurable instead of fixed at 60 seconds.
- `login --via-agy` now runs in an isolated temporary home and imports the credential only after successful sign-in; cancel/failure leaves the active account untouched.

## [0.1.0] - 2026-10-20

### Added

- Multi-account snapshots for Antigravity CLI (`agy`).
- `list`, `add`, `login`, `switch`, `remove`, `alias`, `current`, `status`, `import`, `export`, `path`.
- Interactive account picker and row/alias/email/ID queries.
- Google OAuth PKCE login with runtime discovery of the Antigravity client from the installed `agy` binary; `--via-agy` fallback.
- Keyring + file-mirror storage with atomic `0600` writes.
- JSON output for machine-readable commands.
- npm distribution with prebuilt Linux, macOS, and Windows binaries for x64 and arm64.
- GitHub Actions CI and release workflows.

[0.3.0]: https://github.com/fikrilal/agy-auth/releases/tag/v0.3.0
[0.2.0]: https://github.com/fikrilal/agy-auth/releases/tag/v0.2.0
[0.1.0]: https://github.com/fikrilal/agy-auth/releases/tag/v0.1.0
