// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

// A weekly-only plan has no five-hour window to fall back on. A one-second
// earlier reset_at for the same window must not hold its healthy quota.
func TestWeeklyOnlyQuotaToleratesResetAtJitter(t *testing.T) {
	now := time.Date(2026, 12, 19, 1, 25, 0, 0, time.UTC)
	observed := time.Date(2026, 12, 24, 23, 43, 7, 0, time.UTC)
	r := weeklyRedemption{resetHistory: resetHistory{WeeklyObservedEnd: &observed}}
	for _, tc := range []struct {
		end  time.Time
		want bool
	}{
		{observed.Add(-time.Second), false},
		{observed, false},
		{observed.Add(-time.Hour), true},
	} {
		end := tc.end
		q := QuotaSnapshot{Weekly: &Window{RemainingPercent: 95, UsedPercent: 5, ResetsAt: &end, WindowSeconds: 604800}}
		if got := r.waitingForReset(q, now); got != tc.want {
			t.Fatalf("waitingForReset(end=%s) = %v, want %v", end, got, tc.want)
		}
	}
}

func TestAutoResetRequiresCurrentWeeklyWindow(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	recoveredEnd := now.Add(7 * 24 * time.Hour)
	snapshot := func(used int, end time.Time) string {
		return fmt.Sprintf(`{"rate_limit":{"secondary_window":{"used_percent":%d,"reset_at":%d}}}`, used, end.Unix())
	}
	var reported atomic.Value
	var consumed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /usage":
			fmt.Fprint(w, reported.Load().(string))
		case "GET /credits":
			fmt.Fprintf(w, `{"available_count":1,"credits":[{"id":"credit-%d","status":"available","is_supported_by_plan":true}]}`, consumed.Load()+1)
		case "POST /credits/consume":
			id := consumed.Add(1)
			reported.Store(snapshot(0, recoveredEnd))
			fmt.Fprintf(w, `{"code":"reset","credit":{"id":"credit-%d"}}`, id)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	store := NewStore(t.TempDir(), t.TempDir())
	account := StoredAccount{ID: "seat", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccessToken: "test-token"}}
	if err := store.Save(&AccountsStore{Accounts: []StoredAccount{account}}); err != nil {
		t.Fatal(err)
	}
	firstEnd := now.Add(time.Hour)
	for _, step := range []struct {
		name     string
		end      time.Time
		redeemed bool
		total    int32
	}{
		{"first sample is past the reset time", now.Add(-time.Minute), false, 0},
		{"current window reaches one percent", firstEnd, true, 1},
		{"last depleted window reappears after recovery", firstEnd, false, 1},
		{"new window also reaches one percent", recoveredEnd, true, 2},
	} {
		reported.Store(snapshot(99, step.end))
		client := NewUsageClient()
		client.Now = func() time.Time { return now }
		client.UsageURL = server.URL + "/usage"
		client.ResetCreditsURL = server.URL + "/credits"
		quota, reset, err := client.FetchUsageWithAutoReset(context.Background(), store, account, true)
		if err != nil || reset.Redeemed() != step.redeemed || consumed.Load() != step.total {
			t.Fatalf("%s: redeemed=%t, total=%d, err=%v", step.name, reset.Redeemed(), consumed.Load(), err)
		}
		if step.redeemed && (quota.Weekly == nil || quota.Weekly.RemainingPercent != 100) {
			t.Fatalf("%s: weekly quota after reset = %+v", step.name, quota.Weekly)
		}
	}
}

func TestAutoResetRetriesLostResponseWithSameRedemption(t *testing.T) {
	type redemption struct {
		RequestID string `json:"redeem_request_id"`
		CreditID  string `json:"credit_id"`
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var first atomic.Pointer[redemption]
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /usage":
			used := 99
			if attempts.Load() == 2 {
				used = 0
			}
			fmt.Fprintf(w, `{"rate_limit":{"secondary_window":{"used_percent":%d,"reset_at":%d}}}`, used, now.Add(7*24*time.Hour).Unix())
		case "GET /credits":
			fmt.Fprintf(w, `{"available_count":1,"credits":[{"id":"banked-%d","status":"available","is_supported_by_plan":true}]}`, attempts.Load()+1)
		case "POST /credits/consume":
			var req redemption
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			if attempts.Add(1) == 1 {
				first.Store(&req)
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
				return
			}
			if r.Header.Get("ChatGPT-Account-Id") != "a" || r.Header.Get("Authorization") != "Bearer renewed" {
				t.Error("retry used a different workspace or stale credentials")
			}
			if req != *first.Load() || req.RequestID == "" || req.CreditID != "banked-1" {
				t.Errorf("retried redemption %+v, first %+v", req, first.Load())
			}
			fmt.Fprint(w, `{"code":"already_redeemed","credit":{"id":"banked-1"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	storeDir, codexDir := t.TempDir(), t.TempDir()
	a, b := "a", "b"
	account := StoredAccount{ID: "seat", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccountID: &a, AccessToken: "test-token", RefreshToken: "first"}}
	if err := NewStore(storeDir, codexDir).Save(&AccountsStore{Accounts: []StoredAccount{account}}); err != nil {
		t.Fatal(err)
	}
	fetch := func() (QuotaSnapshot, *ConsumeResetResult, error) {
		client := NewUsageClient()
		client.Now = func() time.Time { return now }
		client.UsageURL = server.URL + "/usage"
		client.ResetCreditsURL = server.URL + "/credits"
		return client.FetchUsageWithAutoReset(context.Background(), NewStore(storeDir, codexDir), account, true)
	}
	if _, reset, err := fetch(); !errors.Is(err, ErrResetPending) || !errors.Is(err, usage.ErrNetwork) || reset != nil || attempts.Load() != 1 {
		t.Fatalf("lost first reply: reset=%+v, err=%v, attempts=%d", reset, err, attempts.Load())
	}
	reopen := func(workspace *string, token string) {
		t.Helper()
		store := NewStore(storeDir, codexDir)
		next := account
		next.AuthData.AccountID, next.AuthData.AccessToken, next.AuthData.RefreshToken = workspace, token, token+"-refresh"
		if err := store.PersistRefreshedAccount(next, account.AuthData.RefreshToken, now); err != nil {
			t.Fatal(err)
		}
		data, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		account = *data.ByID(account.ID)
	}
	checkPending := func() {
		t.Helper()
		if _, reset, err := fetch(); !errors.Is(err, ErrResetPending) || reset != nil || attempts.Load() != 1 {
			t.Fatalf("unbound retry: reset=%+v, err=%v, attempts=%d", reset, err, attempts.Load())
		}
	}
	reopen(&b, "rebound")
	checkPending()
	reopen(&a, "renewed")
	path := filepath.Join(storeDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(account.ID))))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var legacy weeklyRedemption
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatal(err)
	}
	legacy.Seat = ""
	if err := legacy.save(path); err != nil {
		t.Fatal(err)
	}
	checkPending()
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	quota, reset, err := fetch()
	if err != nil || !reset.Redeemed() || reset.CreditID != "banked-1" || quota.Weekly == nil || quota.Weekly.RemainingPercent != 100 || attempts.Load() != 2 {
		t.Fatalf("restarted client: weekly=%+v, reset=%+v, err=%v, attempts=%d", quota.Weekly, reset, err, attempts.Load())
	}
}

func TestRetirePendingResetIsScopedAndAtomic(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	for _, scenario := range []string{"rebind", "new-request", "renew", "failed-write", "concurrent-confirm", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s := NewStore(t.TempDir(), t.TempDir())
			a, b := "original", "different"
			seat := StoredAccount{ID: "test", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccountID: &a, AccessToken: "old", RefreshToken: "first"}}
			must(s.Save(&AccountsStore{Accounts: []StoredAccount{seat}}))
			path := s.weeklyResetPath(seat.ID)
			pending := weeklyRedemption{RequestID: "original", CreditID: "banked"}
			must(pending.save(path))
			before, err := s.PendingReset(seat, "", clock)
			must(err)
			if before.Confirmation == "" {
				t.Fatal("missing confirmation")
			}
			original, err := os.ReadFile(path)
			must(err)
			confirm := func() (ResetStatus, error) { return s.PendingReset(seat, before.Confirmation, clock) }
			switch scenario {
			case "rebind", "renew":
				next := seat
				if scenario == "rebind" {
					next.AuthData.AccountID = &b
				}
				next.AuthData.RefreshToken = "rotated"
				next.AuthData.AccessToken = "rotated"
				must(s.PersistRefreshedAccount(next, seat.AuthData.RefreshToken, now))
				if scenario == "rebind" {
					if _, err := confirm(); !errors.Is(err, ErrResetMismatch) {
						t.Fatal("stale target accepted")
					}
					if _, err := s.PendingReset(next, before.Confirmation, clock); !errors.Is(err, ErrResetMismatch) {
						t.Fatal("stale code accepted for replacement")
					}
				} else {
					result, err := confirm()
					must(err)
					if result.State != "retired" {
						t.Fatal("same workspace renewal prevented retirement")
					}
					return
				}
			case "new-request":
				unlock, err := filelock.Acquire(path + ".lock")
				must(err)
				result := make(chan error, 1)
				go func() { _, err := confirm(); result <- err }()
				pending.RequestID = "replacement"
				err = pending.save(path)
				original, readErr := os.ReadFile(path)
				unlock()
				must(err)
				must(readErr)
				if err := <-result; !errors.Is(err, ErrResetMismatch) {
					t.Fatal("retired a replacement request")
				}
				current, err := os.ReadFile(path)
				must(err)
				if string(current) != string(original) {
					t.Fatal("changed replacement request")
				}
				return
			case "failed-write":
				must(os.Chmod(s.SwitcherDir, 0500))
				defer os.Chmod(s.SwitcherDir, 0700)
				if f, err := os.CreateTemp(s.SwitcherDir, "probe"); err == nil {
					f.Close()
					t.Skip("filesystem permits writes to read-only directory")
				}
				if _, err := confirm(); err == nil {
					t.Fatal("failed save reported success")
				}
			case "interrupted":
				must(os.WriteFile(filepath.Join(s.SwitcherDir, ".backup-interrupted"), []byte("{"), 0600))
				again, err := NewStore(s.SwitcherDir, s.CodexHome).PendingReset(seat, "", clock)
				must(err)
				if before.Confirmation != again.Confirmation {
					t.Fatal("partial write changed pending request")
				}
			case "concurrent-confirm":
				results := make(chan ResetStatus, 8)
				for range 8 {
					go func() {
						status, err := confirm()
						if err != nil {
							t.Error(err)
						}
						results <- status
					}()
				}
				for range 8 {
					result := <-results
					if result.HoldUntil == nil || !result.HoldUntil.Equal(*before.ProposedUntil) {
						t.Error("inconsistent deadline")
					}
				}
				info, err := os.Stat(path)
				must(err)
				if info.Mode().Perm() != 0600 {
					t.Error("retired record permissions changed")
				}
				return
			}
			after, err := os.ReadFile(path)
			must(err)
			if string(after) != string(original) {
				t.Fatal("unconfirmed pending request changed")
			}
		})
	}
}
