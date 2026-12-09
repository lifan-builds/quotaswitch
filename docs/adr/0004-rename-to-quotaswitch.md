# ADR-0004: Rename project and CLI to quotaswitch

- **Status:** Accepted | **Date:** 2026-11-08 | **Related:** [`docs/adr/0003-unified-codex-provider-support.md`](0003-unified-codex-provider-support.md)

## Context

After unifying Antigravity and Codex switching, the Antigravity-only `agy-auth` name no longer fit the tool's scope.

## Decision

1. Rename repo (`lifan-builds/quotaswitch`), Go module, unscoped npm package, and primary CLI to `quotaswitch`; keep `agy-auth` as a secondary bin alias.
2. Preserve vault and config compatibility: keep `snapshotPrefix = "agy-auth-encrypted:v1:"` in `internal/agy/snapshot.go`, check `QUOTASWITCH_*` before `AGY_AUTH_*`, and fall back from `<UserConfigDir>/quotaswitch` to `<UserConfigDir>/agy-auth` when an unmigrated legacy registry exists.

## Consequences

Provider-agnostic branding and unscoped `npx quotaswitch` with zero breaking impact on existing vaults or `agy-auth` scripts; historical ADRs (`0001`–`0003`) retain `agy-auth` wording.
