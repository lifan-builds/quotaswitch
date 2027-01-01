// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/probe"
)

func newProbeFixtureServer(t *testing.T, actualModel, actualTokClass, wireAPI string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	bank, err := probe.DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	ref, ok := probe.ResolveReferenceModel(bank, actualModel)
	if !ok {
		t.Fatalf("model %q not in bank", actualModel)
	}
	total := 0
	for _, c := range ref.Counts {
		total += c
	}
	cdf := make([]int, len(ref.Counts))
	acc := 0
	for i, c := range ref.Counts {
		acc += c
		cdf[i] = acc
	}
	tokDeltas := map[string]int{}
	for _, cls := range bank.Tokenizer.Classes {
		if cls.ID == actualTokClass {
			for i, p := range bank.Tokenizer.Probes {
				tokDeltas[bank.Tokenizer.WrapperPrefix+p.Text+bank.Tokenizer.WrapperSuffix] = cls.Counts[i]
			}
			break
		}
	}
	basePrompt := bank.Tokenizer.WrapperPrefix + bank.Tokenizer.WrapperSuffix

	var hits atomic.Int32
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		var prompt, model string
		if wireAPI == probe.WireAPIResponses {
			var req struct {
				Model string `json:"model"`
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			prompt, model = req.Input, req.Model
		} else {
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			model = req.Model
			if len(req.Messages) > 0 {
				prompt = req.Messages[0].Content
			}
		}

		reply := "OK"
		promptTokens := 20
		if prompt == basePrompt {
			promptTokens = 20
		} else if d, ok := tokDeltas[prompt]; ok {
			promptTokens = 20 + d
		} else {
			rng := rand.New(rand.NewSource(int64(400 + round.Add(1)*29)))
			var b strings.Builder
			prev := -100
			for i := 0; i < 300; i++ {
				var v int
				for tries := 0; tries < 6; tries++ {
					x := rng.Intn(total)
					lo, hi := 0, len(cdf)-1
					for lo < hi {
						mid := (lo + hi) / 2
						if cdf[mid] > x {
							hi = mid
						} else {
							lo = mid + 1
						}
					}
					v = lo + 1
					if v-prev > 20 || prev-v > 20 {
						break
					}
				}
				prev = v
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(strconv.Itoa(v))
			}
			reply = b.String()
			promptTokens = 110
		}

		w.Header().Set("Content-Type", "application/json")
		if wireAPI == probe.WireAPIResponses {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model":       model,
				"output_text": reply,
				"usage":       map[string]int{"input_tokens": promptTokens, "output_tokens": 2},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": model,
			"choices": []map[string]any{
				{"message": map[string]string{"role": "assistant", "content": reply}},
			},
			"usage": map[string]int{"prompt_tokens": promptTokens, "completion_tokens": 2},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func newProbeTestApp(t *testing.T, now time.Time) (*App, *codex.Store, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("QUOTASWITCH_NO_UPDATE_CHECK", "1")
	t.Setenv("QUOTASWITCH_CODEX_OAUTH_DISABLED", "")
	t.Setenv("QUOTASWITCH_CODEX_OAUTH_GATE_PATH", "")
	t.Setenv("QUOTASWITCH_CODEX_OAUTH_GATE_REQUIRED", "")

	dir := t.TempDir()
	store := &codex.Store{
		SwitcherDir: filepath.Join(dir, "codex"),
		CodexHome:   filepath.Join(dir, "codex-home"),
	}
	var out, errOut bytes.Buffer
	app := &App{
		Out:        &out,
		Err:        &errOut,
		CodexStore: store,
		Now:        func() time.Time { return now },
	}
	return app, store, &out, &errOut
}

func TestCLIProbeMatchDowngradeAndBenchmark(t *testing.T) {
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)

	// 1. True match (exit 0).
	srvMatch, _ := newProbeFixtureServer(t, "gpt-6.3-astra", "o200k", probe.WireAPIChatCompletions)
	app, _, out, errOut := newProbeTestApp(t, now)
	code := app.Run([]string{
		"--json", "ops", "probe",
		"--base-url", srvMatch.URL + "/v1",
		"--model", "gpt-6.3-astra",
		"--tokenizer",
		"--benchmark",
	})
	if code != 0 {
		t.Fatalf("match exit=%d want 0 (out=%s err=%s)", code, out.String(), errOut.String())
	}
	var env struct {
		SchemaVersion int          `json:"schema_version"`
		Command       string       `json:"command"`
		Data          probe.Report `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, out.String())
	}
	if env.Command != "ops.probe" || env.Data.Verdict != probe.VerdictMatch {
		t.Fatalf("unexpected match envelope: %+v", env)
	}
	if !strings.Contains(env.Data.BenchmarkMarkdown, "| `gpt-6.3-astra` | `match` |") {
		t.Fatalf("missing benchmark markdown row: %q", env.Data.BenchmarkMarkdown)
	}

	// 2. Silent downgrade (exit 1).
	srvSwap, _ := newProbeFixtureServer(t, "qwen3.8-27b", "qwen3.5", probe.WireAPIChatCompletions)
	app2, _, out2, errOut2 := newProbeTestApp(t, now)
	code2 := app2.Run([]string{
		"--json", "ops", "probe",
		"--base-url", srvSwap.URL + "/v1",
		"--model", "gpt-6.3-astra",
		"--tokenizer",
	})
	if code2 != 1 {
		t.Fatalf("downgrade exit=%d want 1 (out=%s err=%s)", code2, out2.String(), errOut2.String())
	}
	var env2 struct {
		Data probe.Report `json:"data"`
	}
	if err := json.Unmarshal(out2.Bytes(), &env2); err != nil {
		t.Fatalf("unmarshal downgrade json: %v", err)
	}
	if env2.Data.Verdict != probe.VerdictSuspectedDowngrade {
		t.Fatalf("verdict=%q want suspected_downgrade", env2.Data.Verdict)
	}
	if env2.Data.Tokenizer == nil || env2.Data.Tokenizer.Status != probe.TokenizerStatusMismatch || env2.Data.Tokenizer.PredictedClass != "qwen3.5" {
		t.Fatalf("expected tokenizer mismatch qwen3.5, got %+v", env2.Data.Tokenizer)
	}
}

func TestCLIProbeLockedAccountGuardAndRelayAllowed(t *testing.T) {
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	cooldownUntil := time.Date(2026, 12, 31, 19, 0, 0, 0, time.FixedZone("PST", -8*3600))

	app, store, out, errOut := newProbeTestApp(t, now)

	// Persist a ChatGPT OAuth seat and a local mock relay in the isolated store.
	relaySrv, relayHits := newProbeFixtureServer(t, "gpt-6.3-astra", "o200k", probe.WireAPIResponses)
	key := "sk-relay-local-key"
	data := &codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{
				ID:       "seat-locked-1",
				Name:     "locked-oauth",
				AuthMode: codex.AuthModeChatGPT,
				AuthData: codex.AuthData{
					AccessToken: "tok-locked",
				},
			},
		},
	}
	if err := store.Save(data); err != nil {
		t.Fatalf("store.Save: %v", err)
	}
	if _, _, err := store.UpsertRelay(codex.RelayConfig{
		Alias:   "local-relay",
		BaseURL: relaySrv.URL + "/v1",
		APIKey:  &key,
		WireAPI: codex.WireAPIResponses,
		Models:  []string{"gpt-6.3-astra"},
	}, now); err != nil {
		t.Fatalf("UpsertRelay: %v", err)
	}

	// Activate Item 633 72h zero-traffic cooldown lock.
	gate := &codex.OAuthPoolGate{}
	gate.Disable(now, cooldownUntil, "Item 633 P0 72h zero-traffic cooldown", "633")
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatalf("SaveOAuthPoolGate: %v", err)
	}

	// Guard 1: Probing the locked Codex OAuth seat must skip with zero network traffic.
	code := app.Run([]string{"--json", "ops", "probe", "--profile", "locked-oauth", "--model", "gpt-6.3-astra"})
	if code != 0 {
		t.Fatalf("locked profile exit=%d want 0 (out=%s err=%s)", code, out.String(), errOut.String())
	}
	var envLocked struct {
		Data probe.Report `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envLocked); err != nil {
		t.Fatalf("unmarshal locked json: %v", err)
	}
	if envLocked.Data.Verdict != probe.VerdictSkipped || !envLocked.Data.GuardBlocked || envLocked.Data.RequestsSent != 0 {
		t.Fatalf("expected guard-skipped report with 0 requests, got %+v", envLocked.Data)
	}
	if envLocked.Data.GuardReason != "codex_oauth_gate_disabled" || envLocked.Data.CooldownUntil == "" {
		t.Fatalf("missing guard reason or cooldown_until: %+v", envLocked.Data)
	}

	// Guard 2: Direct official OpenAI URL is also guarded while gate is disabled.
	out.Reset()
	errOut.Reset()
	codeDirect := app.Run([]string{"--json", "ops", "probe", "--base-url", "https://api.openai.com/v1", "--model", "gpt-6.3-astra"})
	if codeDirect != 0 {
		t.Fatalf("direct openai guard exit=%d want 0 (err=%s)", codeDirect, errOut.String())
	}
	var envDirect struct {
		Data probe.Report `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envDirect); err != nil {
		t.Fatalf("unmarshal direct guard json: %v", err)
	}
	if !envDirect.Data.GuardBlocked || envDirect.Data.RequestsSent != 0 {
		t.Fatalf("expected direct openai URL to be blocked by active OAuth gate, got %+v", envDirect.Data)
	}

	// Guard 3: Non-OpenAI local relay profile is still allowed while OAuth gate is disabled.
	out.Reset()
	errOut.Reset()
	codeRelay := app.Run([]string{"--json", "ops", "probe", "--profile", "local-relay", "--tokenizer"})
	if codeRelay != 0 {
		t.Fatalf("relay probe exit=%d want 0 (out=%s err=%s)", codeRelay, out.String(), errOut.String())
	}
	var envRelay struct {
		Data probe.Report `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envRelay); err != nil {
		t.Fatalf("unmarshal relay json: %v", err)
	}
	if envRelay.Data.Verdict != probe.VerdictMatch || envRelay.Data.WireAPI != probe.WireAPIResponses {
		t.Fatalf("unexpected relay probe result: %+v", envRelay.Data)
	}
	if relayHits.Load() == 0 {
		t.Fatal("expected relay server to receive requests")
	}
}

func TestCLIProbeDryRunHelpAndValidation(t *testing.T) {
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	app, _, out, errOut := newProbeTestApp(t, now)

	// --help works cleanly.
	if code := app.Run([]string{"ops", "probe", "--help"}); code != 0 || errOut.Len() != 0 || !strings.Contains(out.String(), "--tokenizer") {
		t.Fatalf("probe --help failed: code=%d err=%s out=%s", code, errOut.String(), out.String())
	}

	// --dry-run sends zero network traffic.
	srv, hits := newProbeFixtureServer(t, "gpt-6.3-astra", "o200k", probe.WireAPIChatCompletions)
	out.Reset()
	errOut.Reset()
	if code := app.Run([]string{"--json", "ops", "probe", "--base-url", srv.URL + "/v1", "--model", "gpt-6.3-astra", "--tokenizer", "--dry-run"}); code != 0 {
		t.Fatalf("dry-run failed: code=%d err=%s", code, errOut.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("dry-run hit server %d times", hits.Load())
	}

	// Missing --model fails with usage exit code 2.
	out.Reset()
	errOut.Reset()
	if code := app.Run([]string{"ops", "probe", "--base-url", srv.URL + "/v1"}); code != 2 {
		t.Fatalf("missing --model exit=%d want 2", code)
	}

	// Error redaction when upstream returns 503 with key echoed.
	secret := "sk-cli-secret-redact-5555"
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, "upstream rejected %s", secret)
	}))
	t.Cleanup(errSrv.Close)

	out.Reset()
	errOut.Reset()
	if code := app.Run([]string{"ops", "probe", "--base-url", errSrv.URL + "/v1", "--model", "gpt-6.3-astra", "--api-key", secret, "--rounds", "1", "--samples", "100"}); code != 1 {
		t.Fatalf("503 exit=%d want 1", code)
	}
	if strings.Contains(errOut.String(), secret) {
		t.Fatalf("stderr leaked secret: %s", errOut.String())
	}
}
