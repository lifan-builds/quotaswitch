// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestOrcaOAuthExhaustedNeverUsesCredits(t *testing.T) {
	store := codex.NewStore(t.TempDir(), t.TempDir())
	key, ws := "fixture", "ws"
	exp := time.Now().Add(24 * time.Hour)
	if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{
		{ID: "org", SubscriptionExpiresAt: &exp, Name: "org", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Key: &key}},
		{ID: "seat", Name: "seat", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccountID: &ws, AccessToken: makeGatewayTestJWT(t, time.Now().Add(time.Hour))}},
	}}); err != nil {
		t.Fatal(err)
	}
	seedTestGrants(t, store, time.Now())
	var paid, oauth atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("ChatGPT-Account-Id") == ws {
			oauth.Add(1)
		} else {
			paid.Add(1)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer up.Close()
	p := NewPool(store, nil, nil, nil)
	s := NewServer(p, "", "")
	s.CodexResponsesURL = up.URL
	s.OpenAIBaseURL = up.URL
	for _, tc := range []struct {
		path, auth, tier string
		want             int
	}{
		{"/quotaswitch/codex-oauth/responses", "", "primary", 429},
		{"/quotaswitch/codex-oauth/v1/responses", "credits_first", "background", 429},
		{"/quotaswitch/codex-oauth/v1/chat/completions", "api_key", "background", 429},
		{"/v1/responses", "oauth", "background", 429},
		{"/quotaswitch/codex-oauth/v1/embeddings", "", "primary", 400},
		{"/v1/embeddings", "oauth", "primary", 400},
	} {
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"test"}],"previous_response_id":"prev"}`))
		req.Header.Set(HeaderAuth, tc.auth)
		req.Header.Set(HeaderTier, tc.tier)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != tc.want || (tc.want == 429 && !strings.Contains(w.Body.String(), "quota_exhausted")) {
			t.Errorf("%s: status %d, expected %d and pool error", tc.path, w.Code, tc.want)
		}
		p.UpdateSeatHeadroom(BackendCodex, "seat", 0)
	}
	if paid.Load() != 0 || oauth.Load() != 1 {
		t.Fatalf("paid calls %d, OAuth calls %d", paid.Load(), oauth.Load())
	}
	if c, err := p.CodexCandidatesForTier("", "auto", TierBackground); err != nil || len(c) == 0 || c[0].ID != "org" {
		t.Fatal("unrelated background router changed")
	}
}
