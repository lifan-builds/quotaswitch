// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func makeSeatJWT(t *testing.T, email, sub, ws, plan string, exp time.Time) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"email": email,
		"sub":   sub,
		"exp":   exp.Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": ws,
			"chatgpt_plan_type":  plan,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func TestPoolExcludesPersistedInvalidAndRestoresAfterVerifiedRecovery(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))

	wsInv := "ws-inv"
	wsExhausted := "ws-exh"
	wsValid := "ws-ok"

	expiredInv := makeSeatJWT(t, "inv@example.com", "sub-inv", wsInv, "team", now.Add(-time.Hour))
	freshInv := makeSeatJWT(t, "inv@example.com", "sub-inv", wsInv, "team", now.Add(2*time.Hour))
	okExh := makeSeatJWT(t, "exh@example.com", "sub-exh", wsExhausted, "team", now.Add(2*time.Hour))
	okValid := makeSeatJWT(t, "ok@example.com", "sub-ok", wsValid, "team", now.Add(2*time.Hour))

	invAcct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: expiredInv, AccessToken: expiredInv, RefreshToken: "inv-ref-old", AccountID: &wsInv,
	}, "InvalidSeat", false, now)
	if err != nil {
		t.Fatal(err)
	}
	exhAcct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: okExh, AccessToken: okExh, RefreshToken: "exh-ref", AccountID: &wsExhausted,
	}, "ExhaustedSeat", false, now)
	if err != nil {
		t.Fatal(err)
	}
	validAcct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: okValid, AccessToken: okValid, RefreshToken: "ok-ref", AccountID: &wsValid,
	}, "HealthySeat", true, now)
	if err != nil {
		t.Fatal(err)
	}

	var invValid atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"refresh_token_reused","message":"revoked"}}`)
		case "/usage":
			switch r.Header.Get("chatgpt-account-id") {
			case wsInv:
				if !invValid.Load() {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":10,"limit_window_seconds":604800}}}`)
			case wsExhausted:
				fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
			default:
				fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":15,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = srv.URL + "/usage"
	usageClient.OAuth.Issuer = srv.URL
	usageClient.Now = func() time.Time { return now }

	// Run usage checks to persist statuses: invAcct -> invalid, exhAcct -> quota_exhausted, validAcct -> valid.
	if _, err := usageClient.FetchUsage(t.Context(), store, *invAcct, false); err == nil {
		t.Fatal("expected revoked seat fetch to fail")
	}
	if _, err := usageClient.FetchUsage(t.Context(), store, *exhAcct, false); err != nil {
		t.Fatalf("exhausted seat fetch failed: %v", err)
	}
	if _, err := usageClient.FetchUsage(t.Context(), store, *validAcct, false); err != nil {
		t.Fatalf("healthy seat fetch failed: %v", err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.ByID(invAcct.ID).IsAuthInvalid() {
		t.Fatal("revoked seat not persistently marked invalid")
	}
	if loaded.ByID(exhAcct.ID).AuthStatus != codex.AuthStatusQuotaExhausted || loaded.ByID(exhAcct.ID).IsAuthInvalid() {
		t.Fatalf("exhausted seat misclassified: %q", loaded.ByID(exhAcct.ID).AuthStatus)
	}

	// Pool without even running EnableHealth must exclude the persisted invalid seat.
	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	cands, err := pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cands {
		if c.ID == invAcct.ID {
			t.Fatal("persisted invalid OAuth seat was returned as a routing candidate")
		}
	}

	// Re-login with verified matching identity + fresh provider check restores eligibility.
	invValid.Store(true)
	if _, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: freshInv, AccessToken: freshInv, RefreshToken: "inv-ref-new", AccountID: &wsInv,
	}, "InvalidSeat", false, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	reloaded, _ := store.Load()
	if _, err := usageClient.FetchUsage(t.Context(), store, *reloaded.ByID(invAcct.ID), false); err != nil {
		t.Fatalf("post-recovery usage check failed: %v", err)
	}
	cands, err = pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cands {
		if c.ID == invAcct.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("recovered OAuth seat was not restored to routing eligibility")
	}
}

func TestPoolKeepsInvalidSeatIneligibleWithoutVerifiedProviderCheck(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 20, 0, 0, time.UTC)
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))

	ws := "ws-inv-gate"
	expiredTok := makeSeatJWT(t, "gate@example.com", "sub-gate", ws, "team", now.Add(-time.Hour))
	freshTok := makeSeatJWT(t, "gate@example.com", "sub-gate", ws, "team", now.Add(2*time.Hour))

	acct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: expiredTok, AccessToken: expiredTok, RefreshToken: "ref-old", AccountID: &ws,
	}, "GateSeat", true, now)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var usageOK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token":      freshTok,
				"access_token":  freshTok,
				"refresh_token": "ref-new",
			})
		case "/usage":
			if !usageOK.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":12,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := codex.DefaultOAuthConfig()
	cfg.Issuer = srv.URL

	// 1. Initial failed refresh marks seat invalid (Failures=1).
	if _, err := store.RefreshAccount(t.Context(), codex.RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
	}); err == nil {
		t.Fatal("expected initial 400 refresh failure")
	}

	// 2. An unverified refresh (Verify == nil) rotates the token on disk, but
	// MUST NOT clear invalid or make the seat eligible in the gateway pool.
	refreshed, err := store.RefreshAccount(t.Context(), codex.RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("unverified refresh failed: %v", err)
	}
	if !refreshed.IsAuthInvalid() {
		t.Fatalf("expected invalid status to remain set before provider check, got %q", refreshed.AuthStatus)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now.Add(time.Minute) }
	pool.CodexOAuth = cfg

	cands, err := pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err == nil && len(cands) != 0 {
		t.Fatalf("unverified refreshed invalid seat became eligible in pool: %+v", cands)
	}
	cand := buildCodexCandidate(refreshed, true)
	if err := pool.EnsureCodexToken(t.Context(), &cand, false); err == nil {
		t.Fatal("EnsureCodexToken allowed unverified invalid seat")
	}

	// 3. Only after a fresh provider /usage check succeeds does eligibility return.
	usageOK.Store(true)
	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = srv.URL + "/usage"
	usageClient.OAuth = cfg
	usageClient.Now = pool.Now
	if _, err := usageClient.FetchUsage(t.Context(), store, refreshed, true); err != nil {
		t.Fatalf("verified provider usage check failed: %v", err)
	}
	cands, err = pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err != nil || len(cands) != 1 || cands[0].ID != acct.ID {
		t.Fatalf("seat did not regain eligibility after verified provider check: cands=%+v err=%v", cands, err)
	}
}

func TestPoolKeepsInvalidSeatExcludedWhenVerifyFailsTransiently(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 35, 0, 0, time.UTC)
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))

	ws := "ws-verify-503"
	expiredTok := makeSeatJWT(t, "v503@example.com", "sub-v503", ws, "team", now.Add(-time.Hour))
	freshTok := makeSeatJWT(t, "v503@example.com", "sub-v503", ws, "team", now.Add(2*time.Hour))

	acct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: expiredTok, AccessToken: expiredTok, RefreshToken: "ref-v1", AccountID: &ws,
	}, "SeatVerify503", true, now)
	if err != nil {
		t.Fatal(err)
	}

	var oauthCalls atomic.Int32
	var usageOK atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			if oauthCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token":      freshTok,
				"access_token":  freshTok,
				"refresh_token": "ref-v2",
			})
		case "/usage":
			if !usageOK.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":15,"limit_window_seconds":18000},"secondary_window":{"used_percent":25,"limit_window_seconds":604800}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := codex.DefaultOAuthConfig()
	cfg.Issuer = srv.URL

	// 1. Initial 400 marks seat invalid (Failures=1).
	if _, err := store.RefreshAccount(t.Context(), codex.RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
	}); err == nil {
		t.Fatal("expected initial refresh failure")
	}

	// 2. RetryRejected refresh rotates token, but Verify fails with transient 503.
	// The rotated refresh token must be preserved, AND the seat MUST remain durably
	// invalid (bound to ref-v2) and excluded from gateway eligibility.
	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = srv.URL + "/usage"
	usageClient.OAuth = cfg
	usageClient.Now = func() time.Time { return now.Add(time.Minute) }

	_, err = store.RefreshAccount(t.Context(), codex.RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(time.Minute),
		Verify: func(vctx context.Context, candidate codex.StoredAccount) error {
			_, vErr := usageClient.FetchUsage(vctx, nil, candidate, true)
			return vErr
		},
	})
	if err == nil {
		t.Fatal("expected transient Verify error")
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	persisted := loaded.ByID(acct.ID)
	if persisted.AuthData.RefreshToken != "ref-v2" {
		t.Fatalf("rotated refresh token not preserved: %q", persisted.AuthData.RefreshToken)
	}
	if persisted.AuthStatus != codex.AuthStatusInvalid || !persisted.IsAuthInvalid() {
		t.Fatalf("transient Verify failure downgraded invalid seat: status=%q isInvalid=%v", persisted.AuthStatus, persisted.IsAuthInvalid())
	}

	// Fresh Pool (no in-memory health state) must still exclude this seat.
	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now.Add(2 * time.Minute) }
	pool.CodexOAuth = cfg
	cands, err := pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err == nil && len(cands) != 0 {
		t.Fatalf("invalid seat became routable after transient Verify failure: %+v", cands)
	}
	cand := buildCodexCandidate(*persisted, true)
	if err := pool.EnsureCodexToken(t.Context(), &cand, false); err == nil {
		t.Fatal("EnsureCodexToken accepted invalid seat after transient Verify failure")
	}

	// 3. Only after a fresh provider 200 /usage check succeeds is eligibility restored.
	usageOK.Store(true)
	usageClient.Now = pool.Now
	if _, err := usageClient.FetchUsage(t.Context(), store, *persisted, true); err != nil {
		t.Fatalf("verified provider usage check failed: %v", err)
	}
	cands, err = pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err != nil || len(cands) != 1 || cands[0].ID != acct.ID {
		t.Fatalf("seat did not regain eligibility after verified provider 200: cands=%+v err=%v", cands, err)
	}
}

func TestFetchUsageTransientErrorPreservesInvalidStatusAndPoolExclusion(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 40, 0, 0, time.UTC)
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))

	ws := "ws-fetch-503"
	expiredTok := makeSeatJWT(t, "f503@example.com", "sub-f503", ws, "team", now.Add(-time.Hour))
	freshTok := makeSeatJWT(t, "f503@example.com", "sub-f503", ws, "team", now.Add(2*time.Hour))

	acct, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: expiredTok, AccessToken: expiredTok, RefreshToken: "ref-f1", AccountID: &ws,
	}, "SeatFetch503", true, now)
	if err != nil {
		t.Fatal(err)
	}

	var oauthCalls atomic.Int32
	var usageMode atomic.Int32 // 0 = 503, 1 = 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			if oauthCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token":      freshTok,
				"access_token":  freshTok,
				"refresh_token": "ref-f2",
			})
		case "/usage":
			if usageMode.Load() == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := codex.DefaultOAuthConfig()
	cfg.Issuer = srv.URL

	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = srv.URL + "/usage"
	usageClient.OAuth = cfg
	usageClient.Now = func() time.Time { return now.Add(time.Minute) }

	// 1. Initial 400 marks seat invalid, then RetryRejected refresh rotates to freshTok/ref-f2
	// while Verify fails with HTTP 503, leaving seat invalid with a still-usable access token.
	if _, err := store.RefreshAccount(t.Context(), codex.RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
	}); err == nil {
		t.Fatal("expected initial 400 refresh failure")
	}
	if _, err := store.RefreshAccount(t.Context(), codex.RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(time.Minute),
		Verify: func(vctx context.Context, candidate codex.StoredAccount) error {
			_, vErr := usageClient.FetchUsage(vctx, nil, candidate, true)
			return vErr
		},
	}); err == nil {
		t.Fatal("expected transient 503 during Verify")
	}

	// 2. Next health/sample FetchUsage (with store wired!) hits HTTP 503 using freshTok.
	// FetchUsage calls UpdateAuthStatus; it MUST NOT downgrade AuthStatusInvalid to transient.
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	persisted := loaded.ByID(acct.ID)
	if persisted.AuthData.RefreshToken != "ref-f2" || !persisted.IsAuthInvalid() {
		t.Fatalf("unexpected state before subsequent FetchUsage: ref=%q status=%q", persisted.AuthData.RefreshToken, persisted.AuthStatus)
	}
	usageClient.Now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := usageClient.FetchUsage(t.Context(), store, *persisted, true); err == nil {
		t.Fatal("expected HTTP 503 from subsequent FetchUsage")
	}
	if _, err := usageClient.FetchUsage(t.Context(), store, *persisted, false); err == nil {
		t.Fatal("expected HTTP 503 from subsequent FetchUsage (skipRefresh=false)")
	}

	after503, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	got := after503.ByID(acct.ID)
	if got.AuthStatus != codex.AuthStatusInvalid || !got.IsAuthInvalid() {
		t.Fatalf("subsequent 503 FetchUsage downgraded invalid seat: status=%q isInvalid=%v", got.AuthStatus, got.IsAuthInvalid())
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now.Add(3 * time.Minute) }
	pool.CodexOAuth = cfg
	cands, err := pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err == nil && len(cands) != 0 {
		t.Fatalf("invalid seat became routable after subsequent 503 FetchUsage: %+v", cands)
	}
	cand := buildCodexCandidate(*got, true)
	if err := pool.EnsureCodexToken(t.Context(), &cand, false); err == nil {
		t.Fatal("EnsureCodexToken accepted invalid seat after subsequent 503 FetchUsage")
	}

	// 3. Only a fresh successful provider 200 clears AuthStatusInvalid and restores routing.
	usageMode.Store(1)
	usageClient.Now = pool.Now
	if _, err := usageClient.FetchUsage(t.Context(), store, *got, true); err != nil {
		t.Fatalf("fresh provider 200 FetchUsage failed: %v", err)
	}
	cands, err = pool.CodexCandidatesForRequest("", "oauth", TierPrimary, "")
	if err != nil || len(cands) != 1 || cands[0].ID != acct.ID {
		t.Fatalf("seat did not recover after fresh provider 200: cands=%+v err=%v", cands, err)
	}
}
