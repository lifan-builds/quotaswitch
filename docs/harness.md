# Repository Harness

`cmd/harness` (`internal/harness`) mechanically enforces AST lints, secret scanning, doc link/version parity, contract fixtures, and commit format.

```shell
make verify        # fast gate: format, AST lints, secrets, docs, contracts, vet, build, short tests
make verify-full   # adds -race + current-target npm smoke
make verify-ci     # CI parity: shuffled -race + all-target npm packaging
make hooks         # enables .githooks/ (pre-commit fast verify + Conventional Commits)
go run ./cmd/harness list   # authoritative list of profiles, AST rules, and contract fixtures
```

`harness/fixtures/` contains hand-maintained external credential/registry fixtures validated by `harness contracts`; update only when external schemas change.

Related: [ADRs](adr/README.md) · [Development](development.md) · [Internals](internals.md) · [Release](release.md) · [AGENTS.md](../AGENTS.md)
