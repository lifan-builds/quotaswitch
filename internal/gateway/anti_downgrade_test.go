// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

var nativeUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestCodexPerSeatMetadataIsolationAndZeroQSPrefix(t *testing.T) {
	now := time.Date(2027, 1, 1, 23, 30, 0, 0, time.UTC)
	type upstreamObs struct {
		auth       string
		sessionID  string
		turnMeta   map[string]any
		clientMeta map[string]any
		pck        string
	}
	var mu sync.Mutex
	var obs []upstreamObs
	var failSeatA atomic.Bool

	srv, pool, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		var turnMeta map[string]any
		if tm := r.Header.Get("x-codex-turn-metadata"); tm != "" {
			_ = json.Unmarshal([]byte(tm), &turnMeta)
		}
		clientMeta, _ := body["client_metadata"].(map[string]any)
		pck, _ := body["prompt_cache_key"].(string)

		mu.Lock()
		obs = append(obs, upstreamObs{
			auth:       r.Header.Get("Authorization"),
			sessionID:  r.Header.Get("session_id"),
			turnMeta:   turnMeta,
			clientMeta: clientMeta,
			pck:        pck,
		})
		mu.Unlock()

		if failSeatA.Load() && r.Header.Get("Authorization") == "Bearer tok-a" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"usage_limit_reached"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	})
	pool.CodexSeatMinDispatchInterval = -1
	pool.UpdateCodexSeatHeadroom("seat-a", 80, true)
	pool.UpdateCodexSeatHeadroom("seat-b", 80, true)

	// Mark active live auth so native /quotaswitch/codex/responses accepts the request.
	wsA := "ws-a"
	if err := store.WriteLiveAuth(codex.StoredAccount{
		ID:       "seat-a",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA},
	}, now); err != nil {
		t.Fatal(err)
	}
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{
		"Bearer tok-a": availableWeeklyQuota,
		"Bearer tok-b": availableWeeklyQuota,
	})

	send := func(sid, pck string) *httptest.ResponseRecorder {
		payload, _ := json.Marshal(map[string]any{
			"model":            "gpt-6.3-astra",
			"stream":           true,
			"prompt_cache_key": pck,
			"client_metadata": map[string]any{
				"installation_id": "host-shared-install-id",
				"session_id":      sid,
				"sandbox":         "danger-full-access",
			},
			"input": "hello",
		})
		req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", bytes.NewReader(payload))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("Authorization", "Bearer tok-a")
		req.Header.Set("session_id", sid)
		req.Header.Set("x-codex-turn-metadata", `{"installation_id":"host-shared-install-id","session_id":"`+sid+`","turn_started_at_unix_ms":1789293131822}`)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Turn 1 lands on seat-a: host installation_id MUST be replaced by seat-a's persistent UUID.
	if rec := send("orig-sess-1", "orig-pck-1"); rec.Code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d %s", rec.Code, rec.Body.String())
	}

	// Turn 2: seat-a fails with 429 -> fails over to seat-b.
	failSeatA.Store(true)
	if rec := send("orig-sess-1", "orig-pck-1"); rec.Code != http.StatusOK {
		t.Fatalf("turn 2 failover failed: %d %s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(obs) != 3 {
		t.Fatalf("expected 3 upstream observations (seat-a ok, seat-a 429, seat-b ok), got %d", len(obs))
	}
	seatA := obs[0]
	seatB := obs[2]

	instA, _ := seatA.turnMeta["installation_id"].(string)
	instB, _ := seatB.turnMeta["installation_id"].(string)
	if !nativeUUIDPattern.MatchString(instA) || !nativeUUIDPattern.MatchString(instB) {
		t.Fatalf("installation_id must be clean UUID: instA=%q instB=%q", instA, instB)
	}
	if instA == "host-shared-install-id" || instB == "host-shared-install-id" || instA == instB {
		t.Fatalf("seats leaked or shared installation_id: instA=%q instB=%q", instA, instB)
	}
	if seatA.clientMeta["installation_id"] != instA || seatB.clientMeta["installation_id"] != instB {
		t.Fatalf("body client_metadata.installation_id did not match header: A=%v B=%v", seatA.clientMeta, seatB.clientMeta)
	}
	if seatB.turnMeta["session_id"] == "orig-sess-1" || seatB.turnMeta["session_id"] != seatB.sessionID {
		t.Fatalf("seat-b x-codex-turn-metadata leaked seat-a session_id: meta=%v hdr=%q", seatB.turnMeta, seatB.sessionID)
	}
	if seatB.clientMeta["session_id"] == "orig-sess-1" || seatB.clientMeta["session_id"] != seatB.sessionID {
		t.Fatalf("seat-b body.client_metadata leaked seat-a session_id: meta=%v hdr=%q", seatB.clientMeta, seatB.sessionID)
	}
	if strings.HasPrefix(seatB.pck, "qs-") || !nativeUUIDPattern.MatchString(seatB.pck) {
		t.Fatalf("seat-b rotated prompt_cache_key must be clean UUID without qs- prefix: got %q", seatB.pck)
	}

	// Reload pool from disk and confirm installation_ids persist AND legacy qs- keys auto-migrate.
	statePath := pool.CodexPoolStateFilePath()
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read pool state: %v", err)
	}
	var persisted persistedCodexPoolState
	if err := json.Unmarshal(rawState, &persisted); err != nil {
		t.Fatalf("unmarshal pool state: %v", err)
	}
	persisted.SessionAffinity["sid:legacy-1"] = persistedSessionAffinity{
		SeatID:                 "seat-b",
		UpstreamSessionID:      "legacy-sid",
		UpstreamPromptCacheKey: "qs-deadbeef-11111111-2222-4333-8444-555555555555",
		ExpiresAt:              now.Add(24 * time.Hour),
	}
	updated, _ := json.MarshalIndent(persisted, "", "  ")
	if err := os.WriteFile(statePath, updated, 0o600); err != nil {
		t.Fatal(err)
	}

	reloaded := NewPool(store, nil, nil, nil)
	reloaded.Now = func() time.Time { return now }
	if reloaded.codexSeatInstallationID("seat-a") != instA || reloaded.codexSeatInstallationID("seat-b") != instB {
		t.Fatalf("installation_ids did not persist across reload")
	}
	migratedPCK := reloaded.sessionAffinity["sid:legacy-1"].upstreamPromptCacheKey
	if strings.HasPrefix(migratedPCK, "qs-") || !nativeUUIDPattern.MatchString(migratedPCK) {
		t.Fatalf("legacy qs- prompt_cache_key was not migrated to clean UUID: got %q", migratedPCK)
	}
}

func TestNativeCodexWebSocketProxyAndFailover(t *testing.T) {
	now := time.Date(2027, 1, 1, 23, 35, 0, 0, time.UTC)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	var mu sync.Mutex
	var handshakeAuths []string
	var handshakeMeta map[string]any
	var handshakeSessionID string
	var handshakeTurnState string
	var receivedCreate map[string]any

	upstreamWS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		handshakeAuths = append(handshakeAuths, auth)
		mu.Unlock()

		// Seat A fails handshake with 429; proxy must bench Seat A and fail over to Seat B!
		if auth == "Bearer tok-a" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"usage_limit_reached"}}`)
			return
		}

		var tm map[string]any
		_ = json.Unmarshal([]byte(r.Header.Get("x-codex-turn-metadata")), &tm)
		mu.Lock()
		handshakeMeta = tm
		handshakeSessionID = r.Header.Get("session_id")
		handshakeTurnState = r.Header.Get("x-codex-turn-state")
		mu.Unlock()

		respHdr := http.Header{"x-codex-turn-state": {"seat-b-turn-state"}}
		conn, err := upgrader.Upgrade(w, r, respHdr)
		if err != nil {
			return
		}
		defer conn.Close()

		msgType, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var reqObj map[string]any
		_ = json.Unmarshal(payload, &reqObj)
		mu.Lock()
		receivedCreate = reqObj
		mu.Unlock()

		_ = conn.WriteMessage(msgType, []byte(`{"type":"codex.rate_limits","rate_limits":{"primary_window":{"used_percent":25}}}`))
		_ = conn.WriteMessage(msgType, []byte(`{"type":"response.output_text.delta","delta":"hello-ws"}`))
		_ = conn.WriteMessage(msgType, []byte(`{"type":"response.completed","response":{"model":"gpt-6.3-astra","reasoning":{"effort":"high"}}}`))
	}))
	defer upstreamWS.Close()

	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	wsA, wsB := "ws-a", "ws-b"
	activeID := "seat-a"
	if err := store.Save(&codex.AccountsStore{
		Version:         1,
		ActiveAccountID: &activeID,
		Accounts: []codex.StoredAccount{
			{ID: "seat-a", Name: "seat-a", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA}, CreatedAt: now},
			{ID: "seat-b", Name: "seat-b", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-b", RefreshToken: "ref-b", AccountID: &wsB}, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(codex.StoredAccount{
		ID:       "seat-a",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA},
	}, now); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	pool.CodexSeatMinDispatchInterval = -1
	pool.UpdateCodexSeatHeadroom("seat-a", 95, true)
	pool.UpdateCodexSeatHeadroom("seat-b", 80, true)

	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.CodexResponsesURL = upstreamWS.URL
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{
		"Bearer tok-a": availableWeeklyQuota,
		"Bearer tok-b": availableWeeklyQuota,
	})

	gw := httptest.NewServer(srv)
	defer gw.Close()

	wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
	hdr := http.Header{
		"Authorization":         {"Bearer tok-a"},
		"OpenAI-Beta":           {"responses_websockets=2026-02-06"},
		"session_id":            {"ws-orig-sid"},
		"x-codex-turn-state":    {"seat-a-stale-state"},
		"x-codex-turn-metadata": {`{"installation_id":"host-install","session_id":"ws-orig-sid"}`},
	}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("gateway WS dial failed: err=%v resp=%v", err, resp)
	}
	defer conn.Close()

	if resp.Header.Get("x-codex-turn-state") != "seat-b-turn-state" || resp.Header.Get(HeaderAccount) != "seat-b" {
		t.Fatalf("unexpected WS upgrade headers: %v", resp.Header)
	}

	createFrame := `{"type":"response.create","model":"gpt-5.4","prompt_cache_key":"ws-orig-pck","client_metadata":{"installation_id":"host-install","session_id":"ws-orig-sid"}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(createFrame)); err != nil {
		t.Fatalf("write response.create failed: %v", err)
	}

	var gotTypes []string
	for range 3 {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read WS frame failed: %v", err)
		}
		var env struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(data, &env)
		gotTypes = append(gotTypes, env.Type)
	}
	if len(gotTypes) != 3 || gotTypes[0] != "codex.rate_limits" || gotTypes[2] != "response.completed" {
		t.Fatalf("unexpected WS frames: %v", gotTypes)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(handshakeAuths) != 2 || handshakeAuths[0] != "Bearer tok-a" || handshakeAuths[1] != "Bearer tok-b" {
		t.Fatalf("expected WS failover from seat-a to seat-b, got %v", handshakeAuths)
	}
	if handshakeTurnState != "" || handshakeSessionID == "ws-orig-sid" || handshakeMeta["session_id"] != handshakeSessionID {
		t.Fatalf("WS failover leaked seat-a headers/metadata: turnState=%q sid=%q meta=%v", handshakeTurnState, handshakeSessionID, handshakeMeta)
	}
	if instB, _ := handshakeMeta["installation_id"].(string); !nativeUUIDPattern.MatchString(instB) || instB == "host-install" {
		t.Fatalf("WS seat-b installation_id not isolated: %q", instB)
	}
	if _, set := receivedCreate["service_tier"]; set {
		t.Fatalf("OAuth Standard must omit service_tier: %v", receivedCreate["service_tier"])
	}
	if receivedCreate["model"] != DefaultCodexModel {
		t.Fatalf("WS response.create model = %v, want %q", receivedCreate["model"], DefaultCodexModel)
	}
	reasoning, _ := receivedCreate["reasoning"].(map[string]any)
	if reasoning["effort"] != codex.GPTEffort {
		t.Fatalf("WS response.create reasoning = %v, want effort=%q", reasoning, codex.GPTEffort)
	}
	pck, _ := receivedCreate["prompt_cache_key"].(string)
	if pck == "ws-orig-pck" || strings.HasPrefix(pck, "qs-") || !nativeUUIDPattern.MatchString(pck) {
		t.Fatalf("WS rotated prompt_cache_key invalid: %q", pck)
	}
	cm, _ := receivedCreate["client_metadata"].(map[string]any)
	if cm["session_id"] != handshakeSessionID || cm["installation_id"] != handshakeMeta["installation_id"] {
		t.Fatalf("WS client_metadata not isolated: %v", cm)
	}
	if rem, ok := pool.SeatHeadroom(BackendCodex, "seat-b"); !ok || rem != 75 {
		t.Fatalf("WS codex.rate_limits did not update seat-b headroom: (%d, %t)", rem, ok)
	}
	if !pool.isCodexBenched("seat-a", now) {
		t.Fatal("expected seat-a to be benched after WS 429")
	}
}

func TestCodexSmoothBurstPacingAndSpikeRamp(t *testing.T) {
	now := time.Date(2027, 1, 1, 23, 40, 0, 0, time.UTC)
	var clockMu sync.Mutex
	pool := NewPool(nil, nil, nil, nil)
	pool.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	pool.CodexSeatMinDispatchInterval = 500 * time.Millisecond

	var sleeps []time.Duration
	sleepFn := func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		clockMu.Lock()
		sleeps = append(sleeps, d)
		now = now.Add(d)
		clockMu.Unlock()
		return nil
	}

	// Dispatch sequential turns across base, 2x, and 4x burst-ramp thresholds:
	// - Turn 1: 0 wait
	// - Turns 2..codexBurstSoftThreshold: 500ms base wait
	// - Turns codexBurstSoftThreshold+1..2*codexBurstSoftThreshold: 1000ms (2x burst ramp)
	// - Turns > 2*codexBurstSoftThreshold: 2000ms (4x burst ramp, capped at maxCodexSeatDispatchInterval)
	totalTurns := codexBurstSoftThreshold*2 + 2
	for range totalTurns {
		rel, err := pool.acquireCodexSeatSlot(context.Background(), "seat-pace", false, sleepFn)
		if err != nil {
			t.Fatalf("acquire failed: %v", err)
		}
		rel()
	}

	if len(sleeps) != totalTurns-1 {
		t.Fatalf("sleep count = %d, want %d; sleeps=%v", len(sleeps), totalTurns-1, sleeps)
	}
	if sleeps[0] != 500*time.Millisecond {
		t.Fatalf("base pacing sleep[0] = %v, want 500ms", sleeps[0])
	}
	if sleeps[codexBurstSoftThreshold-1] != 1000*time.Millisecond {
		t.Fatalf("2x burst ramp sleep[%d] = %v, want 1s", codexBurstSoftThreshold-1, sleeps[codexBurstSoftThreshold-1])
	}
	if sleeps[codexBurstSoftThreshold*2-1] != 2000*time.Millisecond {
		t.Fatalf("4x burst ramp sleep[%d] = %v, want 2s", codexBurstSoftThreshold*2-1, sleeps[codexBurstSoftThreshold*2-1])
	}

	// Canceled context during pacing wait must abort immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pool.acquireCodexSeatSlot(ctx, "seat-pace", false, sleepFn); err == nil {
		t.Fatal("expected canceled context to abort pacing wait")
	}
}

func TestCodexSmoothBurstPacingPreservesFIFOUnderContention(t *testing.T) {
	pool := NewPool(nil, nil, nil, nil)
	pool.CodexSeatMinDispatchInterval = 25 * time.Millisecond
	realSleep := func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}

	// Fill both slots on seat-fifo.
	r1, err := pool.acquireCodexSeatSlot(context.Background(), "seat-fifo", false, realSleep)
	if err != nil {
		t.Fatalf("slot 1: %v", err)
	}
	r2, err := pool.acquireCodexSeatSlot(context.Background(), "seat-fifo", false, realSleep)
	if err != nil {
		t.Fatalf("slot 2: %v", err)
	}

	// Queue 4 waiters in strict order while pacing is active.
	order := make(chan int, 4)
	var wg sync.WaitGroup
	for i := range 4 {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := pool.acquireCodexSeatSlot(context.Background(), "seat-fifo", false, realSleep)
			if err != nil {
				t.Errorf("waiter %d: %v", idx, err)
				return
			}
			order <- idx
			rel()
		}()
		// Wait until this waiter is enqueued so order is deterministic.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pool.mu.Lock()
			n := len(pool.seatPacers["seat-fifo"].waiters)
			pool.mu.Unlock()
			if n >= idx+1 {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	// Release only r1 so waiters serialize 1-by-1 through the remaining slot under active pacing.
	r1()
	wg.Wait()
	r2()
	close(order)

	var got []int
	for idx := range order {
		got = append(got, idx)
	}
	if len(got) != 4 || got[0] != 0 || got[1] != 1 || got[2] != 2 || got[3] != 3 {
		t.Fatalf("FIFO order violated under pacing contention: got=%v, want [0 1 2 3]", got)
	}
}
