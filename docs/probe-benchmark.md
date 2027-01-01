# Silent-Downgrade Probe Benchmark Guide

`quotaswitch ops probe` detects silent model downgrades and cross-family swaps on OpenAI-compatible APIs, relays, and local gateways using two complementary signals (inspired by [Ikaleio/dubias](https://github.com/Ikaleio/dubias)):

1. **Random-Integer Distribution Fingerprinting (`1..355`)**: Requests 3 rounds of 300 instinct-picked integers in `1..355`, checks LLM sequence order habits (negative autocorrelation / small-step avoidance) to reject tool-generated RNG outputs, and compares the observed histogram, 16 range buckets, and final-digit frequencies against a built-in 27-model reference bank via Jensen-Shannon divergence, Hellinger distance, and cosine distance.
2. **Tokenizer Usage Probe (`--tokenizer`)**: Sends an opening baseline, 12 deterministic multilingual probes, and a closing baseline inside a fixed wrapper (`Reply with OK.\n<<<\n...\n>>>`), cancels hidden system-prompt length via `prompt_tokens - baseline_tokens`, and scores the observed deltas against 13 tokenizer families (`o200k`, `cl100k`, `gemma3`, `gemma2`, `deepseek-v3`, `qwen2`, `qwen3.5`, `llama3`, `llama4`, `glm-5`, `kimi`, `minimax`, `tekken`) via Bayesian posterior inference.

## Safety & Cooldown Guard

`quotaswitch ops probe` automatically enforces the Codex OAuth pool gate (`codex_oauth_gate.json`):

- Probing a locked/disabled Codex OAuth seat (`--profile <seat>`) or direct official OpenAI endpoints (`api.openai.com` / `chatgpt.com`) while the gate is disabled cleanly skips with `verdict: "skipped"`, `guard_blocked: true`, and `requests_sent: 0`.
- Custom relays (`quotaswitch codex add-relay ...`) and local loopback targets (`http://127.0.0.1:...`) can be audited independently at any time.
- Pass `--dry-run` to inspect planned calls, reference coverage, and expected tokenizer classes with zero network traffic.

## Reproducible Benchmark Workflow

### 1. Dry-run preflight (zero network calls)

```sh
quotaswitch ops probe \
  --base-url https://relay.example.com/v1 \
  --model gpt-5.4 \
  --api-key-env RELAY_API_KEY \
  --tokenizer \
  --dry-run \
  --json
```

### 2. Audit a relay or gateway endpoint with Markdown table output

```sh
quotaswitch ops probe \
  --profile <relay-alias> \
  --model gpt-5.4 \
  --tokenizer \
  --benchmark
```

Or machine-readable JSON for batch benchmark tables:

```sh
quotaswitch ops probe \
  --base-url https://relay.example.com/v1 \
  --model gpt-6.3-astra \
  --api-key-env RELAY_API_KEY \
  --tokenizer \
  --benchmark \
  --json
```

### 3. Capture and verify a private/custom model baseline

For newly released or custom models not yet in the built-in 27-model bank, capture a trusted baseline once and compare relays against it later:

```sh
# Step 1: Capture baseline from a verified first-party endpoint
quotaswitch ops probe \
  --base-url https://trusted-upstream.example.com/v1 \
  --model my-new-model \
  --api-key-env TRUSTED_KEY \
  --reference-save ./baselines/my-new-model.json

# Step 2: Audit third-party relay against that baseline
quotaswitch ops probe \
  --base-url https://relay.example.com/v1 \
  --model my-new-model \
  --api-key-env RELAY_KEY \
  --reference ./baselines/my-new-model.json \
  --tokenizer \
  --benchmark
```

### 4. Batch benchmark script (post-cooldown comparison matrix)

```sh
#!/usr/bin/env bash
set -euo pipefail

TARGETS=(
  "relay-a|gpt-5.4"
  "relay-b|gpt-5.4"
  "relay-c|claude-sonnet-5.6"
)

echo "| Profile | Claimed Model | Verdict | Confidence | Top Match | JSD | Tokenizer | Calls |"
echo "| --- | --- | --- | ---: | --- | ---: | --- | ---: |"

for entry in "${TARGETS[@]}"; do
  IFS="|" read -r profile model <<< "$entry"
  out="$(quotaswitch ops probe --profile "$profile" --model "$model" --tokenizer --json || true)"
  echo "$out" | jq -r --arg p "$profile" '
    .data |
    "| `\($p)` | `\(.claimed_model)` | `\(.verdict)` | \((.confidence * 1000 | round) / 10)% | `\(.distribution.top_match.model // "-")` | \(.distribution.claimed_score.js_divergence // "-") | `\(.tokenizer.status // "skipped")` (\(.tokenizer.predicted_class // "-")) | \(.requests_sent) |"
  '
done
```

## Interpreting Verdicts & Exit Codes

| Verdict | Exit Code | Meaning |
| --- | ---: | --- |
| `match` | `0` | Observed random-integer distribution ranks #1 for the claimed model (within distance threshold) and tokenizer usage does not contradict the claimed family. |
| `suspected_downgrade` | `1` | Either the tokenizer usage probe proved a cross-family swap (`expected_probability <= 0.10`, competing class `>= 0.85`), or a competing model in the reference bank fits the 1..355 distribution by a clear margin (`z_gap >= 0.70`, or rank `>= 4` with `z_gap >= 0.45`). |
| `inconclusive` | `0` | Model is not in the reference bank, sequence order looked tool/RNG-generated (`model_like: false`), baseline tokens drifted (`|drift| > 3`), or close same-family siblings fell within sampling noise. |
| `skipped` | `0` | Blocked by the Codex OAuth cooldown/lock gate (`guard_blocked: true`, `requests_sent: 0`). |
