# Architecture Decision Records

Record durable architecture, security, public behavior, or release decisions. Supersede accepted ADRs with a new ADR rather than altering their decisions.

| ADR | Status | Decision |
|---|---|---|
| [0001](0001-repository-harness.md) | Accepted | Repository-local Go harness with mechanical guardrails |
| [0002](0002-antigravity-desktop-support.md) | Accepted | Dual-target CLI + Antigravity Desktop switching with `--relaunch` |
| [0003](0003-unified-codex-provider-support.md) | Accepted | Unified OpenAI Codex multi-account switching and quota rotation |
| [0004](0004-rename-to-quotaswitch.md) | Accepted | Rename project/CLI to `quotaswitch` with `agy-auth` alias |
| [0005](0005-local-llm-gateway.md) | Accepted | Local LLM gateway pooling Codex and Antigravity quota |
| [0006](0006-gateway-owns-antigravity-failover.md) | Accepted | Gateway owns Antigravity account failover when enabled |
| [0007](0007-codex-owned-storage.md) | Accepted | Native Quotaswitch Codex storage with legacy fallback |

Related: [Harness](../harness.md) · [Internals](../internals.md)
