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

func TestSingleWeeklySeatConcurrent429BurstRecoversWithoutSeatEmptyStorm(t *testing.T) {
	for _, tc := range []struct {
		name       string
		retryAfter string
		body       string
	}{
		{
			name:       "transient_rate_limit_no_retry_after",
			retryAfter: "",
			body:       `{"error":{"code":"rate_limit_exceeded","message":"Too many concurrent requests"}}`,
		},
		{
			name:       "transient_rate_limit_short_retry_after",
			retryAfter: "30",
			body:       `{"error":{"code":"too_many_requests","message":"Rate limit reached"}}`,
		},
		{
			name:       "weekly_only_short_rpm_reset",
			retryAfter: "",
			body:       `{"error":{"type":"usage_limit_reached","resets_in_seconds":45,"message":"Burst limit reached"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
			var clockMu sync.Mutex
			now := time.Date(2026, 12, 28, 18, 40, 14, 0, time.UTC)
			getNow := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			advanceNow := func(d time.Duration) {
				clockMu.Lock()
				now = now.Add(d)
				clockMu.Unlock()
			}

			ws1, ws2, ws3, wsProlite := "ws-team-1", "ws-team-2", "ws-team-3", "ws-prolite"
			relayKey := "oh-relay-key"
			relayBase := "https://llm-proxy.app.all-hands.dev/v1"
			activeID := "seat-936af51e43d2"
			accounts := []codex.StoredAccount{
				{ID: "team-1", Name: "team-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-team-1", AccountID: &ws1}},
				{ID: "team-2", Name: "team-2", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-team-2", AccountID: &ws2}},
				{ID: "team-3", Name: "team-3", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-team-3", AccountID: &ws3}},
				{
					ID:       activeID,
					Name:     "xinyiw9596@gmail.com",
					AuthMode: codex.AuthModeChatGPT,
					AuthData: codex.AuthData{AccessToken: "tok-prolite", RefreshToken: "ref-prolite", AccountID: &wsProlite},
				},
				{
					ID:       "openhands",
					Name:     "openhands",
					AuthMode: codex.AuthModeAPIKey,
					AuthData: codex.AuthData{
						Key:     &relayKey,
						BaseURL: relayBase,
						WireAPI: codex.WireAPIChatCompletions,
						Models:  []string{"gpt-6.3-astra"},
					},
				},
			}
			if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: accounts}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(accounts[3], getNow()); err != nil {
				t.Fatal(err)
			}

			reset5h := getNow().Add(2 * time.Hour).Unix()
			resetWeekly := getNow().Add(6 * 24 * time.Hour).Unix()
			wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer tok-prolite" {
					fmt.Fprintf(w, `{"plan_type":"self_serve_business_prolite","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":11,"limit_window_seconds":604800,"reset_at":%d}}}`, resetWeekly)
					return
				}
				fmt.Fprintf(w, `{"plan_type":"team","rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":31,"limit_window_seconds":604800,"reset_at":%d}}}`, reset5h, resetWeekly)
			}))
			defer wham.Close()

			var inFlight, peakInFlight, totalUpstream, injected429 atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tok-prolite" {
					t.Errorf("unexpected authorization: %s", r.Header.Get("Authorization"))
				}
				cur := inFlight.Add(1)
				for {
					prev := peakInFlight.Load()
					if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)

				n := totalUpstream.Add(1)
				if n <= 2 {
					injected429.Add(1)
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				time.Sleep(5 * time.Millisecond)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedCodexTestStream)
			}))
			defer upstream.Close()

			pool := NewPool(store, nil, nil, nil)
			pool.Now = getNow
			srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-key")
			srv.CodexResponsesURL = upstream.URL
			srv.CodexUsage = codex.NewUsageClient()
			srv.CodexUsage.UsageURL = wham.URL + "/usage"
			srv.CodexUsage.ResetCreditsURL = wham.URL + "/credits"
			srv.CodexUsage.Now = getNow
			srv.Sleep = func(ctx context.Context, d time.Duration) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				advanceNow(d)
				return nil
			}
			var logMu sync.Mutex
			var logs []string
			srv.Logf = func(format string, args ...any) {
				logMu.Lock()
				logs = append(logs, fmt.Sprintf(format, args...))
				logMu.Unlock()
			}

			// Seed initial headroom like the live gateway sampler does.
			pool.SyncSeatHeadroom(t.Context(), srv.CodexUsage)

			const workers = 10
			var wg sync.WaitGroup
			results := make([]*httptest.ResponseRecorder, workers)
			start := make(chan struct{})
			for i := range workers {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true}`))
					req.RemoteAddr = "127.0.0.1:5000"
					req.Header.Set("Authorization", "Bearer tok-prolite")
					rec := httptest.NewRecorder()
					srv.ServeHTTP(rec, req)
					results[idx] = rec
				}(i)
			}
			close(start)
			wg.Wait()

			for i, rec := range results {
				if rec.Code != http.StatusOK {
					t.Fatalf("worker %d got status=%d body=%s", i, rec.Code, rec.Body.String())
				}
			}
			if injected429.Load() != 2 {
				t.Fatalf("injected 429s = %d, want 2", injected429.Load())
			}
			if peak := peakInFlight.Load(); peak > singleSeatDefaultConcurrency {
				t.Fatalf("peak concurrent upstream requests on sole seat = %d, want <= %d", peak, singleSeatDefaultConcurrency)
			}

			// Verify no seat=- 429 storm occurred in gateway logs.
			for _, line := range logs {
				if strings.Contains(line, "status=429 seat=-") {
					t.Fatalf("unexpected seat=- 429 storm log: %s", line)
				}
			}

			// Verify seat headroom was never falsely poisoned to 0% and routing never says OAuth exhausted.
			rem, ok := pool.SeatHeadroom(BackendCodex, activeID)
			if !ok || rem != 89 {
				t.Fatalf("prolite seat headroom = (%d, %t), want (89, true)", rem, ok)
			}
			routing, _, err := pool.RoutingSummary(srv.CodexHome, &srv.Stats)
			if err != nil {
				t.Fatal(err)
			}
			if routing.OAuthCandidates != 1 {
				t.Fatalf("OAuthCandidates = %d, want 1", routing.OAuthCandidates)
			}

			// Even while transiently rate-limited, RoutingSummary must still report OAuthCandidates == 1.
			pool.markCodexRateLimited(activeID, getNow().Add(45*time.Second), 45*time.Second, getNow())
			routingDuringHold, _, err := pool.RoutingSummary(srv.CodexHome, &srv.Stats)
			if err != nil {
				t.Fatal(err)
			}
			if routingDuringHold.OAuthCandidates != 1 {
				t.Fatalf("during transient rate limit OAuthCandidates = %d, want 1 (must not report OAuth exhausted)", routingDuringHold.OAuthCandidates)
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

	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true}`))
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

func TestSingleSeatTransient429SSEBeforeOutputRetries(t *testing.T) {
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
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\"}\n\n")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"Too many requests\"}}}\n\n")
			return
		}
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer upstream.Close()

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-key")
	srv.CodexResponsesURL = upstream.URL
	srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer tok-sse": availableWeeklyQuota})
	srv.Sleep = func(ctx context.Context, d time.Duration) error {
		now = now.Add(d)
		return ctx.Err()
	}

	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.2-sol","stream":true}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer tok-sse")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || calls.Load() != 2 || !strings.Contains(rec.Body.String(), "healthy reply") {
		t.Fatalf("status=%d calls=%d body=%s", rec.Code, calls.Load(), rec.Body.String())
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
