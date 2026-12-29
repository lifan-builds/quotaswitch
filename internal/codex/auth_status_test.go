// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestAuthStatusForErrorAndUsageClassification(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		err       error
		wantState string
		wantSub   string
		wantRetry bool
	}{
		{
			name:      "flat invalid_grant",
			err:       &RefreshError{Code: "invalid_grant", Status: 400, Cause: ErrRefreshRejected},
			wantState: AuthStatusInvalid,
			wantSub:   "invalid_grant",
		},
		{
			name:      "nested refresh_token_reused",
			err:       &RefreshError{Code: "refresh_token_reused", Status: 401, Cause: ErrRefreshRejected},
			wantState: AuthStatusInvalid,
			wantSub:   "refresh_token_reused",
		},
		{
			name:      "429 with Retry-After",
			err:       &RefreshError{Code: "rate_limit", Status: 429, RetryAfter: 90 * time.Second, Cause: ErrRefreshUnavailable},
			wantState: AuthStatusTransient,
			wantSub:   "HTTP 429",
			wantRetry: true,
		},
		{
			name:      "503 server error",
			err:       &RefreshError{Status: 503, Cause: ErrRefreshUnavailable},
			wantState: AuthStatusTransient,
			wantSub:   "HTTP 503",
			wantRetry: true,
		},
		{
			name:      "network error wrapped in usage.ErrRefresh stays transient",
			err:       fmt.Errorf("%w: %w", usage.ErrRefresh, &net.DNSError{Err: "no such host", IsTemporary: true}),
			wantState: AuthStatusTransient,
			wantSub:   "network/timeout",
			wantRetry: true,
		},
		{
			name:      "usage 429 HTTPError with Retry-After",
			err:       &usage.HTTPError{Status: http.StatusTooManyRequests, RetryAfter: 45 * time.Second},
			wantState: AuthStatusTransient,
			wantSub:   "HTTP 429",
			wantRetry: true,
		},
		{
			name:      "identity mismatch",
			err:       ErrIdentityMismatch,
			wantState: AuthStatusInvalid,
			wantSub:   "identity mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, reason, retryAt := AuthStatusForErrorAt(tc.err, now)
			if status != tc.wantState {
				t.Fatalf("status = %q, want %q (reason=%q)", status, tc.wantState, reason)
			}
			if !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantSub)
			}
			if tc.wantRetry && (retryAt == nil || !retryAt.After(now)) {
				t.Fatalf("retryAt = %v, want future timestamp after %v", retryAt, now)
			}
			if !tc.wantRetry && retryAt != nil {
				t.Fatalf("retryAt = %v, want nil", retryAt)
			}
		})
	}

	// Exhausted healthy seat (0% quota) must be quota_exhausted, never invalid.
	exhausted := QuotaSnapshot{
		Plan:     "team",
		FiveHour: &Window{RemainingPercent: 0, UsedPercent: 100},
		Weekly:   &Window{RemainingPercent: 40, UsedPercent: 60},
	}
	if st, reason := AuthStatusForUsage(exhausted); st != AuthStatusQuotaExhausted || !strings.Contains(reason, "OAuth healthy") {
		t.Fatalf("exhausted healthy seat classified as (%q, %q), want quota_exhausted", st, reason)
	}
	healthy := QuotaSnapshot{
		Plan:     "team",
		FiveHour: &Window{RemainingPercent: 80, UsedPercent: 20},
		Weekly:   &Window{RemainingPercent: 90, UsedPercent: 10},
	}
	if st, _ := AuthStatusForUsage(healthy); st != AuthStatusValid {
		t.Fatalf("healthy seat classified as %q, want valid", st)
	}
}

func TestRefreshAccountConcurrentSingleFlightInProcess(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	ws := "ws-sf"
	expiredID := makeTestIDToken(t, "sf@example.com", "sub-sf", ws, "team", now.Add(-time.Hour))
	freshID := makeTestIDToken(t, "sf@example.com", "sub-sf", ws, "team", now.Add(2*time.Hour))

	acct, _, err := store.UpsertTokens(TokenData{
		IDToken:      expiredID,
		AccessToken:  expiredID,
		RefreshToken: "single-use-sf-1",
		AccountID:    &ws,
	}, "SFSeat", false, now)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) != 1 || r.FormValue("refresh_token") != "single-use-sf-1" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":"refresh_token_reused","message":"already used"}}`)
			return
		}
		time.Sleep(40 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"id_token":      freshID,
			"access_token":  freshID,
			"refresh_token": "single-use-sf-2",
		})
	}))
	defer oauthSrv.Close()

	cfg := DefaultOAuthConfig()
	cfg.Issuer = oauthSrv.URL

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, rErr := store.RefreshAccount(t.Context(), RefreshAccountOptions{
				AccountID:       acct.ID,
				ExpectedSeat:    acct,
				OAuth:           cfg,
				Now:             now,
				PreviousAccess:  expiredID,
				PreviousRefresh: "single-use-sf-1",
			})
			if rErr != nil {
				errs <- rErr
				return
			}
			if got.AuthData.RefreshToken != "single-use-sf-2" {
				errs <- fmt.Errorf("got refresh token %q, want single-use-sf-2", got.AuthData.RefreshToken)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent refresh made %d HTTP calls, want 1", got)
	}
}

func TestRefreshAccountRevokedStopsRetryLoopAndExternalTokenClearsInvalid(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{
			name:     "oauth2_invalid_grant",
			status:   http.StatusBadRequest,
			body:     `{"error":"invalid_grant","error_description":"refresh token revoked"}`,
			wantCode: "invalid_grant",
		},
		{
			name:     "openai_nested_refresh_token_reused",
			status:   http.StatusUnauthorized,
			body:     `{"error":{"code":"refresh_token_reused","message":"Your refresh token has already been used."}}`,
			wantCode: "refresh_token_reused",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
			now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
			ws := "ws-revoked"
			expiredID := makeTestIDToken(t, "rev@example.com", "sub-rev", ws, "team", now.Add(-time.Hour))

			acct, _, err := store.UpsertTokens(TokenData{
				IDToken:      expiredID,
				AccessToken:  expiredID,
				RefreshToken: "revoked-grant",
				AccountID:    &ws,
			}, "RevokedSeat", false, now)
			if err != nil {
				t.Fatal(err)
			}

			var calls atomic.Int32
			oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer oauthSrv.Close()

			cfg := DefaultOAuthConfig()
			cfg.Issuer = oauthSrv.URL

			// First attempt hits provider and persists invalid status.
			_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
				AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: now,
			})
			if !errors.Is(err, ErrRefreshRejected) {
				t.Fatalf("first error = %v, want ErrRefreshRejected", err)
			}
			// Subsequent attempts (even with RetryRejected) must NOT hammer provider.
			for range 3 {
				_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
					AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(5 * time.Minute),
				})
				if !errors.Is(err, ErrRefreshRejected) {
					t.Fatalf("repeat error = %v, want ErrRefreshRejected", err)
				}
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("revoked token caused %d HTTP calls, want 1", got)
			}

			loaded, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			stored := loaded.ByID(acct.ID)
			if stored.AuthStatus != AuthStatusInvalid || stored.AuthStatusCode != tc.wantCode || !strings.Contains(stored.AuthStatusReason, tc.wantCode) {
				t.Fatalf("persisted status = (%q, code=%q, reason=%q)", stored.AuthStatus, stored.AuthStatusCode, stored.AuthStatusReason)
			}

			// Simulate external relogin (e.g. relogin.py) writing a new refresh token
			// directly without clearing auth_status: stale invalid hash must auto-clear.
			stored.AuthData.RefreshToken = "brand-new-relogin-refresh"
			if err := store.Save(loaded); err != nil {
				t.Fatal(err)
			}
			reloaded, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.ByID(acct.ID).IsAuthInvalid() {
				t.Fatal("stale AuthStatusInvalid stayed active after external refresh token replacement")
			}
		})
	}
}

func TestRefreshAccount429And5xxCooldownBackoffAndRecovery(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	ws := "ws-rl"
	expiredID := makeTestIDToken(t, "rl@example.com", "sub-rl", ws, "team", now.Add(-time.Hour))
	freshID := makeTestIDToken(t, "rl@example.com", "sub-rl", ws, "team", now.Add(2*time.Hour))

	acct, _, err := store.UpsertTokens(TokenData{
		IDToken:      expiredID,
		AccessToken:  expiredID,
		RefreshToken: "rl-refresh-1",
		AccountID:    &ws,
	}, "RLSeat", false, now)
	if err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32 // 0 = 429 Retry-After: 60, 1 = 503, 2 = 200 ok
	var calls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case 0:
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate_limit_exceeded"}`)
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token":      freshID,
				"access_token":  freshID,
				"refresh_token": "rl-refresh-2",
			})
		}
	}))
	defer oauthSrv.Close()

	cfg := DefaultOAuthConfig()
	cfg.Issuer = oauthSrv.URL

	// 1. Hit 429 with Retry-After: 60s.
	_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: now,
	})
	if !errors.Is(err, ErrRefreshUnavailable) {
		t.Fatalf("429 err = %v, want ErrRefreshUnavailable", err)
	}
	// Concurrent/immediate retry 10s later must be blocked by cooldown (0 new HTTP calls).
	_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: now.Add(10 * time.Second),
	})
	if !errors.Is(err, ErrRefreshUnavailable) {
		t.Fatalf("cooldown err = %v, want ErrRefreshUnavailable", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls during 429 cooldown = %d, want 1", calls.Load())
	}

	// Verify persisted state is transient with retry_at = now + 60s.
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	stored := loaded.ByID(acct.ID)
	if stored.AuthStatus != AuthStatusTransient || stored.AuthStatusRetryAt == nil || !stored.AuthStatusRetryAt.Equal(now.Add(60*time.Second)) {
		t.Fatalf("429 persisted status = %q retryAt=%v, want transient @ %v", stored.AuthStatus, stored.AuthStatusRetryAt, now.Add(60*time.Second))
	}

	// 2. After 61s, provider returns 503 -> exponential backoff (2nd failure = 30s).
	mode.Store(1)
	t2 := now.Add(61 * time.Second)
	_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: t2,
	})
	if !errors.Is(err, ErrRefreshUnavailable) || calls.Load() != 2 {
		t.Fatalf("503 err=%v calls=%d", err, calls.Load())
	}
	// Retry 10s later blocked by 503 backoff.
	_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: t2.Add(10 * time.Second),
	})
	if !errors.Is(err, ErrRefreshUnavailable) || calls.Load() != 2 {
		t.Fatalf("503 backoff failed: err=%v calls=%d", err, calls.Load())
	}

	// 3. After backoff elapses, provider succeeds -> verified recovery restores valid status.
	mode.Store(2)
	t3 := t2.Add(time.Minute)
	recovered, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: t3,
		Verify: func(_ context.Context, cand StoredAccount) error {
			if cand.AuthData.AccessToken != freshID {
				return errors.New("verify saw stale token")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("recovery failed: %v", err)
	}
	if recovered.AuthStatus != AuthStatusValid || recovered.AuthStatusRetryAt != nil || recovered.AuthStatusFailures != 0 {
		t.Fatalf("recovered status = (%q, retryAt=%v, failures=%d)", recovered.AuthStatus, recovered.AuthStatusRetryAt, recovered.AuthStatusFailures)
	}
}

func TestRefreshAccountVerifiedRecoveryRejectsIdentityMismatchAndPostRefresh401(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)

	t.Run("account_mismatch_rejected", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
		ws := "ws-orig"
		origID := makeTestIDToken(t, "alice@example.com", "sub-alice", ws, "team", now.Add(-time.Hour))
		wrongAccountID := makeTestIDToken(t, "bob@example.com", "sub-bob", ws, "team", now.Add(2*time.Hour))

		acct, _, err := store.UpsertTokens(TokenData{
			IDToken: origID, AccessToken: origID, RefreshToken: "alice-ref", AccountID: &ws,
		}, "Alice", false, now)
		if err != nil {
			t.Fatal(err)
		}
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token": wrongAccountID, "access_token": wrongAccountID, "refresh_token": "bob-ref",
			})
		}))
		defer oauthSrv.Close()

		cfg := DefaultOAuthConfig()
		cfg.Issuer = oauthSrv.URL
		_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: now,
		})
		if !errors.Is(err, ErrIdentityMismatch) {
			t.Fatalf("expected ErrIdentityMismatch, got %v", err)
		}
		loaded, _ := store.Load()
		got := loaded.ByID(acct.ID)
		if got.AuthData.RefreshToken != "alice-ref" || got.AuthStatus != AuthStatusInvalid {
			t.Fatalf("mismatched account overwrote tokens or failed to mark invalid: ref=%q status=%q", got.AuthData.RefreshToken, got.AuthStatus)
		}
	})

	t.Run("workspace_mismatch_rejected", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
		ws := "ws-orig"
		origID := makeTestIDToken(t, "alice@example.com", "sub-alice", ws, "team", now.Add(-time.Hour))
		wrongWSID := makeTestIDToken(t, "alice@example.com", "sub-alice", "ws-other", "team", now.Add(2*time.Hour))

		acct, _, err := store.UpsertTokens(TokenData{
			IDToken: origID, AccessToken: origID, RefreshToken: "alice-ref", AccountID: &ws,
		}, "Alice", false, now)
		if err != nil {
			t.Fatal(err)
		}
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token": wrongWSID, "access_token": wrongWSID, "refresh_token": "other-ws-ref",
			})
		}))
		defer oauthSrv.Close()

		cfg := DefaultOAuthConfig()
		cfg.Issuer = oauthSrv.URL
		_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Now: now,
		})
		if !errors.Is(err, ErrIdentityMismatch) {
			t.Fatalf("expected ErrIdentityMismatch, got %v", err)
		}
		loaded, _ := store.Load()
		got := loaded.ByID(acct.ID)
		if got.AuthData.RefreshToken != "alice-ref" || got.AuthStatus != AuthStatusInvalid {
			t.Fatalf("mismatched workspace overwrote tokens or failed to mark invalid: ref=%q status=%q", got.AuthData.RefreshToken, got.AuthStatus)
		}
	})

	t.Run("permanent_401_after_refresh_marks_invalid", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
		ws := "ws-401"
		expiredID := makeTestIDToken(t, "rev401@example.com", "sub-401", ws, "team", now.Add(-time.Hour))
		freshID := makeTestIDToken(t, "rev401@example.com", "sub-401", ws, "team", now.Add(2*time.Hour))

		acct, _, err := store.UpsertTokens(TokenData{
			IDToken: expiredID, AccessToken: expiredID, RefreshToken: "ref-1", AccountID: &ws,
		}, "Seat401", false, now)
		if err != nil {
			t.Fatal(err)
		}
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token": freshID, "access_token": freshID, "refresh_token": "ref-2",
			})
		}))
		defer oauthSrv.Close()
		usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer usageSrv.Close()

		client := NewUsageClient()
		client.UsageURL = usageSrv.URL
		client.OAuth.Issuer = oauthSrv.URL
		client.Now = func() time.Time { return now }

		if _, err := client.FetchUsage(t.Context(), store, *acct, false); !errors.Is(err, usage.ErrAuth) {
			t.Fatalf("expected usage.ErrAuth, got %v", err)
		}
		loaded, _ := store.Load()
		got := loaded.ByID(acct.ID)
		if got.AuthStatus != AuthStatusInvalid || !strings.Contains(got.AuthStatusReason, "401 after refresh") {
			t.Fatalf("expected invalid after post-refresh 401, got (%q, %q)", got.AuthStatus, got.AuthStatusReason)
		}
	})
}

func TestStartPKCELoginIgnoresStaleCallbackStateAndRetries429CodeExchange(t *testing.T) {
	var tokenAttempts atomic.Int32
	freshID := makeTestIDToken(t, "pkce@example.com", "sub-pkce", "ws-pkce", "team", time.Now().Add(time.Hour))
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		if tokenAttempts.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate_limit_exceeded"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"id_token":      freshID,
			"access_token":  "pkce-access",
			"refresh_token": "pkce-refresh",
		})
	}))
	defer issuer.Close()

	cfg := DefaultOAuthConfig()
	cfg.Issuer = issuer.URL
	session, err := StartPKCELogin(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	authURL, err := url.Parse(session.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	wantState := authURL.Query().Get("state")

	// 1. Stale tab hits callback with wrong state -> 400, listener MUST stay alive!
	staleResp, err := http.Get(session.RedirectURI + "?state=stale-old-state&code=stale-code")
	if err != nil {
		t.Fatalf("stale callback failed: %v", err)
	}
	_ = staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("stale callback status = %d, want 400", staleResp.StatusCode)
	}

	// 2. Real callback arrives with matching state -> listener still alive -> 200 OK.
	waitDone := make(chan struct{})
	var gotTokens TokenData
	var waitErr error
	go func() {
		defer close(waitDone)
		gotTokens, waitErr = session.Wait(t.Context())
	}()

	realResp, err := http.Get(session.RedirectURI + "?state=" + url.QueryEscape(wantState) + "&code=real-code")
	if err != nil {
		t.Fatalf("real callback failed (listener exited early!): %v", err)
	}
	body, _ := io.ReadAll(realResp.Body)
	_ = realResp.Body.Close()
	if realResp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Codex sign-in complete") {
		t.Fatalf("real callback response = %d %q", realResp.StatusCode, string(body))
	}

	<-waitDone
	if waitErr != nil {
		t.Fatalf("session.Wait failed: %v", waitErr)
	}
	if gotTokens.AccessToken != "pkce-access" || gotTokens.RefreshToken != "pkce-refresh" || tokenAttempts.Load() != 2 {
		t.Fatalf("tokens=%+v attempts=%d", gotTokens, tokenAttempts.Load())
	}
}

func TestRefreshAccountUnverifiedRefreshOfInvalidSeatKeepsInvalid(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
	ws := "ws-unverified"
	expiredID := makeTestIDToken(t, "unver@example.com", "sub-unver", ws, "team", now.Add(-time.Hour))
	freshID := makeTestIDToken(t, "unver@example.com", "sub-unver", ws, "team", now.Add(2*time.Hour))

	acct, _, err := store.UpsertTokens(TokenData{
		IDToken: expiredID, AccessToken: expiredID, RefreshToken: "ref-1", AccountID: &ws,
	}, "SeatUnverified", false, now)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			// Initial unrecognized 400 marks seat invalid (Failures=1).
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"id_token":      freshID,
			"access_token":  freshID,
			"refresh_token": "ref-2",
		})
	}))
	defer oauthSrv.Close()

	cfg := DefaultOAuthConfig()
	cfg.Issuer = oauthSrv.URL

	// 1. First failure marks seat invalid.
	if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
	}); !errors.Is(err, ErrRefreshRejected) {
		t.Fatalf("expected ErrRefreshRejected on initial 400, got %v", err)
	}

	// 2. Refreshing an invalid seat WITHOUT Verify persists the rotated token
	// (preventing single-use loss) but MUST keep AuthStatusInvalid so eligibility
	// is never restored before a fresh provider check succeeds.
	got, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("unverified retry failed unexpectedly: %v", err)
	}
	if got.AuthData.RefreshToken != "ref-2" {
		t.Fatalf("rotated refresh token not preserved: %q", got.AuthData.RefreshToken)
	}
	if !got.IsAuthInvalid() || got.AuthStatus != AuthStatusInvalid {
		t.Fatalf("unverified refresh cleared invalid status: status=%q isInvalid=%v", got.AuthStatus, got.IsAuthInvalid())
	}
	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	persisted := reloaded.ByID(acct.ID)
	if !persisted.IsAuthInvalid() || persisted.AuthStatus != AuthStatusInvalid {
		t.Fatalf("persisted status cleared invalid without Verify: status=%q isInvalid=%v", persisted.AuthStatus, persisted.IsAuthInvalid())
	}

	// 3. Subsequent unverified RefreshAccount on that still-invalid seat must fail closed.
	if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: false, Now: now.Add(2 * time.Minute),
	}); !errors.Is(err, ErrRefreshRejected) {
		t.Fatalf("expected ErrRefreshRejected for still-invalid seat, got %v", err)
	}

	// 4. Only a verified fresh provider result clears invalid and restores valid status.
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusValid, "OAuth healthy", now.Add(3*time.Minute), nil); err != nil {
		t.Fatal(err)
	}
	reloaded, _ = store.Load()
	if reloaded.ByID(acct.ID).IsAuthInvalid() || reloaded.ByID(acct.ID).AuthStatus != AuthStatusValid {
		t.Fatalf("verified provider result did not restore valid status: %+v", reloaded.ByID(acct.ID))
	}
}

func TestRefreshAccountEmptyBody400Or401ReachesDurableTerminalState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"empty_400", http.StatusBadRequest, ""},
		{"empty_401", http.StatusUnauthorized, ""},
		{"nonstandard_401", http.StatusUnauthorized, "unauthorized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 12, 27, 19, 10, 0, 0, time.UTC)
			dir := t.TempDir()
			switcherDir := filepath.Join(dir, "switcher")
			liveDir := filepath.Join(dir, "live")
			store := NewStore(switcherDir, liveDir)
			ws := "ws-term"
			expiredID := makeTestIDToken(t, "term@example.com", "sub-term", ws, "team", now.Add(-time.Hour))

			acct, _, err := store.UpsertTokens(TokenData{
				IDToken: expiredID, AccessToken: expiredID, RefreshToken: "ref-revoked", AccountID: &ws,
			}, "SeatTerm", false, now)
			if err != nil {
				t.Fatal(err)
			}

			var calls atomic.Int32
			oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer oauthSrv.Close()

			cfg := DefaultOAuthConfig()
			cfg.Issuer = oauthSrv.URL

			// Call 1: initial rejection persists invalid (Failures=1).
			if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
				AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
			}); !errors.Is(err, ErrRefreshRejected) {
				t.Fatalf("initial refresh err = %v, want ErrRefreshRejected", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("expected 1 call after initial rejection, got %d", calls.Load())
			}

			// Normal callers (RetryRejected=false) are immediately blocked.
			if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
				AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now.Add(time.Minute),
			}); !errors.Is(err, ErrRefreshRejected) {
				t.Fatalf("second normal refresh err = %v, want ErrRefreshRejected", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("normal caller retried invalid seat: calls=%d", calls.Load())
			}

			// Health single confirmation retry (RetryRejected=true) runs at most once -> terminal (Failures=2).
			if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
				AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(2 * time.Minute),
			}); !errors.Is(err, ErrRefreshRejected) {
				t.Fatalf("confirmation retry err = %v, want ErrRefreshRejected", err)
			}
			if calls.Load() != 2 {
				t.Fatalf("expected 2 total calls after single confirmation retry, got %d", calls.Load())
			}

			// Repeated RetryRejected=true calls — even from a fresh Store instance (simulated restart) —
			// MUST NOT hit /oauth/token again until credentials change.
			restartedStore := NewStore(switcherDir, liveDir)
			for i := range 3 {
				if _, err := restartedStore.RefreshAccount(t.Context(), RefreshAccountOptions{
					AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true,
					Now: now.Add(time.Duration(i+3) * time.Minute),
				}); !errors.Is(err, ErrRefreshRejected) {
					t.Fatalf("post-terminal retry %d err = %v, want ErrRefreshRejected", i, err)
				}
			}
			if calls.Load() != 2 {
				t.Fatalf("revoked token redeemed past terminal state: calls=%d, want 2", calls.Load())
			}
		})
	}
}

func TestStartPKCELoginIgnoresErrorCallbackWithoutMatchingState(t *testing.T) {
	t.Run("missing_and_mismatched_state_ignored_then_real_code_succeeds", func(t *testing.T) {
		freshID := makeTestIDToken(t, "pkce2@example.com", "sub-pkce2", "ws-pkce2", "team", time.Now().Add(time.Hour))
		issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/oauth/token" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token":      freshID,
				"access_token":  "pkce-access-2",
				"refresh_token": "pkce-refresh-2",
			})
		}))
		defer issuer.Close()

		cfg := DefaultOAuthConfig()
		cfg.Issuer = issuer.URL
		session, err := StartPKCELogin(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()

		authURL, err := url.Parse(session.AuthorizeURL)
		if err != nil {
			t.Fatal(err)
		}
		wantState := authURL.Query().Get("state")

		waitDone := make(chan struct{})
		var gotTokens TokenData
		var waitErr error
		go func() {
			defer close(waitDone)
			gotTokens, waitErr = session.Wait(t.Context())
		}()

		// Error callback with missing state must be ignored (HTTP 400, login stays open).
		resp1, err := http.Get(session.RedirectURI + "?error=access_denied")
		if err != nil {
			t.Fatalf("missing-state error callback failed: %v", err)
		}
		_ = resp1.Body.Close()
		if resp1.StatusCode != http.StatusBadRequest {
			t.Fatalf("missing-state error callback status = %d, want 400", resp1.StatusCode)
		}

		// Error callback with wrong state must also be ignored.
		resp2, err := http.Get(session.RedirectURI + "?error=access_denied&state=wrong-state")
		if err != nil {
			t.Fatalf("wrong-state error callback failed: %v", err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusBadRequest {
			t.Fatalf("wrong-state error callback status = %d, want 400", resp2.StatusCode)
		}

		// Valid callback with matching state still completes login cleanly.
		resp3, err := http.Get(session.RedirectURI + "?state=" + url.QueryEscape(wantState) + "&code=valid-code")
		if err != nil {
			t.Fatalf("real callback failed after ignored error callbacks: %v", err)
		}
		_ = resp3.Body.Close()
		if resp3.StatusCode != http.StatusOK {
			t.Fatalf("real callback status = %d, want 200", resp3.StatusCode)
		}

		<-waitDone
		if waitErr != nil {
			t.Fatalf("session.Wait failed: %v", waitErr)
		}
		if gotTokens.AccessToken != "pkce-access-2" {
			t.Fatalf("unexpected tokens: %+v", gotTokens)
		}
	})

	t.Run("matching_state_error_callback_terminates_login", func(t *testing.T) {
		cfg := DefaultOAuthConfig()
		cfg.Issuer = "http://127.0.0.1:1"
		session, err := StartPKCELogin(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()

		authURL, err := url.Parse(session.AuthorizeURL)
		if err != nil {
			t.Fatal(err)
		}
		wantState := authURL.Query().Get("state")

		waitDone := make(chan struct{})
		var waitErr error
		go func() {
			defer close(waitDone)
			_, waitErr = session.Wait(t.Context())
		}()

		resp, err := http.Get(session.RedirectURI + "?error=access_denied&state=" + url.QueryEscape(wantState))
		if err != nil {
			t.Fatalf("matching-state error callback failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("matching-state error callback status = %d, want 400", resp.StatusCode)
		}

		<-waitDone
		if waitErr == nil || !strings.Contains(waitErr.Error(), "access_denied") {
			t.Fatalf("expected OAuth error access_denied, got %v", waitErr)
		}
	})
}

func TestRefreshAccountInvalidSeatRecoveryRejectsMissingIdentityEvidence(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 30, 0, 0, time.UTC)

	t.Run("missing_id_token_and_account_id", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
		ws := "ws-require-id"
		expiredID := makeTestIDToken(t, "req@example.com", "sub-req", ws, "team", now.Add(-time.Hour))

		acct, _, err := store.UpsertTokens(TokenData{
			IDToken: expiredID, AccessToken: expiredID, RefreshToken: "ref-orig", AccountID: &ws,
		}, "SeatReqID", false, now)
		if err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// OAuth response omits id_token and workspace identity entirely.
			_ = json.NewEncoder(w).Encode(map[string]string{
				"access_token":  "opaque-access-without-id",
				"refresh_token": "ref-new-no-id",
			})
		}))
		defer oauthSrv.Close()

		cfg := DefaultOAuthConfig()
		cfg.Issuer = oauthSrv.URL

		if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
		}); !errors.Is(err, ErrRefreshRejected) {
			t.Fatalf("initial refresh err = %v, want ErrRefreshRejected", err)
		}

		verifyCalled := false
		_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(time.Minute),
			Verify: func(context.Context, StoredAccount) error {
				verifyCalled = true
				return nil
			},
		})
		if !errors.Is(err, ErrIdentityMismatch) {
			t.Fatalf("expected ErrIdentityMismatch when refreshed token omits id_token/AccountID, got %v", err)
		}
		if verifyCalled {
			t.Fatal("Verify callback should not run when refreshed identity evidence is missing")
		}
		loaded, _ := store.Load()
		got := loaded.ByID(acct.ID)
		if got.AuthData.RefreshToken != "ref-orig" || !got.IsAuthInvalid() {
			t.Fatalf("tokens or invalid status corrupted on missing identity: ref=%q status=%q isInvalid=%v", got.AuthData.RefreshToken, got.AuthStatus, got.IsAuthInvalid())
		}
	})

	t.Run("id_token_missing_workspace_claim", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
		ws := "ws-require-ws"
		expiredID := makeTestIDToken(t, "wsreq@example.com", "sub-wsreq", ws, "team", now.Add(-time.Hour))
		noWSID := makeTestIDToken(t, "wsreq@example.com", "sub-wsreq", "", "team", now.Add(2*time.Hour))

		acct, _, err := store.UpsertTokens(TokenData{
			IDToken: expiredID, AccessToken: expiredID, RefreshToken: "ref-ws-orig", AccountID: &ws,
		}, "SeatReqWS", false, now)
		if err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"id_token":      noWSID,
				"access_token":  noWSID,
				"refresh_token": "ref-ws-new",
			})
		}))
		defer oauthSrv.Close()

		cfg := DefaultOAuthConfig()
		cfg.Issuer = oauthSrv.URL

		if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
		}); !errors.Is(err, ErrRefreshRejected) {
			t.Fatalf("initial refresh err = %v, want ErrRefreshRejected", err)
		}

		_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, RetryRejected: true, Now: now.Add(time.Minute),
			Verify: func(context.Context, StoredAccount) error { return nil },
		})
		if !errors.Is(err, ErrIdentityMismatch) {
			t.Fatalf("expected ErrIdentityMismatch when workspace claim is missing, got %v", err)
		}
		loaded, _ := store.Load()
		got := loaded.ByID(acct.ID)
		if got.AuthData.RefreshToken != "ref-ws-orig" || !got.IsAuthInvalid() {
			t.Fatalf("tokens or invalid status corrupted on missing workspace: ref=%q status=%q isInvalid=%v", got.AuthData.RefreshToken, got.AuthStatus, got.IsAuthInvalid())
		}
	})
}

func TestMissingRefreshTokenInvalidClearsAfterExternalRelogin(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
	ws := "ws-noref"
	idTok := makeTestIDToken(t, "noref@example.com", "sub-noref", ws, "team", now.Add(time.Hour))

	acct := StoredAccount{
		ID:       "seat-noref",
		Name:     "SeatNoRef",
		AuthMode: AuthModeChatGPT,
		AuthData: AuthData{
			Type:        AuthModeChatGPT,
			IDToken:     idTok,
			AccessToken: idTok,
			AccountID:   &ws,
		},
	}
	if err := store.Save(&AccountsStore{Version: 1, Accounts: []StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: missing refresh token", now, nil); err != nil {
		t.Fatal(err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.ByID(acct.ID).IsAuthInvalid() {
		t.Fatalf("expected missing-refresh-token seat to be invalid, got %+v", loaded.ByID(acct.ID))
	}

	// Simulate an external relogin writing a brand-new refresh token to accounts.json
	// without touching auth_status.json.
	for i := range loaded.Accounts {
		if loaded.Accounts[i].ID == acct.ID {
			loaded.Accounts[i].AuthData.RefreshToken = "ref-fresh-external"
			loaded.Accounts[i].clearAuthStatus()
		}
	}
	if err := store.Save(loaded); err != nil {
		t.Fatal(err)
	}

	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ByID(acct.ID).IsAuthInvalid() {
		t.Fatalf("stale invalid state persisted onto new refresh token: %+v", reloaded.ByID(acct.ID))
	}

	// A transient provider error on the fresh token must NOT resurrect the old invalid state.
	retryAt := now.Add(30 * time.Second)
	if err := store.UpdateAuthStatus(acct.ID, AuthStatusTransient, "provider HTTP 503", now.Add(time.Minute), &retryAt); err != nil {
		t.Fatal(err)
	}
	afterTransient, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if afterTransient.ByID(acct.ID).AuthStatus != AuthStatusTransient {
		t.Fatalf("expected transient status after fresh token error, got %q (%q)", afterTransient.ByID(acct.ID).AuthStatus, afterTransient.ByID(acct.ID).AuthStatusReason)
	}
}

func TestRefreshAccountTransientBackoffPreservesNon429Status(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "live"))
	ws := "ws-503"
	expiredID := makeTestIDToken(t, "503@example.com", "sub-503", ws, "team", now.Add(-time.Hour))

	acct, _, err := store.UpsertTokens(TokenData{
		IDToken: expiredID, AccessToken: expiredID, RefreshToken: "ref-503", AccountID: &ws,
	}, "Seat503", false, now)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer oauthSrv.Close()

	cfg := DefaultOAuthConfig()
	cfg.Issuer = oauthSrv.URL

	if _, err := store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now,
	}); !errors.Is(err, ErrRefreshUnavailable) {
		t.Fatalf("first refresh err = %v, want ErrRefreshUnavailable", err)
	}

	// Second call during backoff must short-circuit without calling OAuth and must NOT report HTTP 429.
	_, err = store.RefreshAccount(t.Context(), RefreshAccountOptions{
		AccountID: acct.ID, ExpectedSeat: acct, OAuth: cfg, Force: true, Now: now.Add(5 * time.Second),
	})
	if !errors.Is(err, ErrRefreshUnavailable) {
		t.Fatalf("backoff refresh err = %v, want ErrRefreshUnavailable", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", calls.Load())
	}
	var refreshErr *RefreshError
	if !errors.As(err, &refreshErr) || refreshErr.Status == http.StatusTooManyRequests {
		t.Fatalf("503 backoff misclassified as 429: %+v", refreshErr)
	}
	status, reason, _ := AuthStatusForErrorAt(err, now.Add(5*time.Second))
	if status != AuthStatusTransient || strings.Contains(reason, "429") {
		t.Fatalf("AuthStatusForErrorAt(%v) = (%q, %q), must not report 429", err, status, reason)
	}
}
