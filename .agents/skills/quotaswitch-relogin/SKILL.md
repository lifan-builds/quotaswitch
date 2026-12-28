---
name: quotaswitch-relogin
description: Renew logged-out OpenAI Codex accounts via Quotaswitch OAuth, Agent Autofill OTPs, and direct FMU browser automation while preserving each email, workspace, and active account. Use for requested single-seat or batch reauthentication and automatic invalid-seat recovery on macOS.
---

# Quotaswitch Codex Re-Login

Renew logged-out seats (`auth_status=invalid`, gateway `reauth_needed`, or `usage_error` in `refresh_failed`, `auth`, `missing_auth`; quota exhaustion is separate) using the turnkey direct in-process FMU driver (`--driver direct`, default — no helper GPT seat or sandboxed `gpt-delegate` worker required) while preserving row IDs, aliases, emails, `auth_data.account_id`, and active seat selection.

```bash
SCRIPT="/Users/lfan/Project/quotaswitch/.agents/skills/quotaswitch-relogin/scripts/relogin.py"
python3 "$SCRIPT" plan                                # inspect invalid/reauth_needed seats
python3 "$SCRIPT" run --account <query> --no-activate # turnkey single-seat relogin
python3 "$SCRIPT" run-all                             # batch relogin all invalid seats (12s pacing, --no-activate)
python3 "$SCRIPT" run --all-invalid                   # alias for batch mode (`run -h` for flags)
```

## Invariants

- **Cross-process serialization & pacing:** `relogin.py` acquires `<QUOTASWITCH_HOME>/relogin.lock` (`0600`) before planning or opening Chrome so concurrent manual runs and daemon auto-relogin never collide on Chrome or `localhost:1455`. Batch runs process seats strictly sequentially with 12s inter-seat pacing (`--delay 12`) and emit a structured `recovered` vs `hard_stopped` summary.
- **Direct FMU driver & automatic invalid-seat recovery:** Default `--driver direct` runs FMU + `fill-otp` + `resend-otp` directly in-process (fixing sandboxed `gpt-delegate cua` `worker_partial` failures and working even when 0/10 seats are healthy). `quotaswitch` (`gateway serve` and `rotate --watch`) automatically invokes `relogin.py run --account <id> --no-activate` via `AutoReloginer` (`auto_relogin_runner.lock` + `auto_relogin_state.json`, 15m cooldown, max 2 attempts per token fingerprint; set `QUOTASWITCH_AUTO_RELOGIN=0` to disable). Legacy `--driver cua` remains available as an opt-in fallback when a healthy helper seat exists.
- **Store & backups:** Native store `~/Library/Application Support/quotaswitch/codex/accounts.json` (`QUOTASWITCH_HOME`/`AGY_AUTH_HOME`/`CODEX_SWITCHER_HOME`). `relogin.py backup` snapshots `accounts.json` and `~/.codex/auth.json` (`0700`/`0600`) first; never restore an older whole-file backup over accounts already renewed in the current run.
- **Isolated staging & active-account preservation:** Groups rows by email (`prompt=login` on first workspace, reusing browser session for siblings), stages in an isolated `0700` `QUOTASWITCH_HOME` without activating, and merges under `accounts.lock` only after verifying `email` + `auth_data.account_id`. `--no-activate` (default on `run-all` / `--all-invalid` and daemon auto-relogin) preserves both `active_account_id` and live `~/.codex/auth.json`. See [references/recovery.md](references/recovery.md) for interrupted checkpoints and active-seat coordination.
- **Zero-leak OTP, resend pacing & hard stops:** `relogin.py fill-otp` fetches the 6-digit code from `agent-autofill` (`codex-switcher-relogin`, 5m window) in memory, records hash-only consumed markers in `relogin-otp-state.json` (`0600`), and submits it with `FMU_LOG=0`—never print OAuth URLs, callbacks, tokens, or OTPs. Always route resends through `relogin.py resend-otp` (60s cooldown, max 2/10m, honors HTTP 429 / `Retry-After`). CAPTCHA, Google 2FA, password-only screens, or ambiguous multi-workspace choices hard-stop immediately, keeping only blocked tabs open for the user.
- **Callback listener lifetime:** `start_staged_codex_login` runs `quotaswitch codex login --no-activate --no-browser --timeout 600s` on `localhost:1455`, monitors listener liveness throughout browser automation, and cleans up deterministically on completion or abort.
- **Runtime binaries:** Broker calls use the uv-installed `/opt/homebrew/bin/agent-autofill`; browser automation uses the `fmu` CLI and its JSON stdin protocol.
