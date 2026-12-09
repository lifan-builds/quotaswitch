# ADR-0002: Antigravity Desktop support and profile management

- **Status:** Accepted | **Date:** 2026-10-25 | **Related:** [`docs/internals.md`](../internals.md)

## Context

Antigravity Desktop (Electron) keeps its own Chromium session state (cookies, LevelDB local storage, `app_storage.json`), separate from `agy` CLI credentials. Live token injection was rejected because Electron webviews expose no credential hot-swap API, and modifying SQLite/LevelDB while running risks corruption.

## Decision

Support dual-target switching (`--target=all` default, `--target=cli` opt-out) via `internal/desktop`: whitelist-snapshot Desktop auth files under `desktop/<account-id>/`, restore atomically with `0700`/`0600` permissions, block Desktop writes with a warning if Desktop is running without `--relaunch`, and gracefully terminate (`SIGTERM`, 5s wait), swap, and relaunch detached when `--relaunch` is passed.

## Consequences

One command switches CLI and Desktop without cache bloat or SQLite corruption; Desktop profile swaps require restarting the app.
