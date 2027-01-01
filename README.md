# quotaswitch

[![Go 1.24+](https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![Website](https://img.shields.io/badge/website-clifan.com%2Fquotaswitch-0b1220?color=f59e0b)](https://clifan.com/quotaswitch/)
[![CI](https://github.com/lifan-builds/quotaswitch/actions/workflows/ci.yml/badge.svg)](https://github.com/lifan-builds/quotaswitch/actions/workflows/ci.yml)
[![license](https://img.shields.io/github/license/lifan-builds/quotaswitch)](LICENSE)

Check quota, sign in and switch accounts for [Antigravity](https://antigravity.google/docs/cli/overview) and OpenAI Codex. Use the local gateway to pool accounts and fail over when one runs out of quota.

| Task | Antigravity | Codex |
| --- | --- | --- |
| See both pools | `quotaswitch quota` | `quotaswitch quota` |
| Sign in | `quotaswitch login agy --alias work` | `quotaswitch login codex --alias work` |
| Save an existing sign-in | `quotaswitch account add` | `quotaswitch account add --provider codex` |
| See quota windows | `quotaswitch account usage` | `quotaswitch account usage --provider codex` |
| Switch | `quotaswitch switch agy work` | `quotaswitch switch codex work` |
| Check the gateway | `quotaswitch gateway status` | `quotaswitch gateway status` |

Run `quotaswitch help all` for the command list or `quotaswitch help gateway` for setup. See the [user guide](docs/user-guide.md) for routing, credentials and [command changes](docs/user-guide.md#command-changes).

[Interactive gateway demo](https://clifan.com/quotaswitch/) · [Gemini and Codex routing workflow](https://clifan.com/journal/#codex-quota-worker)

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
./quotaswitch account list --provider=all
```

See the [command migration table](docs/user-guide.md#command-changes) before upgrading scripts and services.

## Turn Unused Codex Quotas into a Bounded Execution Worker (2-Minute Setup)

Use `codex exec` to run tests, inspect logs or edit an explicit list of files.

```shell
# 1. Install quotaswitch (Go 1.24+)
go install github.com/lifan-builds/quotaswitch/cmd/quotaswitch@latest

# 2. Add one or more ChatGPT/Codex subscription seats
quotaswitch login codex --alias seat1
quotaswitch login codex --alias seat2 --no-activate

# 3. Inspect 5H, WEEKLY, and banked manual reset credits (RESETS) across seats
quotaswitch account list --provider codex

# 4. Delegate execution work (strictly READ-ONLY workspace by default, gpt-6.3-astra high)
quotaswitch codex exec --json "Run the Go test suite and return failing test names"

# 5. Or delegate strictly bounded code edits (gpt-6.3-astra high, only applies allowed changes in Git repositories)
quotaswitch codex exec --allow internal/foo.go --json "Add ParseBar(s string) per the spec above"
```

On timeout, `codex exec` exits with code 124 and prints the last available assistant message. For Git edits, stderr lists the files applied to your checkout.

To let QuotaSwitch choose a model, run `quotaswitch ops prepare-session --auto --work coding --session job-42 --readonly --json` to preview the selection. Coding tries Codex first. Use `--model` to pin a specific model.

To adjust effort for a task, preview `quotaswitch ops prepare-session --auto --category coding_implementation --complexity medium --readonly --json`. Low, medium and high complexity select medium, high and xhigh Codex effort. A category alone defaults to medium complexity. An explicit `--effort` takes priority. Orca receives the Gemini model and effort separately.

With a fresh `skill-loop export-routing-scores` file, coding, repair and browser work favor Codex. Low-complexity writing and releases favor Hydrogen when it matches or beats Neon. Research and general assistance use the better score. Explicit `--work` eligibility still applies. QuotaSwitch looks for five samples per model at the requested complexity, then uses the weighted category mean. Missing, invalid or older-than-seven-day scores fall back to work preferences. Override `~/.local/state/quotaswitch/routing-scores.json` with `QUOTASWITCH_ROUTING_SCORES`.

The gateway publishes the latest upstream authentication failure or pool-wide headroom below 10% to `~/.local/state/quotaswitch/events/auth-alert.json` (override with `QUOTASWITCH_AUTH_ALERT`). It suppresses repeats for 30 minutes per pool and reason. A null `remaining_pct` means the auth error supplied no quota reading.

## Quick start

![Interactive Account Switcher](assets/demo-switch.png)

```shell
# Add an account directly through Google OAuth.
quotaswitch login agy --alias personal

# Already signed in with agy? Save that account instead:
# quotaswitch account add --alias personal

# Add a second account.
quotaswitch login agy --alias work

# Inspect and switch.
quotaswitch account list
quotaswitch switch agy work

# Toggle back to the previous account.
quotaswitch switch agy -
```

After switching, restart `agy`; a running session keeps the old credential in memory. By default, `quotaswitch switch agy` updates both the CLI credential and Antigravity Desktop profile; use `--relaunch` to restart Desktop automatically.

## Commands

Start with `quotaswitch quota`. Use `quotaswitch login agy` or `quotaswitch login codex` to add an account. Select it with `quotaswitch switch agy work` or `quotaswitch switch codex work`. Check the pool with `quotaswitch gateway status`.

Run `quotaswitch help all` to find advanced commands. Use `quotaswitch help account`, `quotaswitch help ops` or `quotaswitch help codex` for each group.

Use `quotaswitch account list --provider all` to compare accounts. Select one by row number, account ID, alias, email or ID prefix. For local inventory without quota requests or snapshot sync, use `quotaswitch account list --provider all --no-usage --no-sync --json`.

| Task | Command |
| --- | --- |
| See live identity and credential health | `quotaswitch account status` |
| Rotate both providers on exhaustion | `quotaswitch ops rotate --provider all` |
| Preview an agent launch | `quotaswitch ops prepare-session --auto --work coding --readonly --json` |
| Pool subscriptions in Codex | `quotaswitch gateway enable --client codex` |
| See local service health on macOS | `quotaswitch ops service status` |

Add `--json` for [machine-readable output](docs/user-guide.md#json-output) or `--no-color` for plain text.

## Quota and live views

`quotaswitch account list` shows the current plan and the 5-hour/weekly quota groups, including reset times. `quotaswitch account usage --all` shows every group for every stored account:

![Quota Groups Comparison](assets/demo-usage.png)

```shell
quotaswitch account usage --all
```

For an interactive view:

```shell
quotaswitch account list --live
quotaswitch switch agy --live
quotaswitch account remove --live
```

In `switch agy --live`, pressing Enter switches and keeps the view open. The view can also switch automatically when a quota group is exhausted. See the [user guide](docs/user-guide.md#quota-and-live-views) for keys and details.

## Batch Onboarding & Continuous Auto-Switch (macOS)

```shell
# 1. Batch-login multiple Google accounts (~4s for Chrome-signed-in accounts, ~8s with password)
AGY_LOGIN_PASS='<password>' node scripts/batch-login.mjs user1@gmail.com user2@gmail.com

# 2. Complete one-time phone QR verification for any unactivated (403 VALIDATION_REQUIRED) accounts
AGY_LOGIN_PASS='<password>' node scripts/onboard-accounts.mjs

# 3. Check 5-hour and weekly quota across both Antigravity and OpenAI Codex
quotaswitch account list --provider=all

# 4. Install and start the unified background 30s auto-switcher + auto-continue LaunchAgent (--provider=all)
./scripts/install-autoswitch-service.sh
```

## Updates

Run `quotaswitch ops update --check` to check GitHub Releases and `quotaswitch ops update` to install or see package-manager instructions. Updates are explicit. Regular commands and background services never check for or install releases.

## Storage and safety

`quotaswitch` uses the same credential storage as `agy` (OS keyring with a file fallback). Account snapshots and active-credential backups are encrypted with AES-256-GCM. `quotaswitch account path` prints the storage locations.

Codex accounts use `os.UserConfigDir()/quotaswitch/codex/accounts.json` (`~/Library/Application Support/quotaswitch/codex/accounts.json` on macOS). An existing `~/.codex-switcher/accounts.json` remains the fallback until a native store is present. Codex JSON contains plaintext tokens with private file permissions; see the [Codex storage and migration guide](docs/user-guide.md#codex-accounts).

> Back up the encryption key separately. The default path is `~/Library/Application Support/quotaswitch/encryption.key` on macOS and `~/.config/quotaswitch/encryption.key` on Linux. Without it, encrypted snapshots cannot be recovered. Exported credentials are plaintext; delete them after use.

See [Security](SECURITY.md) and the [user guide](docs/user-guide.md#storage-and-switching) for the trust model and recovery details.

## Requirements

- Antigravity CLI installed. `quotaswitch login agy` adds accounts directly; it uses the installed CLI to discover the OAuth client. Signing in to `agy` first is only needed for `quotaswitch account add` and for running `agy` after a switch.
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
