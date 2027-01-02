// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestAuthEvidenceBodyBounds(t *testing.T) {
	const doc = `{"request_id":"body-A","error_code":"account_deactivated","message":"private"}`
	exact := doc + strings.Repeat(" ", 1<<20-len(doc))
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{{"complete", 401, exact}, {"oversize", 403, exact + " "}, {"short", 401, doc}} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Request-ID", "header-A")
				if tc.name == "short" {
					w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+1))
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer up.Close()
			want := AuthEvidence{Status: tc.status, RequestID: "header-A"}
			if tc.name == "complete" {
				want.BodyRequestID, want.Code = "body-A", AccountDeactivated
			}
			client := UsageClient{UsageURL: up.URL, HTTPClient: up.Client()}
			_, _, err := client.requestUsage(t.Context(), nil, StoredAccount{AuthData: AuthData{AccessToken: "fake-access"}}, time.Now())
			var failure *usageFailure
			if !errors.As(err, &failure) || failure.evidence != want || strings.Contains(err.Error(), "private") {
				t.Error("unexpected usage evidence", failure)
			}
			_, refreshErr := RefreshTokens(t.Context(), OAuthConfig{Issuer: up.URL, HTTPClient: up.Client()}, "fake-refresh")
			_, exchangeErr := exchangeAuthorizationCode(t.Context(), up.Client(), up.URL, "client", "redirect", "verifier", "authcode")
			for label, err := range map[string]error{"refresh": refreshErr, "exchange": exchangeErr} {
				var rejected *RefreshError
				if !errors.As(err, &rejected) || !errors.Is(err, ErrRefreshRejected) || rejected.Evidence == nil || *rejected.Evidence != want || strings.Contains(err.Error(), "private") {
					t.Error(label, "unexpected OAuth evidence", err)
				}
			}
		})
	}
}

func TestAuthEvidenceReadError(t *testing.T) {
	for _, cause := range []error{context.Canceled, io.ErrUnexpectedEOF} {
		reader := io.MultiReader(strings.NewReader(`{"error":"account_deactivated"}`), iotest.ErrReader(cause))
		body, err := readProviderResponse(&http.Response{StatusCode: 401, Body: io.NopCloser(reader)})
		if body != nil || errors.Is(err, context.Canceled) != (cause == context.Canceled) {
			t.Errorf("read error %v returned %d bytes, err=%v", cause, len(body), err)
		}
	}
}

func TestAuthEvidenceBeforeRemoval(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		status                int
		body, code, requestID string
	}{
		{"deactivated", 401, `{"error":{"code":"account_deactivated","request_id":"Deact-42"}}`, "account_deactivated", "Deact-42"},
		{"ambiguous", 403, `{"error":"invalid_token","request_id":"Err-43","message":"account_deactivated"}`, "invalid_token", "Err-43"},
		{"missing", 0, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir(), t.TempDir())
			seat := StoredAccount{ID: "seat", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccessToken: "access", RefreshToken: "refresh"}}
			other := StoredAccount{ID: "other", AuthMode: AuthModeChatGPT}
			data := &AccountsStore{Accounts: []StoredAccount{seat, other}, ActiveAccountID: &other.ID}
			if err := store.Save(data); err != nil {
				t.Fatal(err)
			}
			if tc.status != 0 {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" {
						t.Error("unexpected token refresh")
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()
				c := NewUsageClient()
				c.UsageURL = srv.URL
				c.OAuth.Issuer = srv.URL
				if _, err := c.FetchUsage(t.Context(), store, seat, true); err == nil {
					t.Fatal("expected rejection")
				}
			}
			before, err := store.Load()
			if err != nil || len(before.Accounts) != 2 || before.Accounts[0].IsAuthInvalid() != (tc.code == "account_deactivated") {
				t.Fatal("wrong roster or auth state", err)
			}
			// Make the event lock unavailable. The roster must not be rewritten.
			lock := store.authEventsPath() + ".lock"
			if err := os.Remove(lock); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}
			next := &AccountsStore{Accounts: []StoredAccount{other}, ActiveAccountID: &other.ID}
			if err := store.Save(next); err == nil || !strings.Contains(err.Error(), "removal evidence") {
				t.Fatalf("save error %v", err)
			}
			if unchanged, err := store.Load(); err != nil || len(unchanged.Accounts) != 2 {
				t.Fatal("removed before logging", err)
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if err := store.Save(next); err != nil {
				t.Fatal(err)
			}
			log, err := os.ReadFile(store.authEventsPath())
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(log), []byte("\n"))
			var event AuthEvent
			if err := json.Unmarshal(lines[len(lines)-1], &event); err != nil || event.Source != "before_remove" || event.AccountID != "seat" || event.Code != tc.code || event.RequestID != tc.requestID || event.Status != tc.status {
				t.Fatal(string(log), err)
			}
			if after, err := store.Load(); err != nil || len(after.Accounts) != 1 || after.Accounts[0].ID != "other" {
				t.Fatal("wrong account removed", err)
			}
		})
	}
}

func TestAuthEvidenceAcrossLiveSync(t *testing.T) {
	store := NewStore(t.TempDir(), t.TempDir())
	now := time.Now().UTC()
	tokens := func(id string) TokenData {
		token := makeTestIDToken(t, id+"@example.com", "sub-"+id, id, "team", now.Add(time.Hour))
		return TokenData{IDToken: token, AccessToken: token, RefreshToken: "fake-ref-" + id, AccountID: &id}
	}
	first, _, err := store.UpsertTokens(tokens("first"), "first", true, now)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	second := tokens("second")
	raw, err := json.Marshal(AuthDotJson{Tokens: &second, LastRefresh: &now})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.LiveAuthPath(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	login, err := store.SyncLiveAuthToPool(now)
	if err != nil || login.Action != LiveSyncIngestedNew {
		t.Fatal("failed external login ingest", err)
	}
	if err := store.Save(stale); err == nil {
		t.Fatal("stale roster overwrote new login")
	}
	want := AuthEvidence{Status: 401, RequestID: "Header.A", BodyRequestID: "Body.B", Code: AccountDeactivated}
	if err := store.RecordAuthEvent(AuthEvent{AccountID: login.AccountID, Source: "usage", At: now.Add(time.Second), AuthEvidence: want}); err != nil {
		t.Fatal(err)
	}
	rotated, err := store.RotateLiveAuthToAccount(sha256Hex(raw), *first, now.Add(time.Minute))
	if err != nil || rotated.Action != LiveSyncAutoRotated {
		t.Fatal("failed rotation", err)
	}
	data, err := store.Load()
	if err != nil || len(data.Accounts) != 2 || data.ActiveAccountID == nil || *data.ActiveAccountID != first.ID {
		t.Fatal("rotation changed roster", err)
	}
	data.Accounts = []StoredAccount{*data.ByID(first.ID)}
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	sync, err := store.SyncLiveAuthToPool(now.Add(2 * time.Minute))
	if err != nil || sync.Reason != "own_write" {
		t.Fatal("rotation loop suppression failed", err)
	}
	log, err := os.ReadFile(store.authEventsPath())
	lines := bytes.Split(bytes.TrimSpace(log), []byte("\n"))
	var event AuthEvent
	if err != nil || len(lines) != 2 || json.Unmarshal(lines[1], &event) != nil || event.Source != "before_remove" || event.AccountID != login.AccountID || event.AuthEvidence != want {
		t.Fatal("incorrect removal evidence after rotation", err)
	}
}

func TestRefreshEvidence(t *testing.T) {
	store := NewStore(t.TempDir(), t.TempDir())
	acct := StoredAccount{ID: "seat", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccessToken: "access-secret", RefreshToken: "refresh-secret"}}
	if err := store.Save(&AccountsStore{Accounts: []StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "req-H")
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"code":"account_deactivated","message":"secret description"},"request_id":"req-B"}`)
	}))
	defer srv.Close()
	cfg := DefaultOAuthConfig()
	cfg.Issuer = srv.URL
	_, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{AccountID: acct.ID, OAuth: cfg, Force: true, Now: time.Now()})
	if !errors.Is(err, ErrRefreshRejected) || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
	events, err := store.LatestAuthEvents()
	e := events[acct.ID]
	if err != nil || e.Source != "refresh" || e.RequestID != "req-H" || e.BodyRequestID != "req-B" || e.Diagnosis() != "account_deactivated" {
		t.Fatal(err, e)
	}
	for _, path := range []string{store.AuthStatusPath(), store.authEventsPath()} {
		if raw, err := os.ReadFile(path); err != nil || bytes.Contains(raw, []byte("secret")) {
			t.Fatalf("evidence missing or unsafe %s", path)
		}
	}
}

func TestProbeRespectsGate(t *testing.T) {
	t.Setenv("QUOTASWITCH_CODEX_OAUTH_DISABLED", "1")
	c := NewUsageClient()
	c.UsageURL = "://must-not-request"
	_, err := c.ProbeAuth(t.Context(), NewStore(t.TempDir(), t.TempDir()), StoredAccount{AuthMode: AuthModeChatGPT, AuthData: AuthData{AccessToken: "unused"}})
	if !errors.Is(err, ErrCodexOAuthDisabled) {
		t.Fatal(err)
	}
}
