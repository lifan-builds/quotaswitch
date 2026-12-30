// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	"context"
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
)

// sampleModelLikeSequence draws n integers from counts and reorders consecutive
// values so neighboring draws stay >20 apart (matching empirical LLM order habits).
func sampleModelLikeSequence(rng *rand.Rand, counts []int, n int) []int {
	total := 0
	for _, c := range counts {
		total += c
	}
	cdf := make([]int, len(counts))
	acc := 0
	for i, c := range counts {
		acc += c
		cdf[i] = acc
	}
	drawOne := func() int {
		r := rng.Intn(total)
		lo, hi := 0, len(cdf)-1
		for lo < hi {
			mid := (lo + hi) / 2
			if cdf[mid] > r {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		return lo + ValueMin
	}

	out := make([]int, 0, n)
	for len(out) < n {
		v := drawOne()
		if len(out) > 0 && intAbs(v-out[len(out)-1]) <= 20 {
			for tries := 0; tries < 6 && intAbs(v-out[len(out)-1]) <= 20; tries++ {
				v = drawOne()
			}
		}
		out = append(out, v)
	}
	return out
}

func formatInts(nums []int) string {
	var b strings.Builder
	for i, n := range nums {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Itoa(n))
	}
	return b.String()
}

func TestParseNumbersAndOutOfRange(t *testing.T) {
	reply := "Sure! Here are the numbers:\n12, 0, 356, 88, 199, 7, 42, -5, 355\nDone 99."
	got := ParseNumbers(reply)
	want := []int{12, 88, 199, 7, 42, 355}
	if len(got) != len(want) {
		t.Fatalf("ParseNumbers len=%d want=%d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ParseNumbers[%d]=%d want=%d", i, got[i], want[i])
		}
	}
	if oor := RawOutOfRangeCount(reply); oor != 3 { // 0, 356, -5
		t.Fatalf("RawOutOfRangeCount=%d want 3", oor)
	}
}

func TestEvaluateSequenceSeparatesLLMAndSorted(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	ref, ok := ResolveReferenceModel(bank, "gpt-6.3-astra")
	if !ok {
		t.Fatal("gpt-6.3-astra missing from builtin bank")
	}

	rng := rand.New(rand.NewSource(7))
	llmRuns := [][]int{
		sampleModelLikeSequence(rng, ref.Counts, 300),
		sampleModelLikeSequence(rng, ref.Counts, 300),
		sampleModelLikeSequence(rng, ref.Counts, 300),
	}
	llmSeq := EvaluateSequence(llmRuns)
	if !llmSeq.ModelLike {
		t.Fatalf("expected LLM-like sequence to pass ModelLike check, got %+v", llmSeq)
	}

	sorted := make([]int, 300)
	for i := range sorted {
		sorted[i] = (i % 355) + 1
	}
	sortedSeq := EvaluateSequence([][]int{sorted})
	if sortedSeq.ModelLike {
		t.Fatalf("expected sorted sequence to fail ModelLike check, got %+v", sortedSeq)
	}
}

func newMockLLMServer(t *testing.T, bank *Bank, actualModelID, actualTokClass, wireAPI string, baseTokens, driftOnClose int, omitUsage bool, failStatus int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	actualRef, ok := ResolveReferenceModel(bank, actualModelID)
	if !ok {
		t.Fatalf("actualModelID %q not in bank", actualModelID)
	}
	tokCounts := map[string]int{}
	for _, cls := range bank.Tokenizer.Classes {
		if cls.ID == actualTokClass {
			for i, p := range bank.Tokenizer.Probes {
				tokCounts[bank.Tokenizer.WrapperPrefix+p.Text+bank.Tokenizer.WrapperSuffix] = cls.Counts[i]
			}
			break
		}
	}
	basePrompt := bank.Tokenizer.WrapperPrefix + bank.Tokenizer.WrapperSuffix

	var hits atomic.Int32
	var baseHits atomic.Int32
	var roundIdx atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if failStatus != 0 {
			w.WriteHeader(failStatus)
			fmt.Fprintf(w, `{"error":{"message":"upstream failure %d"}}`, failStatus)
			return
		}
		var prompt string
		var model string
		if wireAPI == WireAPIResponses {
			if r.URL.Path != "/v1/responses" {
				http.NotFound(w, r)
				return
			}
			var req struct {
				Model string `json:"model"`
				Input string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			prompt, model = req.Input, req.Model
		} else {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			model = req.Model
			if len(req.Messages) > 0 {
				prompt = req.Messages[0].Content
			}
		}

		var replyText string
		promptTokens := 120
		if prompt == basePrompt {
			n := baseHits.Add(1)
			replyText = "OK"
			promptTokens = baseTokens
			if n >= 2 {
				promptTokens += driftOnClose
			}
		} else if delta, isTok := tokCounts[prompt]; isTok {
			replyText = "OK"
			promptTokens = baseTokens + delta
		} else {
			idx := int(roundIdx.Add(1))
			rng := rand.New(rand.NewSource(int64(1000 + idx*37)))
			replyText = formatInts(sampleModelLikeSequence(rng, actualRef.Counts, 300))
		}

		w.Header().Set("Content-Type", "application/json")
		if wireAPI == WireAPIResponses {
			resp := map[string]any{
				"model":       model,
				"output_text": replyText,
			}
			if !omitUsage {
				resp["usage"] = map[string]int{"input_tokens": promptTokens, "output_tokens": 2}
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		resp := map[string]any{
			"model": model,
			"choices": []map[string]any{
				{"message": map[string]string{"role": "assistant", "content": replyText}},
			},
		}
		if !omitUsage {
			resp["usage"] = map[string]int{"prompt_tokens": promptTokens, "completion_tokens": 2}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestRunTrueModelMatchChatAndResponses(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}

	for _, wire := range []string{WireAPIChatCompletions, WireAPIResponses} {
		t.Run(wire, func(t *testing.T) {
			srv, hits := newMockLLMServer(t, bank, "gpt-6.3-astra", "o200k", wire, 18, 0, false, 0)
			rep, err := Run(context.Background(), Config{
				BaseURL:         srv.URL + "/v1",
				APIKey:          "sk-test-secret-1234",
				WireAPI:         wire,
				ClaimedModel:    "gpt-6.3-astra",
				Rounds:          3,
				SamplesPerRound: 300,
				RunTokenizer:    true,
				TokenizerProbes: 12,
				Bank:            bank,
			})
			if err != nil {
				t.Fatalf("Run failed: %v", err)
			}
			if rep.Verdict != VerdictMatch {
				t.Fatalf("verdict=%q want %q (reason=%s)", rep.Verdict, VerdictMatch, rep.Reason)
			}
			if rep.Tokenizer == nil || rep.Tokenizer.Status != TokenizerStatusMatch {
				t.Fatalf("tokenizer=%+v want match", rep.Tokenizer)
			}
			if rep.Tokenizer.PredictedClass != "o200k" {
				t.Fatalf("predicted tokenizer=%q want o200k", rep.Tokenizer.PredictedClass)
			}
			if rep.Distribution == nil || rep.Distribution.ClaimedRank != 1 {
				t.Fatalf("expected claimed rank 1, got %+v", rep.Distribution)
			}
			// 3 distribution rounds + 1 opening baseline + 12 probes + 1 closing baseline = 17 calls.
			if got := int(hits.Load()); got != 17 || rep.RequestsSent != 17 {
				t.Fatalf("requests=%d (hits=%d) want 17", rep.RequestsSent, got)
			}
		})
	}
}

func TestRunSilentDowngradeDistributionMismatch(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	// Endpoint claims gpt-6.3-astra (same o200k tokenizer) but secretly serves gpt-5.4!
	srv, _ := newMockLLMServer(t, bank, "gpt-5.4", "o200k", WireAPIChatCompletions, 20, 0, false, 0)

	rep, err := Run(context.Background(), Config{
		BaseURL:         srv.URL + "/v1",
		ClaimedModel:    "gpt-6.3-astra",
		Rounds:          3,
		SamplesPerRound: 300,
		RunTokenizer:    true,
		TokenizerProbes: 12,
		Bank:            bank,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rep.Verdict != VerdictSuspectedDowngrade {
		t.Fatalf("verdict=%q want %q (reason=%s)", rep.Verdict, VerdictSuspectedDowngrade, rep.Reason)
	}
	if rep.Distribution.TopMatch == nil || rep.Distribution.TopMatch.Model != "gpt-5.4" {
		t.Fatalf("expected top match gpt-5.4, got %+v", rep.Distribution.TopMatch)
	}
	if rep.Tokenizer.Status != TokenizerStatusMatch {
		t.Fatalf("same-family swap should still match o200k tokenizer, got %+v", rep.Tokenizer)
	}
}

func TestRunTokenizerSwapCaughtImmediately(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	// Endpoint claims gpt-6.3-astra (o200k) but serves deepseek-v4.1-flash (deepseek-v3 tokenizer).
	srv, _ := newMockLLMServer(t, bank, "deepseek-v4.1-flash", "deepseek-v3", WireAPIChatCompletions, 22, 0, false, 0)

	rep, err := Run(context.Background(), Config{
		BaseURL:          srv.URL + "/v1",
		ClaimedModel:     "gpt-6.3-astra",
		RunTokenizer:     true,
		TokenizerProbes:  12,
		SkipDistribution: true,
		Bank:             bank,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if rep.Verdict != VerdictSuspectedDowngrade {
		t.Fatalf("verdict=%q want %q (reason=%s)", rep.Verdict, VerdictSuspectedDowngrade, rep.Reason)
	}
	if rep.Tokenizer.Status != TokenizerStatusMismatch {
		t.Fatalf("tokenizer status=%q want mismatch", rep.Tokenizer.Status)
	}
	if rep.Tokenizer.PredictedClass != "deepseek-v3" {
		t.Fatalf("predicted tokenizer=%q want deepseek-v3", rep.Tokenizer.PredictedClass)
	}
}

func TestTokenizerBaselineDriftAndMissingUsage(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}

	// Drift of +9 tokens between opening and closing baselines -> inconclusive.
	driftSrv, _ := newMockLLMServer(t, bank, "gpt-6.3-astra", "o200k", WireAPIChatCompletions, 20, 9, false, 0)
	repDrift, err := Run(context.Background(), Config{
		BaseURL:          driftSrv.URL + "/v1",
		ClaimedModel:     "gpt-6.3-astra",
		RunTokenizer:     true,
		TokenizerProbes:  6,
		SkipDistribution: true,
		Bank:             bank,
	})
	if err != nil {
		t.Fatalf("drift Run failed: %v", err)
	}
	if repDrift.Tokenizer.Status != TokenizerStatusInconclusive || repDrift.Tokenizer.BaselineDrift != 9 {
		t.Fatalf("expected inconclusive drift=9, got %+v", repDrift.Tokenizer)
	}

	// Missing usage field -> unavailable after single baseline call.
	noUsageSrv, hits := newMockLLMServer(t, bank, "gpt-6.3-astra", "o200k", WireAPIChatCompletions, 20, 0, true, 0)
	repNoUsage, err := Run(context.Background(), Config{
		BaseURL:          noUsageSrv.URL + "/v1",
		ClaimedModel:     "gpt-6.3-astra",
		RunTokenizer:     true,
		TokenizerProbes:  12,
		SkipDistribution: true,
		Bank:             bank,
	})
	if err != nil {
		t.Fatalf("noUsage Run failed: %v", err)
	}
	if repNoUsage.Tokenizer.Status != TokenizerStatusUnavailable {
		t.Fatalf("expected unavailable, got %+v", repNoUsage.Tokenizer)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected early stop after 1 baseline call, got %d calls", got)
	}
}

func TestDryRunSendsZeroRequests(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	srv, hits := newMockLLMServer(t, bank, "gpt-6.3-astra", "o200k", WireAPIChatCompletions, 20, 0, false, 0)

	rep, err := Run(context.Background(), Config{
		BaseURL:         srv.URL + "/v1",
		ClaimedModel:    "gpt-6.3-astra",
		Rounds:          3,
		SamplesPerRound: 300,
		RunTokenizer:    true,
		TokenizerProbes: 12,
		DryRun:          true,
		Bank:            bank,
	})
	if err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if !rep.DryRun || rep.RequestsSent != 0 || hits.Load() != 0 {
		t.Fatalf("dry-run sent requests: rep=%d hits=%d", rep.RequestsSent, hits.Load())
	}
	if rep.Plan == nil || rep.Plan.TotalPlannedCalls != 17 || rep.Plan.ExpectedTokenizer != "o200k" {
		t.Fatalf("unexpected dry-run plan: %+v", rep.Plan)
	}
}

func TestReferenceSaveAndReloadSingleModelBank(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	srvGood, _ := newMockLLMServer(t, bank, "qwen3.8-27b", "qwen3.5", WireAPIChatCompletions, 18, 0, false, 0)
	savePath := filepath.Join(t.TempDir(), "custom_ref.json")

	// Save baseline for a custom private model ID.
	repSave, err := Run(context.Background(), Config{
		BaseURL:         srvGood.URL + "/v1",
		ClaimedModel:    "private-internal-v1",
		Rounds:          3,
		SamplesPerRound: 300,
		ReferenceSave:   savePath,
		Bank:            bank,
	})
	if err != nil {
		t.Fatalf("reference save Run failed: %v", err)
	}
	if repSave.ReferenceSavedTo != savePath {
		t.Fatalf("ReferenceSavedTo=%q want %q", repSave.ReferenceSavedTo, savePath)
	}
	// Reload as isolated custom bank and verify match against same endpoint.
	customBank, err := LoadBankFile(savePath)
	if err != nil {
		t.Fatalf("LoadBankFile: %v", err)
	}
	repMatch, err := Run(context.Background(), Config{
		BaseURL:         srvGood.URL + "/v1",
		ClaimedModel:    "private-internal-v1",
		Rounds:          3,
		SamplesPerRound: 300,
		Bank:            customBank,
	})
	if err != nil {
		t.Fatalf("custom match Run failed: %v", err)
	}
	if repMatch.Verdict != VerdictMatch {
		t.Fatalf("expected match against saved reference, got %q (%s)", repMatch.Verdict, repMatch.Reason)
	}
	// Verify mismatch when endpoint silently swaps to a totally different distribution.
	srvSwapped, _ := newMockLLMServer(t, bank, "claude-haiku-4.5", "o200k", WireAPIChatCompletions, 18, 0, false, 0)
	repSwap, err := Run(context.Background(), Config{
		BaseURL:         srvSwapped.URL + "/v1",
		ClaimedModel:    "private-internal-v1",
		Rounds:          3,
		SamplesPerRound: 300,
		Bank:            customBank,
	})
	if err != nil {
		t.Fatalf("custom swap Run failed: %v", err)
	}
	if repSwap.Verdict != VerdictSuspectedDowngrade {
		t.Fatalf("expected suspected_downgrade against saved reference, got %q (%s)", repSwap.Verdict, repSwap.Reason)
	}
}

func TestHTTPErrorRedactsAPIKey(t *testing.T) {
	bank, err := DefaultBank()
	if err != nil {
		t.Fatalf("DefaultBank: %v", err)
	}
	secret := "sk-super-secret-probe-key-9876"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":"invalid key %s"}`, secret)
	}))
	t.Cleanup(srv.Close)

	_, err = Run(context.Background(), Config{
		BaseURL:         srv.URL + "/v1",
		APIKey:          secret,
		ClaimedModel:    "gpt-6.3-astra",
		Rounds:          1,
		SamplesPerRound: 100,
		Bank:            bank,
	})
	if err == nil {
		t.Fatal("expected HTTP 401 error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
	if !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted marker in error: %v", err)
	}
}
