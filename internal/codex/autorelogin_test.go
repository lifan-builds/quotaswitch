// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

func makeAutoReloginTestJWT(t *testing.T, email, sub, ws string, exp time.Time) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"email": email,
		"sub":   sub,
		"exp":   exp.Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": ws,
			"chatgpt_plan_type":  "team",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestNeedsRefreshPrefersAccessTokenOverExpiredIDToken(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	expiredID := makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", "ws-1", now.Add(-2*time.Hour))
	validAccess := makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", "ws-1", now.Add(9*24*time.Hour))
	expiringAccess := makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", "ws-1", now.Add(30*time.Second))

	if NeedsRefresh(expiredID, validAccess, now) {
		t.Fatal("NeedsRefresh must not refresh on expired id_token when access_token has days of validity")
	}
	if !NeedsRefresh(expiredID, expiringAccess, now) {
		t.Fatal("NeedsRefresh must refresh when access_token expires within skew")
	}
	if !NeedsRefresh(expiredID, "opaque-non-jwt-access-token", now) {
		t.Fatal("NeedsRefresh must fall back to id_token expiry when access_token is opaque")
	}
}

func TestInvalidPollBackoffExponentialAndResetOnTokenChange(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		failures int
		want     time.Duration
	}{
		{1, 5 * time.Minute},
		{2, 5 * time.Minute},
		{3, 10 * time.Minute},
		{4, 20 * time.Minute},
		{5, 30 * time.Minute},
		{10, 30 * time.Minute},
	}
	for _, tc := range cases {
		if got := InvalidPollBackoff(tc.failures); got != tc.want {
			t.Fatalf("InvalidPollBackoff(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}

	store := NewStore(t.TempDir(), t.TempDir())
	ws := "ws-backoff"
	acct, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", ws, now.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", ws, now.Add(24*time.Hour)),
		RefreshToken: "ref-old",
		AccountID:    &ws,
	}, "seat-1", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now, nil); err != nil {
		t.Fatal(err)
	}
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded := data.ByID(acct.ID)
	if !loaded.ShouldSkipInvalidPoll(now.Add(4 * time.Minute)) {
		t.Fatal("expected backoff skip at +4m")
	}
	if loaded.ShouldSkipInvalidPoll(now.Add(5 * time.Minute)) {
		t.Fatal("expected backoff to expire at +5m")
	}

	// Second invalid check escalates backoff to 10m.
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now.Add(5*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now.Add(5*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	data, _ = store.Load()
	loaded = data.ByID(acct.ID)
	if !loaded.ShouldSkipInvalidPoll(now.Add(14 * time.Minute)) {
		t.Fatalf("expected escalated 10m backoff at +9m after check, failures=%d", loaded.AuthStatusFailures)
	}

	// Replacing refresh token clears invalid state and bypasses backoff immediately.
	if _, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", ws, now.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "seat@example.com", "sub-1", ws, now.Add(24*time.Hour)),
		RefreshToken: "ref-new",
		AccountID:    &ws,
	}, "seat-1", false, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	data, _ = store.Load()
	if data.ByID(acct.ID).ShouldSkipInvalidPoll(now.Add(6 * time.Minute)) {
		t.Fatal("new credentials must bypass invalid-poll backoff immediately")
	}
}

func TestAutoReloginerSingleFlightPacingAndCrossProcessLock(t *testing.T) {
	baseNow := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	now := baseNow
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	stateDir := t.TempDir()
	store := NewStore(filepath.Join(stateDir, "codex"), t.TempDir())
	ws1, ws2 := "ws-1", "ws-2"
	s1, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "s1@example.com", "sub-1", ws1, baseNow.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "s1@example.com", "sub-1", ws1, baseNow.Add(24*time.Hour)),
		RefreshToken: "ref-s1-old",
		AccountID:    &ws1,
	}, "seat-1", false, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	s2, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "s2@example.com", "sub-2", ws2, baseNow.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "s2@example.com", "sub-2", ws2, baseNow.Add(24*time.Hour)),
		RefreshToken: "ref-s2-old",
		AccountID:    &ws2,
	}, "seat-2", false, baseNow)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.UpdateAuthStatus(s1.ID, AuthStatusInvalid, "relogin required: token_revoked", baseNow, nil)
	_ = store.UpdateAuthStatus(s2.ID, AuthStatusInvalid, "relogin required: token_revoked", baseNow, nil)

	var inFlight atomic.Int32
	var maxConcurrent atomic.Int32
	var mu sync.Mutex
	var order []string
	var sleeps []time.Duration
	var recovered []string

	relog := &AutoReloginer{
		Store:          store,
		StateDir:       stateDir,
		Enabled:        true,
		InterSeatDelay: 12 * time.Second,
		Now:            getNow,
		Sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
			clockMu.Lock()
			now = now.Add(d)
			clockMu.Unlock()
			return nil
		},
		Run: func(_ context.Context, req AutoReloginRequest) AutoReloginResult {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := maxConcurrent.Load()
				if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			mu.Lock()
			order = append(order, req.AccountID)
			mu.Unlock()
			// Simulate relogin.py saving fresh tokens on disk.
			ws := ws1
			email, sub, name := "s1@example.com", "sub-1", "seat-1"
			if req.AccountID == s2.ID {
				ws, email, sub, name = ws2, "s2@example.com", "sub-2", "seat-2"
			}
			_, _, _ = store.UpsertTokens(TokenData{
				IDToken:      makeAutoReloginTestJWT(t, email, sub, ws, getNow().Add(time.Hour)),
				AccessToken:  makeAutoReloginTestJWT(t, email, sub, ws, getNow().Add(24*time.Hour)),
				RefreshToken: "ref-fresh-" + req.AccountID,
				AccountID:    &ws,
			}, name, false, getNow())
			return AutoReloginResult{Outcome: "recovered", Reason: "relogin_succeeded"}
		},
		OnRecovered: func(req AutoReloginRequest) {
			mu.Lock()
			recovered = append(recovered, req.AccountID)
			mu.Unlock()
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	relog.Start(ctx)

	// Hold the cross-process lock briefly to prove AutoReloginer waits for it.
	unlock, err := filelock.Acquire(filepath.Join(stateDir, autoReloginLockFilename))
	if err != nil {
		t.Fatal(err)
	}

	if !relog.Trigger(AutoReloginRequest{AccountID: s1.ID, Seat: "seat-1", Reason: "token_revoked", Source: "test"}) {
		t.Fatal("first trigger for s1 should enqueue")
	}
	// Duplicate trigger while queued/running must be deduplicated.
	if relog.Trigger(AutoReloginRequest{AccountID: s1.ID, Seat: "seat-1", Reason: "token_revoked", Source: "test"}) {
		t.Fatal("duplicate trigger for s1 should be deduplicated")
	}
	if !relog.Trigger(AutoReloginRequest{AccountID: s2.ID, Seat: "seat-2", Reason: "token_revoked", Source: "test"}) {
		t.Fatal("trigger for s2 should enqueue")
	}

	unlock()
	waitCtx, waitCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer waitCancel()
	if err := relog.WaitIdle(waitCtx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}

	if maxConcurrent.Load() != 1 {
		t.Fatalf("max concurrent relogins = %d, want 1", maxConcurrent.Load())
	}
	if len(order) != 2 || order[0] != s1.ID || order[1] != s2.ID {
		t.Fatalf("execution order = %v, want [%s %s]", order, s1.ID, s2.ID)
	}
	if len(sleeps) != 1 || sleeps[0] != 12*time.Second {
		t.Fatalf("inter-seat sleeps = %v, want [12s]", sleeps)
	}
	if len(recovered) != 2 {
		t.Fatalf("recovered callbacks = %v, want 2", recovered)
	}
	state, err := LoadAutoReloginState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if state.Seats[s1.ID].LastOutcome != "recovered" || state.Seats[s2.ID].LastOutcome != "recovered" {
		t.Fatalf("unexpected persisted state: %+v", state.Seats)
	}

	// Re-triggering an already-recovered seat must skip without calling Run.
	relog.Trigger(AutoReloginRequest{AccountID: s1.ID, Seat: "seat-1", Reason: "stale", Source: "test"})
	if err := relog.WaitIdle(waitCtx); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 {
		t.Fatalf("already-recovered seat should be skipped, got runs=%v", order)
	}
}

func TestAutoReloginerCooldownBudgetHardStopAndTokenReset(t *testing.T) {
	now := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	store := NewStore(filepath.Join(stateDir, "codex"), t.TempDir())
	ws := "ws-budget"
	acct, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "b@example.com", "sub-b", ws, now.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "b@example.com", "sub-b", ws, now.Add(24*time.Hour)),
		RefreshToken: "ref-v1",
		AccountID:    &ws,
	}, "budget-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now, nil)

	var runs int
	nextOutcome := AutoReloginResult{Outcome: "failed", Reason: "cua_transient"}
	relog := &AutoReloginer{
		Store:          store,
		StateDir:       stateDir,
		Enabled:        true,
		Cooldown:       15 * time.Minute,
		MaxAttempts:    2,
		InterSeatDelay: -1,
		Now:            func() time.Time { return now },
		Run: func(_ context.Context, _ AutoReloginRequest) AutoReloginResult {
			runs++
			return nextOutcome
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	relog.Start(ctx)

	triggerAndWait := func() {
		t.Helper()
		relog.Trigger(AutoReloginRequest{AccountID: acct.ID, Seat: "budget-seat", Reason: "token_revoked", Source: "test"})
		wctx, wcancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer wcancel()
		if err := relog.WaitIdle(wctx); err != nil {
			t.Fatal(err)
		}
	}

	// Attempt 1 fails -> sets 15m cooldown.
	triggerAndWait()
	if runs != 1 {
		t.Fatalf("runs = %d, want 1", runs)
	}
	// Within cooldown (+5m): must skip.
	now = now.Add(5 * time.Minute)
	triggerAndWait()
	if runs != 1 {
		t.Fatalf("within cooldown runs = %d, want 1", runs)
	}
	// After cooldown (+16m): attempt 2 fails -> exhausts MaxAttempts=2.
	now = now.Add(11 * time.Minute)
	triggerAndWait()
	if runs != 2 {
		t.Fatalf("attempt 2 runs = %d, want 2", runs)
	}
	// Even 2 hours later, budget is exhausted for ref-v1 -> no infinite loop!
	now = now.Add(2 * time.Hour)
	triggerAndWait()
	if runs != 2 {
		t.Fatalf("exhausted budget runs = %d, want 2", runs)
	}

	// New refresh token on disk resets budget; hard_stopped immediately exhausts budget on attempt 1.
	_, _, err = store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "b@example.com", "sub-b", ws, now.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "b@example.com", "sub-b", ws, now.Add(24*time.Hour)),
		RefreshToken: "ref-v2",
		AccountID:    &ws,
	}, "budget-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now, nil)
	nextOutcome = AutoReloginResult{Outcome: "hard_stopped", Reason: "human_verification_required"}
	triggerAndWait()
	if runs != 3 {
		t.Fatalf("new token runs = %d, want 3", runs)
	}
	// After cooldown, hard_stopped must stay stopped (budget exhausted immediately).
	now = now.Add(time.Hour)
	triggerAndWait()
	if runs != 3 {
		t.Fatalf("hard_stopped seat must not retry, runs = %d, want 3", runs)
	}
}
