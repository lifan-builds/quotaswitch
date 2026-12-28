---
name: quotaswitch-relogin
description: Renew logged-out OpenAI Codex accounts via Quotaswitch OAuth, Agent Autofill OTPs, and a healthy GPT helper seat while preserving each email and workspace. Use for requested reauthentication or interrupted login recovery on macOS.
---

# Quotaswitch Codex Re-Login

Renew logged-out seats (`usage_error` in `refresh_failed`, `auth`, `missing_auth`; quota exhaustion is separate) via `gpt-delegate cua` (`gpt-6.2-astra`) while preserving row IDs, aliases, emails, and `auth_data.account_id`.

```bash
SCRIPT="/Users/lfan/Project/quotaswitch/.agents/skills/quotaswitch-relogin/scripts/relogin.py"
python3 "$SCRIPT" plan                    # inspect logged-out seats & helper seat
python3 "$SCRIPT" run                     # backup, stage, delegate OAuth+OTP, verify & merge
python3 "$SCRIPT" run --account <query>   # renew one seat (`run -h` for flags)
```

## Invariants

- **Store & backups:** Native store `~/Library/Application Support/quotaswitch/codex/accounts.json` (`QUOTASWITCH_HOME`/`AGY_AUTH_HOME`/`CODEX_SWITCHER_HOME`). `relogin.py backup` snapshots `accounts.json` and `~/.codex/auth.json` (`0700`/`0600`) first; never restore an older whole-file backup over accounts already renewed in the current run.
- **Helper routing:** Uses a healthy `chat_g_p_t` seat (`>= 2%` remaining or reset credits) via pooled gateway failover or an isolated `0700` `CODEX_HOME`.
- **Isolated staging & merge:** Groups rows by email (`prompt=login` on first workspace, reusing browser session for siblings), stages in an isolated `0700` `QUOTASWITCH_HOME` without activating, and merges under `accounts.lock` only after verifying `email` + `auth_data.account_id`. See [references/recovery.md](references/recovery.md) for interrupted checkpoints and active-seat coordination.
- **Zero-leak OTP & resend pacing:** `relogin.py fill-otp` fetches the 6-digit code from `agent-autofill` (`codex-switcher-relogin`, 5m window) in memory, records hash-only consumed markers in `relogin-otp-state.json` (`0600`), and submits it with `FMU_LOG=0`—never print OAuth URLs, callbacks, tokens, or OTPs. Always route resends through `relogin.py resend-otp` (60s cooldown, max 2/10m, honors HTTP 429 / `Retry-After`). Hand CAPTCHA/unavailable MFA to the user keeping only blocked tabs open.
- **Callback listener lifetime:** `start_staged_codex_login` runs `quotaswitch codex login --no-activate --no-browser --timeout 600s` on `localhost:1455`, monitors listener liveness during CUA delegation, and cleans up deterministically on completion or abort.
- **Runtime binaries:** Broker calls use the uv-installed `/opt/homebrew/bin/agent-autofill`; browser CUA uses the `fmu` CLI and its JSON stdin protocol.
