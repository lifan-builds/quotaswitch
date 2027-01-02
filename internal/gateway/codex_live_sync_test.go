// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func makeGatewayTestIDToken(t *testing.T, email, sub, ws, plan string, exp time.Time) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payloadBytes, err := json.Marshal(map[string]any{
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
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return header + "." + payload + ".sig"
}

func setupLiveSyncTestPool(t *testing.T, now time.Time) (*Pool, *codex.Store, codex.StoredAccount, codex.StoredAccount, codex.StoredAccount) {
	t.Helper()
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))

	id1 := makeGatewayTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(4*time.Hour))
	id2 := makeGatewayTestIDToken(t, "two@example.com", "sub-2", "ws-2", "team", now.Add(4*time.Hour))
	id3 := makeGatewayTestIDToken(t, "three@example.com", "sub-3", "ws-3", "pro", now.Add(4*time.Hour))
	ws1, ws2, ws3 := "ws-1", "ws-2", "ws-3"

	a1, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: id1, AccessToken: "tok-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now)
	if err != nil {
		t.Fatal(err)
	}
	a2, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: id2, AccessToken: "tok-2", RefreshToken: "ref-2", AccountID: &ws2,
	}, "Seat Two", false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	a3, _, err := store.UpsertTokens(codex.TokenData{
		IDToken: id3, AccessToken: "tok-3", RefreshToken: "ref-3", AccountID: &ws3,
	}, "Seat Three", false, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Also add an API-key account to verify Direction A NEVER writes API keys to auth.json.
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	apiKey := "sk-never-write-to-live-auth"
	apiPlan := "api_key"
	data.Accounts = append(data.Accounts, codex.StoredAccount{
		ID:       "api-key-seat",
		Name:     "API Key Seat",
		PlanType: &apiPlan,
		AuthMode: codex.AuthModeAPIKey,
		AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
	})
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	return pool, store, *a1, *a2, *a3
}

func TestCodexLiveSync_ExhaustedActiveAutoRotatesToHealthiestOAuthSeat(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, a3 := setupLiveSyncTestPool(t, now)

	var logs []string
	pool.Logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	// Seat 1 (active in auth.json): weekly 0% exhausted.
	// Seat 2: 5h cap, 60% remaining.
	// Seat 3: no 5h cap, 85% remaining -> healthiest eligible OAuth seat.
	wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer tok-1":
			io.WriteString(w, `{"rate_limit":{"allowed":false,"primary_window":{"used_percent":40,"limit_window_seconds":18000},"secondary_window":{"used_percent":100,"limit_window_seconds":604800}}}`)
		case "Bearer tok-2":
			io.WriteString(w, `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":40,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`)
		case "Bearer tok-3":
			io.WriteString(w, `{"rate_limit":{"allowed":true,"secondary_window":{"used_percent":15,"limit_window_seconds":604800}}}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer wham.Close()

	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = wham.URL + "/usage"
	usageClient.Now = func() time.Time { return now }

	pool.SyncSeatHeadroom(t.Context(), usageClient)

	// Verify auth.json was atomically rewritten with 0600 perms to Seat 3 (OAuth-only, zero API key).
	info, err := os.Stat(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected auth.json mode 0600, got %o", perm)
	}
	live, err := store.ReadLiveAuth()
	if err != nil {
		t.Fatal(err)
	}
	if live.OpenAIAPIKey != nil {
		t.Fatalf("expected OAuth-only auth.json, found OPENAI_API_KEY")
	}
	if live.Tokens == nil || live.Tokens.AccessToken != "tok-3" || live.Tokens.RefreshToken != "ref-3" {
		t.Fatalf("expected auth.json rotated to Seat 3, got %+v", live.Tokens)
	}

	// Verify active '*' marker updated in accounts.json.
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != a3.ID {
		t.Fatalf("expected active=%s, got %v (a1=%s a2=%s)", a3.ID, loaded.ActiveAccountID, a1.ID, a2.ID)
	}

	// Verify observability log emitted with zero token secrets.
	joinedLogs := strings.Join(logs, "\n")
	if !strings.Contains(joinedLogs, "codex_live_sync action=auto_rotated") {
		t.Fatalf("expected auto_rotated log, got %q", joinedLogs)
	}
	for _, secret := range []string{"tok-1", "tok-2", "tok-3", "ref-1", "ref-2", "ref-3"} {
		if strings.Contains(joinedLogs, secret) {
			t.Fatalf("log leaked secret %q: %s", secret, joinedLogs)
		}
	}

	// Verify own-write loop suppression on next tick: no extra ingest or rotation.
	res := pool.SyncCodexLiveAuthFromDisk(now.Add(time.Minute))
	if res.Action != codex.LiveSyncNoop || res.Reason != "own_write" {
		t.Fatalf("expected own_write loop suppression, got %+v", res)
	}
}

func TestCodexLiveSync_PrefersNoFiveHourCapOnEqualHeadroom(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, a3 := setupLiveSyncTestPool(t, now)

	// Seat 1: 5h exhausted (0%).
	// Seat 2: has 5h cap, 80% remaining.
	// Seat 3: no 5h cap, 80% remaining -> preferred on tie.
	pool.UpdateCodexSeatHeadroom(a1.ID, 0, true)
	pool.UpdateCodexSeatHeadroom(a2.ID, 80, true)
	pool.UpdateCodexSeatHeadroom(a3.ID, 80, false)

	res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != codex.LiveSyncAutoRotated || res.AccountID != a3.ID {
		t.Fatalf("expected rotation to no-5h-cap seat %s, got %+v", a3.ID, res)
	}
	live, err := store.ReadLiveAuth()
	if err != nil || live.Tokens == nil || live.Tokens.AccessToken != "tok-3" {
		t.Fatalf("expected tok-3 in auth.json, got %+v err=%v", live, err)
	}
}

func TestCodexLiveSync_HealthyActiveSeatDoesNotFlap(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, a3 := setupLiveSyncTestPool(t, now)

	// Seat 1 is healthy (35%), even though Seat 2 & 3 have higher headroom (95%).
	pool.UpdateCodexSeatHeadroom(a1.ID, 35, true)
	pool.UpdateCodexSeatHeadroom(a2.ID, 95, true)
	pool.UpdateCodexSeatHeadroom(a3.ID, 95, false)

	beforeRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != codex.LiveSyncNoop || res.Reason != "current_seat_healthy" {
		t.Fatalf("healthy active seat should not rotate, got %+v", res)
	}
	afterRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatalf("healthy active auth.json was modified")
	}

	// Transient 429 on healthy active seat must also NOT rotate.
	pool.markCodexRateLimited(a1.ID, now.Add(30*time.Second), 30*time.Second, now)
	res, err = pool.MaybeAutoRotateCodexLiveAuth(now)
	if err != nil || res.Action != codex.LiveSyncNoop {
		t.Fatalf("transient 429 should not rotate live auth.json, got res=%+v err=%v", res, err)
	}
}

func TestCodexLiveSync_AllSeatsExhaustedIsSafeNoop(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, a3 := setupLiveSyncTestPool(t, now)

	pool.UpdateCodexSeatHeadroom(a1.ID, 0, true)
	pool.UpdateCodexSeatHeadroom(a2.ID, 0, true)
	pool.UpdateCodexSeatHeadroom(a3.ID, 0, false)

	beforeRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != codex.LiveSyncNoop || res.Reason != "no_healthy_alternative" {
		t.Fatalf("expected no_healthy_alternative noop, got %+v", res)
	}
	afterRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatal("all-exhausted noop modified ~/.codex/auth.json")
	}
}

func TestCodexLiveSync_ExternalManualSwitchAndBrandNewLoginInSyncLoop(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, _, a2, _ := setupLiveSyncTestPool(t, now)

	wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":20,"limit_window_seconds":18000},"secondary_window":{"used_percent":25,"limit_window_seconds":604800}}}`)
	}))
	defer wham.Close()
	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = wham.URL + "/usage"
	usageClient.Now = func() time.Time { return now }

	// Step 1: User manually switches ~/.codex/auth.json to Seat 2 (healthy).
	ws2 := "ws-2"
	later := now.Add(5 * time.Minute)
	manualAuth := codex.AuthDotJson{
		Tokens: &codex.TokenData{
			IDToken:      a2.AuthData.IDToken,
			AccessToken:  "tok-2-manual",
			RefreshToken: "ref-2-manual",
			AccountID:    &ws2,
		},
		LastRefresh: &later,
	}
	rawManual, _ := json.MarshalIndent(manualAuth, "", "  ")
	if err := os.WriteFile(store.LiveAuthPath(), rawManual, 0o600); err != nil {
		t.Fatal(err)
	}

	pool.Now = func() time.Time { return later }
	pool.SyncSeatHeadroom(t.Context(), usageClient)

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != a2.ID {
		t.Fatalf("expected manual switch to Seat 2 respected, got active=%v", loaded.ActiveAccountID)
	}
	afterManual, _ := os.ReadFile(store.LiveAuthPath())
	if !bytes.Equal(afterManual, rawManual) {
		t.Fatal("SyncSeatHeadroom overwrote user's healthy manual switch")
	}

	// Step 2: User runs `codex login` with a brand-new OAuth account.
	loginAt := later.Add(5 * time.Minute)
	idNew := makeGatewayTestIDToken(t, "fresh@example.com", "sub-fresh", "ws-fresh", "pro", loginAt.Add(4*time.Hour))
	wsFresh := "ws-fresh"
	freshAuth := codex.AuthDotJson{
		Tokens: &codex.TokenData{
			IDToken:      idNew,
			AccessToken:  "tok-fresh",
			RefreshToken: "ref-fresh",
			AccountID:    &wsFresh,
		},
		LastRefresh: &loginAt,
	}
	rawFresh, _ := json.MarshalIndent(freshAuth, "", "  ")
	if err := os.WriteFile(store.LiveAuthPath(), rawFresh, 0o600); err != nil {
		t.Fatal(err)
	}

	pool.Now = func() time.Time { return loginAt }
	pool.SyncSeatHeadroom(t.Context(), usageClient)

	loaded, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil {
		t.Fatal("expected active account set after brand-new login ingest")
	}
	active := loaded.ByID(*loaded.ActiveAccountID)
	if active == nil || active.EmailString() != "fresh@example.com" {
		t.Fatalf("expected fresh@example.com ingested and active, got %+v", active)
	}
	afterFresh, _ := os.ReadFile(store.LiveAuthPath())
	if !bytes.Equal(afterFresh, rawFresh) {
		t.Fatal("SyncSeatHeadroom clobbered brand-new external login")
	}
}

func TestCodexLiveSync_OptOutDisablesAutoSync(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, _ := setupLiveSyncTestPool(t, now)
	pool.UpdateCodexSeatHeadroom(a1.ID, 0, true)
	pool.UpdateCodexSeatHeadroom(a2.ID, 90, false)

	t.Run("struct_flag", func(t *testing.T) {
		pool.DisableCodexLiveAuthAutoSync = true
		defer func() { pool.DisableCodexLiveAuthAutoSync = false }()
		res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
		if err != nil || res.Action != codex.LiveSyncNoop || res.Reason != "disabled" {
			t.Fatalf("expected disabled noop, got res=%+v err=%v", res, err)
		}
	})

	t.Run("env_var", func(t *testing.T) {
		t.Setenv(envCodexLiveSync, "0")
		res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
		if err != nil || res.Action != codex.LiveSyncNoop || res.Reason != "disabled" {
			t.Fatalf("expected env disabled noop, got res=%+v err=%v", res, err)
		}
		live, err := store.ReadLiveAuth()
		if err != nil || live.Tokens == nil || live.Tokens.AccessToken != "tok-1" {
			t.Fatalf("auth.json should remain on tok-1 when disabled")
		}
	})
}

func TestCodexLiveSync_APIKeyAndMalformedAuthNeverClobberedInDirectionA(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, _ := setupLiveSyncTestPool(t, now)
	pool.UpdateCodexSeatHeadroom(a1.ID, 0, true)
	pool.UpdateCodexSeatHeadroom(a2.ID, 90, false)

	for _, tc := range []struct {
		name    string
		content string
	}{
		{"api_key_only", `{"OPENAI_API_KEY":"sk-user-key"}`},
		{"malformed", `{"tokens":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(store.LiveAuthPath(), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
			if err != nil || res.Action != codex.LiveSyncNoop {
				t.Fatalf("expected noop for %s, got res=%+v err=%v", tc.name, res, err)
			}
			got, err := os.ReadFile(store.LiveAuthPath())
			if err != nil || string(got) != tc.content {
				t.Fatalf("%s auth.json was clobbered: %q", tc.name, string(got))
			}
		})
	}
}

func TestCodexLiveSync_UnknownHeadroomAlternateIsSafeNoop(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, _, _ := setupLiveSyncTestPool(t, now)

	// Seat 1 is exhausted, while Seat 2 & Seat 3 have never been sampled (unknown headroom).
	pool.UpdateCodexSeatHeadroom(a1.ID, 0, true)

	beforeRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	res, err := pool.MaybeAutoRotateCodexLiveAuth(now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != codex.LiveSyncNoop || res.Reason != "no_healthy_alternative" {
		t.Fatalf("expected no_healthy_alternative when alternates have unknown headroom, got %+v", res)
	}
	afterRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatal("unknown-headroom noop modified ~/.codex/auth.json")
	}
}

func TestCodexLiveSync_CanceledContextSkipsAutoRotate(t *testing.T) {
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	pool, store, a1, a2, _ := setupLiveSyncTestPool(t, now)

	// Seat 1 exhausted, Seat 2 verified healthy.
	pool.UpdateCodexSeatHeadroom(a1.ID, 0, true)
	pool.UpdateCodexSeatHeadroom(a2.ID, 90, false)

	usageClient := codex.NewUsageClient()
	usageClient.UsageURL = "http://127.0.0.1:1/unused"
	usageClient.Now = func() time.Time { return now }

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	beforeRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	pool.SyncSeatHeadroom(ctx, usageClient)

	afterRaw, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || !bytes.Equal(beforeRaw, afterRaw) {
		t.Fatal("SyncSeatHeadroom rotated ~/.codex/auth.json despite canceled context")
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != a1.ID {
		t.Fatalf("expected active seat unchanged (%s), got %v", a1.ID, loaded.ActiveAccountID)
	}
}
