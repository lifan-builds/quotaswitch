# External System Contracts & Recovery

Non-discoverable external protocol quirks that `quotaswitch` relies on (see Go source for internal implementation details).

## Antigravity CLI Keyring & Fallback

- `agy` uses `github.com/zalando/go-keyring` with service `gemini`, user `antigravity` (Linux Secret Service schema `org.freedesktop.Secret.Generic`, label `Password for 'antigravity' on 'gemini'`; macOS Keychain generic password; Windows Credential Manager).
- File fallback: `$HOME/.gemini/antigravity-cli/antigravity-oauth-token`. Because `agy` may write a keyring timeout marker and switch to the file after a keyring error, `quotaswitch` writes both stores on `switch` and `login`.
- Linux `go-keyring` `Set` uses `CreateItem(..., replace=true)` on `(service, username)`, preserving a single item in place.

## Google Code Assist Quota User-Agent Quirk

The Code Assist backend (`daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary`) gates response groups on the `User-Agent` prefix: `antigravity/cli/<version>` returns all quota groups (Gemini + Claude/GPT), whereas a generic `antigravity/quotaswitch/...` client receives only the Claude/GPT group. Keep `usage.DefaultUserAgent` on the `antigravity/cli/...` family.

## OAuth Client Rotation & `--via-agy` Isolation

The repository stores only SHA-256 hashes of the public `agy` OAuth client ID and secret (runtime discovery scans the installed `agy` binary or Antigravity Desktop `language_server`; override via `AGY_AUTH_CLIENT_ID` / `AGY_AUTH_CLIENT_SECRET`).

When Google rotates the client:

```shell
strings "$(command -v agy)" | grep -oE 'GOCSPX-[A-Za-z0-9_-]+|[0-9]+-[a-z0-9]+\.apps\.googleusercontent\.com' | sort -u
printf %s '<client-id>' | sha256sum
printf %s '<client-secret>' | sha256sum
```

Update `antigravityClientIDHash` and `antigravityClientSecretHash` in `internal/oauth/oauth.go` (hashes only, never raw values) and verify with `quotaswitch login --no-browser` and `go test ./internal/oauth`.

`login --via-agy` clears `DBUS_SESSION_BUS_ADDRESS` and `XDG_RUNTIME_DIR` inside a temporary `HOME` so `agy` writes to the file mirror instead of overwriting the live OS keyring mid-login.

## Antigravity Desktop Electron Sessions

- User data directories: `~/.config/Antigravity/` (Linux), `~/Library/Application Support/Antigravity` (macOS), `%APPDATA%\Antigravity` (Windows).
- Swapped session files: `Cookies`, `Cookies-journal`, `Local Storage/leveldb/`, `app_storage.json`, `Preferences`.
- On Linux, Chromium encrypts cookies with a per-user Secret Service key (`application: Antigravity`, `schema: chrome_libsecret_os_crypt_password_v2`), so snapshotted profiles decrypt transparently across swaps on the same machine.
- Swapping SQLite/LevelDB files while Antigravity Desktop runs risks WAL corruption; without `--relaunch`, Desktop profile updates defer with a warning.

## Registry Recovery

Account snapshots (`accounts/<id>.json`) are authoritative; rebuild a lost or corrupted `registry.json` with:

```shell
quotaswitch import --purge
```
