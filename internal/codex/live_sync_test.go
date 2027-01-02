// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSyncLiveAuthToPool_ExternalSwitchToKnownSeatUpdatesActiveAndToken(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	id1 := makeTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(2*time.Hour))
	id2 := makeTestIDToken(t, "two@example.com", "sub-2", "ws-2", "team", now.Add(2*time.Hour))
	ws1, ws2 := "ws-1", "ws-2"

	acct1, _, err := store.UpsertTokens(TokenData{
		IDToken: id1, AccessToken: "acc-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now)
	if err != nil {
		t.Fatal(err)
	}
	acct2, _, err := store.UpsertTokens(TokenData{
		IDToken: id2, AccessToken: "acc-2-old", RefreshToken: "ref-2-old", AccountID: &ws2,
	}, "Seat Two", false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate user externally switching ~/.codex/auth.json to Seat Two with a newer token.
	later := now.Add(10 * time.Minute)
	externalAuth := AuthDotJson{
		Tokens: &TokenData{
			IDToken:      id2,
			AccessToken:  "acc-2-new",
			RefreshToken: "ref-2-new",
			AccountID:    &ws2,
		},
		LastRefresh: &later,
	}
	rawExternal, err := json.MarshalIndent(externalAuth, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.LiveAuthPath(), rawExternal, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := store.SyncLiveAuthToPool(later)
	if err != nil {
		t.Fatalf("SyncLiveAuthToPool: %v", err)
	}
	if res.Action != LiveSyncActivatedKnown || res.AccountID != acct2.ID || res.FromID != acct1.ID {
		t.Fatalf("unexpected result: %+v", res)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != acct2.ID {
		t.Fatalf("expected active=%s, got %v", acct2.ID, loaded.ActiveAccountID)
	}
	updated2 := loaded.ByID(acct2.ID)
	if updated2.AuthData.AccessToken != "acc-2-new" || updated2.AuthData.RefreshToken != "ref-2-new" {
		t.Fatalf("expected newer token synced, got access=%q refresh=%q", updated2.AuthData.AccessToken, updated2.AuthData.RefreshToken)
	}

	// Verify ~/.codex/auth.json was NOT overwritten by Direction B.
	afterLive, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterLive, rawExternal) {
		t.Fatal("Direction B modified ~/.codex/auth.json unexpectedly")
	}
}

func TestSyncLiveAuthToPool_BrandNewOAuthAccountAutoIngested(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	id1 := makeTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(2*time.Hour))
	ws1 := "ws-1"
	acct1, _, err := store.UpsertTokens(TokenData{
		IDToken: id1, AccessToken: "acc-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate user running `codex login` for a brand-new OAuth account.
	loginAt := now.Add(5 * time.Minute)
	idNew := makeTestIDToken(t, "brandnew@example.com", "sub-new", "ws-new", "plus", loginAt.Add(2*time.Hour))
	wsNew := "ws-new"
	newLive := AuthDotJson{
		Tokens: &TokenData{
			IDToken:      idNew,
			AccessToken:  "acc-new",
			RefreshToken: "ref-new",
			AccountID:    &wsNew,
		},
		LastRefresh: &loginAt,
	}
	rawNew, _ := json.MarshalIndent(newLive, "", "  ")
	if err := os.WriteFile(store.LiveAuthPath(), rawNew, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := store.SyncLiveAuthToPool(loginAt)
	if err != nil {
		t.Fatalf("SyncLiveAuthToPool: %v", err)
	}
	if res.Action != LiveSyncIngestedNew || res.FromID != acct1.ID {
		t.Fatalf("expected LiveSyncIngestedNew from %s, got %+v", acct1.ID, res)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Accounts) != 2 {
		t.Fatalf("expected 2 accounts after ingest, got %d", len(loaded.Accounts))
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != res.AccountID {
		t.Fatalf("expected newly ingested seat %s active, got %v", res.AccountID, loaded.ActiveAccountID)
	}
	ingested := loaded.ByID(res.AccountID)
	if ingested == nil || ingested.EmailString() != "brandnew@example.com" || ingested.PlanString() != "plus" {
		t.Fatalf("unexpected ingested account: %+v", ingested)
	}
	if ingested.AuthData.AccessToken != "acc-new" || ingested.AuthData.RefreshToken != "ref-new" {
		t.Fatalf("ingested tokens mismatch")
	}

	// Verify accounts.json permissions are 0600 and live auth.json was untouched.
	info, err := os.Stat(store.AccountsPath())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected accounts.json mode 0600, got %o", perm)
	}
	afterLive, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || !bytes.Equal(afterLive, rawNew) {
		t.Fatalf("external login auth.json was modified: err=%v", err)
	}

	// Second call is an idempotent no-op (does not duplicate the seat).
	res2, err := store.SyncLiveAuthToPool(loginAt.Add(time.Minute))
	if err != nil || res2.Action != LiveSyncNoop {
		t.Fatalf("expected second sync to be noop, got res=%+v err=%v", res2, err)
	}
}

func TestSyncLiveAuthToPool_OwnWriteLoopSuppressionAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	id1 := makeTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(2*time.Hour))
	ws1 := "ws-1"
	if _, _, err := store.UpsertTokens(TokenData{
		IDToken: id1, AccessToken: "acc-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now); err != nil {
		t.Fatal(err)
	}

	// Immediate sync sees own_write in memory.
	res, err := store.SyncLiveAuthToPool(now.Add(time.Second))
	if err != nil || res.Action != LiveSyncNoop || res.Reason != "own_write" {
		t.Fatalf("expected own_write noop, got res=%+v err=%v", res, err)
	}

	// Simulate process restart by clearing in-memory hash cache; disk state still suppresses loop.
	ownLiveAuthHashes.Delete(filepath.Clean(store.LiveAuthPath()))
	res2, err := store.SyncLiveAuthToPool(now.Add(2 * time.Second))
	if err != nil || res2.Action != LiveSyncNoop || res2.Reason != "own_write" {
		t.Fatalf("expected persisted own_write noop after restart, got res=%+v err=%v", res2, err)
	}
}

func TestSyncLiveAuthToPool_APIKeyAndMalformedSafeNoop(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	if err := os.MkdirAll(store.CodexHome, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		content    string
		wantReason string
	}{
		{"malformed_json", `{"tokens":{"access_token":"partial`, "malformed_live_auth"},
		{"api_key_only", `{"OPENAI_API_KEY":"sk-proj-test-key"}`, "non_oauth_live_auth"},
		{"missing_refresh", `{"tokens":{"access_token":"acc-only","account_id":"ws-x"}}`, "incomplete_live_auth"},
		{"missing_identity", `{"tokens":{"access_token":"acc-only","refresh_token":"ref-only"}}`, "incomplete_live_auth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(store.LiveAuthPath(), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			res, err := store.SyncLiveAuthToPool(now)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Action != LiveSyncNoop || res.Reason != tc.wantReason {
				t.Fatalf("got action=%s reason=%s, want noop/%s", res.Action, res.Reason, tc.wantReason)
			}
			// Verify auth.json was never clobbered.
			got, err := os.ReadFile(store.LiveAuthPath())
			if err != nil || string(got) != tc.content {
				t.Fatalf("live auth.json was altered: got=%q err=%v", string(got), err)
			}
		})
	}
}

func TestRotateLiveAuthToAccount_AbortsOnConcurrentExternalEdit(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	id1 := makeTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(2*time.Hour))
	id2 := makeTestIDToken(t, "two@example.com", "sub-2", "ws-2", "team", now.Add(2*time.Hour))
	ws1, ws2 := "ws-1", "ws-2"

	if _, _, err := store.UpsertTokens(TokenData{
		IDToken: id1, AccessToken: "acc-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now); err != nil {
		t.Fatal(err)
	}
	acct2, _, err := store.UpsertTokens(TokenData{
		IDToken: id2, AccessToken: "acc-2", RefreshToken: "ref-2", AccountID: &ws2,
	}, "Seat Two", false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, origHash, ok := store.InspectLiveOAuthAccount(data)
	if !ok {
		t.Fatal("expected InspectLiveOAuthAccount to match Seat One")
	}

	// Simulate user editing auth.json concurrently before rotation commits.
	concurrentContent := `{"tokens":{"access_token":"brand-new-concurrent","refresh_token":"ref-concurrent"}}`
	if err := os.WriteFile(store.LiveAuthPath(), []byte(concurrentContent), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := store.RotateLiveAuthToAccount(origHash, *acct2, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Action != LiveSyncNoop || res.Reason != "live_auth_changed_concurrently" {
		t.Fatalf("expected concurrent change abort, got %+v", res)
	}
	got, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || string(got) != concurrentContent {
		t.Fatalf("rotation clobbered concurrent external edit: %q", string(got))
	}
}

func TestSyncLiveAuthToPool_ExternalRevertToPreviouslyWrittenBytesNotSuppressed(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	id1 := makeTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(2*time.Hour))
	id2 := makeTestIDToken(t, "two@example.com", "sub-2", "ws-2", "team", now.Add(2*time.Hour))
	ws1, ws2 := "ws-1", "ws-2"

	acct1, _, err := store.UpsertTokens(TokenData{
		IDToken: id1, AccessToken: "acc-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now)
	if err != nil {
		t.Fatal(err)
	}
	acct2, _, err := store.UpsertTokens(TokenData{
		IDToken: id2, AccessToken: "acc-2", RefreshToken: "ref-2", AccountID: &ws2,
	}, "Seat Two", false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	// Capture H1 bytes written by QuotaSwitch for Seat One.
	rawH1, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}

	// External switch to Seat Two (H2).
	t2 := now.Add(5 * time.Minute)
	rawH2, _ := json.MarshalIndent(AuthDotJson{
		Tokens: &TokenData{
			IDToken: id2, AccessToken: "acc-2", RefreshToken: "ref-2", AccountID: &ws2,
		},
		LastRefresh: &t2,
	}, "", "  ")
	if err := os.WriteFile(store.LiveAuthPath(), rawH2, 0o600); err != nil {
		t.Fatal(err)
	}
	res2, err := store.SyncLiveAuthToPool(t2)
	if err != nil || res2.Action != LiveSyncActivatedKnown || res2.AccountID != acct2.ID {
		t.Fatalf("expected external switch to Seat Two, got res=%+v err=%v", res2, err)
	}
	if _, err := os.Stat(store.liveAuthSyncStatePath()); !os.IsNotExist(err) {
		t.Fatalf("expected live_auth_sync.json removed after external change, err=%v", err)
	}

	// External revert back to exact H1 bytes must NOT be suppressed as own_write.
	if err := os.WriteFile(store.LiveAuthPath(), rawH1, 0o600); err != nil {
		t.Fatal(err)
	}
	res1, err := store.SyncLiveAuthToPool(t2.Add(time.Minute))
	if err != nil || res1.Action != LiveSyncActivatedKnown || res1.AccountID != acct1.ID {
		t.Fatalf("expected external revert to Seat One, got res=%+v err=%v", res1, err)
	}

	// Missing auth.json also clears own-write hash.
	if err := store.WriteLiveAuth(*acct1, t2.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rawAgain, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(store.LiveAuthPath()); err != nil {
		t.Fatal(err)
	}
	resMissing, err := store.SyncLiveAuthToPool(t2.Add(3 * time.Minute))
	if err != nil || resMissing.Action != LiveSyncNoop || resMissing.Reason != "no_live_auth" {
		t.Fatalf("expected no_live_auth, got res=%+v err=%v", resMissing, err)
	}
	if err := os.WriteFile(store.LiveAuthPath(), rawAgain, 0o600); err != nil {
		t.Fatal(err)
	}
	resRestored, err := store.SyncLiveAuthToPool(t2.Add(4 * time.Minute))
	if err != nil || resRestored.Reason == "own_write" {
		t.Fatalf("restored file after deletion should not be suppressed as own_write: res=%+v err=%v", resRestored, err)
	}
}

func TestSyncLiveAuthToPool_ConcurrentActivateNoTOCTOUClobber(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

	id1 := makeTestIDToken(t, "one@example.com", "sub-1", "ws-1", "team", now.Add(4*time.Hour))
	id2 := makeTestIDToken(t, "two@example.com", "sub-2", "ws-2", "team", now.Add(4*time.Hour))
	ws1, ws2 := "ws-1", "ws-2"

	acct1, _, err := store.UpsertTokens(TokenData{
		IDToken: id1, AccessToken: "acc-1", RefreshToken: "ref-1", AccountID: &ws1,
	}, "Seat One", true, now)
	if err != nil {
		t.Fatal(err)
	}
	acct2, _, err := store.UpsertTokens(TokenData{
		IDToken: id2, AccessToken: "acc-2", RefreshToken: "ref-2", AccountID: &ws2,
	}, "Seat Two", false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if _, err := store.SyncLiveAuthToPool(now.Add(2 * time.Minute)); err != nil {
						t.Errorf("SyncLiveAuthToPool error: %v", err)
					}
				}
			}
		}()
	}

	for i := range 20 {
		target := *acct2
		if i%2 == 1 {
			target = *acct1
		}
		if _, err := store.ActivateAccount(target, now.Add(time.Duration(i+3)*time.Minute)); err != nil {
			t.Fatalf("ActivateAccount %d: %v", i, err)
		}
	}
	// Final activation to Seat Two while SyncLiveAuthToPool goroutines are racing.
	if _, err := store.ActivateAccount(*acct2, now.Add(time.Hour)); err != nil {
		t.Fatalf("final ActivateAccount: %v", err)
	}
	close(stop)
	wg.Wait()

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != acct2.ID {
		t.Fatalf("concurrent SyncLiveAuthToPool clobbered active seat: want %s, got %v", acct2.ID, loaded.ActiveAccountID)
	}
	live, err := store.ReadLiveAuth()
	if err != nil || live.Tokens == nil || live.Tokens.AccessToken != "acc-2" {
		t.Fatalf("expected live auth.json on Seat Two, got %+v err=%v", live, err)
	}
}
