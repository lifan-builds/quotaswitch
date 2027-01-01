# Isolated CLI Status, Paths & Listing

## Sub-features
- Version attribution (`version`)
- Path resolution (`account path --json`)
- Empty-state readiness (`account status --json`, `account list --json`, `account list --provider codex --json`)

## How to get to it (user POV)
A user runs `quotaswitch` on a fresh machine to inspect storage locations and verify health before adding accounts.

## Driving it with CLI
```bash
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" "$QS_SCRATCH/quotaswitch" account path --json > "$QS_EVIDENCE/paths.json"
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" "$QS_SCRATCH/quotaswitch" account list --json > "$QS_EVIDENCE/list.json"
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" "$QS_SCRATCH/quotaswitch" account list --provider codex --json > "$QS_EVIDENCE/codex-list.json"
```
Verify: All commands exit `0`, return valid JSON, and every path points inside `$QS_SCRATCH`.

## Gotchas
- Never omit `HOME`/`QUOTASWITCH_HOME`/`CODEX_HOME`, or commands will read real user credentials or touch `~/.codex/auth.json`.
