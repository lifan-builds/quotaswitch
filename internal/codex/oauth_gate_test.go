// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthPoolGateLifecycle72hCooldownCanaryConfirm(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	t0 := time.Date(2026, 12, 28, 19, 0, 0, 0, time.FixedZone("PST", -8*3600))
	cooldownEnd := t0.Add(72 * time.Hour) // 2026-12-31T19:00:00-08:00

	seatA := StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: AuthModeChatGPT}
	seatB := StoredAccount{ID: "seat-b", Name: "seat-b", AuthMode: AuthModeChatGPT}
	apiSeat := StoredAccount{ID: "api-1", Name: "api-1", AuthMode: AuthModeAPIKey}

	// Default (no gate file): full mode.
	if gate, status := store.OAuthGate(t0); status != OAuthPoolStatusFull || gate != nil {
		t.Fatalf("default gate = (%v, %q), want (nil, full)", gate, status)
	}

	// Disable for 72h cooldown.
	gate := &OAuthPoolGate{}
	gate.Disable(t0, cooldownEnd, "Item 633 P0 72h cooldown", "633")
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	loaded, status := store.OAuthGate(t0.Add(time.Hour))
	if status != OAuthPoolStatusDisabled || !loaded.IsDisabled(t0.Add(time.Hour)) {
		t.Fatalf("during cooldown status = %q, want disabled", status)
	}
	if loaded.AllowsSeat(seatA, t0.Add(time.Hour)) || loaded.AllowsSeat(seatB, t0.Add(time.Hour)) {
		t.Fatal("disabled gate must block all OAuth seats")
	}
	if !loaded.AllowsSeat(apiSeat, t0.Add(time.Hour)) {
		t.Fatal("API key seat should not be blocked by OAuth gate")
	}

	// Cannot start canary before T+72h cooldown ends.
	if err := loaded.StartCanary(cooldownEnd.Add(-time.Minute), seatA.ID, seatA.Name, 20*time.Minute); !errors.Is(err, ErrCooldownActive) {
		t.Fatalf("early StartCanary err = %v, want ErrCooldownActive", err)
	}

	// Confirm delay must be in [15m, 30m].
	if err := loaded.StartCanary(cooldownEnd, seatA.ID, seatA.Name, 5*time.Minute); err == nil {
		t.Fatal("expected error for confirm delay < 15m")
	}
	if err := loaded.StartCanary(cooldownEnd, seatA.ID, seatA.Name, 45*time.Minute); err == nil {
		t.Fatal("expected error for confirm delay > 30m")
	}

	// At T+72h, enable strictly 1 canary seat with 20m confirmation window.
	if err := loaded.StartCanary(cooldownEnd, seatA.ID, seatA.Name, 20*time.Minute); err != nil {
		t.Fatalf("StartCanary at T+72h failed: %v", err)
	}
	if err := store.SaveOAuthPoolGate(loaded); err != nil {
		t.Fatal(err)
	}

	canaryNow := cooldownEnd.Add(5 * time.Minute)
	loaded, status = store.OAuthGate(canaryNow)
	if status != OAuthPoolStatusCanary || loaded.MaxSeats != 1 {
		t.Fatalf("canary status = %q max_seats=%d, want canary max_seats=1", status, loaded.MaxSeats)
	}
	if !loaded.AllowsSeat(seatA, canaryNow) || loaded.AllowsSeat(seatB, canaryNow) {
		t.Fatal("canary mode must allow strictly the 1 designated canary seat")
	}

	// Cannot confirm to full before the 20m confirmation delay elapses.
	if err := loaded.ConfirmFull(cooldownEnd.Add(19*time.Minute), true); !errors.Is(err, ErrCanaryNotReady) {
		t.Fatalf("early ConfirmFull err = %v, want ErrCanaryNotReady", err)
	}

	// Cannot confirm to full if the second confirmation check is unhealthy.
	if err := loaded.ConfirmFull(cooldownEnd.Add(20*time.Minute), false); err == nil {
		t.Fatal("unhealthy canary must not flip to full")
	}

	// After 20m with healthy second check, flip to full.
	if err := loaded.ConfirmFull(cooldownEnd.Add(20*time.Minute), true); err != nil {
		t.Fatalf("ConfirmFull after 20m failed: %v", err)
	}
	if err := store.SaveOAuthPoolGate(loaded); err != nil {
		t.Fatal(err)
	}

	loaded, status = store.OAuthGate(cooldownEnd.Add(21 * time.Minute))
	if status != OAuthPoolStatusFull || !loaded.AllowsSeat(seatA, cooldownEnd.Add(21*time.Minute)) || !loaded.AllowsSeat(seatB, cooldownEnd.Add(21*time.Minute)) {
		t.Fatalf("after confirm status = %q, want full allowing all seats", status)
	}
}

func TestOAuthPoolGateEnvOverrideForcesDisabled(t *testing.T) {
	t.Setenv(envCodexOAuthDisabled, "1")
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Now().UTC()
	if !store.OAuthGateDisabled(now) {
		t.Fatal("expected env override to force Codex OAuth pool disabled")
	}
}

func makeGateTestJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body, err := json.Marshal(map[string]any{"exp": exp.Unix(), "email": "gate@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".sig"
}

func TestOAuthGateBlocksCoreClientsAndAutoRelogin(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 19, 30, 0, 0, time.UTC)
	cooldownEnd := now.Add(72 * time.Hour)
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))

	wsA, wsB := "ws-a", "ws-b"
	expiredTokA := makeGateTestJWT(t, now.Add(-time.Hour))
	validTokA := makeGateTestJWT(t, now.Add(time.Hour))
	expiredTokB := makeGateTestJWT(t, now.Add(-time.Hour))
	activeID := "seat-a"
	seatA := StoredAccount{
		ID:       "seat-a",
		Name:     "seat-a",
		AuthMode: AuthModeChatGPT,
		AuthData: AuthData{AccessToken: expiredTokA, IDToken: expiredTokA, RefreshToken: "ref-a", AccountID: &wsA},
	}
	seatB := StoredAccount{
		ID:       "seat-b",
		Name:     "seat-b",
		AuthMode: AuthModeChatGPT,
		AuthData: AuthData{AccessToken: expiredTokB, IDToken: expiredTokB, RefreshToken: "ref-b", AccountID: &wsB},
	}
	if err := store.Save(&AccountsStore{ActiveAccountID: &activeID, Accounts: []StoredAccount{seatA, seatB}}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAuthStatus(seatA.ID, AuthStatusInvalid, "refresh_token_reused", now, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAuthStatus(seatB.ID, AuthStatusInvalid, "refresh_token_reused", now, nil); err != nil {
		t.Fatal(err)
	}

	var seatACalls, seatBCalls, totalCalls atomic.Int32
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		auth := r.Header.Get("Authorization")
		if strings.Contains(auth, validTokA) || strings.Contains(auth, expiredTokA) {
			seatACalls.Add(1)
		} else {
			seatBCalls.Add(1)
		}
		if strings.HasSuffix(r.URL.Path, "/wham/usage") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"plan_type":"team","rate_limit":{"allowed":true,"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`))
			return
		}
		if strings.Contains(r.URL.Path, "/accounts/check") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accounts":{}}`))
			return
		}
		http.Error(w, "unexpected endpoint", http.StatusTeapot)
	}))
	defer mockOpenAI.Close()

	client := NewUsageClient()
	client.UsageURL = mockOpenAI.URL + "/wham/usage"
	client.ResetCreditsURL = mockOpenAI.URL + "/wham/credits"
	client.ConsumeResetCreditURL = mockOpenAI.URL + "/wham/credits/consume"
	client.AccountsCheckURL = mockOpenAI.URL + "/accounts/check"
	client.SubscriptionsURL = mockOpenAI.URL + "/subscriptions"
	client.WarmupURL = mockOpenAI.URL + "/codex/responses"
	client.OAuth.Issuer = mockOpenAI.URL
	client.Now = func() time.Time { return now }

	gate := &OAuthPoolGate{}
	gate.Disable(now, cooldownEnd, "Item 633 P0", "633")
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	// 1. Disabled gate blocks all core OpenAI OAuth operations with zero network calls.
	if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{AccountID: seatA.ID, OAuth: client.OAuth, Now: now}); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("RefreshAccount while disabled err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, err := client.FetchUsage(t.Context(), store, seatA, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("FetchUsage while disabled err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, _, err := client.FetchUsageWithAutoReset(t.Context(), store, seatA, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("FetchUsageWithAutoReset while disabled err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, err := client.FetchBilling(t.Context(), store, []StoredAccount{seatA, seatB}, seatA.ID, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("FetchBilling while disabled err = %v, want ErrCodexOAuthDisabled", err)
	}
	if err := client.WarmupAccount(t.Context(), store, seatA, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("WarmupAccount while disabled err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, _, err := client.ConsumeResetCredit(t.Context(), store, seatA, "cred-1", nil, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("ConsumeResetCredit while disabled err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, err := os.Stat(store.weeklyResetPath(seatA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ConsumeResetCredit created reset lock file while disabled: err=%v", err)
	}

	var runnerCalls atomic.Int32
	relog := NewAutoReloginer(store, filepath.Join(dir, "state"), nil)
	relog.Now = func() time.Time { return now }
	relog.Run = func(_ context.Context, _ AutoReloginRequest) AutoReloginResult {
		runnerCalls.Add(1)
		return AutoReloginResult{Outcome: "succeeded"}
	}
	res := relog.processRequest(t.Context(), AutoReloginRequest{AccountID: seatA.ID, Force: true})
	if res.Outcome != "skipped" || res.Reason != "oauth_pool_disabled" || runnerCalls.Load() != 0 {
		t.Fatalf("AutoReloginer while disabled = %+v (runner=%d), want skipped oauth_pool_disabled", res, runnerCalls.Load())
	}
	if totalCalls.Load() != 0 {
		t.Fatalf("total OpenAI calls while disabled = %d, want 0", totalCalls.Load())
	}

	// 2. Canary gate (seat-a only) permits seat-a and blocks seat-b with zero network/relogin calls.
	now = cooldownEnd
	validTokA = makeGateTestJWT(t, now.Add(time.Hour))
	seatA.AuthData.AccessToken = validTokA
	seatA.AuthData.IDToken = validTokA
	seatA.AuthData.RefreshToken = "ref-a-fresh"
	if err := store.Save(&AccountsStore{ActiveAccountID: &activeID, Accounts: []StoredAccount{seatA, seatB}}); err != nil {
		t.Fatal(err)
	}
	if err := gate.StartCanary(now, seatA.ID, seatA.Name, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	if _, err := client.FetchUsage(t.Context(), store, seatA, false); err != nil {
		t.Fatalf("canary seat-a FetchUsage failed: %v", err)
	}
	if _, err := client.FetchUsage(t.Context(), store, seatB, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("non-canary seat-b FetchUsage err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{AccountID: seatB.ID, OAuth: client.OAuth, Now: now}); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("non-canary seat-b RefreshAccount err = %v, want ErrCodexOAuthDisabled", err)
	}
	if err := client.WarmupAccount(t.Context(), store, seatB, false); !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatalf("non-canary seat-b WarmupAccount err = %v, want ErrCodexOAuthDisabled", err)
	}
	if _, err := client.FetchBilling(t.Context(), store, []StoredAccount{seatA, seatB}, seatA.ID, false); err != nil {
		t.Fatalf("canary FetchBilling failed: %v", err)
	}
	resB := relog.processRequest(t.Context(), AutoReloginRequest{AccountID: seatB.ID, Force: true})
	if resB.Outcome != "skipped" || resB.Reason != "oauth_pool_disabled" || runnerCalls.Load() != 0 {
		t.Fatalf("non-canary AutoReloginer = %+v (runner=%d), want skipped oauth_pool_disabled", resB, runnerCalls.Load())
	}
	if seatBCalls.Load() != 0 {
		t.Fatalf("non-canary seat-b OpenAI calls = %d, want 0", seatBCalls.Load())
	}
	if seatACalls.Load() == 0 {
		t.Fatal("canary seat-a expected to reach OpenAI")
	}
}
