// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestThreeTierPoolOrderAndFloors(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	store := codex.NewStore(filepath.Join(t.TempDir(), "switcher"), codexHome)

	oauthID := "oauth-seat-1"
	officialKey := "official-api-fixture-1"
	relayZeroKey := "relay-zero-fixture-1"
	relayFloorKey := "relay-floor-fixture-1"
	exp := now.Add(10 * 24 * time.Hour)

	data := &codex.AccountsStore{
		Version:         1,
		ActiveAccountID: &oauthID,
		Accounts: []codex.StoredAccount{
			{
				ID:       "relay-zero",
				Name:     "relay-zero",
				AuthMode: codex.AuthModeAPIKey,
				AuthData: codex.AuthData{
					Type:    codex.AuthModeAPIKey,
					Key:     &relayZeroKey,
					BaseURL: "https://relay-zero.example/v1",
					Models:  []string{"gpt-6.3-astra"},
				},
				CreatedAt: now,
			},
			{
				ID:                    "official-api",
				Name:                  "official-api",
				SubscriptionExpiresAt: &exp,
				AuthMode:              codex.AuthModeAPIKey,
				AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &officialKey},
				CreatedAt:             now,
			},
			{
				ID:       oauthID,
				Name:     "oauth-primary",
				AuthMode: codex.AuthModeChatGPT,
				AuthData: codex.AuthData{
					Type:         codex.AuthModeChatGPT,
					AccessToken:  "oauth-token-1",
					RefreshToken: "oauth-refresh-1",
				},
				CreatedAt: now,
			},
			{
				ID:       "relay-floor",
				Name:     "relay-floor",
				AuthMode: codex.AuthModeAPIKey,
				AuthData: codex.AuthData{
					Type:    codex.AuthModeAPIKey,
					Key:     &relayFloorKey,
					BaseURL: "https://relay-floor.example/v1",
				},
				CreatedAt: now,
			},
		},
	}
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}

	grant10 := 10.0
	used4 := 4.0
	noCard := true
	if _, err := store.CalibrateCredit(data.Accounts[1], codex.CreditCalibration{GrantUSD: &grant10, UsedUSD: &used4, NoCardVerified: &noCard, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	// relay-zero has $0.25 left with default $0 floor -> usable!
	used975 := 9.75
	if _, err := store.CalibrateCredit(data.Accounts[0], codex.CreditCalibration{GrantUSD: &grant10, UsedUSD: &used975, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	// relay-floor has $1.80 left with custom $2.00 floor -> blocked!
	used820 := 8.20
	floor2 := 2.0
	if _, err := store.CalibrateCredit(data.Accounts[3], codex.CreditCalibration{GrantUSD: &grant10, UsedUSD: &used820, SafetyFloorUSD: &floor2, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	pool.UpdateCodexSeatHeadroom(oauthID, 80, true)

	// 1. All 3 tiers ready -> OAuth -> Official API -> Relay (relay-floor blocked by custom floor)
	cands, err := pool.CodexCandidatesForRequest("", "auto", TierPrimary, "gpt-6.3-astra")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range cands {
		ids = append(ids, c.ID)
	}
	want := []string{oauthID, "official-api", "relay-zero"}
	if !slices.Equal(ids, want) {
		t.Fatalf("tier order = %v, want %v", ids, want)
	}

	// Verify native pool order matches strict 3-tier order.
	nativeCands, err := pool.codexCandidates("", nativePoolAuth, TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	var nativeIDs []string
	for _, c := range nativeCands {
		nativeIDs = append(nativeIDs, c.ID)
	}
	if !slices.Equal(nativeIDs, want) {
		t.Fatalf("native tier order = %v, want %v", nativeIDs, want)
	}

	// 2. OAuth exhausted + official API hits $3.00 floor ($2.50 left) -> falls back to relay-zero!
	pool.UpdateCodexSeatHeadroom(oauthID, 0, true)
	used750 := 7.50
	if _, err := store.CalibrateCredit(data.Accounts[1], codex.CreditCalibration{UsedUSD: &used750, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	cands, err = pool.CodexCandidatesForRequest("", "auto", TierPrimary, "gpt-6.3-astra")
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].ID != "relay-zero" {
		t.Fatalf("expected only relay-zero after OAuth exhausted and official at $3 floor, got %+v", cands)
	}

	rt, credits, err := pool.RoutingSummary(codexHome, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rt.CodexCredit != nil {
		t.Fatalf("expected official CodexCredit nil at $3 floor, got %+v", rt.CodexCredit)
	}
	if rt.CodexRelay == nil || rt.CodexRelay.Account != "relay-zero" || rt.CodexRelay.SafetyFloorUSD != 0 {
		t.Fatalf("expected relay-zero in RoutingSummary.CodexRelay, got %+v", rt.CodexRelay)
	}
	if rt.Primary.Provider != "codex-relay" || rt.Primary.Account != "relay-zero" {
		t.Fatalf("expected Primary to target codex-relay, got %+v", rt.Primary)
	}
	// CreditsSummary must list official API before relays.
	if len(credits.Accounts) != 3 || credits.Accounts[0].ID != "official-api" || !credits.Accounts[1].IsRelay {
		t.Fatalf("CreditsSummary ordering wrong: %+v", credits.Accounts)
	}
}

func TestGatewayRelayRoutingAllPathsHeadersAllowlistAndErrors(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	store := codex.NewStore(filepath.Join(t.TempDir(), "switcher"), codexHome)

	relayRespKey := "relay-resp-secret-fixture-77"
	relayChatKey := "relay-chat-secret-fixture-88"

	var respHits atomic.Int32
	var lastRespAuth, lastRespUA, lastRespOrig, lastRespExtra, lastRespModel, lastRespTurnState, lastRespCE, lastRespChatGPTID string
	respRelaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		respHits.Add(1)
		lastRespAuth = r.Header.Get("Authorization")
		lastRespUA = r.Header.Get("User-Agent")
		lastRespOrig = r.Header.Get("originator")
		lastRespExtra = r.Header.Get("X-Relay-Profile")
		lastRespTurnState = r.Header.Get("x-codex-turn-state")
		lastRespCE = r.Header.Get("Content-Encoding")
		lastRespChatGPTID = r.Header.Get("ChatGPT-Account-Id")
		var doc map[string]any
		_ = json.NewDecoder(r.Body).Decode(&doc)
		lastRespModel, _ = doc["model"].(string)
		if _, set := doc["service_tier"]; set {
			t.Errorf("unexpected service tier on relay: %v", doc["service_tier"])
		}
		if doc["reasoning"].(map[string]any)["effort"] != "high" {
			t.Error("responses effort")
		}

		if doc["input"] == "trigger-upstream-400" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"bad payload for `+relayRespKey+`"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"relay-ok\"}\n\n"+
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_relay\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n")
	}))
	defer respRelaySrv.Close()

	var chatHits atomic.Int32
	var lastChatAuth, lastChatUA, lastChatExtra, lastChatModel string
	chatRelaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		chatHits.Add(1)
		lastChatAuth = r.Header.Get("Authorization")
		lastChatUA = r.Header.Get("User-Agent")
		lastChatExtra = r.Header.Get("X-Chat-Relay")
		var doc map[string]any
		_ = json.NewDecoder(r.Body).Decode(&doc)
		lastChatModel, _ = doc["model"].(string)
		if doc["reasoning_effort"] != "high" {
			t.Errorf("chat effort = %v", doc["reasoning_effort"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-relay","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"chat-relay-ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":4,"total_tokens":12}}`)
	}))
	defer chatRelaySrv.Close()

	// Seed an exhausted OAuth seat (so live auth exists for /quotaswitch/codex/responses) + two relays.
	liveTok := "live-oauth-exhausted-token"
	oauthAcct := codex.StoredAccount{
		ID:       "oauth-1",
		Name:     "oauth-1",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{
			Type:         codex.AuthModeChatGPT,
			AccessToken:  liveTok,
			RefreshToken: "ref-1",
		},
		CreatedAt: now,
	}
	if err := store.Save(&codex.AccountsStore{
		Version:         1,
		ActiveAccountID: &oauthAcct.ID,
		Accounts:        []codex.StoredAccount{oauthAcct},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(oauthAcct, now); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.UpsertRelay(codex.RelayConfig{
		Alias:        "keyruo",
		BaseURL:      respRelaySrv.URL + "/v1",
		APIKey:       &relayRespKey,
		ExtraHeaders: map[string]string{"X-Relay-Profile": "codex-v1"},
		WireAPI:      codex.WireAPIResponses,
		Models:       []string{"gpt-6.3-astra"},
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.UpsertRelay(codex.RelayConfig{
		Alias:        "chat-relay",
		BaseURL:      chatRelaySrv.URL + "/v1",
		APIKey:       &relayChatKey,
		ExtraHeaders: map[string]string{"X-Chat-Relay": "direct"},
		WireAPI:      codex.WireAPIChatCompletions,
		Models:       []string{"gpt-6.3-astra"},
	}, now); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.UpsertRelay(codex.RelayConfig{Alias: "incompatible", BaseURL: respRelaySrv.URL + "/excluded", APIKey: &relayRespKey, WireAPI: codex.WireAPIResponses, Models: []string{"gpt-fixture"}}, now); err != nil {
		t.Fatal(err)
	}
	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	pool.UpdateCodexSeatHeadroom(oauthAcct.ID, 0, true)

	srv := NewServer(pool, codexHome, "gw-test-key")
	// Set CodexResponsesURL to an invalid endpoint to prove relays ALWAYS use their own base_url.
	srv.CodexResponsesURL = "http://127.0.0.1:1/should-not-be-called"

	// 1. /quotaswitch/codex/responses (native zstd + Codex headers)
	t.Run("native codex responses routes to relay with codex headers", func(t *testing.T) {
		raw := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[{"type":"message","role":"user","content":"hi"}],"service_tier":"priority","client_metadata":{"x":"y"}}`)
		enc, _ := zstd.NewWriter(nil)
		wire := enc.EncodeAll(raw, nil)
		enc.Close()

		req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", bytes.NewReader(wire))
		req.RemoteAddr = "127.0.0.1:4321"
		req.Header.Set("Authorization", "Bearer "+liveTok)
		req.Header.Set("Content-Encoding", "zstd")
		req.Header.Set("User-Agent", "codex_cli_rs/0.180.0 (Mac OS 26.0; arm64)")
		req.Header.Set("x-codex-turn-state", "turn-abc")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("native responses status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get(HeaderAuth) != "relay" || rec.Header().Get(HeaderAccount) != "keyruo" || rec.Header().Get(HeaderModel) != "gpt-6.3-astra" {
			t.Fatalf("unexpected route headers: %v", rec.Header())
		}
		if lastRespAuth != "Bearer "+relayRespKey || lastRespUA != "codex_cli_rs/0.180.0 (Mac OS 26.0; arm64)" ||
			lastRespOrig != "codex_cli_rs" || lastRespExtra != "codex-v1" || lastRespModel != "gpt-6.3-astra" ||
			lastRespTurnState != "turn-abc" || lastRespCE != "" || lastRespChatGPTID != "" {
			t.Fatalf("unexpected upstream relay headers: auth=%q ua=%q orig=%q extra=%q model=%q turn=%q ce=%q chatgpt=%q",
				lastRespAuth, lastRespUA, lastRespOrig, lastRespExtra, lastRespModel, lastRespTurnState, lastRespCE, lastRespChatGPTID)
		}
	})

	// 2. /v1/responses -> relay with default Codex CLI User-Agent + originator + extra_headers
	t.Run("v1 responses routes to relay", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"hello","stream":true}`))
		req.Header.Set("Authorization", "Bearer gw-test-key")
		req.Header.Set("User-Agent", "curl/8.7.1")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/responses status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get(HeaderAuth) != "relay" || !strings.HasPrefix(lastRespUA, "codex_cli_rs/") || lastRespOrig != "codex_cli_rs" || lastRespExtra != "codex-v1" {
			t.Fatalf("unexpected /v1/responses relay headers: auth=%q ua=%q orig=%q extra=%q", rec.Header().Get(HeaderAuth), lastRespUA, lastRespOrig, lastRespExtra)
		}
	})

	// 3. /v1/chat/completions via wire_api=responses (default translation)
	t.Run("v1 chat completions via responses relay", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set(HeaderAccount, "keyruo")
		req.Header.Set("Authorization", "Bearer gw-test-key")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "relay-ok") {
			t.Fatalf("/v1/chat/completions (responses relay) status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get(HeaderAuth) != "relay" || rec.Header().Get(HeaderAccount) != "keyruo" {
			t.Fatalf("unexpected route headers: %v", rec.Header())
		}
	})

	// 4. /v1/chat/completions via wire_api=chat_completions (direct passthrough respecting allowlist)
	t.Run("v1 chat completions via chat_completions relay respecting allowlist", func(t *testing.T) {
		beforeResp := respHits.Load()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-fixture","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set(HeaderAccount, "chat-relay")
		req.Header.Set("Authorization", "Bearer gw-test-key")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "chat-relay-ok") {
			t.Fatalf("/v1/chat/completions (chat relay) status=%d body=%s", rec.Code, rec.Body.String())
		}
		if respHits.Load() != beforeResp || chatHits.Load() != 1 {
			t.Fatalf("expected allowlist to skip keyruo and hit chat-relay once: resp=%d chat=%d", respHits.Load()-beforeResp, chatHits.Load())
		}
		if lastChatAuth != "Bearer "+relayChatKey || !strings.HasPrefix(lastChatUA, "codex_cli_rs/") || lastChatExtra != "direct" || lastChatModel != "gpt-6.3-astra" {
			t.Fatalf("unexpected chat relay upstream: auth=%q ua=%q extra=%q model=%q", lastChatAuth, lastChatUA, lastChatExtra, lastChatModel)
		}
	})

	// 5. Model not in any allowlist -> 400 model_not_found without calling any relay
	t.Run("disallowed model fails cleanly without silent fallback", func(t *testing.T) {
		beforeResp := respHits.Load()
		beforeChat := chatHits.Load()
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"o3-disallowed","input":"hi"}`))
		req.Header.Set(HeaderAccount, "incompatible")
		req.Header.Set("Authorization", "Bearer gw-test-key")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model_not_found") {
			t.Fatalf("expected 400 model_not_found, got status=%d body=%s", rec.Code, rec.Body.String())
		}
		if respHits.Load() != beforeResp || chatHits.Load() != beforeChat {
			t.Fatal("disallowed model should not invoke any upstream relay")
		}
	})

	// 6. Upstream 400 error surfaces cleanly with raw key redacted
	t.Run("upstream error propagates with key redaction", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"trigger-upstream-400"}`))
		req.Header.Set(HeaderAccount, "keyruo")
		req.Header.Set("Authorization", "Bearer gw-test-key")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 upstream error, got status=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), relayRespKey) {
			t.Fatalf("upstream error leaked relay API key: %s", rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "[REDACTED]") {
			t.Fatalf("expected redacted error body, got %s", rec.Body.String())
		}
	})
}
