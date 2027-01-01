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

	// Cannot confirm to full on bare true flag without recorded healthy canary telemetry.
	if err := loaded.ConfirmFull(cooldownEnd.Add(20*time.Minute), true); !errors.Is(err, ErrCanaryTelemetryUnhealthy) {
		t.Fatalf("ConfirmFull without recorded telemetry err = %v, want ErrCanaryTelemetryUnhealthy", err)
	}

	// Record verified healthy canary telemetry during the confirmation window.
	if err := store.RecordCanarySuccess(cooldownEnd.Add(15*time.Minute), seatA.ID); err != nil {
		t.Fatalf("RecordCanarySuccess failed: %v", err)
	}
	loaded, status = store.OAuthGate(cooldownEnd.Add(20 * time.Minute))
	if status != OAuthPoolStatusCanary || loaded.CanaryTelemetry == nil || loaded.CanaryTelemetry.SuccessCount != 1 {
		t.Fatalf("expected persisted canary telemetry, got status=%q tel=%+v", status, loaded.CanaryTelemetry)
	}

	// After 20m with recorded healthy canary telemetry, flip to full.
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
		http.Error(w, "unexpected endpoint", http.StatusTeapot)
	}))
	defer mockOpenAI.Close()

	client := NewUsageClient()
	client.UsageURL = mockOpenAI.URL + "/wham/usage"
	client.ResetCreditsURL = mockOpenAI.URL + "/wham/credits"
	client.ConsumeResetCreditURL = mockOpenAI.URL + "/wham/credits/consume"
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

func TestOAuthPoolGateFailClosedOnCorruptionUnreadableAndConfiguredMissing(t *testing.T) {
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)
	seatA := StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: AuthModeChatGPT}
	apiSeat := StoredAccount{ID: "api-1", Name: "api-1", AuthMode: AuthModeAPIKey}

	corruptCases := []struct {
		name    string
		content string
	}{
		{"invalid_json", "{not valid json"},
		{"empty_file", ""},
		{"json_null", "null"},
		{"empty_object", "{}"},
		{"unknown_status", `{"version":1,"status":"mystery"}`},
		{"canary_missing_seat", `{"version":1,"status":"canary"}`},
	}
	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
			if err := os.MkdirAll(store.SwitcherDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store.OAuthGatePath(), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.LoadOAuthPoolGate(); !errors.Is(err, ErrOAuthGateCorrupt) {
				t.Fatalf("LoadOAuthPoolGate(%s) err = %v, want ErrOAuthGateCorrupt", tc.name, err)
			}
			gate, status := store.OAuthGate(now)
			if status != OAuthPoolStatusDisabled || gate == nil || !gate.IsDisabled(now) {
				t.Fatalf("OAuthGate(%s) = (%+v, %q), want non-nil disabled gate", tc.name, gate, status)
			}
			if gate.AllowsSeat(seatA, now) {
				t.Fatalf("corrupted gate (%s) must never allow ChatGPT OAuth seat via AllowsSeat", tc.name)
			}
			if !gate.AllowsSeat(apiSeat, now) {
				t.Fatalf("corrupted OAuth gate (%s) should not block API key seat", tc.name)
			}
		})
	}

	t.Run("unreadable_directory_at_gate_path", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		if err := os.MkdirAll(store.OAuthGatePath(), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := store.LoadOAuthPoolGate(); err == nil {
			t.Fatal("expected read error when gate path is a directory")
		}
		gate, status := store.OAuthGate(now)
		if status != OAuthPoolStatusDisabled || gate == nil || gate.AllowsSeat(seatA, now) {
			t.Fatalf("unreadable gate = (%+v, %q), want fail-closed disabled", gate, status)
		}
	})

	t.Run("configured_gate_path_missing_fails_closed", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv(envCodexOAuthGatePath, filepath.Join(dir, "missing_gate.json"))
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		if _, err := store.LoadOAuthPoolGate(); !errors.Is(err, ErrOAuthGateMissing) {
			t.Fatalf("missing configured gate err = %v, want ErrOAuthGateMissing", err)
		}
		gate, status := store.OAuthGate(now)
		if status != OAuthPoolStatusDisabled || gate == nil || gate.AllowsSeat(seatA, now) {
			t.Fatalf("missing configured gate = (%+v, %q), want fail-closed disabled", gate, status)
		}
	})

	t.Run("required_env_missing_fails_closed", func(t *testing.T) {
		t.Setenv(envCodexOAuthGateRequired, "1")
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		gate, status := store.OAuthGate(now)
		if status != OAuthPoolStatusDisabled || gate == nil || gate.AllowsSeat(seatA, now) {
			t.Fatalf("required missing gate = (%+v, %q), want fail-closed disabled", gate, status)
		}
	})

	t.Run("deleted_after_observed_fails_closed", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		g := &OAuthPoolGate{}
		g.Disable(now, now.Add(72*time.Hour), "lock", "642")
		if err := store.SaveOAuthPoolGate(g); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(store.OAuthGatePath()); err != nil {
			t.Fatal(err)
		}
		gate, status := store.OAuthGate(now)
		if status != OAuthPoolStatusDisabled || gate == nil || gate.AllowsSeat(seatA, now) {
			t.Fatalf("deleted observed gate = (%+v, %q), want fail-closed disabled", gate, status)
		}
	})
}

func TestOAuthPoolGateConfirmFullVerifiesCanaryTelemetry(t *testing.T) {
	t0 := time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC)

	newCanary := func() *OAuthPoolGate {
		g := &OAuthPoolGate{}
		if err := g.StartCanary(t0, "seat-a", "seat-a", 20*time.Minute); err != nil {
			t.Fatal(err)
		}
		return g
	}

	// 1. Bare flag without telemetry fails.
	g := newCanary()
	if err := g.ConfirmFull(t0.Add(20*time.Minute), true); !errors.Is(err, ErrCanaryTelemetryUnhealthy) {
		t.Fatalf("no telemetry err = %v, want ErrCanaryTelemetryUnhealthy", err)
	}

	// 2. Wrong-seat success does not count.
	if g.RecordCanarySuccess(t0.Add(15*time.Minute), "seat-other") {
		t.Fatal("wrong seat must not record canary success")
	}
	if err := g.ConfirmFull(t0.Add(20*time.Minute), true); !errors.Is(err, ErrCanaryTelemetryUnhealthy) {
		t.Fatalf("wrong-seat telemetry err = %v, want ErrCanaryTelemetryUnhealthy", err)
	}

	// 3. Telemetry containing a 429 or 401 error fails ConfirmFull even after a later success.
	for _, failStatus := range []int{http.StatusTooManyRequests, http.StatusUnauthorized} {
		gErr := newCanary()
		gErr.RecordCanaryFailure(t0.Add(5*time.Minute), "seat-a", failStatus, "upstream error")
		gErr.RecordCanarySuccess(t0.Add(18*time.Minute), "seat-a")
		if err := gErr.ConfirmFull(t0.Add(20*time.Minute), true); !errors.Is(err, ErrCanaryTelemetryUnhealthy) {
			t.Fatalf("telemetry with status %d err = %v, want ErrCanaryTelemetryUnhealthy", failStatus, err)
		}
	}

	// 4. Stale telemetry (> MaxCanaryTelemetryAge) fails ConfirmFull.
	gStale := newCanary()
	gStale.RecordCanarySuccess(t0.Add(1*time.Minute), "seat-a")
	if err := gStale.ConfirmFull(t0.Add(45*time.Minute), true); !errors.Is(err, ErrCanaryTelemetryUnhealthy) {
		t.Fatalf("stale telemetry err = %v, want ErrCanaryTelemetryUnhealthy", err)
	}

	// 5. Telemetry predating CanaryStartedAt fails ConfirmFull.
	gPre := newCanary()
	pre := t0.Add(-time.Minute)
	gPre.CanaryTelemetry = &CanaryTelemetry{
		SuccessCount:     1,
		FirstSuccessAt:   &pre,
		LastSuccessAt:    &pre,
		LastProbeAt:      &pre,
		LastProbeHealthy: true,
	}
	if err := gPre.ConfirmFull(t0.Add(20*time.Minute), true); !errors.Is(err, ErrCanaryTelemetryUnhealthy) {
		t.Fatalf("predated telemetry err = %v, want ErrCanaryTelemetryUnhealthy", err)
	}

	// 6. Fresh, clean telemetry succeeds.
	gOK := newCanary()
	gOK.RecordCanarySuccess(t0.Add(18*time.Minute), "seat-a")
	if err := gOK.ConfirmFull(t0.Add(20*time.Minute), true); err != nil {
		t.Fatalf("fresh clean telemetry ConfirmFull failed: %v", err)
	}
	if gOK.Status != OAuthPoolStatusFull || gOK.ConfirmedAt == nil {
		t.Fatalf("expected full confirmed gate, got %+v", gOK)
	}
}

func TestOAuthCircuitBreakerTripsOn429StormAnd401BanWave(t *testing.T) {
	now := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)

	t.Run("429_never_trips_while_other_eligible_seats_remain_and_expires_old_events", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		data := &AccountsStore{}
		for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
			data.Accounts = append(data.Accounts, StoredAccount{ID: id, AuthMode: AuthModeChatGPT})
		}
		for _, id := range []string{"relay", "api"} {
			data.Accounts = append(data.Accounts, StoredAccount{ID: id, AuthMode: AuthModeAPIKey})
		}
		if err := store.Save(data); err != nil {
			t.Fatal(err)
		}
		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())
		// First 3 seats expire after the 5m window; then 4 of 6 seats (d, e, f, b)
		// hit 429 — MUST NOT trip a global lock while seats a and c are untouched!
		// Only when all 6 eligible seats (d, e, f, b, a, c) are hit in-window does it trip.
		seq := []string{"a", "b", "c", "removed", "d", "e", "f", "b", "a", "c"}
		for i, id := range seq {
			at := now.Add(time.Duration(i) * time.Second)
			if i >= 4 {
				at = at.Add(DefaultCircuit429Window + time.Second)
			}
			tripped, _, err := cb.Record(store, at, OAuthCircuitEvent429, id, 429, "rate limit")
			if err != nil || tripped != (i == len(seq)-1) {
				t.Fatalf("event %d, seat %s: tripped=%t err=%v (want tripped=%t)", i, id, tripped, err, i == len(seq)-1)
			}
		}
	})

	t.Run("canary_still_trips_on_repeated_429", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		g := &OAuthPoolGate{}
		if err := g.StartCanary(now, "seat", "seat", 20*time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveOAuthPoolGate(g); err != nil {
			t.Fatal(err)
		}
		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())
		for i := 1; i <= 2; i++ {
			tripped, _, err := cb.Record(store, now, OAuthCircuitEvent429, "seat", 429, "rate limit")
			if err != nil || tripped != (i == 2) {
				t.Fatalf("canary event %d: tripped=%t err=%v", i, tripped, err)
			}
		}
	})

	t.Run("429_storm_distinct_seats_trips_disabled", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())

		data := &AccountsStore{}
		for _, id := range []string{"seat-1", "seat-2", "seat-3"} {
			data.Accounts = append(data.Accounts, StoredAccount{ID: id, AuthMode: AuthModeChatGPT})
		}
		if err := store.Save(data); err != nil {
			t.Fatal(err)
		}
		for i, seat := range []string{"seat-1", "seat-2"} {
			tripped, _, err := cb.Record(store, now.Add(time.Duration(i)*time.Second), OAuthCircuitEvent429, seat, 429, "rate_limit_exceeded")
			if err != nil || tripped {
				t.Fatalf("seat %s tripped=%t err=%v, want false/nil", seat, tripped, err)
			}
		}
		tripped, reason, err := cb.Record(store, now.Add(20*time.Second), OAuthCircuitEvent429, "seat-3", 429, "rate_limit_exceeded")
		if err != nil || !tripped || !strings.Contains(reason, "429 storm") {
			t.Fatalf("3rd distinct seat 429 = (tripped=%t, reason=%q, err=%v), want tripped 429 storm", tripped, reason, err)
		}
		gate, status := store.OAuthGate(now.Add(30 * time.Second))
		if status != OAuthPoolStatusDisabled || gate == nil || gate.TripCount != 1 || gate.CooldownUntil == nil {
			t.Fatalf("persisted tripped gate = (%+v, %q), want disabled trip_count=1", gate, status)
		}
	})

	t.Run("401_ban_wave_distinct_seats_trips_disabled", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())

		// 1 seat failing 401 does not trip full pool.
		tripped, _, err := cb.Record(store, now, OAuthCircuitEvent401, "seat-1", 401, "token_revoked")
		if err != nil || tripped {
			t.Fatalf("1st seat 401 tripped=%t err=%v, want false/nil", tripped, err)
		}
		// 2nd distinct seat failing 401 within 10m trips ban wave breaker.
		tripped, reason, err := cb.Record(store, now.Add(time.Minute), OAuthCircuitEvent401, "seat-2", 401, "token_revoked")
		if err != nil || !tripped || !strings.Contains(reason, "401 ban wave") {
			t.Fatalf("2nd distinct seat 401 = (tripped=%t, reason=%q, err=%v), want tripped 401 ban wave", tripped, reason, err)
		}
		gate, status := store.OAuthGate(now.Add(2 * time.Minute))
		if status != OAuthPoolStatusDisabled || gate == nil || gate.TripCount != 1 {
			t.Fatalf("persisted tripped gate = (%+v, %q), want disabled trip_count=1", gate, status)
		}
	})

	t.Run("canary_single_401_trips_back_to_disabled", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		g := &OAuthPoolGate{}
		if err := g.StartCanary(now, "seat-canary", "seat-canary", 20*time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveOAuthPoolGate(g); err != nil {
			t.Fatal(err)
		}
		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())
		tripped, _, err := cb.Record(store, now.Add(time.Minute), OAuthCircuitEvent401, "seat-canary", 401, "token_revoked")
		if err != nil || !tripped {
			t.Fatalf("canary 401 tripped=%t err=%v, want true/nil", tripped, err)
		}
		gate, status := store.OAuthGate(now.Add(2 * time.Minute))
		if status != OAuthPoolStatusDisabled || gate.CanarySeatID != "" {
			t.Fatalf("canary after 401 = (%+v, %q), want disabled with cleared canary", gate, status)
		}
	})

	t.Run("existing_longer_lock_never_shortened", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		longLock := now.Add(100 * time.Hour)
		g := &OAuthPoolGate{}
		g.Disable(now, longLock, "existing 100h lock", "642")
		if err := store.SaveOAuthPoolGate(g); err != nil {
			t.Fatal(err)
		}
		loaded, tripped, err := store.TripOAuthGate(now.Add(time.Hour), 72*time.Hour, "should not shorten")
		if err != nil || tripped {
			t.Fatalf("TripOAuthGate on already-disabled gate = (tripped=%t, err=%v), want false/nil", tripped, err)
		}
		if loaded == nil || loaded.CooldownUntil == nil || !loaded.CooldownUntil.Equal(longLock) {
			t.Fatalf("existing lock altered: %+v", loaded)
		}
	})

	t.Run("429_storm_uses_5h_reset_and_auto_recovers_without_72h_lock", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		// Seed a previously confirmed gate carrying a historical item_ref="633".
		past := now.Add(-100 * time.Hour)
		seed := &OAuthPoolGate{
			Version:     1,
			Status:      OAuthPoolStatusFull,
			ItemRef:     "633",
			ConfirmedAt: &past,
			UpdatedAt:   past,
		}
		if err := store.SaveOAuthPoolGate(seed); err != nil {
			t.Fatal(err)
		}
		data := &AccountsStore{}
		for _, id := range []string{"seat-1", "seat-2", "seat-3"} {
			data.Accounts = append(data.Accounts, StoredAccount{ID: id, AuthMode: AuthModeChatGPT})
		}
		if err := store.Save(data); err != nil {
			t.Fatal(err)
		}

		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())
		resetAt := now.Add(4*time.Hour + 30*time.Minute)
		for i, seat := range []string{"seat-1", "seat-2"} {
			tripped, _, err := cb.RecordWithReset(store, now.Add(time.Duration(i)*time.Second), OAuthCircuitEvent429, seat, 429, "usage_limit_reached", resetAt)
			if err != nil || tripped {
				t.Fatalf("seat %s tripped=%t err=%v, want false/nil", seat, tripped, err)
			}
		}
		tripAt := now.Add(10 * time.Second)
		tripped, reason, err := cb.RecordWithReset(store, tripAt, OAuthCircuitEvent429, "seat-3", 429, "usage_limit_reached", resetAt)
		if err != nil || !tripped || !strings.Contains(reason, "429 storm") {
			t.Fatalf("3rd distinct seat 429 = (tripped=%t, reason=%q, err=%v), want tripped 429 storm", tripped, reason, err)
		}

		gate, status := store.OAuthGate(tripAt.Add(time.Minute))
		if status != OAuthPoolStatusDisabled || gate == nil {
			t.Fatalf("during 5h reset pause gate=(%+v, %q), want disabled", gate, status)
		}
		if !gate.AutoRecover || gate.CooldownKind != OAuthCooldownKindQuotaReset || gate.ItemRef != "" {
			t.Fatalf("429 storm gate policy = (auto_recover=%t kind=%q item_ref=%q), want (true, quota_reset, empty)", gate.AutoRecover, gate.CooldownKind, gate.ItemRef)
		}
		if gate.CooldownUntil == nil || !gate.CooldownUntil.Equal(resetAt) {
			t.Fatalf("429 storm cooldown_until = %v, want 5h reset %v (not 72h)", gate.CooldownUntil, resetAt)
		}

		// Once the 5h reset elapses, OAuth MUST auto-recover to full without manual canary/confirm.
		_, postStatus := store.OAuthGate(resetAt)
		if postStatus != OAuthPoolStatusFull {
			t.Fatalf("post-5h-reset effective status = %q, want full", postStatus)
		}
	})

	t.Run("429_storm_without_reset_uses_short_backoff_and_caps_above_5h30m", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			resetAt  time.Time
			wantWait time.Duration
		}{
			{"unknown_reset_uses_20m", time.Time{}, DefaultCircuit429Cooldown},
			{"weekly_7d_reset_capped_at_5h30m", now.Add(7 * 24 * time.Hour), MaxCircuit429Cooldown},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
				data := &AccountsStore{}
				for _, id := range []string{"seat-1", "seat-2", "seat-3"} {
					data.Accounts = append(data.Accounts, StoredAccount{ID: id, AuthMode: AuthModeChatGPT})
				}
				if err := store.Save(data); err != nil {
					t.Fatal(err)
				}
				cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())
				for i, seat := range []string{"seat-1", "seat-2", "seat-3"} {
					tripped, _, err := cb.RecordWithReset(store, now, OAuthCircuitEvent429, seat, 429, "rate_limit_exceeded", tc.resetAt)
					if err != nil || tripped != (i == 2) {
						t.Fatalf("seat %s tripped=%t err=%v", seat, tripped, err)
					}
				}
				gate, _ := store.OAuthGate(now.Add(time.Minute))
				if gate == nil || !gate.AutoRecover || gate.CooldownUntil == nil {
					t.Fatalf("unexpected gate: %+v", gate)
				}
				if got := gate.CooldownUntil.Sub(now); got != tc.wantWait {
					t.Fatalf("cooldown wait = %s, want %s", got, tc.wantWait)
				}
			})
		}
	})

	t.Run("downgrade_and_401_locks_stay_72h_without_auto_recover", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		g := &OAuthPoolGate{}
		g.Disable(now, now.Add(DefaultCooldownDuration), "confirmed downgrade", "633")
		if err := store.SaveOAuthPoolGate(g); err != nil {
			t.Fatal(err)
		}
		loaded, status := store.OAuthGate(now.Add(80 * time.Hour))
		if status != OAuthPoolStatusDisabled || loaded.AutoRecover || loaded.CooldownKind != OAuthCooldownKindDowngrade {
			t.Fatalf("downgrade lock after 80h = (%+v, %q), want disabled without auto-recover", loaded, status)
		}

		dir2 := t.TempDir()
		store2 := NewStore(filepath.Join(dir2, "switcher"), filepath.Join(dir2, "codex"))
		cb := NewOAuthCircuitBreaker(DefaultOAuthCircuitBreakerConfig())
		_, _, _ = cb.Record(store2, now, OAuthCircuitEvent401, "seat-1", 401, "token_revoked")
		tripped, _, err := cb.Record(store2, now.Add(time.Minute), OAuthCircuitEvent401, "seat-2", 401, "token_revoked")
		if err != nil || !tripped {
			t.Fatalf("401 ban wave tripped=%t err=%v", tripped, err)
		}
		loaded2, status2 := store2.OAuthGate(now.Add(80 * time.Hour))
		if status2 != OAuthPoolStatusDisabled || loaded2.AutoRecover || loaded2.CooldownKind != OAuthCooldownKindBanWave {
			t.Fatalf("401 ban wave after 80h = (%+v, %q), want disabled without auto-recover", loaded2, status2)
		}
	})

	t.Run("clear_quota_reset_gate_only_clears_quota_reset_never_downgrade_or_ban_wave", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))

		// 1. quota_reset lock clears cleanly.
		qr := &OAuthPoolGate{}
		qr.DisableWithPolicy(now, now.Add(4*time.Hour), "429 storm", "", OAuthCooldownKindQuotaReset, true)
		if err := store.SaveOAuthPoolGate(qr); err != nil {
			t.Fatal(err)
		}
		cleared, ok, err := store.ClearQuotaResetGate(now.Add(time.Minute), "healthy seat available")
		if err != nil || !ok || cleared == nil || cleared.EffectiveStatus(now.Add(time.Minute)) != OAuthPoolStatusFull {
			t.Fatalf("ClearQuotaResetGate(quota_reset) = (%+v, %t, %v), want cleared full", cleared, ok, err)
		}

		// 2. Item 633 downgrade lock is NEVER cleared.
		dg := &OAuthPoolGate{}
		dg.Disable(now, now.Add(72*time.Hour), "Item 633 downgrade", "633")
		if err := store.SaveOAuthPoolGate(dg); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := store.ClearQuotaResetGate(now.Add(time.Minute), "should refuse"); err != nil || ok {
			t.Fatalf("ClearQuotaResetGate(downgrade) = (%t, %v), want (false, nil)", ok, err)
		}
		if _, st := store.OAuthGate(now.Add(time.Minute)); st != OAuthPoolStatusDisabled {
			t.Fatalf("downgrade lock status = %q, want disabled", st)
		}

		// 3. 401 ban wave lock is NEVER cleared.
		bw := &OAuthPoolGate{}
		bw.DisableWithPolicy(now, now.Add(72*time.Hour), "401 ban wave", "", OAuthCooldownKindBanWave, false)
		if err := store.SaveOAuthPoolGate(bw); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := store.ClearQuotaResetGate(now.Add(time.Minute), "should refuse"); err != nil || ok {
			t.Fatalf("ClearQuotaResetGate(ban_wave) = (%t, %v), want (false, nil)", ok, err)
		}
	})
}
