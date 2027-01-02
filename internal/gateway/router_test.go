// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestClassifyRequestAndRouterProfiles(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		tierHdr   string
		taskHdr   string
		wantTier  string
		wantExpl  bool
		wantProf  bool
		wantError bool
	}{
		{name: "default interactive", model: "gpt-6.3-astra", wantTier: TierPrimary},
		{name: "explicit tier background", model: "gpt-6.3-astra", tierHdr: "background", wantTier: TierBackground, wantExpl: true},
		{name: "explicit tier subagent", model: "claude-opus-5-5-high", tierHdr: "subagent", wantTier: TierBackground, wantExpl: true},
		{name: "explicit tier neon", model: "quotaswitch/auto", tierHdr: "neon", wantTier: TierPrimary, wantExpl: true, wantProf: true},
		{name: "explicit tier batch", model: "gemini-4-neon-high", tierHdr: "batch", wantTier: TierBackground, wantExpl: true},
		{name: "explicit tier batch carbon", model: "gemini-4-carbon-high", tierHdr: "batch", wantTier: TierBackground, wantExpl: true},
		{name: "explicit tier cheap", model: "gpt-6.3-astra", tierHdr: "cheap", wantTier: TierBackground, wantExpl: true},
		{name: "explicit tier primary overrides task", model: "quotaswitch/background", tierHdr: "primary", taskHdr: "subagent", wantTier: TierPrimary, wantExpl: true, wantProf: true},
		{name: "task subagent", model: "gpt-6.3-astra", taskHdr: "subagent", wantTier: TierBackground, wantExpl: true},
		{name: "task summarize", model: "gpt-6.3-astra", taskHdr: "summarize", wantTier: TierBackground, wantExpl: true},
		{name: "task architect", model: "gpt-fixture-mini", taskHdr: "architect", wantTier: TierPrimary, wantExpl: true},
		{name: "profile quotaswitch/background", model: "quotaswitch/background", wantTier: TierBackground, wantExpl: true, wantProf: true},
		{name: "profile quotaswitch/subagent", model: "quotaswitch/subagent", wantTier: TierBackground, wantExpl: true, wantProf: true},
		{name: "profile quotaswitch/batch", model: "quotaswitch/batch", wantTier: TierBackground, wantExpl: true, wantProf: true},
		{name: "profile quotaswitch/cheap", model: "quotaswitch/cheap", wantTier: TierBackground, wantExpl: true, wantProf: true},
		{name: "profile quotaswitch/primary", model: "quotaswitch/primary", wantTier: TierPrimary, wantProf: true},
		{name: "profile quotaswitch/auto default primary", model: "quotaswitch/auto", wantTier: TierPrimary, wantProf: true},
		{name: "profile quotaswitch/auto with background task", model: "quotaswitch/auto", taskHdr: "batch", wantTier: TierBackground, wantExpl: true, wantProf: true},
		{name: "implicit gpt-fixture-mini", model: "gpt-fixture-mini", wantTier: TierBackground},
		{name: "implicit gpt-test-mini", model: "gpt-test-mini", wantTier: TierBackground},
		{name: "implicit gemini-3.8-flash-low", model: "gemini-3.8-flash-low", wantTier: TierBackground},
		{name: "invalid tier header", model: "gpt-6.3-astra", tierHdr: "turbo-ultra", wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifyRequest(tc.model, tc.tierHdr, tc.taskHdr)
			if tc.wantError {
				if !errors.Is(err, ErrInvalidRoutingTier) {
					t.Fatalf("err = %v, want ErrInvalidRoutingTier", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.Tier != tc.wantTier || got.Explicit != tc.wantExpl || got.ProfileModel != tc.wantProf {
				t.Fatalf("ClassifyRequest = %+v, want tier=%q explicit=%v profile=%v", got, tc.wantTier, tc.wantExpl, tc.wantProf)
			}
		})
	}
}

func addTestAgyRegistryAccount(t *testing.T, store *registry.Store, alias, email, accessToken string, activate bool) string {
	t.Helper()
	future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	raw := []byte(fmt.Sprintf(`{"email":%q,"token":{"access_token":%q,"refresh_token":%q,"expiry":%q}}`,
		email, accessToken, "refresh-"+alias, future))
	res, err := store.Upsert(raw, alias, activate)
	if err != nil {
		t.Fatalf("Upsert agy %s: %v", alias, err)
	}
	return res.Account.ID
}

func TestSmartRouterCreditExpiryAutopilotAndPrimaryHeadroom(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)

	codexHome := filepath.Join(dir, "codex-home")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cacheJSON := `{
		"client_version": "0.167.0",
		"models": [
			{"slug": "gpt-fixture", "display_name": "gpt-fixture", "description": "Primary", "context_window": 500000, "input_modalities": ["text"]},
			{"slug": "gpt-6.3-astra", "display_name": "gpt-6.3-astra", "description": "Fast subagent", "context_window": 272000, "input_modalities": ["text"]}
		]
	}`
	if err := os.WriteFile(filepath.Join(codexHome, "models_cache.json"), []byte(cacheJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	codexStore := codex.NewStore(filepath.Join(dir, "codex-switcher"), codexHome)
	activeOAuthID := "oauth-primary"
	wsPrimary, wsSecondary := "ws-prim", "ws-sec"
	expPast := now.Add(-12 * time.Hour)
	expExhausted := now.Add(12 * time.Hour)
	expSoon := now.Add(48 * time.Hour)
	expLater := now.Add(9 * 24 * time.Hour)

	kPast := "test-key-past"
	kExh := "test-key-exhausted"
	kSoon := "test-key-soon"
	kLater := "test-key-later"

	acctOAuthPrimary := codex.StoredAccount{
		ID:        activeOAuthID,
		Name:      "codex-primary",
		AuthMode:  codex.AuthModeChatGPT,
		AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "oauth-tok-primary", AccountID: &wsPrimary},
		CreatedAt: now.Add(-10 * 24 * time.Hour),
	}
	acctOAuthSecondary := codex.StoredAccount{
		ID:        "oauth-secondary",
		Name:      "codex-secondary",
		AuthMode:  codex.AuthModeChatGPT,
		AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "oauth-tok-secondary", AccountID: &wsSecondary},
		CreatedAt: now.Add(-10 * 24 * time.Hour),
	}
	acctPast := codex.StoredAccount{
		ID: "api-expired", Name: "promo-expired", SubscriptionExpiresAt: &expPast,
		AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kPast},
		CreatedAt: now.Add(-15 * 24 * time.Hour),
	}
	acctExh := codex.StoredAccount{
		ID: "api-exhausted", Name: "promo-exhausted", SubscriptionExpiresAt: &expExhausted,
		AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kExh},
		CreatedAt: now.Add(-5 * 24 * time.Hour),
	}
	acctSoon := codex.StoredAccount{
		ID: "api-soon", Name: "promo-soon", SubscriptionExpiresAt: &expSoon,
		AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kSoon},
		CreatedAt: now.Add(-4 * 24 * time.Hour),
	}
	acctLater := codex.StoredAccount{
		ID: "api-later", Name: "promo-later", SubscriptionExpiresAt: &expLater,
		AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kLater},
		CreatedAt: now.Add(-2 * 24 * time.Hour),
	}
	if err := codexStore.Save(&codex.AccountsStore{
		Version:         1,
		ActiveAccountID: &activeOAuthID,
		Accounts:        []codex.StoredAccount{acctOAuthPrimary, acctOAuthSecondary, acctPast, acctExh, acctLater, acctSoon},
	}); err != nil {
		t.Fatal(err)
	}

	g30, g80, u5, u30 := 30.0, 80.0, 5.0, 30.0
	exhTrue := true
	if _, err := codexStore.CalibrateCredit(acctExh, CreditCalibrationHelper(g30, u30, &exhTrue), now); err != nil {
		t.Fatal(err)
	}
	if _, err := codexStore.CalibrateCredit(acctSoon, CreditCalibrationHelper(g30, u5, nil), now); err != nil {
		t.Fatal(err)
	}
	if _, err := codexStore.CalibrateCredit(acctLater, CreditCalibrationHelper(g80, u5, nil), now); err != nil {
		t.Fatal(err)
	}

	// Configure two Antigravity OAuth seats (active primary @ 65% headroom, secondary @ 90% headroom).
	agyStore := registry.NewStore(filepath.Join(dir, "agy-store"))
	agyPrimaryID := addTestAgyRegistryAccount(t, agyStore, "agy-primary", "primary@agy.test", "agy-tok-primary", true)
	agySecondaryID := addTestAgyRegistryAccount(t, agyStore, "agy-secondary", "secondary@agy.test", "agy-tok-secondary", false)

	var mu sync.Mutex
	soonExhausted := false
	laterExhausted := false
	var lastCodexModel, lastCodexServiceTier, lastAgyModel string

	codexUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderTier) != "" || r.Header.Get(HeaderTask) != "" {
			t.Errorf("gateway routing headers leaked upstream: tier=%q task=%q", r.Header.Get(HeaderTier), r.Header.Get(HeaderTask))
		}
		auth := r.Header.Get("Authorization")
		raw, _ := ioReadAll(r)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		reasoning, _ := body["reasoning"].(map[string]any)
		if body["model"] != DefaultCodexModel || reasoning["effort"] != "high" || body["reasoning_effort"] != nil {
			t.Errorf("unexpected wire model/effort: %v/%v", body["model"], reasoning["effort"])
		}

		mu.Lock()
		soonEx := soonExhausted
		laterEx := laterExhausted
		lastCodexModel, _ = body["model"].(string)
		lastCodexServiceTier, _ = body["service_tier"].(string)
		mu.Unlock()

		if (auth == "Bearer "+kSoon && soonEx) || (auth == "Bearer "+kLater && laterEx) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`))
			return
		}
		if auth == "Bearer "+kPast || auth == "Bearer "+kExh {
			t.Errorf("unexpected call to expired/exhausted key: %s", auth)
		}

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"type":"response.created","response":{"id":"resp_rt"}}`)
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, `data: {"type":"response.output_text.delta","delta":"routed"}`)
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, `data: {"type":"response.completed","response":{"id":"resp_rt","usage":{"input_tokens":1000,"output_tokens":500,"total_tokens":1500}}}`)
		_, _ = fmt.Fprintln(w)
		_, _ = fmt.Fprintln(w, `data: [DONE]`)
		_, _ = fmt.Fprintln(w)
	}))
	defer codexUpstream.Close()

	agyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-router"}`))
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			raw, _ := ioReadAll(r)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			lastAgyModel, _ = body["model"].(string)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintln(w, `data: {"traceId":"tr-1","response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"agy-ok"}]}}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10,"totalTokenCount":60}}}`)
			_, _ = fmt.Fprintln(w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer agyUpstream.Close()

	agyUsage := usage.NewClient("test")
	agyUsage.Endpoint = agyUpstream.URL + "/v1internal"
	agyUsage.HTTPClient = agyUpstream.Client()

	pool := NewPool(codexStore, agyStore, nil, agyUsage)
	pool.Now = func() time.Time { return now }
	// Seed live OAuth seat headroom: secondary seats have higher headroom than active seats.
	pool.UpdateSeatHeadroom(BackendCodex, activeOAuthID, 72)
	pool.UpdateSeatHeadroom(BackendCodex, "oauth-secondary", 96)
	pool.UpdateSeatHeadroom(BackendAgy, agyPrimaryID, 65)
	pool.UpdateSeatHeadroom(BackendAgy, agySecondaryID, 90)

	srv := NewServer(pool, codexHome, "router-secret")
	srv.CodexResponsesURL = codexUpstream.URL
	srv.AgyEndpoint = agyUpstream.URL
	srv.HTTPClient = codexUpstream.Client()

	doReq := func(path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer router-secret")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Invalid X-Quotaswitch-Tier returns 400 invalid_routing_tier.
	badRec := doReq("/v1/chat/completions", `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]}`, map[string]string{HeaderTier: "invalid-tier"})
	if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), `"code":"invalid_routing_tier"`) {
		t.Fatalf("invalid tier status=%d body=%s", badRec.Code, badRec.Body.String())
	}

	// An explicit OAuth pin still picks the highest-headroom seat.
	primRec := doReq("/v1/chat/completions", `{"model":"quotaswitch/primary","reasoning_effort":"low","messages":[{"role":"user","content":"design architecture"}]}`, map[string]string{HeaderAuth: "oauth"})
	if primRec.Code != http.StatusOK {
		t.Fatalf("primary chat status=%d body=%s", primRec.Code, primRec.Body.String())
	}
	if primRec.Header().Get(HeaderAccount) != "codex-secondary" || primRec.Header().Get(HeaderAuth) != "oauth" || primRec.Header().Get(HeaderTier) != TierPrimary {
		t.Fatalf("primary headers: account=%q auth=%q tier=%q", primRec.Header().Get(HeaderAccount), primRec.Header().Get(HeaderAuth), primRec.Header().Get(HeaderTier))
	}
	if lastCodexModel != "gpt-6.3-astra" || lastCodexServiceTier != "" {
		t.Fatalf("primary model=%q service_tier=%q, want gpt-6.3-astra / OAuth Standard", lastCodexModel, lastCodexServiceTier)
	}

	// 2. Strict subscription-first: even with expiring promo credits (48h left), healthy OAuth seats lead for primary AND background!
	primAutoRec := doReq("/v1/chat/completions", `{"model":"quotaswitch/primary","messages":[{"role":"user","content":"design architecture"}]}`, nil)
	if primAutoRec.Code != http.StatusOK || primAutoRec.Header().Get(HeaderAccount) != "codex-secondary" || primAutoRec.Header().Get(HeaderAuth) != "oauth" || lastCodexModel != "gpt-6.3-astra" || lastCodexServiceTier != "" {
		t.Fatalf("strict subscription-first primary: status=%d hdr=%v model=%q tier=%q", primAutoRec.Code, primAutoRec.Header(), lastCodexModel, lastCodexServiceTier)
	}

	// 3. Antigravity interactive Opus request picks highest-headroom Antigravity seat (agy-secondary @ 90% > agy-primary @ 65%).
	opusRec := doReq("/v1/chat/completions", `{"model":"claude-opus-5-5-high","messages":[{"role":"user","content":"review diff"}]}`, nil)
	if opusRec.Code != http.StatusOK {
		t.Fatalf("opus chat status=%d body=%s", opusRec.Code, opusRec.Body.String())
	}
	if !strings.Contains(opusRec.Header().Get(HeaderAccount), "agy-secondary") || lastAgyModel != "claude-opus-5-5-high" {
		t.Fatalf("opus routed to account=%q model=%q", opusRec.Header().Get(HeaderAccount), lastAgyModel)
	}

	// 4. Background subagent requests also use OAuth first (never pre-empted by expiring API credits).
	bgOAuthAgy := doReq("/v1/chat/completions", `{"model":"claude-opus-5-5-high","messages":[{"role":"user","content":"summarize logs"}]}`, map[string]string{HeaderTask: "subagent"})
	if bgOAuthAgy.Code != http.StatusOK || !strings.Contains(bgOAuthAgy.Header().Get(HeaderAccount), "agy-secondary") || bgOAuthAgy.Header().Get(HeaderModel) != DefaultAgyFlashModel {
		t.Fatalf("bgOAuthAgy: status=%d hdr=%v", bgOAuthAgy.Code, bgOAuthAgy.Header())
	}
	bgOAuthCodex := doReq("/v1/chat/completions", `{"model":"quotaswitch/background","messages":[{"role":"user","content":"run lint triage"}]}`, nil)
	if bgOAuthCodex.Code != http.StatusOK || bgOAuthCodex.Header().Get(HeaderAccount) != "codex-secondary" || bgOAuthCodex.Header().Get(HeaderAuth) != "oauth" || bgOAuthCodex.Header().Get(HeaderModel) != "gpt-6.3-astra" {
		t.Fatalf("bgOAuthCodex: status=%d hdr=%v", bgOAuthCodex.Code, bgOAuthCodex.Header())
	}

	// 5. Once ALL Codex OAuth seats are exhausted (0% headroom), Codex primary & background fall back to soonest-expiring healthy API org (promo-soon)!
	pool.UpdateSeatHeadroom(BackendCodex, activeOAuthID, 0)
	pool.UpdateSeatHeadroom(BackendCodex, "oauth-secondary", 0)

	bgFallback1 := doReq("/v1/chat/completions", `{"model":"quotaswitch/background","messages":[{"role":"user","content":"triage"}]}`, nil)
	if bgFallback1.Code != http.StatusOK || bgFallback1.Header().Get("X-Quotaswitch-Account-ID") != "promo-soon" || bgFallback1.Header().Get(HeaderAuth) != "api_key" || lastCodexModel != "gpt-6.3-astra" || lastCodexServiceTier != "default" {
		t.Fatalf("bgFallback1: status=%d hdr=%v model=%q tier=%q", bgFallback1.Code, bgFallback1.Header(), lastCodexModel, lastCodexServiceTier)
	}

	// A primary /v1/responses request rolls over to promo-later when promo-soon hits insufficient_quota.
	mu.Lock()
	soonExhausted = true
	mu.Unlock()
	respRec := doReq("/v1/responses", `{"model":"models/gpt-fixture","reasoning":{"effort":"medium","summary":"auto"},"input":"classify item"}`, nil)
	if respRec.Code != http.StatusOK {
		t.Fatalf("primary /v1/responses status=%d body=%s", respRec.Code, respRec.Body.String())
	}
	if respRec.Header().Get("X-Quotaswitch-Account-ID") != "promo-later" || respRec.Header().Get(HeaderAuth) != "api_key" || respRec.Header().Get(HeaderTier) != TierPrimary || lastCodexModel != DefaultAPIKeyPrimaryModel || lastCodexServiceTier != "default" {
		t.Fatalf("primary /v1/responses headers: id=%q auth=%q tier=%q", respRec.Header().Get("X-Quotaswitch-Account-ID"), respRec.Header().Get(HeaderAuth), respRec.Header().Get(HeaderTier))
	}

	// 6. When credits also exhaust, fail without switching the GPT request to Gemini.
	mu.Lock()
	laterExhausted = true
	mu.Unlock()

	fbAgyFromBg := doReq("/v1/chat/completions", `{"model":"quotaswitch/background","messages":[{"role":"user","content":"run lint triage"}]}`, nil)
	if fbAgyFromBg.Code < 400 || fbAgyFromBg.Header().Get("X-Quotaswitch-Provider") == BackendAgy {
		t.Fatalf("expected visible exhaustion: status=%d hdr=%v", fbAgyFromBg.Code, fbAgyFromBg.Header())
	}

	// 7. Verify /v1/routing reports strict subscription-first state and counters!
	rtReq := httptest.NewRequest(http.MethodGet, "/v1/routing", nil)
	rtReq.Header.Set("Authorization", "Bearer router-secret")
	rtRec := httptest.NewRecorder()
	srv.ServeHTTP(rtRec, rtReq)
	if rtRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/routing status=%d: %s", rtRec.Code, rtRec.Body.String())
	}
	var rt RoutingSummary
	if err := json.Unmarshal(rtRec.Body.Bytes(), &rt); err != nil {
		t.Fatalf("decode /v1/routing: %v", err)
	}
	if rt.AutopilotState != "oauth_only" || rt.CodexCredit != nil {
		t.Fatalf("AutopilotState = %q CodexCredit = %+v, want oauth_only / nil after promo exhaustion", rt.AutopilotState, rt.CodexCredit)
	}
	if rt.PrimaryRequests != 4 || rt.BackgroundRequests != 3 || rt.PromoCreditRequests != 2 || rt.PromoFallbackRequests != 1 {
		t.Fatalf("unexpected router stats: %+v", rt)
	}

	// Verify /v1/models advertises smart-router profiles.
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer router-secret")
	modelsRec := httptest.NewRecorder()
	srv.ServeHTTP(modelsRec, modelsReq)
	for _, wantID := range []string{ModelProfileAuto, ModelProfilePrimary, ModelProfileBackground} {
		if !strings.Contains(modelsRec.Body.String(), `"`+wantID+`"`) {
			t.Fatalf("/v1/models missing %q: %s", wantID, modelsRec.Body.String())
		}
	}
}

func TestExhaustedGPTDoesNotSwitchProvider(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	k1 := "test-only-api-key"

	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	acct := codex.StoredAccount{
		ID: "api-only", Name: "promo-only", SubscriptionExpiresAt: &exp,
		AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k1},
		CreatedAt: now,
	}
	if err := codexStore.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := codexStore.MarkCreditExhausted(acct, now); err != nil {
		t.Fatal(err)
	}

	agyStore := registry.NewStore(filepath.Join(dir, "agy"))
	_ = addTestAgyRegistryAccount(t, agyStore, "agy-backup", "backup@agy.test", "agy-tok-backup", true)

	agyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-fb"}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintln(w, `data: {"traceId":"tr-fb","response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"flash-fallback-ok"}]}}]}}`)
		_, _ = fmt.Fprintln(w)
	}))
	defer agyUpstream.Close()

	agyUsage := usage.NewClient("test")
	agyUsage.Endpoint = agyUpstream.URL + "/v1internal"
	agyUsage.HTTPClient = agyUpstream.Client()

	pool := NewPool(codexStore, agyStore, nil, agyUsage)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.AgyEndpoint = agyUpstream.URL
	srv.HTTPClient = agyUpstream.Client()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"quotaswitch/background","messages":[{"role":"user","content":"ping"}]}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "credit_balance_exhausted") || srv.Stats.PromoFallbackRequests.Load() != 0 {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestDefaultAgyPrimaryModelRoutesToNeonHighAndPreservesExplicitCarbonOverride(t *testing.T) {
	if DefaultAgyPrimaryModel != "gemini-4-neon-high" {
		t.Fatalf("DefaultAgyPrimaryModel = %q, want gemini-4-neon-high", DefaultAgyPrimaryModel)
	}

	dir := t.TempDir()
	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)

	agyStore := registry.NewStore(filepath.Join(dir, "agy-store"))
	agyID := addTestAgyRegistryAccount(t, agyStore, "agy-primary", "primary@agy.test", "agy-tok-primary", true)

	var mu sync.Mutex
	var seenModels []string
	agyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-neon"}`))
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			raw, _ := ioReadAll(r)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			if m, ok := body["model"].(string); ok {
				mu.Lock()
				seenModels = append(seenModels, m)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintln(w, `data: {"traceId":"tr-neon","response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"neon-ok"}]}}]}}`)
			_, _ = fmt.Fprintln(w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer agyUpstream.Close()

	agyUsage := usage.NewClient("test")
	agyUsage.Endpoint = agyUpstream.URL + "/v1internal"
	agyUsage.HTTPClient = agyUpstream.Client()

	pool := NewPool(nil, agyStore, nil, agyUsage)
	pool.Now = func() time.Time { return now }
	pool.UpdateSeatHeadroom(BackendAgy, agyID, 100)

	rt, _, _ := pool.RoutingSummary(filepath.Join(dir, "codex"), nil)
	if rt.Primary.Provider != BackendAgy || rt.Primary.Model != "gemini-4-neon-high" {
		t.Fatalf("RoutingSummary.Primary = %+v, want provider=%q model=%q", rt.Primary, BackendAgy, "gemini-4-neon-high")
	}

	srv := NewServer(pool, filepath.Join(dir, "codex"), "router-secret")
	srv.AgyEndpoint = agyUpstream.URL
	srv.HTTPClient = agyUpstream.Client()

	doReq := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)))
		req.Header.Set("Authorization", "Bearer router-secret")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// A non-GPT seat is available, but a GPT request must still fail visibly.
	for _, profile := range []string{ModelProfilePrimary, ModelProfileAuto, ModelProfileBackground, "gpt-fixture", "qs/primary", "auto"} {
		if rec := doReq(profile); rec.Code != 503 {
			t.Fatal(profile, rec.Code)
		}
	}
	if rec := doReq(DefaultAgyPrimaryModel); rec.Code != 200 {
		t.Fatal(rec.Code)
	}

	// Explicit caller override for gemini-4-carbon-high continues to pass through cleanly.
	carbonRec := doReq("gemini-4-carbon-high")
	if carbonRec.Code != http.StatusOK {
		t.Fatalf("explicit carbon status=%d body=%s", carbonRec.Code, carbonRec.Body.String())
	}
	if got := carbonRec.Header().Get(HeaderModel); got != "gemini-4-carbon-high" {
		t.Fatalf("explicit carbon X-Quotaswitch-Model = %q, want gemini-4-carbon-high", got)
	}

	mu.Lock()
	defer mu.Unlock()
	wantUpstream := []string{"gemini-4-neon-high", "gemini-4-carbon-high"}
	if len(seenModels) != len(wantUpstream) {
		t.Fatalf("upstream models = %v, want %v", seenModels, wantUpstream)
	}
	for i := range wantUpstream {
		if seenModels[i] != wantUpstream[i] {
			t.Fatalf("upstream models[%d] = %q, want %q (all=%v)", i, seenModels[i], wantUpstream[i], seenModels)
		}
	}
}

func TestFirstRoutingSummaryAfterLiveAPIKeyImport(t *testing.T) {
	for _, path := range []string{"/v1/routing", "/healthz"} {
		t.Run(path, func(t *testing.T) {
			store := codex.NewStore(t.TempDir(), t.TempDir())
			key := "fixture"
			liveAcct := codex.StoredAccount{AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Key: &key}}
			verifiedAt := time.Now().UTC().Format(time.RFC3339)
			if err := os.WriteFile(store.CreditLedgerPath(), []byte(`{"version":1,"accounts":{"API Key account":{"grant_usd":25,"no_card_verified":true,"no_card_verified_at":"`+verifiedAt+`","no_card_verified_identity":"`+liveAcct.NoCardProofIdentity()+`"}}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(liveAcct, time.Now()); err != nil {
				t.Fatal(err)
			}
			srv := NewServer(NewPool(store, nil, nil, nil), store.CodexHome, "fixture")
			for i := range 3 {
				primary, background := "unavailable", "unavailable"
				if i > 0 {
					data, err := store.Load()
					if err != nil {
						t.Fatal(err)
					}
					expiry := time.Now().Add(-time.Hour)
					if i == 1 {
						expiry = time.Now().Add(time.Hour)
						primary, background = "api_credits_only", CreditFallback
					}
					data.Accounts[0].SubscriptionExpiresAt = &expiry
					if err := store.Save(data); err != nil {
						t.Fatal(err)
					}
				}
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.Header.Set("Authorization", "Bearer fixture")
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				var summary RoutingSummary
				count := -1
				var target any = &summary
				if path == "/healthz" {
					target = &struct {
						Routing *RoutingSummary
						Count   *int `json:"codex_accounts"`
					}{&summary, &count}
				}
				if err := json.Unmarshal(w.Body.Bytes(), target); err != nil {
					t.Fatal(err)
				}
				if path == "/healthz" && count != min(i, 1) {
					t.Errorf("request %d count before routing import = %d", i, count)
				}
				if path == "/healthz" && i < 2 {
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
						t.Fatal(err)
					}
					for field, want := range map[string]string{"api_credits_remaining_usd": "25", "api_credits_grant_usd": "25", "api_credits_burn_usd_per_day": "0"} {
						got, exists := fields[field]
						if i == 0 && exists || i == 1 && string(got) != want {
							t.Errorf("health request %d: %s=%s", i, field, got)
						}
					}
				}
				if w.Code != 200 || summary.Primary.Mode != primary || summary.Background.Mode != background {
					t.Errorf("request %d: status=%d routing=%+v", i+1, w.Code, summary)
				}
			}
		})
	}
}

func TestRoutingSummaryFollowsReadySeatsAndCooldownExpiry(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for _, provider := range []string{BackendCodex, BackendAgy} {
		t.Run(provider, func(t *testing.T) {
			active, other := "active", "other"
			var pool *Pool
			if provider == BackendCodex {
				store := codex.NewStore(t.TempDir(), t.TempDir())
				if err := store.Save(&codex.AccountsStore{ActiveAccountID: &active, Accounts: []codex.StoredAccount{
					{ID: active, Name: active, AuthMode: codex.AuthModeChatGPT},
					{ID: other, Name: other, AuthMode: codex.AuthModeChatGPT},
				}}); err != nil {
					t.Fatal(err)
				}
				pool = NewPool(store, nil, nil, nil)
			} else {
				store := registry.NewStore(t.TempDir())
				active = addTestAgyRegistryAccount(t, store, "active", "active@example.com", "first", true)
				other = addTestAgyRegistryAccount(t, store, "other", "other@example.com", "second", false)
				pool = NewPool(nil, store, nil, nil)
			}
			pool.Now = func() time.Time { return now }
			pool.UpdateSeatHeadroom(provider, active, 95)
			pool.UpdateSeatHeadroom(provider, other, 50)
			pool.MarkCooldown(provider, other, time.Minute)
			for _, shared := range []bool{true, false} {
				summary, _, _ := pool.RoutingSummary(t.TempDir(), nil)
				if summary.Primary.Provider != provider || summary.Background.Provider != provider ||
					summary.Primary.Account == "" || (summary.Primary.Account == summary.Background.Account) != shared {
					t.Fatalf("shared=%t, primary=%+v background=%+v", shared, summary.Primary, summary.Background)
				}
				now = now.Add(time.Minute)
			}
		})
	}
}

func TestPoolCodexPrefersFiveHourLimitedSeatsOverWeeklyOnly(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))

	wsWeekly := "ws-weekly-only"
	wsTeamLow := "ws-team-low"
	wsTeamHigh := "ws-team-high"
	activeID := "seat-weekly"
	if err := codexStore.Save(&codex.AccountsStore{
		Version:         1,
		ActiveAccountID: &activeID,
		Accounts: []codex.StoredAccount{
			{
				ID:        "seat-weekly",
				Name:      "ws-4970df",
				AuthMode:  codex.AuthModeChatGPT,
				AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-weekly", AccountID: &wsWeekly},
				CreatedAt: now,
			},
			{
				ID:        "seat-team-low",
				Name:      "team-low",
				AuthMode:  codex.AuthModeChatGPT,
				AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-team-low", AccountID: &wsTeamLow},
				CreatedAt: now,
			},
			{
				ID:        "seat-team-high",
				Name:      "team-high",
				AuthMode:  codex.AuthModeChatGPT,
				AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-team-high", AccountID: &wsTeamHigh},
				CreatedAt: now,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	idByName := map[string]string{
		"ws-4970df": "seat-weekly",
		"team-low":  "seat-team-low",
		"team-high": "seat-team-high",
	}

	pool := NewPool(codexStore, nil, nil, nil)
	pool.Now = func() time.Time { return now }

	// Active weekly-only seat has 100% weekly, while 5H-limited team seats have 40% and 80%.
	// Both 5H seats must strictly beat the weekly-only seat, ordered by headroom within the 5H tier.
	pool.UpdateCodexSeatHeadroom(idByName["ws-4970df"], 100, false)
	pool.UpdateCodexSeatHeadroom(idByName["team-low"], 40, true)
	pool.UpdateCodexSeatHeadroom(idByName["team-high"], 80, true)

	cands, err := pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 3 || cands[0].Account.Name != "team-high" || cands[1].Account.Name != "team-low" || cands[2].Account.Name != "ws-4970df" {
		t.Fatalf("primary order = [%s, %s, %s], want [team-high, team-low, ws-4970df]", cands[0].Account.Name, cands[1].Account.Name, cands[2].Account.Name)
	}

	// Updating a 5H seat's headroom via UpdateSeatHeadroom (e.g. stream event) preserves its 5H tier.
	pool.UpdateSeatHeadroom(BackendCodex, idByName["team-low"], 92)
	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].Account.Name != "team-low" || cands[1].Account.Name != "team-high" || cands[2].Account.Name != "ws-4970df" {
		t.Fatalf("after stream update order = [%s, %s, %s], want [team-low, team-high, ws-4970df]", cands[0].Account.Name, cands[1].Account.Name, cands[2].Account.Name)
	}

	// When all 5H seats drop to reserve/exhausted (<=1%), cleanly fall back to weekly-only seat first.
	pool.UpdateCodexSeatHeadroom(idByName["team-low"], 1, true)
	pool.UpdateCodexSeatHeadroom(idByName["team-high"], 0, true)
	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].Account.Name != "ws-4970df" {
		t.Fatalf("depleted 5H fallback first candidate = %q, want ws-4970df", cands[0].Account.Name)
	}

	// SyncSeatHeadroom populates 5H vs weekly-only tiers directly from wham usage snapshots.
	wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("ChatGPT-Account-Id") {
		case wsWeekly:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "self_serve",
				"rate_limit": map[string]any{
					"primary_window": map[string]any{"used_percent": 0.0, "limit_window_seconds": 604800, "reset_at": now.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		case wsTeamLow:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": 30.0, "limit_window_seconds": 18000, "reset_at": now.Add(2 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 10.0, "limit_window_seconds": 604800, "reset_at": now.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		case wsTeamHigh:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": 5.0, "limit_window_seconds": 18000, "reset_at": now.Add(2 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 2.0, "limit_window_seconds": 604800, "reset_at": now.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		}
	}))
	defer wham.Close()

	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = wham.URL
	usageClient.Now = func() time.Time { return now }
	pool.SyncSeatHeadroom(t.Context(), usageClient)

	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].Account.Name != "team-high" || cands[1].Account.Name != "team-low" || cands[2].Account.Name != "ws-4970df" {
		t.Fatalf("post-sync order = [%s, %s, %s], want [team-high, team-low, ws-4970df]", cands[0].Account.Name, cands[1].Account.Name, cands[2].Account.Name)
	}
}

func CreditCalibrationHelper(grant, used float64, exhausted *bool) codex.CreditCalibration {
	noCard := true
	return codex.CreditCalibration{
		GrantUSD:       &grant,
		UsedUSD:        &used,
		ResetMetered:   true,
		Exhausted:      exhausted,
		NoCardVerified: &noCard,
	}
}

func ioReadAll(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	var buf strings.Builder
	b := make([]byte, 4096)
	for {
		n, err := r.Body.Read(b)
		if n > 0 {
			buf.Write(b[:n])
		}
		if err != nil {
			break
		}
	}
	return []byte(buf.String()), nil
}

func TestStrictSubscriptionFirstNeverPreemptsOAuthWithExpiringCredits(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name    string
		expires time.Duration
		used    float64
	}{
		{"expiring in 1h idle", time.Hour, 0},
		{"expiring in 2d shortfall", 2 * 24 * time.Hour, 1},
		{"expiring in 14d idle", 14 * 24 * time.Hour, 0},
		{"outside window", 14*24*time.Hour + time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := codex.NewStore(t.TempDir(), t.TempDir())
			key := "fixture"
			api := codex.StoredAccount{ID: "promo", Name: "promo", CreatedAt: now.Add(-24 * time.Hour), AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key}}
			if tc.expires != 0 {
				end := now.Add(tc.expires)
				api.SubscriptionExpiresAt = &end
			}
			seat := codex.StoredAccount{ID: "seat", Name: "seat", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "fixture"}}
			if err := store.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{seat, api}}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CalibrateCredit(api, CreditCalibrationHelper(30, tc.used, nil), now); err != nil {
				t.Fatal(err)
			}
			pool := NewPool(store, nil, nil, nil)
			pool.Now = func() time.Time { return now }
			pool.UpdateSeatHeadroom(BackendCodex, "seat", 4)
			for _, tier := range []string{TierPrimary, TierBackground} {
				c, err := pool.CodexCandidatesForTier("", "auto", tier)
				if err != nil || len(c) != 2 || c[0].ID != "seat" || c[1].ID != "promo" {
					t.Fatalf("tier=%s want [seat promo], got %+v err=%v", tier, c, err)
				}
			}
			rt, _, err := pool.RoutingSummary(store.CodexHome, nil)
			if err != nil || rt.Primary.Account != "seat" || rt.Background.Account != "seat" || rt.AutopilotState != "oauth_first_credit_fallback" {
				t.Fatalf("summary primary=%+v background=%+v state=%q err=%v", rt.Primary, rt.Background, rt.AutopilotState, err)
			}
			if rt.CodexCredit == nil || rt.CodexCredit.Account != "promo" || rt.CodexCredit.Mode != CreditFallback {
				t.Fatalf("expected fallback credit target promo, got %+v", rt.CodexCredit)
			}
		})
	}
}
