// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexSeatSlotFIFOAndCancelHandoff(t *testing.T) {
	pool := NewPool(nil, nil, nil, nil)
	pool.CodexMaxConcurrencyPerSeat = 1

	rel0, err := pool.acquireCodexSeatSlot(context.Background(), "seat-1", false, nil)
	if err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}

	const total = 5
	ctxs := make([]context.Context, total)
	cancels := make([]context.CancelFunc, total)
	for i := range total {
		ctxs[i], cancels[i] = context.WithCancel(context.Background())
		defer cancels[i]()
	}

	var mu sync.Mutex
	var order []int
	relCh := make(chan func(), total)
	errCh := make(chan error, total)

	for i := range total {
		go func(idx int) {
			rel, err := pool.acquireCodexSeatSlot(ctxs[idx], "seat-1", false, nil)
			if err != nil {
				errCh <- fmt.Errorf("waiter %d: %w", idx, err)
				return
			}
			mu.Lock()
			order = append(order, idx)
			mu.Unlock()
			relCh <- rel
		}(i)

		deadline := time.Now().Add(2 * time.Second)
		for {
			pool.mu.Lock()
			n := 0
			if p := pool.seatPacers["seat-1"]; p != nil {
				n = len(p.waiters)
			}
			pool.mu.Unlock()
			if n >= i+1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for waiter %d to enqueue (have %d)", i, n)
			}
			time.Sleep(time.Millisecond)
		}
	}

	// Cancel waiter #2 before releasing any slots; it must leave the queue cleanly.
	cancels[2]()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancel error for waiter 2")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for canceled waiter 2")
	}

	rel0()
	for step := range total - 1 {
		select {
		case rel := <-relCh:
			rel()
		case err := <-errCh:
			t.Fatalf("unexpected error on step %d: %v", step, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for granted waiter on step %d", step)
		}
	}

	want := []int{0, 1, 3, 4}
	mu.Lock()
	got := append([]int(nil), order...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("acquisition order = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("acquisition order = %v, want %v", got, want)
		}
	}

	pool.mu.Lock()
	pacer := pool.seatPacers["seat-1"]
	pool.mu.Unlock()
	if pacer != nil {
		t.Fatalf("expected seatPacer cleanup after all releases, got %+v", pacer)
	}
}

func TestCodexSeatSlotConcurrentCancelDoesNotLeakSlots(t *testing.T) {
	pool := NewPool(nil, nil, nil, nil)
	pool.CodexMaxConcurrencyPerSeat = 2

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(2+(idx%7))*time.Millisecond)
			defer cancel()
			rel, err := pool.acquireCodexSeatSlot(ctx, "seat-stress", false, nil)
			if err != nil {
				return
			}
			time.Sleep(3 * time.Millisecond)
			rel()
		}(i)
	}
	wg.Wait()

	pool.mu.Lock()
	pacer := pool.seatPacers["seat-stress"]
	pool.mu.Unlock()
	if pacer != nil && (pacer.inFlight != 0 || len(pacer.waiters) != 0) {
		t.Fatalf("leaked slot state after concurrent cancels: inFlight=%d waiters=%d", pacer.inFlight, len(pacer.waiters))
	}

	// Verify both slots can still be acquired immediately.
	r1, err := pool.acquireCodexSeatSlot(context.Background(), "seat-stress", false, nil)
	if err != nil {
		t.Fatalf("post-stress acquire 1 failed: %v", err)
	}
	r2, err := pool.acquireCodexSeatSlot(context.Background(), "seat-stress", false, nil)
	if err != nil {
		r1()
		t.Fatalf("post-stress acquire 2 failed: %v", err)
	}
	r1()
	r2()
}

func TestCodexBusySeatSpilloverSpreadsUnboundWhileKeepingBoundSticky(t *testing.T) {
	now := time.Date(2027, 1, 1, 23, 5, 0, 0, time.UTC)
	type callRec struct {
		auth      string
		sessionID string
		convID    string
		pck       string
		turnState string
	}
	var mu sync.Mutex
	var calls []callRec
	var holdConcurrent atomic.Bool
	var inFlightA, peakA, inFlightB, peakB atomic.Int32
	seatAHoldReady := make(chan struct{}, 2)
	releaseHold := make(chan struct{})

	srv, pool, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		decoded, _ := decodeCodexRequestBody(raw, r.Header.Get("Content-Encoding"))
		var doc map[string]any
		_ = json.Unmarshal(decoded, &doc)
		pck, _ := doc["prompt_cache_key"].(string)
		auth := r.Header.Get("Authorization")

		if auth == "Bearer tok-a" {
			cur := inFlightA.Add(1)
			for {
				prev := peakA.Load()
				if cur <= prev || peakA.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlightA.Add(-1)
			if holdConcurrent.Load() {
				select {
				case seatAHoldReady <- struct{}{}:
				default:
				}
				<-releaseHold
			}
		} else if auth == "Bearer tok-b" {
			cur := inFlightB.Add(1)
			for {
				prev := peakB.Load()
				if cur <= prev || peakB.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlightB.Add(-1)
		}

		mu.Lock()
		calls = append(calls, callRec{
			auth:      auth,
			sessionID: r.Header.Get("session_id"),
			convID:    r.Header.Get("conversation_id"),
			pck:       pck,
			turnState: r.Header.Get("x-codex-turn-state"),
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	})
	pool.CodexMaxConcurrencyPerSeat = 2
	pool.CodexSeatMinDispatchInterval = -1
	pool.SessionAffinityTTL = 36 * time.Hour

	// Simulate drought: only weekly-only seat-a has headroom; seat-b is at 0%.
	pool.UpdateCodexSeatHeadroom("seat-a", 35, false)
	pool.UpdateCodexSeatHeadroom("seat-b", 0, true)

	sendTurn := func(sid, cid, pck string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"model":            "gpt-6.3-astra",
			"stream":           true,
			"prompt_cache_key": pck,
			"input":            "turn",
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(HeaderAuth, "oauth")
		req.Header.Set("session_id", sid)
		req.Header.Set("conversation_id", cid)
		req.Header.Set("x-codex-turn-state", "turn-state-"+sid)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Bind 3 distinct sessions to seat-a during drought.
	for i := 1; i <= 3; i++ {
		rec := sendTurn(fmt.Sprintf("sess-%d", i), fmt.Sprintf("conv-%d", i), fmt.Sprintf("pck-%d", i))
		if rec.Code != http.StatusOK {
			t.Fatalf("bind sess-%d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}

	// Seat-b resets to 100% 5h headroom.
	pool.UpdateCodexSeatHeadroom("seat-b", 100, true)

	// Fill seat-a's 2 slots with sess-1 and sess-2.
	mu.Lock()
	calls = nil
	mu.Unlock()
	holdConcurrent.Store(true)
	var wg sync.WaitGroup
	wg.Add(2)
	for _, i := range []int{1, 2} {
		go func(idx int) {
			defer wg.Done()
			rec := sendTurn(fmt.Sprintf("sess-%d", idx), fmt.Sprintf("conv-%d", idx), fmt.Sprintf("pck-%d", idx))
			if rec.Code != http.StatusOK {
				t.Errorf("concurrent sess-%d status=%d", idx, rec.Code)
			}
		}(i)
	}
	for range 2 {
		select {
		case <-seatAHoldReady:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for seat-a slots to fill")
		}
	}

	// 1. A NEW unbound session (sess-new) spills immediately onto idle seat-b while seat-a is busy.
	recNew := sendTurn("sess-new", "conv-new", "pck-new")
	if recNew.Code != http.StatusOK {
		close(releaseHold)
		wg.Wait()
		t.Fatalf("unbound sess-new failed: %d %s", recNew.Code, recNew.Body.String())
	}
	mu.Lock()
	if len(calls) != 1 || calls[0].auth != "Bearer tok-b" {
		mu.Unlock()
		close(releaseHold)
		wg.Wait()
		t.Fatalf("expected unbound sess-new to spill immediately to seat-b; calls=%+v", calls)
	}
	mu.Unlock()

	// 2. A BOUND conversation (sess-3, bound to healthy seat-a) must NOT hop onto seat-b
	// mid-conversation; it queues cleanly on seat-a and finishes on seat-a once a slot opens.
	sess3Done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		sess3Done <- sendTurn("sess-3", "conv-3", "pck-3")
	}()
	select {
	case rec := <-sess3Done:
		close(releaseHold)
		wg.Wait()
		t.Fatalf("bound sess-3 hopped off busy healthy seat-a prematurely (status=%d)", rec.Code)
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseHold)
	wg.Wait()
	holdConcurrent.Store(false)

	rec3 := <-sess3Done
	if rec3.Code != http.StatusOK {
		t.Fatalf("bound sess-3 failed after slot release: %d %s", rec3.Code, rec3.Body.String())
	}
	mu.Lock()
	sess3Seat := ""
	for _, c := range calls {
		if c.sessionID == "sess-3" {
			sess3Seat = c.auth
		}
	}
	mu.Unlock()
	if sess3Seat != "Bearer tok-a" {
		t.Fatalf("bound sess-3 seat = %q, want Bearer tok-a (strict conversation affinity)", sess3Seat)
	}
	if peakA.Load() > 2 || peakB.Load() > 2 {
		t.Fatalf("per-seat concurrency cap exceeded: peakA=%d peakB=%d", peakA.Load(), peakB.Load())
	}

	// 3. When seat-a drops to the anti-burst reserve (<= CodexSessionReservePct),
	// sess-3 cleanly fails over to seat-b with rotated native UUID keys (no "qs-" prefix).
	pool.UpdateCodexSeatHeadroom("seat-a", CodexSessionReservePct, false)
	mu.Lock()
	calls = nil
	mu.Unlock()
	if rec := sendTurn("sess-3", "conv-3", "pck-3"); rec.Code != http.StatusOK {
		t.Fatalf("reserve failover sess-3 failed: %d", rec.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0].auth != "Bearer tok-b" {
		t.Fatalf("reserve failover did not route sess-3 to seat-b: %+v", calls)
	}
	if calls[0].sessionID == "sess-3" || calls[0].convID == "conv-3" || calls[0].pck == "pck-3" || calls[0].turnState != "" {
		t.Fatalf("failover leaked seat-a session state onto seat-b: %+v", calls[0])
	}
	if strings.HasPrefix(calls[0].pck, "qs-") {
		t.Fatalf("rotated prompt_cache_key leaked qs- proxy prefix: %q", calls[0].pck)
	}
}

func TestGateway429StormUsesFiveHourResetAndReportsActiveLoad(t *testing.T) {
	now := time.Date(2027, 1, 1, 23, 15, 0, 0, time.UTC)
	_, pool, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {})
	// Add a 3rd seat so 3 distinct seats form a majority for the 429 storm breaker.
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	wsC := "ws-seat-c"
	data.Accounts = append(data.Accounts, codex.StoredAccount{
		ID:       "seat-c",
		Name:     "seat-c",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-c", RefreshToken: "ref-c", AccountID: &wsC},
	})
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}

	// Verify RoutingSummary reports OAuthActiveLoad and OAuthSlotCapacity accurately.
	rel1, err := pool.acquireCodexSeatSlot(context.Background(), "seat-a", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rel1()
	rt, _, err := pool.RoutingSummary(store.CodexHome, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rt.OAuthCandidates != 3 || rt.OAuthSlotCapacity != 6 || rt.OAuthActiveLoad != 1 {
		t.Fatalf("RoutingSummary load = (cands=%d cap=%d load=%d), want (3, 6, 1)", rt.OAuthCandidates, rt.OAuthSlotCapacity, rt.OAuthActiveLoad)
	}

	// Record a known 5h reset 4h40m away on seat-a via observeCodexQuota.
	resetAt := now.Add(4*time.Hour + 40*time.Minute)
	pool.observeCodexQuota("seat-a", data.Accounts[0].SeatDigest(), codex.QuotaSnapshot{
		FiveHour: &codex.Window{RemainingPercent: 0, ResetsAt: &resetAt},
	}, false)

	// Trigger 429 storm across all 3 seats (each seat benched per seat as in codex_responses.go).
	for i, seat := range []string{"seat-a", "seat-b", "seat-c"} {
		pool.MarkCodexBenched(seat, minCodexCapacityBench)
		tripped, _ := pool.recordCodexOAuthCircuitEventWithReset(codex.OAuthCircuitEvent429, seat, 429, "usage_limit_reached", time.Time{})
		if tripped != (i == 2) {
			t.Fatalf("seat %s tripped=%t, want %t", seat, tripped, i == 2)
		}
	}
	gate, status := store.OAuthGate(now.Add(time.Minute))
	if status != codex.OAuthPoolStatusDisabled || gate == nil || !gate.AutoRecover || gate.CooldownKind != codex.OAuthCooldownKindQuotaReset {
		t.Fatalf("429 storm gate = (%+v, %q), want disabled auto_recover quota_reset", gate, status)
	}
	if gate.CooldownUntil == nil || !gate.CooldownUntil.Equal(resetAt) {
		t.Fatalf("429 storm cooldown_until = %v, want %v", gate.CooldownUntil, resetAt)
	}
	if _, postStatus := store.OAuthGate(resetAt); postStatus != codex.OAuthPoolStatusFull {
		t.Fatalf("gate did not auto-recover at 5h reset: status=%q", postStatus)
	}
}

func TestGateway429StormNeverLocksHealthySeatsAndAutoClearsStaleQuotaResetGate(t *testing.T) {
	now := time.Date(2027, 1, 1, 23, 17, 0, 0, time.UTC)
	var seatCalls atomic.Int32
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	// Mirror the real 6-seat incident: seat-1 already quota_exhausted, seats 2..5
	// hit 429, and seat-6 (xinyiw9596 equivalent) remains healthy with usable quota.
	var accounts []codex.StoredAccount
	for i := 1; i <= 6; i++ {
		id := fmt.Sprintf("seat-%d", i)
		ws := fmt.Sprintf("ws-%d", i)
		acct := codex.StoredAccount{
			ID:       id,
			Name:     id,
			AuthMode: codex.AuthModeChatGPT,
			AuthData: codex.AuthData{AccessToken: "tok-" + id, RefreshToken: "ref-" + id, AccountID: &ws},
		}
		if i == 1 {
			acct.AuthStatus = codex.AuthStatusQuotaExhausted
		} else {
			acct.AuthStatus = codex.AuthStatusValid
		}
		accounts = append(accounts, acct)
	}
	activeID := "seat-6"
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: accounts}); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seatCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok-seat-6" {
			t.Errorf("unexpected seat routed: %s", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer up.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
	srv.CodexResponsesURL = up.URL

	// 1. Seats 2..5 hit 429 (4 of 6 seats!). Per-seat bench cools ONLY seats 2..5;
	// global gate MUST NOT trip while seat-6 still has usable quota.
	for _, id := range []string{"seat-2", "seat-3", "seat-4", "seat-5"} {
		srv.coolCodexCandidate(CodexCandidate{ID: id, AuthMode: codex.AuthModeChatGPT}, http.StatusTooManyRequests, errors.New("usage_limit_reached"))
	}
	if _, status := store.OAuthGate(now); status != codex.OAuthPoolStatusFull {
		t.Fatalf("4/6 429 storm globally locked pool while seat-6 is healthy: status=%q", status)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(HeaderAuth, "oauth")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seatCalls.Load() != 1 {
		t.Fatalf("healthy seat-6 request after 4/6 429s = (code=%d calls=%d body=%s), want (200, 1)", rec.Code, seatCalls.Load(), rec.Body.String())
	}

	// 2. Even if a stale quota_reset gate is persisted on disk, Pool auto-clears it
	// and routes live traffic to seat-6 instead of returning 503.
	stale := &codex.OAuthPoolGate{}
	stale.DisableWithPolicy(now, now.Add(4*time.Hour), "stale 429 storm lock", "", codex.OAuthCooldownKindQuotaReset, true)
	if err := store.SaveOAuthPoolGate(stale); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`))
	req2.Header.Set("Authorization", "Bearer gw-secret")
	req2.Header.Set(HeaderAuth, "oauth")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || seatCalls.Load() != 2 {
		t.Fatalf("stale quota_reset gate blocked healthy seat-6: code=%d calls=%d body=%s", rec2.Code, seatCalls.Load(), rec2.Body.String())
	}
	if _, status := store.OAuthGate(now); status != codex.OAuthPoolStatusFull {
		t.Fatalf("stale quota_reset gate was not cleared on disk: status=%q", status)
	}

	// 3. Confirmed Item 633 downgrade 72h lock MUST STILL block ALL seats unconditionally!
	downgrade := &codex.OAuthPoolGate{}
	downgrade.Disable(now, now.Add(72*time.Hour), "Item 633 confirmed downgrade", "633")
	if err := store.SaveOAuthPoolGate(downgrade); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`))
	req3.Header.Set("Authorization", "Bearer gw-secret")
	req3.Header.Set(HeaderAuth, "oauth")
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusServiceUnavailable || seatCalls.Load() != 2 {
		t.Fatalf("Item 633 downgrade lock must block all seats: code=%d calls=%d body=%s", rec3.Code, seatCalls.Load(), rec3.Body.String())
	}
}
