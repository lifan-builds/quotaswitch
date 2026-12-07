# Isolated CLI Status, Paths & Listing

## Sub-features
- Version attribution (`version`)
- Path resolution (`paths --json`)
- Empty-state readiness (`status --json`, `list --json`, `codex list --json`)

## How to get to it (user POV)
A user runs `quotaswitch` on a fresh machine to inspect storage locations and verify health before adding accounts.

## Driving it with CLI
```bash
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" "$QS_SCRATCH/quotaswitch" paths --json > "$QS_EVIDENCE/paths.json"
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" "$QS_SCRATCH/quotaswitch" list --json > "$QS_EVIDENCE/list.json"
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" "$QS_SCRATCH/quotaswitch" codex list --json > "$QS_EVIDENCE/codex-list.json"
```
Verify: All commands exit `0`, return valid JSON, and every path points inside `$QS_SCRATCH`.

## Gotchas
- Never omit `HOME`/`QUOTASWITCH_HOME`/`CODEX_HOME`, or commands will read real user credentials or touch `~/.codex/auth.json`.
