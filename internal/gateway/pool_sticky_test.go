// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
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
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func TestCodexStickySeatPeakReplay(t *testing.T) {
	now := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name              string
		teamSeats         int
		teamRequests      int
		spilloverRequests int
		reqsPerSeatBudget int
	}{
		// Mirrors today's 11h peak: 6 5H team seats (957 requests; previously 345 switches) + weekly fallback.
		{
			name:              "11h_peak_6_team_seats",
			teamSeats:         6,
			teamRequests:      957,
			spilloverRequests: 12,
			reqsPerSeatBudget: 160,
		},
		// Mirrors today's 16h peak: 7 5H team seats (1089 requests; previously 358 switches) + weekly fallback.
		{
			name:              "16h_peak_7_team_seats",
			teamSeats:         7,
			teamRequests:      1089,
			spilloverRequests: 12,
			reqsPerSeatBudget: 156,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))

			accounts := make([]codex.StoredAccount, 0, tc.teamSeats+1)
			weeklyWS := "ws-weekly"
			activeID := "weekly-seat"
			accounts = append(accounts, codex.StoredAccount{
				ID:        activeID,
				Name:      "weekly-seat",
				AuthMode:  codex.AuthModeChatGPT,
				AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-weekly", AccountID: &weeklyWS},
				CreatedAt: now,
			})

			teamIDByToken := make(map[string]string, tc.teamSeats)
			seatReqs := make(map[string]int, tc.teamSeats+1)
			seatRemaining := make(map[string]int, tc.teamSeats+1)
			seatRemaining[activeID] = 100

			for i := 1; i <= tc.teamSeats; i++ {
				id := fmt.Sprintf("team-%d", i)
				ws := fmt.Sprintf("ws-team-%d", i)
				tok := fmt.Sprintf("tok-team-%d", i)
				accounts = append(accounts, codex.StoredAccount{
					ID:        id,
					Name:      id,
					AuthMode:  codex.AuthModeChatGPT,
					AuthData:  codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: tok, AccountID: &ws},
					CreatedAt: now,
				})
				teamIDByToken["Bearer "+tok] = id
				seatRemaining[id] = 100
			}

			if err := codexStore.Save(&codex.AccountsStore{
				Version:         1,
				ActiveAccountID: &activeID,
				Accounts:        accounts,
			}); err != nil {
				t.Fatal(err)
			}

			pool := NewPool(codexStore, nil, nil, nil)
			pool.Now = func() time.Time { return now }
			pool.CodexSeatMinDispatchInterval = -1
			pool.UpdateCodexSeatHeadroom(activeID, 100, false)
			for i := 1; i <= tc.teamSeats; i++ {
				pool.UpdateCodexSeatHeadroom(fmt.Sprintf("team-%d", i), 100, true)
			}

			var mu sync.Mutex
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				mu.Lock()
				seatID, isTeam := teamIDByToken[auth]
				if !isTeam {
					seatID = activeID
				}
				seatReqs[seatID]++
				usedPct := 0
				if isTeam {
					// Drain smoothly from 100% down to the session reserve over reqsPerSeatBudget requests.
					maxUsed := 100 - CodexSessionReservePct
					usedPct = min(maxUsed, (seatReqs[seatID]*maxUsed+tc.reqsPerSeatBudget-1)/tc.reqsPerSeatBudget)
				} else {
					usedPct = min(50, seatReqs[seatID]/2)
				}
				seatRemaining[seatID] = 100 - usedPct
				mu.Unlock()

				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary_window\":{\"used_percent\":%d}}}\n\n", usedPct)
				_, _ = io.WriteString(w, completedCodexTestStream)
			}))
			defer upstream.Close()

			srv := NewServer(pool, filepath.Join(dir, "codex"), "")
			srv.CodexResponsesURL = upstream.URL
			srv.HTTPClient = upstream.Client()

			var teamSequence []string
			var weeklyCount int
			totalReqs := tc.teamRequests + tc.spilloverRequests
			for i := 0; i < totalReqs; i++ {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"ping","stream":true}`))
				req.Header.Set(HeaderAuth, "oauth")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("req %d status=%d body=%s", i, rec.Code, rec.Body.String())
				}
				seat := rec.Header().Get("X-Quotaswitch-Account-ID")
				if seat == activeID {
					weeklyCount++
				} else {
					teamSequence = append(teamSequence, seat)
				}
			}

			teamSwitches := 0
			visited := map[string]bool{}
			for i, seat := range teamSequence {
				visited[seat] = true
				if i > 0 && teamSequence[i] != teamSequence[i-1] {
					teamSwitches++
				}
			}

			t.Logf("%s: team_reqs=%d weekly_reqs=%d seats_used=%d team_switches=%d (max_allowed=%d)",
				tc.name, len(teamSequence), weeklyCount, len(visited), teamSwitches, tc.teamSeats-1)

			if len(visited) != tc.teamSeats {
				t.Fatalf("visited %d team seats, want %d", len(visited), tc.teamSeats)
			}
			if teamSwitches > tc.teamSeats-1 {
				t.Fatalf("team switches = %d, want <= %d", teamSwitches, tc.teamSeats-1)
			}
			for i := 1; i <= tc.teamSeats; i++ {
				id := fmt.Sprintf("team-%d", i)
				rem, ok := pool.SeatHeadroom(BackendCodex, id)
				if !ok || rem != CodexSessionReservePct {
					t.Fatalf("seat %s final headroom = (%d, %t), want (%d, true)", id, rem, ok, CodexSessionReservePct)
				}
			}
			if weeklyCount < tc.spilloverRequests {
				t.Fatalf("weekly spillover requests = %d, want >= %d after all 5H seats hit reserve", weeklyCount, tc.spilloverRequests)
			}
		})
	}
}

func TestCodexStickySeatEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))

	wsW, ws1, ws2, ws3 := "ws-w", "ws-1", "ws-2", "ws-3"
	activeID := "seat-weekly"
	if err := codexStore.Save(&codex.AccountsStore{
		Version:         1,
		ActiveAccountID: &activeID,
		Accounts: []codex.StoredAccount{
			{ID: "seat-weekly", Name: "seat-weekly", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-w", AccountID: &wsW}, CreatedAt: now},
			{ID: "seat-1", Name: "seat-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-1", AccountID: &ws1}, CreatedAt: now},
			{ID: "seat-2", Name: "seat-2", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-2", AccountID: &ws2}, CreatedAt: now},
			{ID: "seat-3", Name: "seat-3", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-3", AccountID: &ws3}, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	agyStore := registry.NewStore(filepath.Join(dir, "agy"))
	agy1 := addTestAgyRegistryAccount(t, agyStore, "agy-1", "a1@example.com", "a1", true)
	agy2 := addTestAgyRegistryAccount(t, agyStore, "agy-2", "a2@example.com", "a2", false)

	pool := NewPool(codexStore, agyStore, nil, nil)
	pool.Now = func() time.Time { return now }

	// 1. Sticky seat stays pinned within the same tier even when lower score than peers.
	pool.UpdateCodexSeatHeadroom("seat-weekly", 100, false)
	pool.UpdateCodexSeatHeadroom("seat-1", 12, true)
	pool.UpdateCodexSeatHeadroom("seat-2", 95, true)
	pool.UpdateCodexSeatHeadroom("seat-3", 80, true)
	pool.MarkHealthy(BackendCodex, "seat-1")

	cands, err := pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].ID != "seat-1" || cands[1].ID != "seat-2" || cands[2].ID != "seat-3" || cands[3].ID != "seat-weekly" {
		t.Fatalf("sticky order = [%s, %s, %s, %s], want [seat-1, seat-2, seat-3, seat-weekly]", cands[0].ID, cands[1].ID, cands[2].ID, cands[3].ID)
	}

	// 2. When sticky seat hits reserve (<=1%), it rotates to highest-headroom same-tier peer (seat-2).
	pool.UpdateCodexSeatHeadroom("seat-1", CodexSessionReservePct, true)
	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].ID != "seat-2" || cands[3].ID != "seat-1" {
		t.Fatalf("after reserve hit order = [%s, %s, %s, %s], want seat-2 first and seat-1 last", cands[0].ID, cands[1].ID, cands[2].ID, cands[3].ID)
	}

	// 3. A late completion on reserve-depleted seat-1 must not steal preferredCodex from seat-2.
	pool.MarkHealthy(BackendCodex, "seat-2")
	pool.UpdateCodexSeatHeadroom("seat-2", 70, true)
	pool.MarkHealthy(BackendCodex, "seat-1")
	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].ID != "seat-2" {
		t.Fatalf("late markHealthy on reserve seat stole priority: first = %q, want seat-2", cands[0].ID)
	}

	// 4. Cooldown immediately rotates off sticky seat-2 to seat-3.
	pool.MarkCooldown(BackendCodex, "seat-2", 2*time.Minute)
	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].ID != "seat-3" {
		t.Fatalf("cooling sticky seat not skipped: first = %q, want seat-3", cands[0].ID)
	}

	// 5. Higher tier (5H reset) still preempts a sticky weekly-only seat.
	pool.UpdateCodexSeatHeadroom("seat-1", 0, true)
	pool.UpdateCodexSeatHeadroom("seat-2", 0, true)
	pool.UpdateCodexSeatHeadroom("seat-3", 0, true)
	pool.MarkHealthy(BackendCodex, "seat-weekly")
	pool.UpdateCodexSeatHeadroom("seat-3", 100, true)
	cands, err = pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if cands[0].ID != "seat-3" {
		t.Fatalf("recovered 5H seat did not preempt sticky weekly seat: first = %q, want seat-3", cands[0].ID)
	}

	// 6. TierBackground still avoids active seat even when active seat is preferredCodex.
	pool.UpdateCodexSeatHeadroom("seat-weekly", 90, false)
	pool.UpdateCodexSeatHeadroom("seat-3", 40, false)
	pool.MarkHealthy(BackendCodex, "seat-weekly")
	bgCands, err := pool.CodexCandidatesForTier("", "oauth", TierBackground)
	if err != nil {
		t.Fatal(err)
	}
	if bgCands[0].ID != "seat-3" {
		t.Fatalf("background tier picked active seat %q, want non-active seat-3", bgCands[0].ID)
	}

	// 7. Non-Codex (Agy) behavior remains unchanged: highest headroom wins over preferredAgy.
	pool.UpdateSeatHeadroom(BackendAgy, agy1, 40)
	pool.UpdateSeatHeadroom(BackendAgy, agy2, 90)
	pool.MarkHealthy(BackendAgy, agy1)
	agyCands, err := pool.AgyCandidatesForTier("", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if agyCands[0].ID != agy2 {
		t.Fatalf("Agy non-Codex order changed: first = %q, want %q", agyCands[0].ID, agy2)
	}
}

func TestCodexStickySeatConcurrentRotationPinsOnRateLimitPrelude(t *testing.T) {
	now := time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	ws1, ws2, ws3 := "ws-1", "ws-2", "ws-3"
	if err := codexStore.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "seat-1", Name: "seat-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-1", AccountID: &ws1}, CreatedAt: now},
			{ID: "seat-2", Name: "seat-2", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-2", AccountID: &ws2}, CreatedAt: now},
			{ID: "seat-3", Name: "seat-3", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: "tok-3", AccountID: &ws3}, CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(codexStore, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	// seat-1 was previously sticky and just hit 1% reserve; seat-2 and seat-3 are fresh at 100%.
	pool.MarkHealthy(BackendCodex, "seat-1")
	pool.UpdateCodexSeatHeadroom("seat-1", CodexSessionReservePct, true)
	pool.UpdateCodexSeatHeadroom("seat-2", 100, true)
	pool.UpdateCodexSeatHeadroom("seat-3", 100, true)

	preludeObserved := make(chan struct{})
	releaseFirst := make(chan struct{})
	var reqCount atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary_window\":{\"used_percent\":1}}}\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		if reqCount.Add(1) == 1 {
			close(preludeObserved)
			<-releaseFirst
		}
		_, _ = io.WriteString(w, completedCodexTestStream)
	}))
	defer upstream.Close()

	srv := NewServer(pool, filepath.Join(dir, "codex"), "")
	srv.CodexResponsesURL = upstream.URL
	srv.HTTPClient = upstream.Client()

	rec1 := httptest.NewRecorder()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"first","stream":true}`))
		req.Header.Set(HeaderAuth, "oauth")
		srv.ServeHTTP(rec1, req)
	}()

	<-preludeObserved
	// Wait briefly for forwardResponsesStream to process the flushed codex.rate_limits prelude.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pct, ok := pool.SeatHeadroom(BackendCodex, "seat-2"); ok && pct == 99 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// While request 1 is still streaming on seat-2 (now 99% vs seat-3 at 100%),
	// request 2 must also land on seat-2 instead of jumping to seat-3.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"second","stream":true}`))
	req2.Header.Set(HeaderAuth, "oauth")
	srv.ServeHTTP(rec2, req2)

	close(releaseFirst)
	<-done1

	if rec1.Code != http.StatusOK || rec2.Code != http.StatusOK {
		t.Fatalf("statuses = (%d, %d), want (200, 200)", rec1.Code, rec2.Code)
	}
	if rec1.Header().Get("X-Quotaswitch-Account-ID") != "seat-2" || rec2.Header().Get("X-Quotaswitch-Account-ID") != "seat-2" {
		t.Fatalf("concurrent rotation routed to (%q, %q), want (seat-2, seat-2)",
			rec1.Header().Get("X-Quotaswitch-Account-ID"), rec2.Header().Get("X-Quotaswitch-Account-ID"))
	}
}
