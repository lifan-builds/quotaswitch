# Repository Harness

`cmd/harness` (`internal/harness`) enforces AST lints, secret scan, doc links/version parity, contract fixtures, and commit format.

```shell
make verify                 # fast gate
make verify-full            # + -race + current-target npm smoke
make verify-ci              # CI parity: shuffled -race + all-target npm pack
make hooks                  # enable .githooks/ (pre-commit + Conventional Commits)
go run ./cmd/harness list   # authoritative profiles, AST rules, and fixtures
```

`harness/fixtures/` holds external credential/registry fixtures validated by `harness contracts`; update only when external schemas change.

Related: [ADRs](adr/README.md) · [Development](development.md) · [Internals](internals.md) · [Release](release.md) · [AGENTS.md](../AGENTS.md)
