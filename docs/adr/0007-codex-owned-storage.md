# ADR-0007: Quotaswitch-owned Codex account storage

- **Status:** Accepted | **Date:** 2026-11-14 | **Related:** [ADR-0003](0003-unified-codex-provider-support.md)

## Context

New Quotaswitch installations should not depend on retired Codex Switcher's directory while keeping existing single-use refresh tokens and accounts usable.

## Decision

Default new installations to `<os.UserConfigDir()/quotaswitch>/codex/accounts.json` with override precedence `CODEX_SWITCHER_HOME` > `QUOTASWITCH_HOME` > `AGY_AUTH_HOME`. Without overrides, prefer the native file and fall back in place to an existing legacy store when absent—never copy or delete credentials during path resolution. Preserve schema/atomic private writes and add `codex login --no-activate` so renewed identities save without touching live auth (active-seat renewal still requires runtime coordination).

## Consequences

Native stores belong to Quotaswitch without forced migration; explicit homes isolate staged logins/tests; Codex storage remains private plaintext JSON separate from encrypted Antigravity snapshots.
