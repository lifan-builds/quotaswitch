// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func makeGatewaySeatJWT(t *testing.T, email, sub, ws string, exp time.Time) string {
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

func drain(t *testing.T, dir string) []HealthEvent {
	t.Helper()
	var got []HealthEvent
	if err := ConsumeHealthEvents(dir, func(events []HealthEvent) error { got = events; return nil }); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestHealthTransitions(t *testing.T) {
	dir := t.TempDir()
	p := NewPool(nil, nil, nil, nil)
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		p.observeSeat("seat", BackendCodex, fmt.Errorf("%w: %w", usage.ErrRefresh, usage.ErrNetwork), true)
		p.observeSeat("seat", BackendAgy, errors.New("token_refresh_failed private-detail"), false)
	}
	if err := ConsumeHealthEvents(dir, func([]HealthEvent) error { return errors.New("delivery failed") }); err == nil {
		t.Fatal("delivery failure ignored")
	}
	e := drain(t, dir)
	if len(e) != 2 || e[0].Class != "network" || e[0].State != "failed" || e[1].Class != "refresh_failed" {
		t.Fatal("failure classification or deduplication")
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "health.json")); err != nil || strings.Contains(string(raw), "private-detail") {
		t.Fatal("unredacted or missing state")
	}
	p = NewPool(nil, nil, nil, nil)
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}
	p.observeSeat("seat", BackendAgy, usage.ErrRefresh, false)
	if len(drain(t, dir)) != 0 {
		t.Fatal("restart repeated events")
	}
	for range 2 {
		p.observeSeat("seat", BackendAgy, usage.ErrRefresh, true)
	}
	for range 2 {
		p.observeSeat("seat", BackendAgy, nil, false)
	}
	p.observeSeat("seat", BackendAgy, usage.ErrRefresh, false)
	e = drain(t, dir)
	if len(e) != 3 || e[0].State != "reauth_needed" || e[1].State != "recovered" || e[2].State != "failed" {
		t.Fatal("escalation, recovery or reset")
	}
}

func TestHealthCreditWindows(t *testing.T) {
	dir := t.TempDir()
	p := NewPool(nil, nil, nil, nil)
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().UTC()
	report := &CreditsReport{Accounts: []AccountCreditStatus{
		{ID: "org", Alias: "user@example.com", RemainingUSD: 1, ExpiresAt: &expiry},
		{Alias: "empty", ExpiresAt: &expiry},
		{Alias: "used", RemainingUSD: 1, Exhausted: true, ExpiresAt: &expiry},
	}}
	for _, hours := range []int{193, 169, 168, 153, 144, 96, 72, 60, 48, 24, 1, 0, -1} {
		p.Now = func() time.Time { return expiry.Add(-time.Duration(hours) * time.Hour) }
		p.observeCredits(report)
	}
	got := drain(t, dir)
	if len(got) != 3 || got[0].State != "7d" || got[1].State != "3d" || got[2].State != "1d" || strings.Contains(got[0].Alias, "@") {
		t.Fatal("expected exactly three sanitized warnings")
	}
}

func TestHealthRefreshIsolationRetryAndRecovery(t *testing.T) {
	var refreshes atomic.Int32
	var recovered atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			refreshes.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !recovered.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":25,"limit_window_seconds":18000}}}`)
	}))
	defer up.Close()
	now := time.Now().UTC()
	dir := t.TempDir()
	store := codex.NewStore(t.TempDir(), t.TempDir())
	active := "seat"
	account := codex.StoredAccount{ID: active, Name: active, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: makeGatewayTestJWT(t, now.Add(time.Hour)), RefreshToken: "fixture"}}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &active, Accounts: []codex.StoredAccount{account}}); err != nil {
		t.Fatal(err)
	}
	p := NewPool(store, nil, nil, nil)
	p.Now = func() time.Time { return now }
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}
	c := codex.NewUsageClient()
	c.OAuth.Issuer = up.URL
	c.UsageURL = up.URL + "/usage"
	c.Now = p.Now
	syncOnce := func() { p.SyncSeatHeadroom(t.Context(), c) }
	syncOnce()
	syncOnce()
	if cand, _ := p.CodexCandidatesWithMode("", "auto"); len(cand) != 0 || refreshes.Load() != 1 {
		t.Fatal("failed OAuth seat was not isolated")
	}
	now = now.Add(time.Minute)
	p.CodexRunning = func() bool { return true }
	syncOnce()
	if refreshes.Load() != 1 {
		t.Fatal("active Codex grant was rotated")
	}
	p.CodexRunning = func() bool { return false }
	syncOnce()
	now = now.Add(2 * time.Minute)
	syncOnce()
	got := drain(t, dir)
	if len(got) != 2 || got[0].State != "failed" || got[1].State != "reauth_needed" || refreshes.Load() != 2 {
		t.Fatalf("wanted one retry and escalation, got %d calls and %d events", refreshes.Load(), len(got))
	}
	// Within 5m invalid-poll backoff, recovery on the server without changing
	// credentials on disk waits until the backoff window elapses.
	recovered.Store(true)
	syncOnce()
	if got := drain(t, dir); len(got) != 0 {
		t.Fatalf("expected invalid-poll backoff at +2m, got %+v", got)
	}
	now = now.Add(5 * time.Minute)
	syncOnce()
	got = drain(t, dir)
	if cand, _ := p.CodexCandidatesWithMode("", "oauth"); len(cand) != 1 || len(got) != 1 || got[0].State != "recovered" {
		t.Fatal("seat did not recover")
	}
}

func TestHealthInvalidPollBackoffAndImmediateAutoRelogin(t *testing.T) {
	var usageCalls atomic.Int32
	var tokenRevoked atomic.Bool
	tokenRevoked.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"token_revoked","message":"revoked"}}`))
			return
		}
		usageCalls.Add(1)
		if tokenRevoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`)
	}))
	defer up.Close()

	now := time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "codex"), t.TempDir())
	ws := "ws-revoked"
	makeSeatJWT := func(exp time.Time) string {
		return makeGatewaySeatJWT(t, "revoked@example.com", "sub-revoked", ws, exp)
	}
	acct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken:      makeSeatJWT(now.Add(time.Hour)),
		AccessToken:  makeSeatJWT(now.Add(24 * time.Hour)),
		RefreshToken: "ref-revoked",
		AccountID:    &ws,
	}, "revoked-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}

	p := NewPool(store, nil, nil, nil)
	p.Now = func() time.Time { return now }
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}

	var triggered atomic.Int32
	relog := &codex.AutoReloginer{
		Store:          store,
		StateDir:       dir,
		Enabled:        true,
		InterSeatDelay: -1,
		Now:            p.Now,
		Run: func(_ context.Context, req codex.AutoReloginRequest) codex.AutoReloginResult {
			triggered.Add(1)
			tokenRevoked.Store(false)
			_, _, _ = store.UpsertTokens(codex.TokenData{
				IDToken:      makeSeatJWT(now.Add(time.Hour)),
				AccessToken:  makeSeatJWT(now.Add(24 * time.Hour)),
				RefreshToken: "ref-renewed",
				AccountID:    &ws,
			}, "revoked-seat", false, now)
			return codex.AutoReloginResult{Outcome: "recovered", Reason: "relogin_succeeded"}
		},
	}
	relog.Start(t.Context())
	p.AutoRelogin = relog

	c := codex.NewUsageClient()
	c.OAuth.Issuer = up.URL
	c.UsageURL = up.URL + "/usage"
	c.Now = p.Now

	// First sync hits 401 -> token_revoked -> escalates directly to reauth_needed
	// and immediately triggers AutoRelogin.
	p.SyncSeatHeadroom(t.Context(), c)
	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := relog.WaitIdle(waitCtx); err != nil {
		t.Fatal(err)
	}
	if triggered.Load() != 1 {
		t.Fatalf("AutoRelogin trigger count = %d, want 1", triggered.Load())
	}
	events := drain(t, dir)
	if len(events) != 1 || events[0].State != "reauth_needed" {
		t.Fatalf("expected immediate reauth_needed on permanent token_revoked, got %+v", events)
	}

	// Next sync after minute cooldown sees renewed token on disk, bypasses invalid backoff, and recovers.
	now = now.Add(time.Minute)
	p.SyncSeatHeadroom(t.Context(), c)
	if cands, err := p.CodexCandidatesWithMode("", "oauth"); err != nil || len(cands) != 1 || cands[0].ID != acct.ID {
		t.Fatalf("expected recovered seat in pool, cands=%+v err=%v", cands, err)
	}
	if usageCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 /usage calls (initial + post-recovery), got %d", usageCalls.Load())
	}
}

func TestHealthImmediateOnRecoveredBypassesMinuteIsolationGuard(t *testing.T) {
	var tokenRevoked atomic.Bool
	tokenRevoked.Store(true)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"token_revoked","message":"revoked"}}`))
			return
		}
		if tokenRevoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000}}}`)
	}))
	defer up.Close()

	now := time.Date(2026, 12, 27, 17, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "codex"), t.TempDir())
	ws := "ws-fast-recover"
	makeSeatJWT := func(exp time.Time) string {
		return makeGatewaySeatJWT(t, "fast@example.com", "sub-fast", ws, exp)
	}
	acct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken:      makeSeatJWT(now.Add(time.Hour)),
		AccessToken:  makeSeatJWT(now.Add(24 * time.Hour)),
		RefreshToken: "ref-fast-old",
		AccountID:    &ws,
	}, "fast-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}

	p := NewPool(store, nil, nil, nil)
	p.Now = func() time.Time { return now }
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}
	c := codex.NewUsageClient()
	c.OAuth.Issuer = up.URL
	c.UsageURL = up.URL + "/usage"
	c.Now = p.Now

	relog := &codex.AutoReloginer{
		Store:          store,
		StateDir:       dir,
		Enabled:        true,
		InterSeatDelay: -1,
		Now:            p.Now,
		Run: func(_ context.Context, _ codex.AutoReloginRequest) codex.AutoReloginResult {
			tokenRevoked.Store(false)
			now = now.Add(5 * time.Second) // Recovery finishes well under 60s.
			_, _, _ = store.UpsertTokens(codex.TokenData{
				IDToken:      makeSeatJWT(now.Add(time.Hour)),
				AccessToken:  makeSeatJWT(now.Add(24 * time.Hour)),
				RefreshToken: "ref-fast-new",
				AccountID:    &ws,
			}, "fast-seat", false, now)
			return codex.AutoReloginResult{Outcome: "recovered", Reason: "relogin_succeeded"}
		},
		OnRecovered: func(codex.AutoReloginRequest) {
			p.SyncSeatHeadroom(t.Context(), c)
		},
	}
	relog.Start(t.Context())
	p.AutoRelogin = relog

	p.SyncSeatHeadroom(t.Context(), c)
	wctx, wcancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer wcancel()
	if err := relog.WaitIdle(wctx); err != nil {
		t.Fatal(err)
	}

	// Without advancing clock past 1 minute, OnRecovered must have cleared isolation immediately.
	if cands, err := p.CodexCandidatesWithMode("", "oauth"); err != nil || len(cands) != 1 || cands[0].ID != acct.ID {
		t.Fatalf("seat must recover immediately (<60s) via OnRecovered, cands=%+v err=%v", cands, err)
	}
	events := drain(t, dir)
	if len(events) != 2 || events[0].State != "reauth_needed" || events[1].State != "recovered" {
		t.Fatalf("expected [reauth_needed, recovered] events, got %+v", events)
	}
}

func TestHealthAgyQuarantine(t *testing.T) {
	dir := t.TempDir()
	store := registry.NewStore(dir)
	addTestAgyRegistryAccount(t, store, "spare", "seat@example.com", "fixture", true)
	now := time.Now().UTC().Add(3 * time.Hour)
	client := usage.NewClient("test")
	client.Now = func() time.Time { return now }
	attempts := 0
	client.RefreshToken = func(context.Context, string) (string, time.Time, error) {
		attempts++
		return "", time.Time{}, errors.New("rejected")
	}
	p := NewPool(nil, store, nil, client)
	p.Now = client.Now
	if err := p.EnableHealth(dir); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		p.SyncSeatHeadroom(t.Context(), nil)
		now = now.Add(time.Minute)
		if c, _ := p.AgyCandidates(); len(c) != 0 {
			t.Fatal("quarantined Antigravity seat was eligible")
		}
	}
	events := drain(t, dir)
	if attempts != 2 || len(events) != 2 || events[1].State != "reauth_needed" {
		t.Fatalf("unexpected attempts %d events %d", attempts, len(events))
	}
}

func TestQuotaSamplerTransitions(t *testing.T) {
	dir := t.TempDir()
	store := registry.NewStore(dir)
	id := addTestAgyRegistryAccount(t, store, "seat", "seat@example.com", "fixture", true)
	var response atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Aicode-Account-Track") != "consumer" {
			t.Error("quota sampler lost consumer track")
		}
		switch r.URL.Path {
		case "/test:loadCodeAssist":
			fmt.Fprint(w, `{}`)
		case "/test:retrieveUserQuotaSummary":
			fmt.Fprint(w, response.Load().(string))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	newPool := func() *Pool {
		client := &usage.Client{Endpoint: server.URL + "/test", HTTPClient: server.Client()}
		p := NewPool(nil, store, nil, client)
		if err := p.EnableHealth(dir); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := newPool()
	sample := func(group string, weekly int) {
		response.Store(fmt.Sprintf(`{"groups":[{"displayName":%q,"buckets":[{"window":"5h","remainingFraction":0.86},{"window":"weekly","remainingFraction":%.2f}]},{"displayName":"Claude","buckets":[{"window":"5h","remainingFraction":1},{"window":"weekly","remainingFraction":1}]}]}`, group, float64(weekly)/100))
		p.SyncSeatHeadroom(t.Context(), nil)
	}
	sample("Gemini 4", 5)
	if pct, ok := p.SeatHeadroom(BackendAgy, id); !ok || pct != 5 {
		t.Fatalf("primary headroom = %d, %v", pct, ok)
	}
	sample("Gemini 4", 4)
	p = newPool()
	sample("Gemini 4", 3)
	events := drain(t, dir)
	if len(events) != 1 || events[0].Class != usage.LowWeekly || events[0].State != "warning" || events[0].Sample == nil || *events[0].Sample.Weekly.RemainingPercent != 5 {
		t.Fatalf("expected one low transition across restart, got %+v", events)
	}
	sample("Gemini 3", 100)
	sample("Gemini 3", 100)
	if _, ok := p.SeatHeadroom(BackendAgy, id); ok {
		t.Fatal("old or unrelated headroom retained after mismatch")
	}
	events = drain(t, dir)
	if len(events) != 1 || events[0].Class != usage.GroupMismatch || events[0].Sample.SampledGroup != "gemini-3" || events[0].Sample.Weekly.RemainingPercent != nil {
		t.Fatalf("unexpected mismatch events %+v", events)
	}
	sample("Gemini 4", 10)
	sample("Gemini 4", 60)
	sample("Gemini 4", 9)
	events = drain(t, dir)
	if len(events) != 3 || events[0].State != "recovered" || events[1].State != "recovered" || events[2].Class != usage.LowWeekly || events[2].State != "warning" {
		t.Fatalf("missing recovery or second low transition %+v", events)
	}

	// Partial sample (missing weekly) must clear primary headroom and must not emit recovery for low_weekly.
	response.Store(`{"groups":[{"displayName":"Gemini 4","buckets":[{"window":"5h","remainingFraction":1}]}]}`)
	p.SyncSeatHeadroom(t.Context(), nil)
	if _, ok := p.SeatHeadroom(BackendAgy, id); ok {
		t.Fatal("partial Gemini 4 sample must not populate primary headroom")
	}
	if got := drain(t, dir); len(got) != 0 {
		t.Fatalf("partial sample must not emit recovery events, got %+v", got)
	}

	// True full (100/100) restores headroom to 100 and emits recovery.
	response.Store(`{"groups":[{"displayName":"Gemini 4","buckets":[{"window":"5h","remainingFraction":1},{"window":"weekly","remainingFraction":1}]}]}`)
	p.SyncSeatHeadroom(t.Context(), nil)
	if pct, ok := p.SeatHeadroom(BackendAgy, id); !ok || pct != 100 {
		t.Fatalf("true full primary headroom = %d, %v; want 100, true", pct, ok)
	}
	events = drain(t, dir)
	if len(events) != 1 || events[0].Class != usage.LowWeekly || events[0].State != "recovered" {
		t.Fatalf("expected low_weekly recovery on true full, got %+v", events)
	}
}
