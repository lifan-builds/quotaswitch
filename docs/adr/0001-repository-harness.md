# ADR-0001: Adopt a repository harness with mechanical guardrails

- **Status:** Accepted | **Date:** 2026-10-21 | **Related:** [Harness](../harness.md), [Internals](../internals.md)

## Context

`agy-auth` handles long-lived OAuth refresh tokens and active credentials and is maintained with coding agents. Prose-only guidance is probabilistic and cannot mechanically stop token leaks, non-atomic writes, unsafe permissions, or boundary/contract drift. Standard linters alone cannot express repo-specific credential invariants, while full kit copies add unnecessary loop-engineering overhead.

## Decision

Adopt a small, repository-local Go harness (`cmd/harness`, `internal/harness`) sharing `fast`/`full`/`ci` profiles between local dev and CI: custom AST lints (output/JSON, keyring boundary, atomic writes, permissions, architecture, panics, `os.Exit`, test isolation), secret scanner, docs/version checks, credential/registry contract fixtures, doctor, and opt-in Conventional Commits/pre-commit hooks (`go run ./cmd/harness list`).

Explicitly **exclude loop engineering** (no execution-plan controller, task authority, repair loop, workspace manager, or autonomous harness edits) and defer separate oracle registries. Humans retain judgment and publication authority.

## Consequences

Unsafe changes fail locally and in CI with identical rules; contract drift is caught mechanically; harness code itself is safety-critical and requires tests and restraint so every rule earns its keep.
