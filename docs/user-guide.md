# User guide

This page covers behavior beyond the [README](../README.md): storage, quota views, OAuth, JSON output, environment variables, and limitations.

## Storage and switching

`quotaswitch` uses the same credential storage as Antigravity CLI:

- The active credential is written to the OS keyring (`gemini` / `antigravity`) and the file mirror at `~/.gemini/antigravity-cli/antigravity-oauth-token`.
- Stored accounts live under `~/.config/quotaswitch/`; use `quotaswitch path` to print the exact locations.

```
~/.config/quotaswitch/
  encryption.key
  registry.json
  accounts/<account-id>.json
  backups/active-<timestamp>.json
  backups/registry-<timestamp>.json
  update-check.json
```

`accounts/*.json` and `backups/active-*.json` are encrypted with AES-256-GCM (`quotaswitch-encrypted:v1:`). `encryption.key` is the separate 32-byte key file (`0600`, directory `0700`). Back up `encryption.key` separately; losing it makes the snapshots unrecoverable. Registry backups contain metadata only and remain plaintext.

Before replacing or deleting the live credential, `quotaswitch` snapshots the current value under `backups/` (`0600`, keep 5). `registry.json` is backed up when its contents change. `clean` prunes managed backups beyond retention and snapshots not referenced by the registry; if `registry.json` is missing, snapshots are preserved for rebuild.

`switch` writes the selected snapshot to both the OS keyring and the file fallback, then updates the registry. By default, `switch` also swaps the Antigravity Desktop profile in `~/.config/Antigravity/` (`--target=all`). Pass `--target=cli` or `--target=desktop` to restrict switching to one environment. Use `--relaunch` to gracefully restart running Desktop processes during switch. `agy` refreshes expired access tokens itself with the stored refresh token. Restart `agy` after switching; running sessions keep the old credential.

`rotate` inspects 5-hour quota across all stored accounts and automatically switches to the healthiest candidate with remaining quota when the active account is exhausted. If the active account is healthy, it reports the remaining quota and exits 0; pass `--force` to rotate unconditionally. It supports `--target=all|cli|desktop`, `--relaunch`, and `--close-desktop`.

`export` decrypts selected snapshots and writes plaintext credential JSON to the destination. Treat exported files as secrets and delete them after use.

## Queries and tables

Queries resolve in this order: row number, exact account ID, exact alias, exact email, account ID prefix, then email/alias/ID substring. An ambiguous query opens a candidate picker in a terminal; non-interactive and `--json` calls return `ambiguous_query` with candidates. `switch -` selects the account that was active before the last switch.

Rows are ordered active first, then email. The same `01`-style numbers are used by `list`, pickers, and numeric queries. Same-email accounts share a dim header and only the indented child rows are numbered. Tables adapt to terminal width, truncating the account column and dropping lower-priority columns.

Account tables show `PLAN`, `5H`, `WEEKLY`, `GROUP`, `5H RESET`, and `WEEKLY RESET` when quota data is available. Token expiry, auth method, and last-used date are JSON-only. The `GROUP` column identifies the quota group owning the lower of the displayed `5H`/`WEEKLY` values; `quotaswitch usage` shows every group explicitly.

## Quota and live views

`list` fetches the current plan and grouped quota summary from the Antigravity Code Assist backend. The quota source uses the project ID cached by `agy`, an `antigravity/cli` User-Agent, and the account's access token; expired access tokens are refreshed in memory through the same OAuth client used by `login`. Results are cached for 60 seconds (or the live interval while a live view is running). Quota failures are non-fatal: the table shows `-` (or cached values marked `*`) and JSON rows carry `usage_error`. Use `list --no-usage` to skip the lookup.

Use `quotaswitch usage --model gemini-4-neon --json` to sample one pool for the current account. Without `--model`, QuotaSwitch uses the Antigravity selection or defaults to Gemini 4 Neon. The sample labels the model, group, time and provider. Cloud Code is the fallback when AI Code lacks usable windows for that model. A missing window has a null percentage.

Weekly quota below 10% triggers `low_weekly`, matching the session rotation cutoff. At 10% the warning clears. Route new work to another pool when the warning appears. For `model_group_mismatch`, check the model selection and sample again before routing. The gateway records transitions for `quotaswitch health events --json` once per account, group and condition. Reading events acknowledges them.

`quotaswitch usage` shows the same grouped quota data as `agy /usage`: `Gemini Models`, `Claude and GPT models`, and any tier-specific group such as Ultra. Each group row has its 5-hour and weekly remaining percentages and reset times. `usage --all` compares every stored account, with a blank line between account blocks; a query selects one account.

`list --live`, `switch --live`, and `remove --live` open an interactive view with a 1 Hz repaint and a configurable 5–3600 second refresh (default 60). Arrow/SS3/CSI-u keys, `j`/`k`, PgUp/PgDn, Home/End, and `0-9` row jumps are supported; lone Esc is distinguished from escape sequences. The frame repaints incrementally and reflows on terminal resize.

`quotaswitch dash` prints one compact table per pool: Antigravity accounts (5H/weekly and the binding window's reset), Codex OAuth seats with headroom totals, API credit grants ordered by expiry with live `$/d` burn-rate and days-until-expiry depletion/unspent forecasts (highlighted warning banner and row emphasis within 5 days, red within 24h), active `primary` vs `background` routing tier targets (plus live gateway request counters when `:18455` is running), and the local gateway's health. `dash --watch` repaints in place every live refresh interval; `--json dash --watch` emits one envelope per refresh.

`switch --live` switches on Enter and stays open; `remove --live` uses Space to check rows and Enter to remove them. `switch --live` also auto-switches when any fresh named quota group is at 0%, choosing the healthy stored account with the earliest reset. If group data is unavailable, it falls back to the shared summary and model detail. `--live` requires a terminal and cannot be combined with `--json`.

## OAuth login

`quotaswitch login` uses the same public OAuth client that Antigravity CLI uses. The client ID and secret are discovered from your installed `agy` binary at runtime; this repository does not embed them. If discovery fails, set `AGY_AUTH_CLIENT_ID` and `AGY_AUTH_CLIENT_SECRET`, or use `--via-agy`. The command prints an authorization URL (and opens a browser when possible), then asks for the authorization code shown at `antigravity.google/oauth-callback`.

The flow uses PKCE (`S256`), `access_type=offline`, and `prompt=consent` so Google returns a refresh token. The account is added and activated without deleting the current credential first.

If you prefer to let `agy` handle sign-in:

```shell
quotaswitch login --via-agy
```

This saves the current account, runs `agy` in an isolated temporary home with file-based credential storage, and imports the resulting credential only after sign-in succeeds. Your active credential is left untouched if you cancel or sign-in fails.

## Codex accounts

`quotaswitch codex login` saves and activates the selected OpenAI identity and workspace. Use `quotaswitch codex login --no-activate` to save or renew an inactive account while preserving the live `auth.json` and active selection. Existing matching identities keep their row IDs, aliases, and creation dates. Sign in to the intended workspace when the same email has more than one.

The native store is `os.UserConfigDir()/quotaswitch/codex/accounts.json`: `~/Library/Application Support/quotaswitch/codex/accounts.json` on macOS and `~/.config/quotaswitch/codex/accounts.json` on Linux. `QUOTASWITCH_HOME` (or legacy `AGY_AUTH_HOME`) selects a different config home and isolates Codex storage under its `codex/` directory. Explicit `CODEX_SWITCHER_HOME` overrides that selection for compatibility.

Without an override, an existing `~/.codex-switcher/accounts.json` is used in place until the native store exists. No credentials are automatically copied or deleted. `quotaswitch codex status` prints the selected paths. Codex account and live-auth files contain plaintext OAuth credentials; directories are created with `0700` and writes use `0600` atomic replacement.

To retire Codex Switcher, quit it and pause any quota watchers, privately back up its account store and the live Codex auth file, then copy the account store to the native path with the same restrictive permissions. Verify the inventory with `quotaswitch codex list --no-sync --no-usage` before restarting the watcher. Keep the original as rollback data until the new setup is verified.

For bulk renewal, process inactive accounts first. A running Codex app can keep older active-account tokens in memory, and later live-auth reconciliation can overwrite tokens saved by `--no-activate` for that same identity. Switch away before renewing the active account, or stage its login in isolated storage and coordinate final activation with a normal `quotaswitch codex switch <account> --relaunch`. `--no-activate` does not reload the running app.

## Pooling subscriptions in one Codex instance

```shell
quotaswitch gateway enable --client codex
quotaswitch gateway status
```

On macOS the enable command starts or reuses the local gateway. If you manage the gateway process yourself, run `quotaswitch gateway serve` and use `gateway enable --client codex --no-service`.

Codex keeps its built-in OpenAI provider, model picker, and chat history. QuotaSwitch adds `openai_base_url` to the user-level Codex config; the active login normally stays in place, but the watcher rotates it to a healthy saved workspace when that sign-in is exhausted enough to disable Send. New chats pick it up immediately. A chat already loaded in Desktop picks it up when it unloads and you reopen it. Restarting a CLI session and resuming its chat also loads the new setting.

QuotaSwitch checks included quota before sending a model request. At **1% or 0% weekly quota**, it checks the workspace’s banked resets and attempts to redeem one. After redemption, it reads quota again before routing the request. A five-hour limit alone does not trigger a reset. Automatic redemption uses an existing reset credit and never purchases one.

A seat with only a weekly window can serve requests when the five-hour seats run out. The gateway skips exhausted seats until the reported reset or retry time and backs off for five minutes when the time is missing or invalid. If a quota check fails temporarily, the gateway tries other seats and can retry the check once. A persistent verification failure returns HTTP 503. The gateway can switch seats on a 429 before sending output to the client.

Codex Desktop can disable Send when the signed-in workspace reaches 1% or 0% in either included window. With `--relaunch` or `--close-desktop`, the watcher rotates that sign-in to the best healthy saved workspace while keeping pooled routing enabled, then auto-continues interrupted sessions. The watcher also checks every saved subscription between requests and redeems a banked reset at the same weekly threshold, even on idle workspaces. If the signed-in workspace’s five-hour or weekly quota is still at 1% or less, the gateway preserves the reserve and uses another eligible subscription. A request already in progress can take the balance below 1%. When no subscription is eligible, the pool stops. API keys remain excluded.

Run `quotaswitch gateway disable --client codex` to restore direct OpenAI requests. The shared gateway continues serving its other clients.

## Using Codex GPT models in Antigravity

`quotaswitch gateway enable` does three things:

1. Writes `gateway` and `models` into `~/.antigravity/settings.json` (other keys are kept; the original file is backed up once to `settings.json.quotaswitch.bak`).
2. Installs and starts the `com.lfan.quotaswitch-gateway` LaunchAgent, which runs `quotaswitch gateway serve` on `127.0.0.1:18455`.
3. Lists visible Codex models from `~/.codex/models_cache.json` plus the live Antigravity agent models.

Restart Antigravity afterwards. GPT models go to the Codex pool; Gemini, Claude, and GPT-OSS go to the Antigravity pool. When an account returns 401/403/429/5xx or a quota error, the gateway cools it down and retries the next account.

### Task-aware routing & credit-expiry autopilot

**For subscription-only use**, choose native Codex or the [OAuth-only base URL](#keep-codex-on-subscriptions). Native Codex sends the original request to the ChatGPT Codex endpoint with workspace authentication. That request can include compressed data, turn state and Codex-specific headers.

The shared `/v1/responses` route can also send standard Responses JSON to the OpenAI platform with an API key. Both `credits_first` and automatic API fallback can incur charges. The local credit ledger estimates usage after requests finish. It cannot reserve provider funds or enforce a free-credit spending cap, even with a token limit. A matching model name alone does not make the two requests interchangeable.

The `:18455` gateway classifies requests into `primary` (interactive architecture, coding, review) and `background` (subagents, batch jobs, summarization, cheap/Flash/mini tasks) via `X-Quotaswitch-Tier` (`primary` | `background` | `subagent` | `batch` | `cheap` | `auto`), `X-Quotaswitch-Task`, or the `quotaswitch/{auto,primary,background}` model profiles:

- **`primary`:** Routes to the highest-headroom primary OAuth seat first, keeping promotional API credits untouched unless every OAuth seat is unavailable.
- **`background`:** Drains soonest-expiring OpenAI promotional API credits first (`gpt-5.4-mini`, round-robined within a 24h expiry bucket), then automatically falls back to secondary Flash/mini OAuth seats (`gpt-6-astra` / `gemini-3.8-flash-low`) before touching active primary Opus/Pro/Neon seats.
- Inspect live tier targets and counters via `GET /v1/routing` (or `/healthz`) and `quotaswitch dash`. Every routed response emits `X-Quotaswitch-{Provider,Account,Account-ID,Auth,Tier,Model}`.

While the Desktop gateway is enabled, automatic Antigravity rotation preserves your model selection and leaves account failover to the gateway. This prevents the native Claude→Gemini waterfall from replacing GPT selections or restarting Desktop. Codex rotation under `--provider=all` continues until Codex pooling is also enabled. `rotate --force` still explicitly rotates the native account, without choosing a different model. Disabling the gateway restores normal Antigravity rotation on the next watcher cycle.

```bash
quotaswitch gateway status    # settings, LaunchAgent, health, pooled account counts
quotaswitch gateway restart   # kickstart loaded gateway LaunchAgent
quotaswitch gateway models    # model IDs and which pool serves each
quotaswitch gateway disable   # remove settings keys and LaunchAgent
```

On macOS, gateway completions go to `~/Library/Application Support/quotaswitch/gateway.err.log`. Each native Codex request records its client-facing HTTP status, last upstream seat alias, time to first body byte, total duration and whether the gateway committed an upstream response. When a quota check skips a seat or the model endpoint returns HTTP 429, a `native_codex_quota` line counts those events separately. Gateway and autoswitch logs rotate at 8 MiB with one `.1` archive per file.

Authenticated `GET /v1/metrics` returns per-route counts and timing percentiles. `ttfb_p50_ms` and `ttfb_p95_ms` measure first-byte latency. `p50_ms` and `p95_ms` cover the entire request. Counts and the last 256 timing samples per route persist in `gateway_metrics.json` across restarts.

The watcher retries a forbidden ignite request at the next quota reset for that account and group, or after five hours if the reset is unknown. Use `ignite --force` to retry sooner.

The standalone `agy` CLI 1.5.3 does not read Desktop's `~/.antigravity/settings.json`. Use its gateway environment overrides to discover and select pooled models (substitute your configured URL/key if changed):

```bash
AGY_LLM_GATEWAY_URL=http://127.0.0.1:18455 \
AGY_LLM_GATEWAY_WIRE_PROTOCOL=openai \
AGY_LLM_GATEWAY_API_KEY=quotaswitch-local \
agy --model <model-id>
```

Use the same environment with `agy models` to check discovery. A globally configured MCP server can delay a turn before any model request; inspect the CLI logs if it waits without sending a request. For an isolated ACP diagnostic, `agy acp --include-default-customizations=false` supports a session with an explicit `mcpServers` list without changing global MCP settings.

Codex failures delivered inside an HTTP 200 event stream now surface as errors. Retryable failures switch accounts only before output is sent; a stream that already emitted text, reasoning, or tool calls is never replayed. See the [Responses streaming event reference](https://developers.openai.com/api/reference/resources/responses/streaming-events).

Existing Antigravity chats can contain interrupted tool calls with no recorded result. The gateway supplies an explicit "execution and outcome unknown" result for each unmatched call in the outgoing GPT request. Saved conversation history and recorded tool results are preserved, and the gateway does not rerun tools. Invalid tool-history errors stop immediately instead of being hidden by a later account's quota error. Gateway logs include model, request size, attempt status, and upstream stream errors for diagnosis; request bodies and credentials are not logged.

## Orca and Watchdog

### Keep Codex on subscriptions

Set the Orca OpenAI-compatible client base URL to `http://127.0.0.1:18455/quotaswitch/codex-oauth/v1` and use the local gateway bearer credential. Use this base URL for foreground and background workers, retries and resumed sessions. It forces OAuth even if a caller sets a different auth preference. API-only operations are rejected. An exhausted subscription pool returns HTTP 429 with `quota_exhausted`. On the shared `/v1` endpoint send `X-Quotaswitch-Auth: oauth` on **every** request. Native Codex pooling at `/quotaswitch/codex` continues to use its own local sign-in.

Read `quotaswitch codex summary --json` before dispatch. Under `data.oauth`, `headroom_seats` sums the minimum known remaining fraction on each seat. `partial_visibility` flags missing windows and `seats_missing_five_hour` counts missing short readings. Use `full_window_headroom_seats` for conservative scheduling. It counts only seats reporting both windows.

| Conservative headroom | Recommended new heavy workers |
| --- | --- |
| Zero | Pause dispatch immediately |
| Below 0.5 twice in succession | Limit to one |
| 0.5 to below 0.75 | Keep the previous limit |
| At least 0.75 | Allow up to three |

### Prepare or launch a new Orca / ACP session

`quotaswitch prepare-session` handles both explicit model/agent pins and subscription-only Orca worker routing:

1. **Explicit Antigravity ACP model pin (`--model <id>`):**
   Run `quotaswitch prepare-session --model gemini-4-neon --session job-42 --readonly --json` to preview. Neon and Carbon use `gemini`, Claude and ACP GPT use `3p`. Both windows must be present and fresh within two minutes. The lower percentage controls selection. Switch from Ultra below 10% to Free at 20% or more. Return to Ultra at 25%. Explicit model pins never fall back across providers or rewrite `--model`. The command checks the shared CLI identity and never restarts Desktop:
   - Omit `--readonly` immediately before launching a new process. Queue on a nonzero exit, including missing quota, a changed identity, a busy lease, or a running `agy` process that would require a cross-account switch.
   - On success start the child and verify its identity against `data.account_alias`. Within 60 seconds run `quotaswitch prepare-session confirm <lease_id> --session job-42 --json` with the returned `data.lease_id`.
   - If launch fails, run `quotaswitch prepare-session rollback <lease_id> --session job-42 --json` within the same lease. A changed login, running process, expired lease, or different session prevents restoring the previous account.

2. **Explicit Devin Max selection (`--agent devin [--model <uid|alias>]`):**
   Run `quotaswitch prepare-session --agent devin --model claude-opus-5-5-high --session job-42 --readonly --json` (or `quotaswitch devin usage --json` / `quotaswitch dash --json`) to inspect local Devin CLI subscription status. QuotaSwitch uses supported Devin CLI interfaces only (`devin auth status --process-model in-process` and the CLI `/usage` command in an isolated ephemeral session—zero LLM prompts, zero persisted sessions, zero raw credential reads, and never counted as Codex OAuth). It distinguishes `missing`, `logged_out`, `unavailable`, `stale`, and `exhausted` states from `usable` subscription quota, and never infers quota from authentication or `devin models list`.
   - Because Orca rejects `--model` and `--effort` on `--agent devin` (`Agent devin does not support launch-time model selection. Omit --model to run the model from its own config.`), QuotaSwitch keeps `orca_args: ["--agent", "devin"]` and—when `--model` (or `--work hard`) is requested without `--readonly`—atomically updates only `agent.model` in `~/.config/devin/config.json` (`0600`, preserving all hooks/settings/unknown fields, with compare-and-swap rollback if `prepare-session launch` fails) and passes `DEVIN_MODEL` in the child environment. Friendly aliases `opus-5.5-high` and `opus55-high` resolve to `claude-opus-5-5-high`. Reasoning effort is encoded in the Devin model UID, so `--effort` is rejected for Devin.
   - Unknown, stale, or 0% quota blocks launch before touching config so automatic workers never trigger prepaid on-demand overage spend.

3. **Automatic subscription fallback & single-execution Orca launch (`--auto` / `prepare-session launch`):**
   For unpinned Orca launches, QuotaSwitch evaluates subscription pools without touching OpenAI API credit grants or Devin paid overage:
   - **`--work hard`:** **Devin Max `claude-opus-5-5-high`** (when usable and weekly headroom is strictly above the 5% reserve) -> **Antigravity Gemini (`--agent antigravity --model gemini-4-neon --effort high`)** -> **pooled Codex OAuth (`--agent codex --model gpt-6.3-astra --effort xhigh`, preferring 5H-limited seats)**.
   - **`--work coding` (default):** **pooled Codex OAuth (`--agent codex --model gpt-6.3-astra --effort xhigh`, preferring 5H-limited seats)** -> **Antigravity Gemini (`gemini-4-neon` `high`)** -> **native Devin (`--agent devin`)**.
   - **`--work creative` / `research` / `coordination`:** **Antigravity Gemini (`gemini-4-neon` `high`)** -> **native Devin (`--agent devin`)** (never Codex).

   ```shell
   # Preview automatic pool selection for hard vs coding vs creative work
   quotaswitch prepare-session --auto --work hard --readonly --json
   quotaswitch prepare-session --auto --work coding --readonly --json
   quotaswitch prepare-session --auto --work creative --readonly --json

   # Route and execute a hard-task Orca worker (prefers Devin claude-opus-5-5-high, falls back cleanly)
   quotaswitch prepare-session launch --auto --work hard --session item-123-hard --json -- \
     orchestration worker-start --environment local --worktree new-child --name task-hard --spec-file ./spec.md --json

   # Explicit Devin Claude Opus 5.5 High launch via Orca CLI (configures agent.model atomically, omits --model from orca argv)
   quotaswitch prepare-session launch --agent devin --model claude-opus-5-5-high --session item-123-devin --json -- \
     orchestration worker-start --environment local --worktree current --spec-file ./spec.md --json
   ```

   - `--work creative|research|coordination` skips pooled GPT (`ineligible_for_<work>`) and falls back directly from Gemini to native Devin when Gemini is unavailable.
   - All fallback checks happen strictly pre-launch. Once `orca` is invoked, QuotaSwitch never retries on another pool, and `--session <id>` records a 7-day single-execution hash in `launches.json` (`0600`) so duplicate calls cannot spawn a second worker for the same job.
   - Limitations: `Orca.app` has no global pre-launch hook when callers invoke bare `orca orchestration worker-start` directly; fleet coordinators (such as `bot:Lead` and Domain Leads) route eligible worker starts through `quotaswitch prepare-session launch` (or `prepare-session --auto` / `--agent devin`). Devin CLI exposes subscription quota through its interactive `/usage` slash command rather than a standalone `devin usage --json` subcommand, so live uncached Devin probes take ~3–4s on Unix PTYs and are cached for 60s (`ErrPTYUnsupported` on Windows).

Use one shared QuotaSwitch home on the host. All launchers must follow the lease protocol. The OS lock serializes decisions and the lease covers the gap before launch confirmation. Keep cross-account launches serialized. An independent manual login can invalidate a lease. Existing sessions have no private credential namespace.

### Recover idle pre-switch Orca `agy acp` sessions (opt-in)

An already-running `agy acp` process keeps the credential it loaded at startup in memory until that process exits. `quotaswitch status` warns whenever running `agy acp` processes predate the last account switch (`stale_agy` / `stale_agy_pids`).

To recycle **only confirmed-idle** pre-switch Orca `agy acp` processes without restarting Orca or disturbing active work:

```shell
# Preview which pre-switch agy acp PIDs are confirmed idle vs skipped (zero mutations)
quotaswitch status --recover-idle-agy --dry-run

# Gracefully terminate confirmed-idle pre-switch Orca agy acp sessions (SIGTERM)
quotaswitch status --recover-idle-agy

# Or combine with switch / rotate
quotaswitch rotate --recover-idle-agy
```

Safety guarantees (strictly opt-in, OFF by default):
- Queries `orca worktree ps --environment local --json` and maps each `agy acp` session directory hash (`sha256(orcaSessionId)[:32]`) to its live Orca session record.
- Only signals processes whose Orca session is confirmed `done` or `idle` with no active tool call and no live/working child subagents or background commands, and re-verifies PID start time + Orca idle state right before sending `SIGTERM`.
- Always skips `working` sessions, unknown/unlisted sessions, non-Orca `agy` CLI processes, and the caller's own PID / ancestor PID chain (failing closed if `orca` is unavailable). Orca transparently respawns a fresh `agy acp` using the active account on the next message.

### Refresh background LaunchAgents after upgrades

On macOS, `make install` performs an atomic binary swap in `$(PREFIX)/bin` and automatically runs `quotaswitch service restart --if-loaded --binary $(PREFIX)/bin/quotaswitch` so loaded `com.lfan.quotaswitch-autoswitch` and `com.lfan.quotaswitch-gateway` LaunchAgents are kickstarted onto the new binary:

```shell
quotaswitch service status               # inspect loaded LaunchAgents
quotaswitch service restart --dry-run    # preview loaded LaunchAgents that would be kickstarted
quotaswitch service restart              # kickstart loaded LaunchAgents
```

### Read local health transitions

Run `quotaswitch health events --json` from one consumer. Successful output acknowledges `data.events` in the local health file. Empty polls return an empty list. Auth failures isolate a seat. The gateway's minute sampler retries once after at least a minute, skips refresh of an active Codex seat in use, and reports `reauth_needed` after rejection. Network errors are separate. Recovery clears the incident. Positive balances emit one reminder in each 7-, 3- and 1-day window, rounding remaining days up.

Run `quotaswitch health probe --listen 127.0.0.1:18455 --json` from the host supervisor every minute. For a custom gateway credential inject `QUOTASWITCH_GATEWAY_API_KEY` through the supervisor's secret store. The probe checks `HEAD /healthz` and authenticated `GET /v1/routing` without inference. Inspect `healthz`, `authenticated_routing`, `health_write_failed` and `oauth_candidates` separately. Zero candidates means pause dispatch. Any supervisor restart policy should verify service ownership and require three consecutive liveness failures. The probe itself never restarts a process.

## Updates

After `list`, `switch`, `status`, or `usage`, `quotaswitch` checks the published npm version at most once every 24 hours. In an interactive terminal it asks `Update now? [y/N]`; non-interactive runs print the update commands. Live views and `--json` do not check. Failures are silent.

- Go/source installs update through `go install github.com/lifan-builds/quotaswitch/cmd/quotaswitch@latest`.
- Standalone Linux/macOS binaries download the matching GitHub release asset and verify its SHA-256 checksum before replacing the executable.
- Windows standalone installs and unsupported platforms print the manual `go install` update command.
- Declining suppresses the prompt for that published version.
- Checksums protect against corrupted downloads, not a compromised GitHub release.

`quotaswitch version --check` forces an immediate check without applying an update. The check only fetches `quotaswitch` metadata from `registry.npmjs.org`; it sends no account or token data. The result is cached in `update-check.json` (`0600`). Disable automatic checks with `QUOTASWITCH_NO_UPDATE_CHECK=1`.

## JSON output

`list`, `add`, `login`, `switch`, `rotate`, `remove`, `current`, `status`, `usage`, `config`, `import`, `export`, `path`, and `version` support `--json`. Every response is one versioned envelope on stdout; warnings go to stderr.

Example (`quotaswitch list --json`):

```json
{
  "schema_version": 1,
  "command": "list",
  "data": {
    "accounts": [
      {
        "number": 1,
        "id": "acct_cb5897f277",
        "active": true,
        "stored": true,
        "email": "user@example.com",
        "alias": "personal",
        "auth_method": "consumer",
        "expires_at": "2026-10-20T23:02:46.46381726+07:00",
        "expired": false,
        "added_at": "2026-10-20T15:58:44Z",
        "plan": "Pro",
        "usage": {
          "five_hour": {
            "remaining_percent": 75,
            "resets_at": "2026-10-22T18:25:48Z"
          },
          "weekly": {
            "remaining_percent": 50,
            "resets_at": "2026-10-29T13:25:48Z"
          },
          "updated_at": "2026-10-22T13:25:47Z"
        }
      }
    ],
    "current": {
      "number": 1,
      "id": "acct_cb5897f277",
      "active": true,
      "stored": true,
      "email": "user@example.com",
      "plan": "Pro"
    }
  }
}
```

Usage and operation errors use the same envelope:

```json
{
  "schema_version": 1,
  "command": "list",
  "error": {
    "code": "usage",
    "message": "list takes no arguments",
    "hint": "Run `quotaswitch list --help` for help and examples."
  }
}
```

`command` is always the canonical command name, even when an alias is used. `plan` and `usage` are omitted when quota data is unavailable. `usage_error` carries a short stable code (`missing_auth`, `auth`, `forbidden`, `unsupported`, `timeout`, `network`, `invalid_response`, `refresh_failed`, or `http_<status>`); `usage.stale: true` marks cached values retained after a failed refresh. Each `five_hour`/`weekly` window may include a `group` field naming the quota group that supplied the limiting value.

`usage --json` returns `account`, `email`, `plan`, `updated_at`, `sample` and `groups` under `data`. The `sample` includes `model`, `model_source`, `expected_group`, `sampled_group`, `source`, `sampled_at`, `fallback`, `warnings` and two windows, `five_hour` and `weekly`. Each window includes `status` (`ok` or `missing`), `remaining_percent` and, when present, `bucket_id` and `resets_at`. Both windows share the sample’s group, source and timestamp. Each group has a `name`, `model_group`, `description`, and `buckets`; each bucket has `id`, `name`, `window` (`5h`/`weekly`), `remaining_fraction`, `remaining_percent`, and `reset_time`. `usage --all --json` returns an `accounts` array with the same group data plus `usage_error`. `config live --json` returns `live_interval_seconds`.

Stable error codes include `usage`, `account_not_found`, `ambiguous_query`, `previous_not_found`, `credential_not_found`, `credential_error`, `credential_write_failed`, `backup_error`, `registry_error`, `state_uncertain`, `oauth_error`, `quota_error`, `import_failed`, `invalid_credential`, `export_failed`, `clean_failed`, `confirmation_required`, `confirmation_declined`, `selection_failed`, `input_error`, `agy_not_found`, `state_conflict`, `update_check_failed`, and `output_error`.

`ambiguous_query` errors include a `candidates` array with account IDs, emails, and aliases. Hints are included when there is a concrete recovery step. `import` and `export` JSON responses include a `files` array with per-file outcomes and a `summary` object; `import` keeps the `imported` account array, and `export` keeps the `exported` array.

## Exit codes

| Code | Meaning |
|------|---------|
| `0` | Success |
| `1` | Operation failed (no stored account, corrupt credential, OAuth failure, and similar) |
| `2` | Usage error (unknown command or flag, wrong argument count, missing selector) |

Usage errors print `error:`, the command's `Usage:` block, and a `hint:` on stderr.

## Environment variables

| Variable | Purpose |
|----------|---------|
| `QUOTASWITCH_HOME` | Override the config home, including the registry and native Codex store |
| `AGY_AUTH_HOME` | Legacy config-home override, used when `QUOTASWITCH_HOME` is absent |
| `CODEX_SWITCHER_HOME` | Explicit Codex account-directory override (takes precedence over config-home overrides) |
| `CODEX_HOME` | Codex live-auth/session directory, normally `~/.codex` |
| `QUOTASWITCH_STORAGE=file` | Disable keyring access and use only the file backend |
| `AGY_AUTH_AGY_TOKEN_FILE` | Override the agy fallback token path |
| `AGY_AUTH_CLIENT_ID` | Override the OAuth client ID |
| `AGY_AUTH_CLIENT_SECRET` | Override the OAuth client secret |
| `AGY_AUTH_PROJECT_ID` | Override the Code Assist project ID used for quota lookups |
| `QUOTASWITCH_NO_UPDATE_CHECK=1` | Disable automatic update checks |

## Limitations

- **Restart agy after switching.** Existing sessions do not pick up the new credential.
- `quotaswitch` is unofficial and can break when Antigravity changes its credential format or OAuth client.
- Plan and quota display depend on undocumented Code Assist endpoints. If an endpoint or project context changes, the command reports a stable quota error or unavailable row instead of failing the account list; `--no-usage` skips the lookup.
- Per-model IDs are provider-specific and may change when Antigravity updates its catalog.
- The direct OAuth flow targets personal Google accounts (`auth_method: consumer`). For enterprise or custom sign-in flows, sign in with `agy` first and use `quotaswitch add`.
- Account snapshots and active-credential backups are encrypted with a local key file, not with your OS login keyring. Protect `encryption.key` and back it up separately; losing it makes the snapshots unrecoverable.
- Exported credential files are intentionally plaintext. Delete them after use.
- The keyring is protected by your OS login keyring. On Linux, a locked or unresponsive keyring falls back to the file mirror after a short timeout.

See [internals](internals.md) for implementation details and [security](../SECURITY.md) for the trust model.
