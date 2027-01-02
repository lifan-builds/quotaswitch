// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestHealthEndpointsRestrictUnauthenticatedDetails(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	k1 := "sk-health-secret"
	exp := now.Add(48 * time.Hour)
	email := "owner-private@example.com"
	acct := codex.StoredAccount{
		ID:                    "api-health",
		Name:                  "secret-promo-alias",
		Email:                 &email,
		AuthMode:              codex.AuthModeAPIKey,
		AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k1},
		SubscriptionExpiresAt: &exp,
		CreatedAt:             now.Add(-24 * time.Hour),
	}
	if err := codexStore.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	grant, used := 50.0, 10.0
	if _, err := codexStore.CalibrateCredit(acct, codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &used, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(codexStore, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(dir, "codex"), "super-secret-key")

	for _, path := range []string{"/", "/health", "/healthz"} {
		for _, authHdr := range []string{"", "Bearer wrong-key"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if authHdr != "" {
				req.Header.Set("Authorization", authHdr)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s (auth=%q) status = %d", path, authHdr, rec.Code)
			}
			body := rec.Body.String()
			for _, forbidden := range []string{
				"routing", "codex_accounts", "agy_accounts", "models_count",
				"api_credits_remaining_usd", "api_credits_grant_usd", "api_credits_burn_usd_per_day",
				"secret-promo-alias", "owner-private@example.com",
			} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("unauthenticated GET %s leaked %q: %s", path, forbidden, body)
				}
			}
			var doc map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatalf("decode %s: %v", path, err)
			}
			if len(doc) != 3 || doc["ok"] != true || doc["service"] != "quotaswitch-gateway" || doc["native_codex"] != true {
				t.Fatalf("unexpected minimal health payload on %s: %#v", path, doc)
			}
		}
	}

	// Authenticated /healthz returns full routing & credit metadata.
	authReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	authReq.Header.Set("Authorization", "Bearer super-secret-key")
	authRec := httptest.NewRecorder()
	srv.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("authenticated /healthz status = %d", authRec.Code)
	}
	var full map[string]any
	if err := json.Unmarshal(authRec.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	for _, wantKey := range []string{"routing", "codex_accounts", "api_credits_remaining_usd", "api_credits_grant_usd"} {
		if _, ok := full[wantKey]; !ok {
			t.Fatalf("authenticated /healthz missing %q: %#v", wantKey, full)
		}
	}
}

func TestPrimaryAndFastCodexBuiltinCatalog(t *testing.T) {
	if models := BuiltinCodexModelEntries(); len(models) != 1 || models[0].ModelID != DefaultCodexModel {
		t.Fatalf("catalog = %+v", models)
	}

	emptyCodexHome := t.TempDir()
	pModel, pEffort := codexOAuthModelFor(RouteDecision{Tier: TierPrimary, ProfileModel: true}, emptyCodexHome)
	if pModel != "gpt-6.3-astra" || pEffort != "high" {
		t.Fatalf("primary profile = (%q, %q), want (gpt-6.3-astra, high)", pModel, pEffort)
	}
	bModel, bEffort := codexOAuthModelFor(RouteDecision{Tier: TierBackground, Explicit: true, ProfileModel: true}, emptyCodexHome)
	if bModel != "gpt-6.3-astra" || bEffort != "high" {
		t.Fatalf("background profile = (%q, %q), want (gpt-6.3-astra, high)", bModel, bEffort)
	}
	_, aliasPrim, aliasPrimEff := ResolveModel("gpt-fixture", emptyCodexHome)
	if aliasPrim != "gpt-6.3-astra" || aliasPrimEff != "high" {
		t.Fatalf("ResolveModel(gpt-6.3-astra, builtin) = (%q, %q), want (gpt-6.3-astra, high)", aliasPrim, aliasPrimEff)
	}
	_, aliasFast, aliasFastEff := ResolveModel("gpt-fixture-mini", emptyCodexHome)
	if aliasFast != "gpt-6.3-astra" || aliasFastEff != "high" {
		t.Fatalf("ResolveModel(gpt-fixture-mini, builtin) = (%q, %q), want (gpt-6.3-astra, high)", aliasFast, aliasFastEff)
	}
	_, astra63, astra63Eff := ResolveModel("gpt-6.3-astra", emptyCodexHome)
	if astra63 != "gpt-6.3-astra" || astra63Eff != "high" {
		t.Fatalf("ResolveModel(gpt-6.3-astra, builtin) = (%q, %q), want (gpt-6.3-astra, high)", astra63, astra63Eff)
	}

	// End-to-end quotaswitch/primary against builtin catalog (no models_cache.json).
	var gotModel, gotEffort string
	srv, _ := codexErrorTestServer(t, completedCodexTestStream, completedCodexTestStream)
	srv.CodexHome = emptyCodexHome
	srv.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Model     string `json:"model"`
			Reasoning struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		gotEffort = body.Reasoning.Effort
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(completedCodexTestStream)),
		}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"quotaswitch/primary","messages":[{"role":"user","content":"design"}]}`))
	req.Header.Set("Authorization", "Bearer test")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotModel != "gpt-6.3-astra" || gotEffort != "high" {
		t.Fatalf("quotaswitch/primary sent model=%q effort=%q, want (gpt-6.3-astra, high)", gotModel, gotEffort)
	}
}

func TestCodexStreamFailoverDoesNotLeakSSEHeaders(t *testing.T) {
	failed := "data: " + `{"type":"response.created","response":{"id":"resp_fail"}}` + "\n\ndata: " + `{"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"quota"}}}` + "\n\n"
	srv, calls := codexErrorTestServer(t, failed, failed)
	rec := codexErrorTestRequest(srv, true)
	if calls.Load() != 2 || rec.Code != http.StatusTooManyRequests {
		t.Fatalf("calls=%d status=%d body=%s", calls.Load(), rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "" {
		t.Fatalf("SSE Cache-Control leaked onto JSON error: %q", cc)
	}
	if conn := rec.Header().Get("Connection"); conn != "" {
		t.Fatalf("SSE Connection leaked onto JSON error: %q", conn)
	}
}

func TestCodexUnifiedSSEMessageFallbackRateLimitsAndUnknownItemID(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_u1"}}`,
		`data: {"type":"codex.rate_limits","rate_limits":{"primary_window":{"used_percent":40}}}`,
		`data: {"type":"response.output_item.added","item":{"id":"fc_1","call_id":"call_1","type":"function_call","name":"run_cmd"}}`,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_unknown","delta":"CORRUPT"}`,
		`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"ok\":true}"}`,
		`data: {"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"fallback text"}]}}`,
		`data: {"type":"response.completed","response":{"id":"resp_u1","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
		"",
	}, "\n")

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			srv, _ := codexErrorTestServer(t, sse, sse)
			rec := codexErrorTestRequest(srv, stream)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, "fallback text") {
				t.Fatalf("missing output_item.done message fallback text:\n%s", body)
			}
			if strings.Contains(body, "CORRUPT") {
				t.Fatalf("unknown item_id corrupted tool call 0:\n%s", body)
			}
			if !strings.Contains(body, `\"ok\":true`) {
				t.Fatalf("missing valid tool call arguments:\n%s", body)
			}
			pct, ok := srv.Pool.SeatHeadroom(BackendCodex, "acc-1")
			if !ok || pct != 60 {
				t.Fatalf("SeatHeadroom = (%d, %t), want (60, true)", pct, ok)
			}
		})
	}
}

func TestResponsesAPIKeyPreservesStoreAndOAuthEnforcesStreamTrue(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	exp := now.Add(48 * time.Hour)
	apiKey := "sk-resp-1"
	ws := "ws-oauth-1"

	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	if err := store.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "api-1", Name: "api-1", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey}, SubscriptionExpiresAt: &exp, CreatedAt: now},
			{ID: "oauth-1", Name: "oauth-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "oauth-tok-1", AccountID: &ws}, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	seedTestGrants(t, store, now)

	var mu sync.Mutex
	var apiPayload, oauthPayload map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if r.Header.Get("Authorization") == "Bearer "+apiKey {
			apiPayload = body
			mu.Unlock()
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded"}}`)
			return
		}
		oauthPayload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer upstream.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.CodexResponsesURL = upstream.URL

	// Request uses credits_first (tries api-1 first, fails over to oauth-1) with stream:false & previous_response_id.
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","previous_response_id":"resp_prev_99","input":"hi","stream":false}`))
	req.Header.Set(HeaderAuth, "credits_first")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	if _, has := apiPayload["store"]; has {
		t.Fatalf("API-key request unexpectedly injected store: %#v", apiPayload)
	}
	if _, has := apiPayload["instructions"]; has {
		t.Fatalf("API-key request unexpectedly injected instructions: %#v", apiPayload)
	}
	if apiPayload["previous_response_id"] != "resp_prev_99" {
		t.Fatalf("API-key request lost previous_response_id: %#v", apiPayload)
	}
	if oauthPayload["stream"] != true || oauthPayload["store"] != false || oauthPayload["instructions"] != defaultDirectInstructions {
		t.Fatalf("OAuth failover payload missing required fields: %#v", oauthPayload)
	}
}

func TestResponsesStreamFailoverOnServerErrorAndPrematureEOF(t *testing.T) {
	prelude := "event: response.created\ndata: {\"type\":\"response.created\"}\n\nevent: response.in_progress\ndata: {\"type\":\"response.in_progress\"}\n\n"
	for _, tc := range []struct {
		name  string
		first string
	}{
		{"retryable 5xx server_error", prelude + "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"message\":\"upstream crashed\"}}}\n\n"},
		{"premature EOF during prelude", prelude},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := codexErrorTestServer(t, tc.first, completedCodexTestStream)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
			req.Header.Set("Authorization", "Bearer test")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if calls.Load() != 2 || rec.Code != http.StatusOK || rec.Body.String() != completedCodexTestStream {
				t.Fatalf("expected failover: calls=%d status=%d body=%q", calls.Load(), rec.Code, rec.Body.String())
			}
			if rec.Header().Get(HeaderAccount) != "account 2" {
				t.Fatalf("account = %q, want account 2", rec.Header().Get(HeaderAccount))
			}
		})
	}
}

func TestResponsesNonStreamingLargeBodyMetersUsage(t *testing.T) {
	srv := platformTestServer(t)
	bigPayload := fmt.Sprintf(`{"id":"resp_big","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}],"usage":{"input_tokens":5000,"input_tokens_details":{"cached_tokens":1000},"output_tokens":2000,"total_tokens":7000}}`, strings.Repeat("A", maxResponseCaptureBytes+64*1024))
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, bigPayload)
	}))
	defer up.Close()
	srv.CodexResponsesURL = up.URL

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"big"}`))
	req.Header.Set("Authorization", "Bearer quotaswitch-local")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != len(bigPayload) {
		t.Fatalf("status=%d bodyLen=%d want %d", rec.Code, rec.Body.Len(), len(bigPayload))
	}
	report, err := srv.Pool.CreditsSummary()
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Accounts) == 0 || report.Accounts[0].InputTokens != 5000 || report.Accounts[0].CachedTokens != 1000 || report.Accounts[0].OutputTokens != 2000 || report.Accounts[0].MeteredUSD <= 0 {
		t.Fatalf("large >1MB non-streaming response metered $0 / wrong tokens: %+v", report.Accounts[0])
	}
}

func TestAgyPreCommitSSEFailoverAcrossAgyAndToCodex(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	agyStore := registry.NewStore(filepath.Join(dir, "agy"))
	id1 := addTestAgyRegistryAccount(t, agyStore, "agy-1", "a1@agy.test", "agy-tok-1", true)
	id2 := addTestAgyRegistryAccount(t, agyStore, "agy-2", "a2@agy.test", "agy-tok-2", false)

	var agyCalls atomic.Int32
	failBothAgy := false
	agyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"proj-1"}`)
			return
		}
		agyCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if failBothAgy || r.Header.Get("Authorization") == "Bearer agy-tok-1" {
			_, _ = io.WriteString(w, `data: {"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"traceId":"tr-2","response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"agy-seat-2-ok"}]}}]}}`+"\n\n")
	}))
	defer agyUp.Close()

	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	ws := "ws-fb"
	if err := codexStore.Save(&codex.AccountsStore{
		Version:  1,
		Accounts: []codex.StoredAccount{{ID: "cdx-1", Name: "cdx-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "cdx-tok", AccountID: &ws}, CreatedAt: now}},
	}); err != nil {
		t.Fatal(err)
	}
	codexUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer codexUp.Close()

	agyUsage := usage.NewClient("test")
	agyUsage.Endpoint = agyUp.URL + "/v1internal"
	agyUsage.HTTPClient = agyUp.Client()

	// 1. Pre-commit RESOURCE_EXHAUSTED on Agy seat 1 fails over to Agy seat 2 (both streaming & non-streaming).
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("agy-to-agy/stream=%t", stream), func(t *testing.T) {
			pool := NewPool(codexStore, agyStore, nil, agyUsage)
			pool.Now = func() time.Time { return now }
			pool.UpdateSeatHeadroom(BackendAgy, id1, 90)
			pool.UpdateSeatHeadroom(BackendAgy, id2, 80)
			srv := NewServer(pool, filepath.Join(dir, "codex"), "")
			srv.AgyEndpoint = agyUp.URL
			srv.CodexResponsesURL = codexUp.URL

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"gemini-4-carbon-high","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, stream)))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "agy-seat-2-ok") {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if !pool.isCoolingDown(BackendAgy, id1, now) {
				t.Fatal("expected seat 1 to be cooling down")
			}
			if pct, ok := pool.SeatHeadroom(BackendAgy, id1); !ok || pct != 0 {
				t.Fatalf("seat 1 headroom = (%d, %t), want (0, true)", pct, ok)
			}
		})
	}

	// 2. When all Agy seats emit pre-commit RESOURCE_EXHAUSTED on quotaswitch/primary, failover continues to Codex!
	failBothAgy = true
	pool := NewPool(codexStore, agyStore, nil, agyUsage)
	pool.Now = func() time.Time { return now }
	pool.UpdateSeatHeadroom(BackendAgy, id1, 95)
	pool.UpdateSeatHeadroom(BackendCodex, "cdx-1", 50)
	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.AgyEndpoint = agyUp.URL
	srv.CodexResponsesURL = codexUp.URL

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"quotaswitch/primary","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "healthy reply") || rec.Header().Get("X-Quotaswitch-Provider") != BackendCodex {
		t.Fatalf("expected failover to Codex: status=%d provider=%q body=%s", rec.Code, rec.Header().Get("X-Quotaswitch-Provider"), rec.Body.String())
	}
}

func TestPoolSeatHeadroomTTLExpiresTransientZero(t *testing.T) {
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	pool := NewPool(nil, nil, nil, nil)
	pool.Now = func() time.Time { return now }

	pool.UpdateSeatHeadroom(BackendCodex, "seat-zero", 0)
	pool.MarkCooldown(BackendCodex, "seat-zero", 5*time.Minute)
	pool.UpdateSeatHeadroom(BackendCodex, "seat-ok", 80)

	now = now.Add(2 * time.Minute)
	if pct, ok := pool.SeatHeadroom(BackendCodex, "seat-zero"); !ok || pct != 0 {
		t.Fatalf("during cooldown: got (%d, %t), want (0, true)", pct, ok)
	}
	if pct, ok := pool.SeatHeadroom(BackendCodex, "seat-ok"); !ok || pct != 80 {
		t.Fatalf("seat-ok at +2m: got (%d, %t), want (80, true)", pct, ok)
	}

	// After 5m cooldown & zero-headroom TTL, transient 0% expires.
	now = now.Add(4 * time.Minute)
	if pct, ok := pool.SeatHeadroom(BackendCodex, "seat-zero"); ok {
		t.Fatalf("after TTL expired: seat-zero still pinned at (%d, %t), want expired", pct, ok)
	}
	if pct, ok := pool.SeatHeadroom(BackendCodex, "seat-ok"); !ok || pct != 80 {
		t.Fatalf("seat-ok at +6m: got (%d, %t), want (80, true)", pct, ok)
	}

	// After 10m TTL, non-zero cached headroom also expires.
	now = now.Add(5 * time.Minute)
	if pct, ok := pool.SeatHeadroom(BackendCodex, "seat-ok"); ok {
		t.Fatalf("seat-ok after 11m: got (%d, %t), want expired", pct, ok)
	}
}

func TestMarkHealthyPreservesPrimaryAffinityFromBackgroundAndAPIKey(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	exp := now.Add(48 * time.Hour)
	apiKey := "sk-bg-key"
	ws1, ws2 := "ws-1", "ws-2"

	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	if err := codexStore.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "oauth-prim", Name: "oauth-prim", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "t1", AccountID: &ws1}, CreatedAt: now},
			{ID: "oauth-sec", Name: "oauth-sec", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "t2", AccountID: &ws2}, CreatedAt: now},
			{ID: "api-bg", Name: "api-bg", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey}, SubscriptionExpiresAt: &exp, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	seedTestGrants(t, codexStore, now)
	agyStore := registry.NewStore(filepath.Join(dir, "agy"))
	agyPrim := addTestAgyRegistryAccount(t, agyStore, "agy-prim", "p@agy.test", "agy-p", true)
	agySec := addTestAgyRegistryAccount(t, agyStore, "agy-sec", "s@agy.test", "agy-s", false)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"p"}`)
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"traceId":"t","response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"ok"}]}}]}}`+"\n\n")
		case strings.HasPrefix(r.URL.Path, "/v1/embeddings"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","model":"text-embedding-3-small","data":[],"usage":{"prompt_tokens":5,"total_tokens":5}}`)
		default:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, completedCodexTestStream)
		}
	}))
	defer up.Close()

	agyUsage := usage.NewClient("test")
	agyUsage.Endpoint = up.URL + "/v1internal"
	agyUsage.HTTPClient = up.Client()

	pool := NewPool(codexStore, agyStore, nil, agyUsage)
	pool.Now = func() time.Time { return now }
	pool.MarkHealthy(BackendCodex, "oauth-prim")
	pool.MarkHealthy(BackendAgy, agyPrim)

	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.CodexResponsesURL = up.URL
	srv.OpenAIBaseURL = up.URL
	srv.AgyEndpoint = up.URL

	for _, tc := range []struct {
		path    string
		body    string
		headers map[string]string
	}{
		{"/v1/chat/completions", `{"model":"quotaswitch/background","messages":[{"role":"user","content":"bg api"}]}`, nil},
		{"/v1/embeddings", `{"model":"text-embedding-3-small","input":"hi"}`, nil},
		{"/v1/chat/completions", `{"model":"quotaswitch/background","messages":[{"role":"user","content":"bg oauth"}]}`, map[string]string{HeaderAuth: "oauth", HeaderAccount: "oauth-sec"}},
		{"/v1/chat/completions", `{"model":"claude-opus-5-5-high","messages":[{"role":"user","content":"bg agy"}]}`, map[string]string{HeaderTier: "background", HeaderAuth: "oauth", HeaderAccount: agySec}},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", tc.path, rec.Code, rec.Body.String())
		}
	}
	if pool.preferredCodex != "oauth-prim" {
		t.Fatalf("preferredCodex overwritten to %q, want oauth-prim", pool.preferredCodex)
	}
	if pool.preferredAgy != agyPrim {
		t.Fatalf("preferredAgy overwritten to %q, want %q", pool.preferredAgy, agyPrim)
	}
}

func TestPlanChatRoutesAndBackgroundAuthValidationAndServedModel(t *testing.T) {
	// 1. Pure PlanChatRoutes unit tests.
	if _, err := PlanChatRoutes(RouteDecision{Tier: TierBackground, Explicit: true}, "", "bogus"); err == nil {
		t.Fatal("PlanChatRoutes accepted invalid authPref")
	}
	// Strict subscription-first: default background Agy route tries Agy OAuth first, then Codex (OAuth -> API fallback).
	steps, err := PlanChatRoutes(RouteDecision{Tier: TierBackground, Explicit: true, RequestedModel: "claude-opus-5-5-high"}, "", "")
	if err != nil || len(steps) != 2 || steps[0].Backend != BackendAgy || steps[0].AuthPref != "oauth" || steps[1].Backend != BackendCodex || steps[1].AuthPref != "auto" {
		t.Fatalf("unexpected background Agy plan: %+v err=%v", steps, err)
	}
	stepsCreditsFirst, err := PlanChatRoutes(RouteDecision{Tier: TierBackground, Explicit: true, RequestedModel: "claude-opus-5-5-high"}, "", "credits_first")
	if err != nil || len(stepsCreditsFirst) != 3 || stepsCreditsFirst[0].Backend != BackendCodex || stepsCreditsFirst[0].AuthPref != "api_key" || stepsCreditsFirst[1].Backend != BackendAgy || stepsCreditsFirst[2].Backend != BackendCodex || stepsCreditsFirst[2].AuthPref != "oauth" {
		t.Fatalf("unexpected explicit credits_first background Agy plan: %+v err=%v", stepsCreditsFirst, err)
	}
	stepsAPIOnly, err := PlanChatRoutes(RouteDecision{Tier: TierBackground, Explicit: true, ProfileModel: true}, "", "credits")
	if err != nil || len(stepsAPIOnly) != 1 || stepsAPIOnly[0].AuthPref != "api_key" {
		t.Fatalf("unexpected api_key-only background plan: %+v err=%v", stepsAPIOnly, err)
	}
	stepsOAuthOnly, err := PlanChatRoutes(RouteDecision{Tier: TierBackground, Explicit: true, ProfileModel: true}, "", "oauth")
	if err != nil || len(stepsOAuthOnly) != 1 || stepsOAuthOnly[0].AuthPref != "oauth" || stepsOAuthOnly[0].PromoFallback {
		t.Fatalf("unexpected oauth-only background plan: %+v err=%v", stepsOAuthOnly, err)
	}

	// 2. HTTP validation of invalid X-Quotaswitch-Auth in explicit background mode + served model reporting + scoped PromoFallbackRequests.
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	expPast := now.Add(-1 * time.Hour)
	kExpired := "sk-expired"
	ws := "ws-1"

	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	if err := store.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "api-exp", Name: "api-exp", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kExpired}, SubscriptionExpiresAt: &expPast, CreatedAt: now.Add(-48 * time.Hour)},
			{ID: "oauth-1", Name: "oauth-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-1", AccountID: &ws}, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer up.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.CodexResponsesURL = up.URL

	// Invalid X-Quotaswitch-Auth in explicit background mode must return 400.
	badAuthReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"quotaswitch/background","messages":[{"role":"user","content":"hi"}]}`))
	badAuthReq.Header.Set(HeaderAuth, "not-a-valid-auth")
	badAuthRec := httptest.NewRecorder()
	srv.ServeHTTP(badAuthRec, badAuthReq)
	if badAuthRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid X-Quotaswitch-Auth status = %d, want 400: %s", badAuthRec.Code, badAuthRec.Body.String())
	}

	// Expired API key must NOT increment PromoFallbackRequests, and downgraded response JSON must report actual served model (gpt-6.3-astra, not gpt-6.3-astra!).
	bgReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","stream":false,"messages":[{"role":"user","content":"lint"}]}`))
	bgReq.Header.Set(HeaderTier, "background")
	bgRec := httptest.NewRecorder()
	srv.ServeHTTP(bgRec, bgReq)
	if bgRec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", bgRec.Code, bgRec.Body.String())
	}
	if srv.Stats.PromoFallbackRequests.Load() != 0 {
		t.Fatalf("PromoFallbackRequests = %d, want 0 when only API key is expired", srv.Stats.PromoFallbackRequests.Load())
	}
	var resp ChatCompletionResponse
	if err := json.Unmarshal(bgRec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Model != "gpt-6.3-astra" {
		t.Fatalf("response JSON model = %q, want actual downgraded model gpt-6.3-astra", resp.Model)
	}

	// With an active unexpired API key present, explicit X-Quotaswitch-Auth=oauth or pinned OAuth account must NOT increment PromoFallbackRequests.
	expFuture := now.Add(48 * time.Hour)
	kActive := "sk-active"
	if err := store.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "api-active", Name: "api-active", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kActive}, SubscriptionExpiresAt: &expFuture, CreatedAt: now},
			{ID: "oauth-1", Name: "oauth-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-1", AccountID: &ws}, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, hdrs := range []map[string]string{
		{HeaderTier: "background", HeaderAuth: "oauth"},
		{HeaderTier: "background", HeaderAccount: "oauth-1"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","stream":false,"messages":[{"role":"user","content":"lint"}]}`))
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("headers=%v status=%d body=%s", hdrs, rec.Code, rec.Body.String())
		}
	}
	if srv.Stats.PromoFallbackRequests.Load() != 0 {
		t.Fatalf("PromoFallbackRequests = %d, want 0 for auth=oauth / pinned non-API-key account", srv.Stats.PromoFallbackRequests.Load())
	}

	// Agy background downgrade (claude-opus-5-5-high -> gemini-3.8-flash-low) also reports served model in JSON.
	agyStore := registry.NewStore(filepath.Join(dir, "agy"))
	_ = addTestAgyRegistryAccount(t, agyStore, "agy-1", "a@agy.test", "agy-tok", true)
	agyUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "loadCodeAssist") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"cloudaicompanionProject":"p"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"traceId":"tr-m","response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"flash-ok"}]}}]}}`+"\n\n")
	}))
	defer agyUp.Close()
	agyUsage := usage.NewClient("test")
	agyUsage.Endpoint = agyUp.URL + "/v1internal"
	agyUsage.HTTPClient = agyUp.Client()
	srv.Pool.AgyStore = agyStore
	srv.Pool.AgyUsage = agyUsage
	srv.AgyEndpoint = agyUp.URL

	agyReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"claude-opus-5-5-high","stream":false,"messages":[{"role":"user","content":"tag"}]}`))
	agyReq.Header.Set(HeaderTier, "background")
	agyReq.Header.Set(HeaderAuth, "oauth")
	agyRec := httptest.NewRecorder()
	srv.ServeHTTP(agyRec, agyReq)
	if agyRec.Code != http.StatusOK {
		t.Fatalf("agy bg status=%d body=%s", agyRec.Code, agyRec.Body.String())
	}
	var agyResp ChatCompletionResponse
	if err := json.Unmarshal(agyRec.Body.Bytes(), &agyResp); err != nil {
		t.Fatal(err)
	}
	if agyResp.Model != DefaultAgyFlashModel {
		t.Fatalf("agy response JSON model = %q, want %q", agyResp.Model, DefaultAgyFlashModel)
	}
}

func TestCreditsSummaryRawBurnAndExpiredBurnAndUnroundedRoutingAlignment(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	expFuture := now.Add(48 * time.Hour)
	expRecent := now.Add(-2 * time.Hour)
	expOld := now.Add(-10 * 24 * time.Hour)
	k1, k2, kRec, kOld := "sk-1", "sk-2", "sk-rec", "sk-old"

	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	acct1 := codex.StoredAccount{ID: "a1", Name: "a1", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k1}, SubscriptionExpiresAt: &expFuture, CreatedAt: now.Add(-5 * 24 * time.Hour)}
	acct2 := codex.StoredAccount{ID: "a2", Name: "a2", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k2}, SubscriptionExpiresAt: &expFuture, CreatedAt: now.Add(-5 * 24 * time.Hour)}
	acctRec := codex.StoredAccount{ID: "a-rec", Name: "a-rec", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kRec}, SubscriptionExpiresAt: &expRecent, CreatedAt: now.Add(-5 * 24 * time.Hour)}
	acctOld := codex.StoredAccount{ID: "a-old", Name: "a-old", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &kOld}, SubscriptionExpiresAt: &expOld, CreatedAt: now.Add(-20 * 24 * time.Hour)}
	if err := store.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{acct1, acct2, acctRec, acctOld}}); err != nil {
		t.Fatal(err)
	}

	// Tiny raw burn ($0.002/day each) on a1 & a2 (each individual floors to $0.01, raw sum is $0.004 -> $0.01 not $0.02!).
	g10, uSubCent := 10.0, 9.996
	if _, err := store.CalibrateCredit(acct1, codex.CreditCalibration{GrantUSD: &g10, UsedUSD: &uSubCent, ResetMetered: true}, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(acct1, codex.CreditCallDelta{Model: "gpt-fixture-mini", CostUSD: 0.002, Requests: 1}, now.Add(-23*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CalibrateCredit(acct2, codex.CreditCalibration{GrantUSD: &g10, UsedUSD: &g10, ResetMetered: true}, now.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(acct2, codex.CreditCallDelta{Model: "gpt-fixture-mini", CostUSD: 0.002, Requests: 1}, now.Add(-23*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Old expired account (10d ago, $50 historical baseline, ZERO trailing-24h buckets) must NOT add to aggregate burn.
	g50, u50 := 50.0, 50.0
	if _, err := store.CalibrateCredit(acctOld, codex.CreditCalibration{GrantUSD: &g50, UsedUSD: &u50, ResetMetered: true}, now.Add(-15*24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }

	// Before adding recently-expired burn, raw sum is 0.004 (rounded/floored to 0.01, NOT 0.02!).
	rep1, err := pool.CreditsSummary()
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(rep1.TotalBurnRateUSDPerDay-0.01) > 1e-6 {
		t.Fatalf("TotalBurnRateUSDPerDay without recently-expired = %.4f, want 0.01 (raw sum, not $0.01-floored sum 0.02)", rep1.TotalBurnRateUSDPerDay)
	}

	// Sub-cent remaining ($0.002 left on a1 out of $10) is well below the $3.00 safety floor:
	// both CodexCandidatesForTier and RoutingSummary must fail closed and refuse it.
	if cands, err := pool.CodexCandidatesForTier("", "api_key", TierBackground); !errors.Is(err, ErrAPIKeyCreditsExhausted) || len(cands) != 0 {
		t.Fatalf("expected safety-floor block on $0.002 remaining, got cands=%+v err=%v", cands, err)
	}
	rtBlocked, _, _ := pool.RoutingSummary(filepath.Join(dir, "codex"), nil)
	if rtBlocked.Background.Mode != "unavailable" || rtBlocked.CodexCredit != nil {
		t.Fatalf("expected unavailable routing at safety floor, got %+v", rtBlocked)
	}

	// Just above safety floor ($3.20 left -> $0.20 usable >= $0.15 background reserve):
	// CodexCandidatesForTier(TierBackground) and RoutingSummary.Background must stay aligned.
	uFloor := 6.80
	noCard := true
	if _, err := store.CalibrateCredit(acct1, codex.CreditCalibration{GrantUSD: &g10, UsedUSD: &uFloor, ResetMetered: false, NoCardVerified: &noCard}, now); err != nil {
		t.Fatal(err)
	}
	cands, err := pool.CodexCandidatesForTier("", "api_key", TierBackground)
	if err != nil || len(cands) != 1 || cands[0].ID != "a1" {
		t.Fatalf("CodexCandidatesForTier = %+v, err=%v; want [a1]", cands, err)
	}
	rt, _, _ := pool.RoutingSummary(filepath.Join(dir, "codex"), nil)
	if rt.Background.Mode != CreditFallback || rt.Background.Account != "a1" {
		t.Fatalf("RoutingSummary diverged from CodexCandidatesForTier above safety floor: %+v", rt.Background)
	}

	// Now add $12 over 12h ($24/day) trailing burn on recently-expired acctRec -> aggregate burn must include $24/day!
	zero := 0.0
	if _, err := store.CalibrateCredit(acctRec, codex.CreditCalibration{GrantUSD: &g50, UsedUSD: &zero, ResetMetered: true}, now.Add(-12*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(acctRec, codex.CreditCallDelta{Model: "gpt-fixture-mini", CostUSD: 12.0, Requests: 10}, now.Add(-12*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rep2, err := pool.CreditsSummary()
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(rep2.TotalBurnRateUSDPerDay-24.0) > 0.02 {
		t.Fatalf("TotalBurnRateUSDPerDay with recently-expired 24h burn = %.4f, want ~24.00", rep2.TotalBurnRateUSDPerDay)
	}
}
