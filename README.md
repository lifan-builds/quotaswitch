# quotaswitch

[![Go 1.24+](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![Website](https://img.shields.io/badge/website-clifan.com%2Fquotaswitch-0b1220?color=f59e0b)](https://clifan.com/quotaswitch/)
[![CI](https://github.com/lifan-builds/quotaswitch/actions/workflows/ci.yml/badge.svg)](https://github.com/lifan-builds/quotaswitch/actions/workflows/ci.yml)
[![license](https://img.shields.io/github/license/lifan-builds/quotaswitch)](LICENSE)

`quotaswitch` is a unified multi-account switcher, 30s background quota auto-rotator, and local OpenAI-compatible gateway (`127.0.0.1:18455/v1`) for **[Google Antigravity](https://antigravity.google/docs/cli/overview) (`agy`)** and **OpenAI Codex (`codex`)**. Keep personal, work, and multi-workspace accounts side by side, drain expiring API credit grants first, monitor 5-hour and weekly rate limits across both ecosystems, rotate automatically before/upon quota exhaustion, and auto-continue interrupted agent sessions.

- **Website & Interactive Gateway Stage:** [https://clifan.com/quotaswitch/](https://clifan.com/quotaswitch/)
- **Workflow Note (Gemini 4 Neon + GPT Quota Routing):** [https://clifan.com/journal/#codex-quota-worker](https://clifan.com/journal/#codex-quota-worker)

![Interactive Account Switcher](assets/demo-switch.png)

## Highlights

- **Scope-Enforced Codex Execution Worker (`quotaswitch codex exec`):** Keep your main orchestrator (e.g. Gemini 4 / Antigravity) on architecture, design, open-ended coding, and diff review while offloading observation and execution work (CLI/ops/logs/build-test loops or strictly file-allowlisted edits) onto your ChatGPT/Codex subscription seats. Both read-only tasks and `--allow <files>` bounded edits default to `gpt-6.3-astra` with high reasoning and fast mode enabled (`service_tier="fast"`, falling back to `gpt-5.4` on API keys). Read-only runs use the read-only sandbox. In Git repositories, bounded edits run in a temporary checkout that includes local changes. Only allowed changes are applied back, and conflicting patches fail without overwriting concurrent work. Quota errors (`usage_limit_exceeded` / `out of credits`) automatically redeem soonest-expiring rate-limit reset credits in place or rotate across healthy seats (prioritizing soonest-expiring reset seats) and retry.
- **Unified Antigravity + OpenAI Codex Support (`--provider=agy|codex|all`):** Manage both Google Antigravity (`Keychain` + `~/.gemini/antigravity-cli/antigravity-oauth-token`) and OpenAI Codex (`codex/accounts.json` in the Quotaswitch config home + `~/.codex/auth.json`) from a single binary and a single background LaunchAgent. Existing Codex Switcher stores remain supported.
- **OpenAI Codex Account Management (`quotaswitch codex ...`):** PKCE S256 login (`quotaswitch codex login`), live credential ingest (`quotaswitch codex add`), safe single-use refresh-token sync (`SyncActiveFromLiveAuth`), ChatGPT `wham/usage` 5-hour/weekly quota + **`wham/rate-limit-reset-credits` manual/auto reset redemption (`RESETS` / `codex reset`)**, expiry-first API credit ledger (`codex credits`), graceful `Codex.app` + VS Code/Antigravity `app-server` reload, and interrupted rollout auto-continuation (`codex queue --thread <id>` + `codex://threads/<id>`).
- **Batch Google OAuth Login (`scripts/batch-login.mjs`):** Onboard multiple Google accounts in ~4–8s per account using a single off-screen Chrome instance seeded with your existing Chrome session cookies (no proxy needed, BotGuard-safe).
- **Phone QR Onboarding Helper (`scripts/onboard-accounts.mjs`):** Automatically signs in to accounts returning `403 VALIDATION_REQUIRED` (`forbidden`) and navigates straight to the one-time phone QR verification screen.
- **Same-Account Model Waterfall (`Claude -> Gemini 4 Argon High`):** Uses your preferred Claude model while Claude quota is available (`> 0%`), then automatically switches the Antigravity Hub model selector to `Gemini 4 Argon High` on the same account when Claude hits `0%` (and treats Free/Starter `aicode-consumers` accounts as Argon-first).
- **Automatic Account Rotation (`quotaswitch rotate --provider=all --watch --interval=30s --relaunch`):** Monitors both Antigravity and Codex every 30s, rotates to the healthiest available account when priority quota hits `0%`, refreshes OAuth tokens safely before swapping, and restarts/hot-reloads Desktop surfaces.
- **One Codex login, pooled subscriptions.** Run `quotaswitch gateway enable --client codex` to use your saved ChatGPT accounts from the same Codex Desktop or CLI. New or reloaded chats use the pool. QuotaSwitch automatically uses an available banked reset at 1% weekly quota or below, even on idle subscriptions while the watcher runs, and handles account failover without relaunching Codex.
- **GPT models & Task-Aware Smart Router inside Antigravity (`quotaswitch gateway enable`):** Runs a local OpenAI-compatible gateway on `127.0.0.1:18455` and points `~/.antigravity/settings.json` at it, so Codex GPT models plus `quotaswitch/{auto,primary,background}` profiles appear in Antigravity's model picker. Interactive primary turns route to highest-headroom primary OAuth seats, while background/subagent/batch/cheap traffic (`X-Quotaswitch-Tier: background|subagent|batch|cheap`, `X-Quotaswitch-Task`, or `quotaswitch/background`) drains soonest-expiring promo API credits first (`gpt-5.4-mini`) and automatically falls back to secondary Flash/mini OAuth seats before touching primary Opus/Pro/Neon seats. `quotaswitch gateway disable` reverts.
- **Automatic Conversation Continuation (`internal/cli/autocontinue.go` & `internal/codex/process.go`):** Detects top-level Antigravity Hub conversations and Codex rollouts stopped mid-turn and automatically resumes them after switching.
- **Full Quota & Status View (`quotaswitch list --provider=all` / `quotaswitch usage --all`):** Shows `5H` and `WEEKLY` quota percentages and reset times across all stored accounts in parallel.
- **Encrypted Snapshots & Cross-Machine Portability:** AES-256-GCM encrypted local Antigravity storage with `quotaswitch export` / `quotaswitch import` for moving accounts across macOS, Windows, and Linux.

## Install

Install with Go 1.24+:

```shell
go install github.com/lifan-builds/quotaswitch/cmd/quotaswitch@latest
quotaswitch version
```

Or build from a local checkout:

```shell
git clone https://github.com/lifan-builds/quotaswitch.git
cd quotaswitch
go build -o quotaswitch ./cmd/quotaswitch
./quotaswitch list --provider=all
```

> You can also alias `agy-auth=quotaswitch` in your shell if migrating from `agy-auth` workflows.

## Turn Unused Codex Quotas into a Bounded Execution Worker (2-Minute Setup)

If you prefer **Gemini 4** (or another orchestrator) for architecture, design, and open-ended coding—because Codex tends to over-engineer defensive guards—you can still burn 100% of your ChatGPT/Codex subscription seats safely on execution work:

```shell
# 1. Install quotaswitch (Go 1.24+)
go install github.com/lifan-builds/quotaswitch/cmd/quotaswitch@latest

# 2. Add one or more ChatGPT/Codex subscription seats
quotaswitch codex login --alias seat1
quotaswitch codex login --alias seat2 --no-activate

# 3. Inspect 5H, WEEKLY, and banked manual reset credits (RESETS) across seats
quotaswitch codex list

# 4. Delegate execution work (strictly READ-ONLY workspace by default, gpt-6.3-astra high)
quotaswitch codex exec --json "Run the Go test suite and return failing test names"

# 5. Or delegate strictly bounded code edits (gpt-6.3-astra high, only applies allowed changes in Git repositories)
quotaswitch codex exec --allow internal/foo.go --json "Add ParseBar(s string) per the spec above"
```

Drop this rule into your orchestrator's `~/.gemini/GEMINI.md` or `AGENTS.md`:

```markdown
- Delegate execution tasks (CLI/ops/build-test/batch runs) to ChatGPT OAuth seats via `quotaswitch codex exec --json "<goal>"` (`gpt-6.3-astra`, high reasoning, fast mode, read-only workspace, automatic seat rotation on quota limit).
- Never delegate design, architecture, open-ended coding, audits, or diff review to GPT models. Delegate code edits only when strictly bounded to an explicit spec and file scope (`quotaswitch codex exec --allow <files> --json "<spec>"`, defaults to `gpt-6.3-astra` high).
```

## Quick start

```shell
# Add an account directly through Google OAuth.
quotaswitch login --alias personal

# Already signed in with agy? Save that account instead:
# quotaswitch add --alias personal

# Add a second account.
quotaswitch login --alias work

# Inspect and switch.
quotaswitch list
quotaswitch switch work

# Toggle back to the previous account.
quotaswitch switch -
```

After switching, restart `agy`; a running session keeps the old credential in memory. By default, `quotaswitch switch` updates both the CLI credential and Antigravity Desktop profile; use `--relaunch` to restart Desktop automatically.

## Commands

| Command | Description |
|---------|-------------|
| `quotaswitch list [--provider agy\|codex\|all] [--active] [--no-sync] [--no-usage] [--live]` | List accounts, plan, and quota across Antigravity and/or Codex |
| `quotaswitch add [--alias <alias>] [--target all\|cli\|desktop]` | Save the account signed in to agy or Desktop |
| `quotaswitch login [--alias <alias>] [--no-browser] [--via-agy]` | Add an account through Google OAuth |
| `quotaswitch switch [<query>\|-] [--live] [--target all\|cli\|desktop] [--relaunch] [--no-relaunch] [--no-auto-continue] [--recover-idle-agy]` | Switch interactively, by query, or to the previous account |
| `quotaswitch rotate [--provider agy\|codex\|all] [--target all\|cli\|desktop] [--relaunch] [--no-relaunch] [--no-auto-continue] [--recover-idle-agy] [--dry-run] [--force] [--watch] [--interval <dur>]` | Automatically switch model/account on quota exhaustion for Antigravity, Codex, or both |
| `quotaswitch codex <list\|usage\|credits\|billing\|summary\|exec\|switch\|rotate\|reset\|add\|login\|warmup\|status> [options]` | Manage OpenAI Codex accounts, 5H/weekly + manual reset credits, bounded `exec` delegation, switching, PKCE login, and session continuation |
| `quotaswitch devin <status\|usage> [--no-usage]` | Inspect separately metered Devin CLI authentication, plan, remaining included subscription usage, and reset timing |
| `quotaswitch prepare-session [--auto \| --agent <id> \| --model <id> \| launch -- <orca...>]` | Select or launch a subscription-backed Antigravity, pooled Codex OAuth, or native Devin session for Orca / ACP |
| `quotaswitch gateway <serve\|enable\|disable\|status\|restart\|models>` | Use pooled subscriptions in Codex Desktop and CLI, or pooled GPT, Gemini, and Claude models in Antigravity |
| `quotaswitch service <status\|restart> [--role all\|autoswitch\|gateway] [--if-loaded] [--dry-run]` | Inspect or kickstart background QuotaSwitch LaunchAgents and verify post-restart PIDs match binary mtime (`daemon` alias supported) |
| `quotaswitch remove [<query>...] [--all] [--logout] [--yes] [--live]` | Remove stored accounts |
| `quotaswitch alias set <query> <alias>` | Set an alias |
| `quotaswitch alias clear <query>` | Clear an alias |
| `quotaswitch alias list` | List aliases |
| `quotaswitch current` | Print the live agy account |
| `quotaswitch status [--fix] [--recover-idle-agy [--dry-run]]` | Show storage paths, credential/daemon health, and optionally recycle confirmed-idle pre-switch Orca `agy acp` sessions |
| `quotaswitch dash [--watch]` | One-screen view of Antigravity quota, Codex seat headroom, API credit burn-rate & expiry forecasts, active routing tiers, and gateway health |
| `quotaswitch usage [<query>] [--all]` | Show or compare quota groups |
| `quotaswitch config live [--interval <seconds>]` | Show or set the live refresh interval |
| `quotaswitch import <file-or-dir> [--alias <alias>] [--activate]` | Import credential JSON |
| `quotaswitch import --purge` | Rebuild the registry from stored snapshots |
| `quotaswitch export [--dir <directory>] [<query>...]` | Export credentials |
| `quotaswitch path` | Print storage locations |
| `quotaswitch clean [--dry-run]` | Prune old backups and orphan snapshots |
| `quotaswitch update [--check]` | Check for or install updates immediately |
| `quotaswitch version [--check]` | Print the version; `--check` queries the latest release |

Queries match row number, account ID, alias, email, or account ID prefix.

Global options: `--json` for machine-readable output and `--no-color` to disable colors. See the [user guide](docs/user-guide.md#json-output) for JSON details.

## Quota and live views

`quotaswitch list` shows the current plan and the 5-hour/weekly quota groups, including reset times. `quotaswitch usage --all` shows every group for every stored account:

![Quota Groups Comparison](assets/demo-usage.png)

```shell
quotaswitch usage --all
```

For an interactive view:

```shell
quotaswitch list --live
quotaswitch switch --live
quotaswitch remove --live
```

In `switch --live`, pressing Enter switches and keeps the view open. The view can also switch automatically when a quota group is exhausted. See the [user guide](docs/user-guide.md#quota-and-live-views) for keys and details.

## Batch Onboarding & Continuous Auto-Switch (macOS)

```shell
# 1. Batch-login multiple Google accounts (~4s for Chrome-signed-in accounts, ~8s with password)
AGY_LOGIN_PASS='<password>' node scripts/batch-login.mjs user1@gmail.com user2@gmail.com

# 2. Complete one-time phone QR verification for any unactivated (403 VALIDATION_REQUIRED) accounts
AGY_LOGIN_PASS='<password>' node scripts/onboard-accounts.mjs

# 3. Check 5-hour and weekly quota across both Antigravity and OpenAI Codex
quotaswitch list --provider=all

# 4. Install and start the unified background 30s auto-switcher + auto-continue LaunchAgent (--provider=all)
./scripts/install-autoswitch-service.sh
```

## Updates

`quotaswitch` checks the latest GitHub release at most once every 24 hours and **auto-updates in the background by default** for writable standalone release binaries (SHA-256 verified atomic replacement) and global npm installs—without blocking CLI commands, non-TTY agent runs (`codex exec`), `rotate --watch`, or `gateway serve`. Homebrew, git checkouts, and unwritable installs are never modified automatically and print package-manager instructions instead.

```shell
quotaswitch update --check   # check latest version and auto-update status (--json supported)
quotaswitch update           # install the latest release immediately
```

Opt out of background auto-updates with `DISABLE_AUTOUPDATER=1` or `QUOTASWITCH_NO_AUTO_UPDATE=1`, or disable all update checks with `QUOTASWITCH_NO_UPDATE_CHECK=1` (also respects `NO_UPDATE_NOTIFIER=1` and `CI=true`).

## Storage and safety

`quotaswitch` uses the same credential storage as `agy` (OS keyring with a file fallback). Account snapshots and active-credential backups are encrypted with AES-256-GCM. `quotaswitch path` prints the storage locations.

Codex accounts use `os.UserConfigDir()/quotaswitch/codex/accounts.json` (`~/Library/Application Support/quotaswitch/codex/accounts.json` on macOS). An existing `~/.codex-switcher/accounts.json` remains the fallback until a native store is present. Codex JSON contains plaintext tokens with private file permissions; see the [Codex storage and migration guide](docs/user-guide.md#codex-accounts).

> Back up the encryption key separately. The default path is `~/Library/Application Support/quotaswitch/encryption.key` on macOS and `~/.config/quotaswitch/encryption.key` on Linux. Without it, encrypted snapshots cannot be recovered. Exported credentials are plaintext; delete them after use.

See [Security](SECURITY.md) and the [user guide](docs/user-guide.md#storage-and-switching) for the trust model and recovery details.

## Requirements

- Antigravity CLI installed. `quotaswitch login` adds accounts directly; it uses the installed CLI to discover the OAuth client. Signing in to `agy` first is only needed for `quotaswitch add` and for running `agy` after a switch.
- Linux, macOS, or Windows. Linux uses a Secret Service provider when available and otherwise falls back to file storage.
- Go 1.24+ when installing via `go install` or building from source; Node.js 18+ is optional and only used by the Playwright onboarding scripts in `scripts/`.

## Learn more

- [User guide](docs/user-guide.md) — storage, quota, OAuth, JSON, environment variables
- [Security](SECURITY.md) — credential handling and reporting
- [Internals](docs/internals.md) — implementation details
- [Contributing](CONTRIBUTING.md) and [Development](docs/development.md) — building and testing
- [Release process](docs/release.md) and [Changelog](CHANGELOG.md)
- [Documentation index](docs/README.md)

## Disclaimer

This project is not affiliated with Google. Use it at your own risk. The default OAuth login uses the same public client as Antigravity CLI; review Google's terms and your account policies before using it with a work or enterprise account.

## License

Open source under [AGPL-3.0-only](LICENSE), with the Section 7 attribution terms in [ATTRIBUTION.md](ATTRIBUTION.md) and summary notices in [NOTICE](NOTICE). Copies and modified versions must keep this credit in their README and `--version` or About output and mark their changes:

> Based on QuotaSwitch by lifan-builds (https://github.com/lifan-builds/quotaswitch)

**Network copyleft (AGPL-3.0 Section 13):** If you modify or host QuotaSwitch (including its local gateway or proxy) for remote users over a network, you must prominently offer all users the Complete Corresponding Source under `AGPL-3.0-only` and retain all legal and attribution notices.

**Trademarks:** `QuotaSwitch`, `quotaswitch`, and `lifan-builds` are proprietary marks of lifan-builds — no license in this repository grants trademark rights (see [TRADEMARKS.md](TRADEMARKS.md)).

Copyright © 2026 [lifan-builds](https://github.com/lifan-builds). Pull requests are welcome under [CONTRIBUTING.md](CONTRIBUTING.md) with a one-time [CLA](CLA.md). For licensing outside AGPL, open an issue.
