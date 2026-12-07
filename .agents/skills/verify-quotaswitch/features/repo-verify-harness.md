# Repo Contract & AST Guard Suite

## Sub-features
- Go AST lints (`cmd/harness`), secret scan, contract fixtures, docs links, and version sync
- Race detector check (`make verify-full` before releases)

## How to get to it (user POV)
Maintainers and CI run `make verify` to enforce repo-wide invariants before merging.

## Driving it with Make
```bash
make verify > "$QS_EVIDENCE/make-verify.txt" 2>&1
```
Verify: Exits `0` with zero lint, secret, or fixture violations.

## Gotchas
- Do not run `AGY_AUTH_KEYRING_TEST=1` unless explicitly testing live OS Keychain integration.
