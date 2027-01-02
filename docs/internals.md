# External System Contracts & Recovery

Non-discoverable external protocol contracts `quotaswitch` relies on (see Go source for internals).

## Antigravity CLI Keyring & Fallback

- `agy` uses `github.com/zalando/go-keyring` (`service=gemini`, `user=antigravity`; Linux Secret Service `org.freedesktop.Secret.Generic`, label `Password for 'antigravity' on 'gemini'`; macOS Keychain; Windows Credential Manager).
- File mirror: `$HOME/.gemini/antigravity-cli/antigravity-oauth-token`. Because `agy` falls back to the file after a keyring timeout, `switch agy`/`login agy` write both stores. Linux `go-keyring` `Set` uses `CreateItem(..., replace=true)` in place.

## Code Assist User-Agent Quirk

`daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary` returns all quota groups (Gemini + Claude/GPT) only for `User-Agent: antigravity/cli/<version>`; generic UAs omit Gemini groups. Keep `usage.DefaultUserAgent` on `antigravity/cli/...`.

## OAuth Client Rotation & `--via-agy` Isolation

Repo stores only SHA-256 hashes of `agy`'s public OAuth client ID/secret (discovered at runtime from `agy` or `language_server`; override via `AGY_AUTH_CLIENT_ID`/`AGY_AUTH_CLIENT_SECRET`). When Google rotates them:

```shell
strings "$(command -v agy)" | grep -oE 'GOCSPX-[A-Za-z0-9_-]+|[0-9]+-[a-z0-9]+\.apps\.googleusercontent\.com' | sort -u
printf %s '<client-id>' | sha256sum
printf %s '<client-secret>' | sha256sum
```

Update `antigravityClientIDHash`/`antigravityClientSecretHash` in `internal/oauth/oauth.go` (hashes only) and verify with `quotaswitch login agy --no-browser` + `go test ./internal/oauth`.

`login agy --via-agy` clears `DBUS_SESSION_BUS_ADDRESS` and `XDG_RUNTIME_DIR` in a temp `HOME` so `agy` writes the file mirror instead of mutating the live OS keyring mid-login.

## Antigravity Desktop Sessions & Registry Recovery

- User data: `~/.config/Antigravity/` (Linux), `~/Library/Application Support/Antigravity` (macOS), `%APPDATA%\Antigravity` (Windows).
- Swapped files: `Cookies`, `Cookies-journal`, `Local Storage/leveldb/`, `app_storage.json`, `Preferences`. Linux Chromium encrypts cookies with a per-user Secret Service key (`application: Antigravity`, `schema: chrome_libsecret_os_crypt_password_v2`), so snapshots decrypt across swaps on the same host.
- Swapping SQLite/LevelDB while Desktop runs risks WAL corruption; without `--relaunch`, Desktop swaps defer with a warning.
- `accounts/<id>.json` encrypted snapshots are authoritative and paired with `encryption.key` (`account status --json` prints both paths).
