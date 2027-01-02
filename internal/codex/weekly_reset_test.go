// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestWeeklyWindowEndsBeforeToleratesResetAtJitter(t *testing.T) {
	observed := time.Date(2026, 12, 24, 23, 43, 7, 0, time.UTC)
	for _, tc := range []struct {
		end  time.Time
		want bool
	}{
		{observed.Add(-time.Second), false},
		{observed, false},
		{observed.Add(-time.Hour), true},
	} {
		end := tc.end
		w := &Window{RemainingPercent: 95, UsedPercent: 5, ResetsAt: &end, WindowSeconds: 604800}
		if got := w.endsBefore(&observed); got != tc.want {
			t.Fatalf("endsBefore(end=%s) = %v, want %v", end, got, tc.want)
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
	a := "a"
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
	if _, reset, err := fetch(); !errors.Is(err, usage.ErrNetwork) || reset != nil || attempts.Load() != 1 {
		t.Fatalf("lost first reply: reset=%+v, err=%v, attempts=%d", reset, err, attempts.Load())
	}

	// Token renewal for the same (account, seat) keeps the same lock path and retries idempotently.
	store := NewStore(storeDir, codexDir)
	next := account
	next.AuthData.AccessToken, next.AuthData.RefreshToken = "renewed", "renewed-refresh"
	if err := store.PersistRefreshedAccount(next, account.AuthData.RefreshToken, now); err != nil {
		t.Fatal(err)
	}
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	account = *data.ByID(account.ID)

	quota, reset, err := fetch()
	if err != nil || !reset.Redeemed() || reset.CreditID != "banked-1" || quota.Weekly == nil || quota.Weekly.RemainingPercent != 100 || attempts.Load() != 2 {
		t.Fatalf("restarted client: weekly=%+v, reset=%+v, err=%v, attempts=%d", quota.Weekly, reset, err, attempts.Load())
	}
}

func TestConsumeResetCreditRefresh(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr error
	}{{"renewed", nil}, {"rejected", usage.ErrAuth}, {"log failure", ErrAuthEvidence}} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir(), t.TempDir())
			account := StoredAccount{ID: "seat", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccessToken: "old", RefreshToken: "refresh"}}
			if err := store.Save(&AccountsStore{Accounts: []StoredAccount{account}}); err != nil {
				t.Fatal(err)
			}
			var attempts, refreshes atomic.Int32
			var firstID atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/credits/consume":
					var req struct {
						ID string `json:"redeem_request_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
						t.Error("missing redemption ID", err)
					}
					if attempts.Add(1) == 1 {
						firstID.Store(req.ID)
						if tc.wantErr == ErrAuthEvidence {
							if err := os.Mkdir(store.authEventsPath(), 0700); err != nil {
								t.Error(err)
							}
						}
						w.WriteHeader(401)
						return
					}
					if firstID.Load() != req.ID || r.Header.Get("Authorization") != "Bearer renewed" {
						t.Error("retry changed redemption ID or used stale token")
					}
					fmt.Fprint(w, `{"code":"reset","credit":{"id":"banked"}}`)
				case "/oauth/token":
					refreshes.Add(1)
					if tc.wantErr != nil {
						w.WriteHeader(401)
						fmt.Fprint(w, `{"error":"invalid_grant"}`)
						return
					}
					fmt.Fprint(w, `{"access_token":"renewed","refresh_token":"new-refresh"}`)
				case "/usage":
					fmt.Fprint(w, `{"rate_limit":{"secondary_window":{"used_percent":0,"limit_window_seconds":604800}}}`)
				case "/credits":
					fmt.Fprint(w, `{"available_count":0,"credits":[]}`)
				default:
					t.Error("unexpected request", r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			client := NewUsageClient()
			client.UsageURL, client.ResetCreditsURL, client.OAuth.Issuer = server.URL+"/usage", server.URL+"/credits", server.URL
			_, result, err := client.ConsumeResetCredit(t.Context(), store, account, "banked", nil, false)
			if refreshes.Load() != 1 {
				t.Fatalf("refreshes=%d", refreshes.Load())
			}
			if tc.wantErr == nil {
				if err != nil || attempts.Load() != 2 || !result.Redeemed() || result.UsageError != nil {
					t.Fatalf("retry failed, attempts=%d err=%v", attempts.Load(), err)
				}
			} else if !errors.Is(err, tc.wantErr) || !errors.Is(err, ErrResetPending) || attempts.Load() != 1 || result != nil {
				t.Fatalf("attempts=%d expected pending with %v, got %v", attempts.Load(), tc.wantErr, err)
			}
		})
	}
}

func TestWeeklyResetPathKeyedByAccountAndSeatAndClearable(t *testing.T) {
	store := NewStore(t.TempDir(), t.TempDir())
	wsA, wsB := "ws-a", "ws-b"
	seatA := StoredAccount{ID: "slot-1", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccountID: &wsA}}
	seatB := StoredAccount{ID: "slot-1", AuthMode: AuthModeChatGPT, AuthData: AuthData{AccountID: &wsB}}
	if store.weeklyResetPath(seatA) == store.weeklyResetPath(seatB) {
		t.Fatal("different seats in the same slot must use distinct reset lock paths")
	}

	// Clearing when no lock exists is a clean no-op.
	cleared, err := store.ClearWeeklyReset(seatA)
	if err != nil || cleared {
		t.Fatalf("ClearWeeklyReset(absent) = (%v, %v), want (false, nil)", cleared, err)
	}

	end := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	rec := weeklyRedemption{RequestID: "req-1", CreditID: "cred-1", WindowEnd: &end, Redeemed: true}
	if err := rec.save(store.weeklyResetPath(seatA)); err != nil {
		t.Fatal(err)
	}

	// Clearing seatB does not touch seatA.
	cleared, err = store.ClearWeeklyReset(seatB)
	if err != nil || cleared {
		t.Fatalf("ClearWeeklyReset(seatB) = (%v, %v), want (false, nil)", cleared, err)
	}
	if _, err := os.Stat(store.weeklyResetPath(seatA)); err != nil {
		t.Fatalf("seatA lock file disappeared: %v", err)
	}

	// Clearing seatA removes its lock file cleanly.
	cleared, err = store.ClearWeeklyReset(seatA)
	if err != nil || !cleared {
		t.Fatalf("ClearWeeklyReset(seatA) = (%v, %v), want (true, nil)", cleared, err)
	}
	if _, err := os.Stat(store.weeklyResetPath(seatA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seatA lock file still present: err=%v", err)
	}
}
