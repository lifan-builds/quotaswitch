// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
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

func TestSingleWeeklySeatFirst429BenchesImmediatelyWithoutRetryLoop(t *testing.T) {
	for _, tc := range []struct {
		name        string
		retryAfter  string
		body        string
		wantBenched bool
		wantWait    time.Duration
	}{
		{
			name:        "transient_rate_limit_no_retry_after",
			retryAfter:  "",
			body:        `{"error":{"code":"rate_limit_exceeded","message":"Too many concurrent requests"}}`,
			wantBenched: false,
			wantWait:    15 * time.Second,
		},
		{
			name:        "transient_rate_limit_short_retry_after",
			retryAfter:  "30",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit reached"}}`,
			wantBenched: false,
			wantWait:    30 * time.Second,
		},
		{
			name:        "weekly_only_short_rpm_reset",
			retryAfter:  "",
			body:        `{"error":{"type":"usage_limit_reached","resets_in_seconds":45,"message":"Burst limit reached"}}`,
			wantBenched: true,
			wantWait:    45 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
			now := time.Date(2026, 12, 28, 18, 40, 14, 0, time.UTC)

			wsProlite := "ws-prolite"
			activeID := "seat-936af51e43d2"
			acct := codex.StoredAccount{
				ID:       activeID,
				Name:     "xinyiw9596@gmail.com",
				AuthMode: codex.AuthModeChatGPT,
				AuthData: codex.AuthData{AccessToken: "tok-prolite", RefreshToken: "ref-prolite", AccountID: &wsProlite},
			}
			if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(acct, now); err != nil {
				t.Fatal(err)
			}

			var totalUpstream atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				totalUpstream.Add(1)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()

			pool := NewPool(store, nil, nil, nil)
			pool.Now = func() time.Time { return now }
			pool.UpdateCodexSeatHeadroom(activeID, 89, false)

			srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-key")
			srv.CodexResponsesURL = upstream.URL
			srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer tok-prolite": availableWeeklyQuota})

			req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
			req.RemoteAddr = "127.0.0.1:5000"
			req.Header.Set("Authorization", "Bearer tok-prolite")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("status = %d, want 429, body = %s", rec.Code, rec.Body.String())
			}
			if calls := totalUpstream.Load(); calls != 1 {
				t.Fatalf("upstream calls = %d, want 1 (zero retry loop on first 429)", calls)
			}
			until, benched := pool.CodexBenchedUntil(activeID)
			if benched != tc.wantBenched {
				t.Fatalf("benched = %t (until=%v), want %t", benched, until, tc.wantBenched)
			}
			if tc.wantBenched {
				if until.Sub(now) != tc.wantWait {
					t.Fatalf("bench duration = %v, want exact observed %v", until.Sub(now), tc.wantWait)
				}
				// A follow-up request during the observed bench must not hit upstream at all.
				req2 := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
				req2.RemoteAddr = "127.0.0.1:5000"
				req2.Header.Set("Authorization", "Bearer tok-prolite")
				rec2 := httptest.NewRecorder()
				srv.ServeHTTP(rec2, req2)
				if rec2.Code != http.StatusTooManyRequests || totalUpstream.Load() != 1 {
					t.Fatalf("benched follow-up status=%d calls=%d, want 429 and 1 total call", rec2.Code, totalUpstream.Load())
				}
				routing, _, err := pool.RoutingSummary(srv.CodexHome, &srv.Stats)
				if err != nil {
					t.Fatal(err)
				}
				if routing.OAuthCandidates != 0 {
					t.Fatalf("while benched OAuthCandidates = %d, want 0", routing.OAuthCandidates)
				}
			} else {
				if !pool.isCoolingDown(BackendCodex, activeID, now.Add(tc.wantWait-time.Second)) {
					t.Fatalf("expected short cooldown active at +%v", tc.wantWait-time.Second)
				}
				if pool.isCoolingDown(BackendCodex, activeID, now.Add(tc.wantWait+time.Second)) {
					t.Fatalf("expected short cooldown expired by +%v", tc.wantWait+time.Second)
				}
			}
		})
	}
}

func TestSingleSeatHardQuotaExhaustionStillStopsImmediately(t *testing.T) {
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	now := time.Date(2026, 12, 28, 18, 40, 0, 0, time.UTC)
	ws := "ws-only"
	activeID := "only-seat"
	acct := codex.StoredAccount{
		ID:       activeID,
		Name:     "only-seat",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-only", RefreshToken: "ref-only", AccountID: &ws},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"usage_limit_reached","message":"You have reached your usage limit"}}`)
	}))
	defer upstream.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	pool.UpdateCodexSeatHeadroom(activeID, 50, true)

	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-key")
	srv.CodexResponsesURL = upstream.URL
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer tok-only": availableWeeklyQuota})

	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer tok-only")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests || calls.Load() != 1 {
		t.Fatalf("hard exhaustion status=%d calls=%d, want 429 and 1 call", rec.Code, calls.Load())
	}
	routing, _, err := pool.RoutingSummary(srv.CodexHome, &srv.Stats)
	if err != nil {
		t.Fatal(err)
	}
	if routing.OAuthCandidates != 0 {
		t.Fatalf("after hard quota exhaustion OAuthCandidates = %d, want 0", routing.OAuthCandidates)
	}
}

func TestSingleSeatSSE429BenchesImmediatelyWithoutRetry(t *testing.T) {
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	now := time.Date(2026, 12, 28, 18, 45, 0, 0, time.UTC)
	ws := "ws-sse"
	activeID := "sse-seat"
	acct := codex.StoredAccount{
		ID:       activeID,
		Name:     "sse-seat",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-sse", RefreshToken: "ref-sse", AccountID: &ws},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"Too many requests\"}}}\n\n")
	}))
	defer upstream.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-key")
	srv.CodexResponsesURL = upstream.URL
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer tok-sse": availableWeeklyQuota})

	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer tok-sse")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (zero retry loop on SSE 429)", calls.Load())
	}
	if _, benched := pool.CodexBenchedUntil(activeID); benched {
		t.Fatal("transient SSE rate_limit_exceeded unexpectedly benched seat")
	}
	if !pool.isCoolingDown(BackendCodex, activeID, now.Add(10*time.Second)) {
		t.Fatal("expected short cooldown active on SSE transient 429")
	}
	if pool.isCoolingDown(BackendCodex, activeID, now.Add(20*time.Second)) {
		t.Fatal("expected short cooldown expired after 15s backoff")
	}
}

func TestSingleSeatHealthyConcurrencyCappedAtDefaultTwo(t *testing.T) {
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	now := time.Date(2026, 12, 28, 18, 50, 0, 0, time.UTC)
	ws := "ws-cap"
	activeID := "cap-seat"
	acct := codex.StoredAccount{
		ID:       activeID,
		Name:     "cap-seat",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-cap", RefreshToken: "ref-cap", AccountID: &ws},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}

	var inFlight, peakInFlight atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := peakInFlight.Load()
			if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer upstream.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-key")
	srv.CodexResponsesURL = upstream.URL
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer tok-cap": availableWeeklyQuota})

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
			req.RemoteAddr = "127.0.0.1:5000"
			req.Header.Set("Authorization", "Bearer tok-cap")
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
	if peak := peakInFlight.Load(); peak > 2 {
		t.Fatalf("peak in-flight = %d, want <= 2", peak)
	}
}

func TestSingleSeatPacerRespectsContextCancellation(t *testing.T) {
	pool := NewPool(nil, nil, nil, nil)
	now := time.Now()
	pool.Now = func() time.Time { return now }
	pool.markCodexRateLimited("seat-1", now.Add(30*time.Second), 30*time.Second, now)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	srv := NewServer(pool, "", "")
	if _, err := pool.acquireCodexSeatSlot(ctx, "seat-1", true, srv.sleep); err == nil {
		t.Fatal("expected canceled context error while waiting on pace gate")
	}
}

func TestSingleSeatFirst429TightensToTwoRegardlessOfInFlight(t *testing.T) {
	for _, inFlight := range []int{0, 1, 2, 3, 4} {
		pool := NewPool(nil, nil, nil, nil)
		now := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
		pool.Now = func() time.Time { return now }
		pool.seatPacers["seat-1"] = &codexSeatPacer{inFlight: inFlight}

		pool.markCodexRateLimited("seat-1", now.Add(5*time.Second), 0, now)
		if got := pool.seatPacers["seat-1"].limit; got != 2 {
			t.Fatalf("inFlight=%d first 429 limit = %d, want 2", inFlight, got)
		}

		// Second distinct 429 burst tightens further to 1.
		now = now.Add(2 * time.Second)
		pool.markCodexRateLimited("seat-1", now.Add(5*time.Second), 0, now)
		if got := pool.seatPacers["seat-1"].limit; got != minPacedConcurrency {
			t.Fatalf("inFlight=%d second 429 limit = %d, want %d", inFlight, got, minPacedConcurrency)
		}
	}
}
