---
name: verify-quotaswitch
description: "End-to-end verification for QuotaSwitch (Go CLI, isolated local OpenAI-compatible gateway, and repo guard harness). Use whenever proving behavior changes in quotaswitch."
disable-model-invocation: true
triggers: [user]
---

# Verify QuotaSwitch

Never touch the user's live `~/.codex/auth.json`, OS Keychain, or active `127.0.0.1:18455` gateway during verification.

## Launch

Build the local checkout binary and isolate all state directories:

```bash
export QS_EVIDENCE="${TMPDIR:-/tmp}/verify-qs-evidence-$(date +%s)"
export QS_SCRATCH="$(mktemp -d "${TMPDIR:-/tmp}/verify-qs-scratch.XXXXXX")"
mkdir -p "$QS_EVIDENCE" "$QS_SCRATCH/home" "$QS_SCRATCH/qs" "$QS_SCRATCH/codex"
export QUOTASWITCH_STORAGE=file
unset AGY_AUTH_KEYRING_TEST CODEX_SWITCHER_HOME AGY_AUTH_AGY_TOKEN_FILE
go build -o "$QS_SCRATCH/quotaswitch" ./cmd/quotaswitch
```

Run every CLI and gateway command with `HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex"`.

## Doctor

```bash
HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" \
  "$QS_SCRATCH/quotaswitch" version > "$QS_EVIDENCE/version.txt"
HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" \
  "$QS_SCRATCH/quotaswitch" account status --json > "$QS_EVIDENCE/status.json"
```
Verify exit code `0`, valid JSON, and `"Based on QuotaSwitch"` attribution in `version.txt`.

## Drive

- **CLI inventory & paths:** Run `account path --json`, `account list --json`, and `account list --provider codex --json` in the isolated home and confirm all paths resolve inside `$QS_SCRATCH`.
- **Isolated local gateway:** Start `gateway serve --listen 127.0.0.1:${QS_PORT} --api-key verify-secret` on an ephemeral port (never `18455`), wait for `GET /v1/models` with `Authorization: Bearer verify-secret` to return HTTP `200`, and verify unauthorized requests without the bearer key are rejected (`401`).
- **Repo verification suite:** Run `make verify` (format, secret scan, contract fixtures, vet, build, tests).

See [features/README.md](features/README.md) for per-feature user POV flows.

## Evidence

Store outputs in `$QS_EVIDENCE/`:
- `version.txt`, `status.json`, `paths.json`
- `gateway-models.json` + `gateway-unauth.status` (proving auth enforcement & model catalog response)
- `make-verify.txt`

## Cleanup

```bash
[ -n "${QS_GW_PID:-}" ] && kill "$QS_GW_PID" 2>/dev/null || true
rm -rf "$QS_SCRATCH"
ls -la "$QS_EVIDENCE"
```
Confirm `$QS_EVIDENCE` survives teardown and only the ephemeral gateway PID was stopped.
