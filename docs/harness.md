# Repository Harness

`cmd/harness` (`internal/harness`) runs the secret scan, contract fixtures, gofmt, vet, build and tests.

```shell
make verify                 # fast gate
make verify-full            # + -race + current-target npm smoke
make verify-ci              # CI parity: shuffled -race + all-target npm pack
make hooks                  # enable .githooks/ (pre-commit)
go run ./cmd/harness list   # authoritative profiles and fixtures
```

`harness/fixtures/` holds external credential/registry fixtures validated by `harness contracts`; update only when external schemas change.

Related: [ADRs](adr/README.md) · [Development](development.md) · [Internals](internals.md) · [Release](release.md) · [AGENTS.md](../AGENTS.md)
