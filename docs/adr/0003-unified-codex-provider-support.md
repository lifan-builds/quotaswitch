# ADR-0003: Unified OpenAI Codex provider support

- **Status:** Accepted | **Date:** 2026-11-08 | **Related:** [`docs/harness.md`](../harness.md)

## Context

Running separate daemons (`agy-auth` + Tauri `codex-switcher`) duplicated monitoring and memory overhead. OpenAI Codex uses single-use rotating OAuth `refresh_token`s in `~/.codex/auth.json`, while `codex-switcher` stored multi-workspace accounts in `~/.codex-switcher/accounts.json` (`auth_mode: "chat_g_p_t"` | `"api_key"`). Importing Codex accounts into a custom vault would break compatibility with existing stores.

## Decision

Add `internal/codex` with atomic, schema-compatible read/write of `~/.codex-switcher/accounts.json` and `~/.codex/auth.json`, reconciling rotated live tokens before switching so background checks never invalidate active sessions. Include PKCE S256 login (`app_EMoamEEZ73f0CkXaXp7hrann`), `wham/usage` quota checks, process coordination, and interrupted rollout continuation (`codex://threads/<id>`). Expose `codex` subcommands and `--provider=agy|codex|all` (`agy` CLI default for compatibility; `all` in the LaunchAgent), enforced by `internal/harness/lint`.

## Consequences

One lightweight Go CLI and LaunchAgent auto-rotates both Antigravity and Codex with zero migration and multi-workspace email disambiguation.
