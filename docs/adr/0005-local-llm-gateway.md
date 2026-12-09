# ADR-0005: Local LLM gateway for pooled Codex and Antigravity models

- **Status:** Accepted | **Date:** 2026-11-08 | **Related:** [`docs/adr/0003-unified-codex-provider-support.md`](0003-unified-codex-provider-support.md)

## Context

Codex and Antigravity quotas were siloed in their own apps, while Antigravity's `language_server` supports an OpenAI-compatible gateway configured via `~/.antigravity/settings.json` (`gateway` + `models`).

## Decision

Add `internal/gateway` on `127.0.0.1:18455`:
1. Route GPT/Codex slugs to `chatgpt.com/backend-api/codex/responses` (Codex pool) and `gemini-*`/`claude-*`/`gpt-oss-*` to CloudCode `v1internal:streamGenerateContent` (Antigravity pool).
2. Refresh once on 401; cool down and fail over to the next pooled account on 401/403/429/5xx or quota errors.
3. Emit exactly one choice per streamed chunk with usage on the final chunk (`language_server`'s OpenAI converter rejects choice-less chunks).
4. `gateway enable`/`disable` manage `~/.antigravity/settings.json` (preserving other keys with a one-time backup) and the `com.lfan.quotaswitch-gateway` LaunchAgent.

## Consequences

GPT and pooled Antigravity models work inside Antigravity across all accounts; upstream private endpoints may drift, and Antigravity depends on the local gateway while enabled (`gateway disable` reverts).
