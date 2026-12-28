// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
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
