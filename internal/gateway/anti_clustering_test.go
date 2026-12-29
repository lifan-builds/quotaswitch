// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func setupTwoSeatAntiClusteringServer(t *testing.T, nowFn func() time.Time, handler http.HandlerFunc) (*Server, *Pool, *codex.Store) {
	t.Helper()
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	wsA, wsB := "ws-seat-a", "ws-seat-b"
	activeID := "seat-a"
	accounts := []codex.StoredAccount{
		{
			ID:       "seat-a",
			Name:     "seat-a",
			AuthMode: codex.AuthModeChatGPT,
			AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA},
		},
		{
			ID:       "seat-b",
			Name:     "seat-b",
			AuthMode: codex.AuthModeChatGPT,
			AuthData: codex.AuthData{AccessToken: "tok-b", RefreshToken: "ref-b", AccountID: &wsB},
		},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: accounts}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(accounts[0], nowFn()); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)

	pool := NewPool(store, nil, nil, nil)
	pool.Now = nowFn
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
	srv.CodexResponsesURL = up.URL
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{
		"Bearer tok-a": availableWeeklyQuota,
		"Bearer tok-b": availableWeeklyQuota,
	})
	return srv, pool, store
}

// 1. Strict 24-48h session-to-account affinity + rotation on cross-seat failover.
func TestStrictSessionAffinitySticky24to48hAndFailoverRotation(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	type wireRecord struct {
		auth           string
		sessionID      string
		conversationID string
		turnState      string
		windowID       string
		promptCacheKey string
	}
	var mu sync.Mutex
	var records []wireRecord
	var failSeatA atomic.Bool

	srv, pool, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		decoded, _ := decodeCodexRequestBody(raw, r.Header.Get("Content-Encoding"))
		var doc map[string]any
		_ = json.Unmarshal(decoded, &doc)
		pck, _ := doc["prompt_cache_key"].(string)

		mu.Lock()
		records = append(records, wireRecord{
			auth:           r.Header.Get("Authorization"),
			sessionID:      r.Header.Get("session_id"),
			conversationID: r.Header.Get("conversation_id"),
			turnState:      r.Header.Get("x-codex-turn-state"),
			windowID:       r.Header.Get("x-codex-window-id"),
			promptCacheKey: pck,
		})
		mu.Unlock()

		if r.Header.Get("Authorization") == "Bearer tok-a" && failSeatA.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"Too many requests"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	})
	pool.SessionAffinityTTL = 36 * time.Hour
	pool.UpdateCodexSeatHeadroom("seat-a", 80, true)
	pool.UpdateCodexSeatHeadroom("seat-b", 60, true)

	sendTurn := func(sid, cid, pck string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"model":            "gpt-6.2-astra",
			"stream":           true,
			"prompt_cache_key": pck,
			"input":            "turn",
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(HeaderAuth, "oauth")
		req.Header.Set("session_id", sid)
		req.Header.Set("conversation_id", cid)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Turn 1 pins session to seat-a and preserves original keys.
	if rec := sendTurn("sess-orig-1", "conv-orig-1", "pck-orig-1"); rec.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 30 hours later (within 36h affinity TTL), even if seat-b has much higher headroom,
	// turn 2 MUST stay pinned to seat-a!
	now = now.Add(30 * time.Hour)
	pool.UpdateCodexSeatHeadroom("seat-a", 20, true)
	pool.UpdateCodexSeatHeadroom("seat-b", 99, true)
	if rec := sendTurn("sess-orig-1", "conv-orig-1", "pck-orig-1"); rec.Code != http.StatusOK {
		t.Fatalf("turn 2 status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Turn 3: seat-a fails with 429 and fails over to seat-b.
	// Seat B MUST NOT receive sess-orig-1, conv-orig-1, or pck-orig-1!
	failSeatA.Store(true)
	if rec := sendTurn("sess-orig-1", "conv-orig-1", "pck-orig-1"); rec.Code != http.StatusOK {
		t.Fatalf("turn 3 failover status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Turn 4: client still sends original keys; gateway MUST keep routing to seat-b
	// with Seat B's rotated session_id and prompt_cache_key (never leaking Seat A's!).
	if rec := sendTurn("sess-orig-1", "conv-orig-1", "pck-orig-1"); rec.Code != http.StatusOK {
		t.Fatalf("turn 4 status=%d body=%s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	// Records: [0]=turn1(A), [1]=turn2(A), [2]=turn3-attempt1(A,429), [3]=turn3-failover(B), [4]=turn4(B)
	if len(records) != 5 {
		t.Fatalf("got %d upstream calls, want 5: %+v", len(records), records)
	}
	if records[0].auth != "Bearer tok-a" || records[1].auth != "Bearer tok-a" {
		t.Fatalf("turns 1-2 did not stay sticky on seat-a: %+v", records[:2])
	}
	if records[0].sessionID != "sess-orig-1" || records[0].promptCacheKey != "pck-orig-1" {
		t.Fatalf("turn 1 altered original keys: %+v", records[0])
	}
	if records[3].auth != "Bearer tok-b" {
		t.Fatalf("turn 3 did not fail over to seat-b: %+v", records[3])
	}
	if records[3].sessionID == "" || records[3].sessionID == "sess-orig-1" ||
		records[3].conversationID == "" || records[3].conversationID == "conv-orig-1" ||
		records[3].promptCacheKey == "" || records[3].promptCacheKey == "pck-orig-1" {
		t.Fatalf("failover to seat-b leaked Seat A session/cache keys: %+v", records[3])
	}
	// Turn 4 stays on Seat B with the SAME rotated keys for Seat B.
	if records[4].auth != "Bearer tok-b" || records[4].sessionID != records[3].sessionID || records[4].promptCacheKey != records[3].promptCacheKey {
		t.Fatalf("turn 4 did not maintain Seat B rotated session continuity: turn3=%+v turn4=%+v", records[3], records[4])
	}
}

func TestNativeZstdFailoverRotatesPromptCacheKeyAndStripsTurnState(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	type seenReq struct {
		auth      string
		sessionID string
		turnState string
		windowID  string
		cacheKey  string
	}
	var seen []seenReq
	var calls atomic.Int32
	srv, _, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		decoded, _ := decodeCodexRequestBody(raw, r.Header.Get("Content-Encoding"))
		var doc map[string]any
		if err := json.Unmarshal(decoded, &doc); err != nil {
			t.Errorf("failed to decode upstream body (encoding=%q): %v", r.Header.Get("Content-Encoding"), err)
		}
		pck, _ := doc["prompt_cache_key"].(string)
		seen = append(seen, seenReq{
			auth:      r.Header.Get("Authorization"),
			sessionID: r.Header.Get("session-id"),
			turnState: r.Header.Get("x-codex-turn-state"),
			windowID:  r.Header.Get("x-codex-window-id"),
			cacheKey:  pck,
		})
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"server_overloaded","message":"The server is overloaded"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	})

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	wire := enc.EncodeAll([]byte(`{"model":"gpt-6.2-sol","stream":true,"prompt_cache_key":"native-pck-seat-a"}`), nil)
	enc.Close()

	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", bytes.NewReader(wire))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer tok-a")
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("session-id", "native-sess-a")
	req.Header.Set("x-codex-turn-state", "turn-state-a")
	req.Header.Set("x-codex-window-id", "window-a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || len(seen) != 2 {
		t.Fatalf("status=%d seen=%d body=%s", rec.Code, len(seen), rec.Body.String())
	}
	if seen[0].sessionID != "native-sess-a" || seen[0].cacheKey != "native-pck-seat-a" || seen[0].turnState != "turn-state-a" {
		t.Fatalf("attempt 1 altered native request: %+v", seen[0])
	}
	if seen[1].auth != "Bearer tok-b" || seen[1].sessionID == "native-sess-a" || seen[1].cacheKey == "native-pck-seat-a" || seen[1].cacheKey == "" || seen[1].turnState != "" || seen[1].windowID != "" {
		t.Fatalf("zstd failover leaked Seat A session state to Seat B: %+v", seen[1])
	}
}

// 2. Hard per-seat concurrency cap <= 2-3 (default 2, configurable up to 3, clamped > 3).
func TestHardPerSeatConcurrencyCapEnforcedEvenWithMultipleSeats(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  int
		wantCap int32
	}{
		{"default_2", 0, 2},
		{"configured_3", 3, 3},
		{"clamped_above_3", 9, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
			var inFlightA, peakA atomic.Int32
			srv, pool, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer tok-a" {
					cur := inFlightA.Add(1)
					for {
						prev := peakA.Load()
						if cur <= prev || peakA.CompareAndSwap(prev, cur) {
							break
						}
					}
					defer inFlightA.Add(-1)
				}
				time.Sleep(20 * time.Millisecond)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedCodexTestStream)
			})
			pool.CodexMaxConcurrencyPerSeat = tc.config
			pool.UpdateCodexSeatHeadroom("seat-a", 95, true)
			pool.UpdateCodexSeatHeadroom("seat-b", 80, true)

			const workers = 10
			var wg sync.WaitGroup
			errs := make(chan error, workers)
			for range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra","stream":true,"input":"hi"}`))
					req.Header.Set("Authorization", "Bearer gw-secret")
					req.Header.Set(HeaderAuth, "oauth")
					rec := httptest.NewRecorder()
					srv.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						errs <- fmt.Errorf("status=%d body=%s", rec.Code, rec.Body.String())
					}
				}()
			}
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
			if peak := peakA.Load(); peak > tc.wantCap {
				t.Fatalf("seat-a peak concurrency = %d, want <= %d", peak, tc.wantCap)
			}
		})
	}
}

// 3. Immediate >= 6h bench on first capacity / overloaded / 429 error with NO retry loop.
func TestImmediate6hBenchOnFirstCapacityOverloadedOr429(t *testing.T) {
	for _, tc := range []struct {
		name       string
		httpStatus int
		sseBody    string
		httpBody   string
	}{
		{
			name:       "http_429_rate_limit",
			httpStatus: http.StatusTooManyRequests,
			httpBody:   `{"error":{"code":"rate_limit_exceeded","message":"Rate limit reached"}}`,
		},
		{
			name:       "http_503_overloaded",
			httpStatus: http.StatusServiceUnavailable,
			httpBody:   `{"error":{"code":"server_overloaded","message":"The server is temporarily overloaded"}}`,
		},
		{
			name:       "http_529_capacity",
			httpStatus: 529,
			httpBody:   `{"error":{"code":"capacity_exceeded","message":"At capacity"}}`,
		},
		{
			name:       "sse_overloaded_before_output",
			httpStatus: http.StatusOK,
			sseBody:    "event: response.created\ndata: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_overloaded\",\"message\":\"Model is currently at capacity\"}}}\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
			var seatACalls, seatBCalls atomic.Int32
			srv, pool, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer tok-a" {
					seatACalls.Add(1)
					if tc.sseBody != "" {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, tc.sseBody)
						return
					}
					w.WriteHeader(tc.httpStatus)
					_, _ = io.WriteString(w, tc.httpBody)
					return
				}
				seatBCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedCodexTestStream)
			})
			pool.UpdateCodexSeatHeadroom("seat-a", 90, true)
			pool.UpdateCodexSeatHeadroom("seat-b", 70, true)

			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra","stream":true,"input":"hi"}`))
			req.Header.Set("Authorization", "Bearer gw-secret")
			req.Header.Set(HeaderAuth, "oauth")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if seatACalls.Load() != 1 || seatBCalls.Load() != 1 {
				t.Fatalf("calls = (seatA=%d, seatB=%d), want (1, 1) with zero retry loop on seatA", seatACalls.Load(), seatBCalls.Load())
			}
			until, benched := pool.CodexBenchedUntil("seat-a")
			if !benched || until.Sub(now) < 6*time.Hour {
				t.Fatalf("seat-a bench = (%v, %t), want >= 6h", until, benched)
			}

			// Even 5h59m later (and after a late MarkHealthy), seat-a remains excluded!
			now = now.Add(5*time.Hour + 59*time.Minute)
			pool.MarkHealthy(BackendCodex, "seat-a")
			cands, err := pool.CodexCandidatesForTier("", "oauth", TierPrimary)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cands {
				if c.ID == "seat-a" {
					t.Fatal("benched seat-a re-entered candidates before 6h elapsed")
				}
			}

			// At 6h01m, seat-a unbenches cleanly.
			now = now.Add(2 * time.Minute)
			cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
			if err != nil {
				t.Fatal(err)
			}
			foundA := false
			for _, c := range cands {
				if c.ID == "seat-a" {
					foundA = true
				}
			}
			if !foundA {
				t.Fatal("seat-a did not unbench after 6h")
			}
		})
	}
}

// 4. Zero background polling & zero OpenAI Codex traffic when Codex OAuth pool is disabled.
func TestZeroOpenAITrafficAndPollingWhenCodexOAuthDisabled(t *testing.T) {
	now := time.Date(2026, 12, 28, 19, 30, 0, 0, time.FixedZone("PST", -8*3600))
	cooldownEnd := time.Date(2026, 12, 31, 19, 0, 0, 0, time.FixedZone("PST", -8*3600))

	var openAICalls atomic.Int32
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAICalls.Add(1)
		http.Error(w, "must never be called while Codex OAuth pool is disabled", http.StatusTeapot)
	}))
	defer mockOpenAI.Close()

	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	wsA := "ws-disabled"
	activeID := "seat-a"
	acct := codex.StoredAccount{
		ID:       activeID,
		Name:     "seat-a",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{
			AccessToken:  makeGatewayTestJWT(t, now.Add(-time.Hour)), // expired so refresh WOULD fire if ungated
			IDToken:      makeGatewayTestJWT(t, now.Add(-time.Hour)),
			RefreshToken: "ref-disabled",
			AccountID:    &wsA,
		},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}

	// Persist disabled 72h gate.
	gate := &codex.OAuthPoolGate{}
	gate.Disable(now, cooldownEnd, "Item 633 P0 72h cooldown", "633")
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	// Set up an Antigravity account to prove Agy polling continues unaffected.
	agyStore := registry.NewStore(filepath.Join(tmp, "agy"))
	addTestAgyRegistryAccount(t, agyStore, "agy-1", "agy@example.com", "agy-1", true)
	var agyCalls atomic.Int32
	agyUsage := usage.NewClient("test")
	agyUsage.HTTPClient = &http.Client{Transport: codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
		agyCalls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}

	pool := NewPool(store, agyStore, nil, agyUsage)
	pool.Now = func() time.Time { return now }
	pool.CodexOAuth.Issuer = mockOpenAI.URL

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = mockOpenAI.URL + "/wham/usage"
	codexUsage.ResetCreditsURL = mockOpenAI.URL + "/wham/credits"
	codexUsage.OAuth.Issuer = mockOpenAI.URL

	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
	srv.CodexResponsesURL = mockOpenAI.URL + "/codex/responses"
	srv.CodexUsage = codexUsage

	// 1. Background SyncSeatHeadroom makes ZERO OpenAI calls while still polling Antigravity.
	pool.SyncSeatHeadroom(t.Context(), codexUsage)
	if openAICalls.Load() != 0 {
		t.Fatalf("SyncSeatHeadroom made %d OpenAI calls while disabled, want 0", openAICalls.Load())
	}
	if agyCalls.Load() == 0 {
		t.Fatal("SyncSeatHeadroom skipped Antigravity while Codex OAuth was disabled")
	}

	// 2. EnsureCodexToken refuses refresh with ZERO OpenAI calls.
	cand := buildCodexCandidate(acct, true)
	if err := pool.EnsureCodexToken(t.Context(), &cand, true); err == nil {
		t.Fatal("EnsureCodexToken succeeded while Codex OAuth pool disabled")
	}

	// 3. Authenticated /health reports codex_oauth_disabled=true and oauth_candidates=0.
	healthReq := httptest.NewRequest(http.MethodGet, "/health", nil)
	healthReq.Header.Set("Authorization", "Bearer gw-secret")
	healthRec := httptest.NewRecorder()
	srv.ServeHTTP(healthRec, healthReq)
	if healthRec.Code != http.StatusOK {
		t.Fatalf("/health status=%d", healthRec.Code)
	}
	var healthDoc map[string]any
	if err := json.Unmarshal(healthRec.Body.Bytes(), &healthDoc); err != nil {
		t.Fatal(err)
	}
	if healthDoc["codex_oauth_disabled"] != true || healthDoc["codex_oauth_pool_status"] != "disabled" {
		t.Fatalf("/health missing disabled flags: %#v", healthDoc)
	}
	routing, _ := healthDoc["routing"].(map[string]any)
	if routing["oauth_candidates"] != float64(0) {
		t.Fatalf("/health oauth_candidates = %#v, want 0", routing["oauth_candidates"])
	}

	// 4. Native Codex /models, native /responses, /v1/responses, and /v1/chat/completions
	// all fail closed (503 codex_oauth_disabled) with ZERO OpenAI upstream calls.
	for _, tc := range []struct {
		method, path, auth, body string
	}{
		{http.MethodGet, nativeCodexPath + "/models", "Bearer " + acct.AuthData.AccessToken, ""},
		{http.MethodPost, nativeCodexPath + "/responses", "Bearer " + acct.AuthData.AccessToken, `{"model":"gpt-6.2-sol","stream":true}`},
		{http.MethodPost, "/v1/responses", "Bearer gw-secret", `{"model":"gpt-6.2-sol","stream":true}`},
		{http.MethodPost, "/v1/chat/completions", "Bearer gw-secret", `{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"hi"}]}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("Authorization", tc.auth)
		req.Header.Set(HeaderAuth, "oauth")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s status=%d want 503, body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	if openAICalls.Load() != 0 {
		t.Fatalf("total OpenAI calls while Codex OAuth pool disabled = %d, want 0", openAICalls.Load())
	}
}

func TestNativeZstdFailoverToRelayRotatesPromptCacheKeyAndStripsTurnState(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))

	type seenReq struct {
		path      string
		auth      string
		sessionID string
		turnState string
		windowID  string
		cacheKey  string
	}
	var mu sync.Mutex
	var seen []seenReq

	oauthUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		decoded, _ := decodeCodexRequestBody(raw, r.Header.Get("Content-Encoding"))
		var doc map[string]any
		_ = json.Unmarshal(decoded, &doc)
		pck, _ := doc["prompt_cache_key"].(string)
		mu.Lock()
		seen = append(seen, seenReq{
			path:      r.URL.Path,
			auth:      r.Header.Get("Authorization"),
			sessionID: r.Header.Get("session-id"),
			turnState: r.Header.Get("x-codex-turn-state"),
			windowID:  r.Header.Get("x-codex-window-id"),
			cacheKey:  pck,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"Too many requests"}}`)
	}))
	defer oauthUp.Close()

	relayUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Errorf("relay expected uncompressed JSON body: %v", err)
		}
		pck, _ := doc["prompt_cache_key"].(string)
		mu.Lock()
		seen = append(seen, seenReq{
			path:      r.URL.Path,
			auth:      r.Header.Get("Authorization"),
			sessionID: r.Header.Get("session-id"),
			turnState: r.Header.Get("x-codex-turn-state"),
			windowID:  r.Header.Get("x-codex-window-id"),
			cacheKey:  pck,
		})
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer relayUp.Close()

	wsA := "ws-a"
	relayKey := "sk-relay-secret"
	activeID := "seat-a"
	accounts := []codex.StoredAccount{
		{
			ID:       "seat-a",
			Name:     "seat-a",
			AuthMode: codex.AuthModeChatGPT,
			AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA},
		},
		{
			ID:       "relay-resp",
			Name:     "relay-resp",
			AuthMode: codex.AuthModeAPIKey,
			AuthData: codex.AuthData{Key: &relayKey, BaseURL: relayUp.URL + "/v1", WireAPI: codex.WireAPIResponses, Models: []string{"gpt-5.4"}},
		},
		{
			ID:       "relay-chat",
			Name:     "relay-chat",
			AuthMode: codex.AuthModeAPIKey,
			AuthData: codex.AuthData{Key: &relayKey, BaseURL: relayUp.URL + "/v1", WireAPI: codex.WireAPIChatCompletions, Models: []string{"gpt-5.4"}},
		},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: accounts}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(accounts[0], now); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
	srv.CodexResponsesURL = oauthUp.URL + "/responses"
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer tok-a": availableWeeklyQuota})

	// 1. Native zstd request fails over from OAuth seat-a to relay-resp (uncompressed apiBody).
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	wire := enc.EncodeAll([]byte(`{"model":"gpt-5.4","stream":true,"prompt_cache_key":"native-pck-seat-a"}`), nil)
	enc.Close()

	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", bytes.NewReader(wire))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer tok-a")
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("session-id", "native-sess-a")
	req.Header.Set("x-codex-turn-state", "turn-state-a")
	req.Header.Set("x-codex-window-id", "window-a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("native zstd failover to relay-resp failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Chat Completions failover to relay-chat strips turn headers and rotates session_id + prompt_cache_key.
	pool.MarkCooldown(BackendCodex, "relay-resp", time.Hour)
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5.4","prompt_cache_key":"native-pck-seat-a","messages":[{"role":"user","content":"hi"}]}`))
	chatReq.Header.Set("Authorization", "Bearer gw-secret")
	chatReq.Header.Set("session-id", "native-sess-a")
	chatReq.Header.Set("x-codex-turn-state", "turn-state-a")
	chatReq.Header.Set("x-codex-window-id", "window-a")
	chatRec := httptest.NewRecorder()
	srv.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("chat failover to relay-chat failed: status=%d body=%s", chatRec.Code, chatRec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("expected 3 upstream requests (oauth, relay-resp, relay-chat), got %d: %+v", len(seen), seen)
	}
	for _, idx := range []int{1, 2} {
		r := seen[idx]
		if r.sessionID == "native-sess-a" || r.turnState != "" || r.windowID != "" || r.cacheKey == "native-pck-seat-a" || r.cacheKey == "" {
			t.Fatalf("relay failover [%d] (%s) leaked Seat A session/cache state: %+v", idx, r.path, r)
		}
	}
}

func TestSessionAffinityYieldsWhenBoundSeatHitsReserve(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	type wireRecord struct {
		auth           string
		sessionID      string
		promptCacheKey string
	}
	var mu sync.Mutex
	var records []wireRecord

	srv, pool, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		pck, _ := doc["prompt_cache_key"].(string)
		mu.Lock()
		records = append(records, wireRecord{
			auth:           r.Header.Get("Authorization"),
			sessionID:      r.Header.Get("session_id"),
			promptCacheKey: pck,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	})
	pool.UpdateCodexSeatHeadroom("seat-a", 80, true)
	pool.UpdateCodexSeatHeadroom("seat-b", 70, true)

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra","stream":true,"prompt_cache_key":"pck-reserve-1","input":"hi"}`))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(HeaderAuth, "oauth")
		req.Header.Set("session_id", "sess-reserve-1")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Turn 1 binds to seat-a.
	if rec := send(); rec.Code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d %s", rec.Code, rec.Body.String())
	}
	// Seat A drops to 1% reserve while Seat B has 80%: Turn 2 must rotate to Seat B
	// with rotated session_id and prompt_cache_key instead of burning Seat A's reserve.
	pool.UpdateCodexSeatHeadroom("seat-a", CodexSessionReservePct, true)
	pool.UpdateCodexSeatHeadroom("seat-b", 80, true)
	if rec := send(); rec.Code != http.StatusOK {
		t.Fatalf("turn 2 failed: %d %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(records) != 2 {
		t.Fatalf("records=%d want 2: %+v", len(records), records)
	}
	if records[0].auth != "Bearer tok-a" || records[1].auth != "Bearer tok-b" {
		t.Fatalf("expected seat-a then rotation off 1%% reserve to seat-b, got %+v", records)
	}
	if records[1].sessionID == "sess-reserve-1" || records[1].promptCacheKey == "pck-reserve-1" || records[1].promptCacheKey == "" {
		t.Fatalf("rotation off reserve seat leaked Seat A session/cache keys: %+v", records[1])
	}
}

func TestNativeModelsCanaryModeNeverUsesNonCanaryActiveToken(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	var seenAuths []string
	srv, _, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6.2-sol"}]}`)
	})
	// Active live auth is seat-a (tok-a), but canary gate strictly allows ONLY seat-b.
	gate := &codex.OAuthPoolGate{}
	if err := gate.StartCanary(now, "seat-b", "seat-b", 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, nativeCodexPath+"/models", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer tok-a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(seenAuths) != 1 || seenAuths[0] != "Bearer tok-b" {
		t.Fatalf("canary /models upstream auths = %v, want strictly [Bearer tok-b]", seenAuths)
	}
}
