// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestParseAndClassifyReloginScriptReport(t *testing.T) {
	// Warning lines before a nested JSON report must parse cleanly (no LastIndexByte('{') truncation).
	raw := []byte("WARN: benign startup notice\n" +
		`{"status":"partial","total":2,"recovered":[{"account_id":"seat-1","meta":{"ws":"w1"}}],"failed":[{"id":"seat-2","reason":"broker_timeout"}],"hard_stopped":[]}` + "\n")
	report, ok := parseReloginScriptReport(raw)
	if !ok {
		t.Fatal("expected nested JSON report after warning line to parse")
	}
	if res := classifyReloginScriptReport(report, "seat-1", nil); res.Outcome != "recovered" {
		t.Fatalf("seat-1 classify = %+v, want recovered", res)
	}
	if res := classifyReloginScriptReport(report, "seat-2", nil); res.Outcome != "failed" || res.Reason != "broker_timeout" {
		t.Fatalf("seat-2 classify = %+v, want failed/broker_timeout", res)
	}

	// 0-seat completed report must NOT falsely claim recovery.
	noopRaw := []byte(`{"status":"completed","total":0,"recovered":[],"renewed":[],"hard_stopped":[],"failed":[],"blocked":[]}`)
	noopReport, ok := parseReloginScriptReport(noopRaw)
	if !ok {
		t.Fatal("expected 0-seat report to parse")
	}
	if res := classifyReloginScriptReport(noopReport, "seat-1", nil); res.Outcome != "noop" {
		t.Fatalf("0-seat completed classify = %+v, want noop", res)
	}

	// Another seat recovering must not classify target seat as recovered.
	if res := classifyReloginScriptReport(report, "seat-other", nil); res.Outcome == "recovered" {
		t.Fatalf("unmatched seat must not classify as recovered: %+v", res)
	}

	// Lock contention report must skip without burning budget.
	lockReport, ok := parseReloginScriptReport([]byte(`{"status":"blocked","reason":"relogin_already_running"}`))
	if !ok {
		t.Fatal("expected lock contention report to parse")
	}
	if res := classifyReloginScriptReport(lockReport, "seat-1", errors.New("exit status 1")); res.Outcome != "skipped" || res.Reason != "relogin_already_running" {
		t.Fatalf("lock contention classify = %+v, want skipped/relogin_already_running", res)
	}
}

func TestAutoReloginerScriptEnvLegacyStoreAndNoopHandling(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	root := t.TempDir()
	fakeHome := filepath.Join(root, "home")
	localBin := filepath.Join(fakeHome, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeFMU := filepath.Join(localBin, "fmu")
	if err := os.WriteFile(fakeFMU, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Legacy SwitcherDir whose basename is NOT "codex".
	legacySwitcherDir := filepath.Join(root, ".codex-switcher")
	stateDir := filepath.Join(root, "qs-state")
	codexHome := filepath.Join(root, ".codex")
	store := NewStore(legacySwitcherDir, codexHome)
	ws := "ws-legacy"
	acct, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "legacy@example.com", "sub-legacy", ws, now.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "legacy@example.com", "sub-legacy", ws, now.Add(24*time.Hour)),
		RefreshToken: "ref-legacy",
		AccountID:    &ws,
	}, "legacy-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now, nil); err != nil {
		t.Fatal(err)
	}

	relog := &AutoReloginer{
		Store:    store,
		StateDir: stateDir,
	}
	env := relog.buildReloginScriptEnv([]string{"HOME=" + fakeHome, "PATH=/usr/bin:/bin"})
	if got := getEnvVar(env, "CODEX_SWITCHER_HOME"); got != legacySwitcherDir {
		t.Fatalf("CODEX_SWITCHER_HOME = %q, want %q", got, legacySwitcherDir)
	}
	if got := getEnvVar(env, "QUOTASWITCH_HOME"); got != stateDir {
		t.Fatalf("QUOTASWITCH_HOME = %q, want %q", got, stateDir)
	}
	if got := getEnvVar(env, "FMU_BIN"); got != fakeFMU {
		t.Fatalf("FMU_BIN = %q, want %q", got, fakeFMU)
	}
	if got := getEnvVar(env, "PATH"); !strings.Contains(got, localBin) {
		t.Fatalf("PATH = %q, want %q included", got, localBin)
	}

	// Run against a real fake python script that verifies --lock-held and emits a 0-seat completed no-op.
	argsFile := filepath.Join(root, "args.txt")
	scriptPath := filepath.Join(root, "fake_relogin.py")
	scriptBody := fmt.Sprintf(`import json, os, sys
with open(%q, "w") as f:
    f.write(" ".join(sys.argv[1:]) + "\n" + os.environ.get("CODEX_SWITCHER_HOME", ""))
print("WARN: simulated stderr-on-stdout warning")
print(json.dumps({"status": "completed", "total": 0, "recovered": [], "renewed": [], "hard_stopped": [], "failed": [], "blocked": []}))
`, argsFile)
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	relog = &AutoReloginer{
		Store:          store,
		StateDir:       stateDir,
		ScriptPath:     scriptPath,
		PythonBin:      "python3",
		Enabled:        true,
		Cooldown:       15 * time.Minute,
		MaxAttempts:    2,
		InterSeatDelay: -1,
		Now:            func() time.Time { return now },
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	relog.Start(ctx)
	relog.Trigger(AutoReloginRequest{AccountID: acct.ID, Seat: "legacy-seat", Reason: "token_revoked", Source: "test"})
	wctx, wcancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer wcancel()
	if err := relog.WaitIdle(wctx); err != nil {
		t.Fatal(err)
	}

	captured, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(captured), "--lock-held") || !strings.Contains(string(captured), legacySwitcherDir) {
		t.Fatalf("unexpected script args/env capture: %q", string(captured))
	}

	// Because seat is still invalid on disk, 0-seat no-op must record failure + cooldown (NOT recovered!).
	state, err := LoadAutoReloginState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	seatState := state.Seats[acct.ID]
	if seatState.LastOutcome != "failed" || seatState.LastReason != "relogin_noop_seat_still_invalid" {
		t.Fatalf("0-seat noop seatState = %+v, want failed/relogin_noop_seat_still_invalid", seatState)
	}
	if seatState.Attempts != 1 || seatState.NextAllowedAt == nil {
		t.Fatalf("0-seat noop must increment attempts and apply cooldown, got %+v", seatState)
	}
}

func TestAutoReloginerShutdownAbortsLockAndRunWithoutBurningBudget(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	stateDir := t.TempDir()
	store := NewStore(filepath.Join(stateDir, "codex"), t.TempDir())
	ws := "ws-shutdown"
	acct, _, err := store.UpsertTokens(TokenData{
		IDToken:      makeAutoReloginTestJWT(t, "sd@example.com", "sub-sd", ws, now.Add(time.Hour)),
		AccessToken:  makeAutoReloginTestJWT(t, "sd@example.com", "sub-sd", ws, now.Add(24*time.Hour)),
		RefreshToken: "ref-sd",
		AccountID:    &ws,
	}, "sd-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: token_revoked", now, nil)

	// Case 1: External holder holds shared relogin.lock; canceling ctx must abort lock wait cleanly.
	unlock, err := filelock.Acquire(filepath.Join(stateDir, autoReloginLockFilename))
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int32
	relog := &AutoReloginer{
		Store:          store,
		StateDir:       stateDir,
		Enabled:        true,
		Cooldown:       15 * time.Minute,
		MaxAttempts:    2,
		InterSeatDelay: -1,
		Now:            func() time.Time { return now },
		Run: func(_ context.Context, _ AutoReloginRequest) AutoReloginResult {
			ran.Add(1)
			return AutoReloginResult{Outcome: "failed", Reason: "should_not_run"}
		},
	}
	ctx1, cancel1 := context.WithCancel(t.Context())
	relog.Start(ctx1)
	if !relog.Trigger(AutoReloginRequest{AccountID: acct.ID, Seat: "sd-seat", Reason: "token_revoked", Source: "test"}) {
		t.Fatal("expected trigger to enqueue")
	}
	time.Sleep(60 * time.Millisecond)
	cancel1()

	wctx, wcancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer wcancel()
	if err := relog.WaitIdle(wctx); err != nil {
		t.Fatalf("WaitIdle hung after cancel during lock wait: %v", err)
	}
	unlock()
	if ran.Load() != 0 {
		t.Fatalf("Run should not execute while lock held and canceled, ran=%d", ran.Load())
	}
	// Late Trigger after worker exit must return false and WaitIdle must return immediately.
	if relog.Trigger(AutoReloginRequest{AccountID: acct.ID, Seat: "sd-seat", Reason: "late", Source: "test"}) {
		t.Fatal("late Trigger after worker shutdown must return false")
	}
	if err := relog.WaitIdle(wctx); err != nil {
		t.Fatalf("WaitIdle after late Trigger must not hang: %v", err)
	}

	// Case 2: Cancel mid-Run must not burn retry budget or cooldown.
	runStarted := make(chan struct{})
	relog2 := &AutoReloginer{
		Store:          store,
		StateDir:       stateDir,
		Enabled:        true,
		Cooldown:       15 * time.Minute,
		MaxAttempts:    2,
		InterSeatDelay: -1,
		Now:            func() time.Time { return now },
		Run: func(rctx context.Context, _ AutoReloginRequest) AutoReloginResult {
			close(runStarted)
			<-rctx.Done()
			return AutoReloginResult{Outcome: "failed", Reason: "killed_by_sigterm"}
		},
	}
	ctx2, cancel2 := context.WithCancel(t.Context())
	relog2.Start(ctx2)
	relog2.Trigger(AutoReloginRequest{AccountID: acct.ID, Seat: "sd-seat", Reason: "token_revoked", Source: "test"})
	<-runStarted
	cancel2()
	if err := relog2.WaitIdle(wctx); err != nil {
		t.Fatalf("WaitIdle after mid-run cancel failed: %v", err)
	}
	state, err := LoadAutoReloginState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	seatState := state.Seats[acct.ID]
	if seatState.Attempts != 0 || seatState.NextAllowedAt != nil || seatState.LastOutcome != "canceled" {
		t.Fatalf("mid-run cancel must not burn budget or cooldown, got %+v", seatState)
	}
}
