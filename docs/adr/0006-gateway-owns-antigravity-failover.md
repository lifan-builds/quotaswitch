# ADR-0006: Gateway owns automatic Antigravity failover

- **Status:** Accepted | **Date:** 2026-11-08 | **Related:** [Local gateway](0005-local-llm-gateway.md)

## Context

With gateway mode enabled, the native watcher still switched the Hub to Gemini and restarted `language_server`, even though native account quota does not govern pooled gateway models.

## Decision

When Desktop settings configure an enabled gateway URL, ordinary Antigravity rotation and live-picker auto-switching defer to the gateway—preserving model selection, live credential, and Desktop process—and reload settings each cycle. Codex rotation still runs under `--provider=all`; `rotate --force` skips Claude/Gemini selection while gateway mode is active.

## Consequences

Gateway GPT selections are never overwritten by the native waterfall; disabling gateway mode restores native rotation (`internal/cli/gateway_rotation_test.go`).
