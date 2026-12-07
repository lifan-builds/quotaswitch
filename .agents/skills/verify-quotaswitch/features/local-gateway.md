# Local OpenAI-Compatible Gateway & Auth

## Sub-features
- Ephemeral loopback binding (`gateway serve --listen 127.0.0.1:<port>`)
- Bearer API key enforcement (`401` without key, `200` with key)
- `/v1/models` catalog response

## How to get to it (user POV)
An agent client points its OpenAI-compatible base URL at `quotaswitch gateway serve` and queries `/v1/models`.

## Driving it with HTTP + curl
Pick a free loopback port `QS_PORT`, launch the server in the background, and probe both auth states:
```bash
env HOME="$QS_SCRATCH/home" QUOTASWITCH_HOME="$QS_SCRATCH/qs" CODEX_HOME="$QS_SCRATCH/codex" \
  "$QS_SCRATCH/quotaswitch" gateway serve --listen "127.0.0.1:${QS_PORT}" --api-key verify-secret \
  > "$QS_SCRATCH/gw.log" 2>&1 &
QS_GW_PID=$!
# Poll until ready, then:
curl -sS -o "$QS_EVIDENCE/gateway-models.json" -w '%{http_code}\n' \
  -H "Authorization: Bearer verify-secret" "http://127.0.0.1:${QS_PORT}/v1/models" > "$QS_EVIDENCE/gateway-auth.status"
curl -sS -o /dev/null -w '%{http_code}\n' "http://127.0.0.1:${QS_PORT}/v1/models" > "$QS_EVIDENCE/gateway-unauth.status"
```
Verify: `gateway-auth.status` is `200`, `gateway-models.json` contains `"data"`, and `gateway-unauth.status` is `401`.

## Gotchas
- Never bind `127.0.0.1:18455` or stop `com.lfan.quotaswitch-gateway` during verification.
- Always kill `$QS_GW_PID` in cleanup (even on failure).
