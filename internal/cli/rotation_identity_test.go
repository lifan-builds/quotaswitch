// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestCodexRotationRosterChange(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		pooled, reset                          bool
		when, change, wantActive, wantRedeemed string
	}{
		{"ranked reorder", false, false, "/usage", "reorder", "b", ""},
		{"ranked replace", false, false, "/usage", "replace", "a", ""},
		{"ranked remove", false, false, "/usage", "remove", "a", ""},
		{"pooled reorder", true, false, "/usage", "reorder", "b", ""},
		{"pooled replace", true, false, "/usage", "replace", "a", ""},
		{"before redeem reorder", false, true, "/usage", "reorder", "b", "b"},
		{"before redeem replace", false, true, "/usage", "replace", "a", ""},
		{"after redeem reorder", false, true, "/resets/consume", "reorder", "b", "b"},
		{"after redeem replace", false, true, "/resets/consume", "replace", "a", "b"},
		{"pooled during credit lookup", true, true, "/resets", "remove", "a", ""},
		{"pooled remove", true, false, "/usage", "remove", "a", ""},
		{"removed during switch", false, false, "stop", "remove", "a", ""},
		{"removed after redeem", false, true, "/resets/consume", "remove", "a", "b"},
		{"ranked fallback after removal", false, false, "/usage", "drop", "c", ""},
		{"ranked fallback after replacement", false, false, "/usage", "substitute", "c", ""},
		{"removed before spend allows fallback", false, true, "/usage", "drop", "c", "c"},
		{"removed during spend with fallback", false, true, "/resets/consume", "drop", "a", "b"},
		{"removed during verification with fallback", false, true, "verify", "drop", "a", "b"},
		{"removed during stop with fallback", false, true, "stop", "drop", "a", "b"},
		{"post spend verification fails", false, true, "verify", "fail", "a", "b"},
		{"post spend quota not recovered", false, true, "verify", "stale", "a", "b"},
		{"workspace rebound before spend", false, true, "/resets", "rebind", "a", ""},
		{"workspace rebound before switch", false, false, "stop", "rebind", "a", ""},
		{"fresh token before spend", false, true, "/resets", "fresh", "b", "b"},
		{"fresh token before switch", false, false, "stop", "fresh", "b", ""},
		{"active expired during sampling", false, false, "/usage", "activeExpired", "b", ""},
		{"active expired before spend", false, true, "/resets", "activeExpired", "b", ""},
		{"pooled active expired before spend", true, true, "/resets", "activeExpired", "b", ""},
		{"active expired after spend", false, true, "verify", "activeExpired", "b", "b"},
		{"healthy active target", false, false, "/usage", "activeHealthy", "b", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, false)
			store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
			seat := func(id string) codex.StoredAccount {
				return codex.StoredAccount{ID: id, Name: id, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{
					AccountID: &id, AccessToken: "access-" + id, RefreshToken: "refresh-" + id, IDToken: makeCodexIDTokenAt(t, "user@example.com", id, id, "team", testNow.Add(time.Hour)),
				}}
			}
			active := "a"
			data := &codex.AccountsStore{ActiveAccountID: &active, Accounts: []codex.StoredAccount{seat("a"), seat("b")}}
			backup := tc.change == "drop" || tc.change == "substitute" || tc.change == "fail" || tc.change == "stale"
			if tc.change == "reorder" || backup {
				data.Accounts = append(data.Accounts, seat("c"))
			}
			if err := store.Save(data); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(data.Accounts[0], testNow); err != nil {
				t.Fatal(err)
			}
			if tc.pooled {
				if err := codex.EnableCodexPool(store.CodexHome, gateway.DefaultGatewayURL); err != nil {
					t.Fatal(err)
				}
			}
			var mu sync.Mutex
			changed, redeemed := false, ""
			checks, stops := 0, 0
			mutate := func(when string) {
				if changed || when != tc.when {
					return
				}
				changed = true
				current, err := store.Load()
				if err != nil {
					t.Error(err)
					return
				}
				b := &current.Accounts[1]
				switch tc.change {
				case "reorder":
					current.Accounts[1], current.Accounts[2] = current.Accounts[2], current.Accounts[1]
				case "replace", "substitute":
					*b = seat("d")
				case "remove", "drop":
					current.Accounts = append(current.Accounts[:1], current.Accounts[2:]...)
				case "fresh", "rebind":
					next := *b
					if tc.change == "rebind" {
						next = seat("d")
						next.ID = b.ID
					} else {
						next.AuthData.AccessToken, next.AuthData.RefreshToken = "new", "new-refresh"
					}
					if err := store.PersistRefreshedAccount(next, b.AuthData.RefreshToken, testNow); err != nil {
						t.Error(err)
					}
					return
				case "activeExpired", "activeHealthy":
					if tc.change == "activeExpired" {
						token := makeCodexIDTokenAt(t, "user@example.com", "b", "b", "team", testNow.Add(-time.Hour))
						b.AuthData.AccessToken, b.AuthData.IDToken = token, token
					}
					current.ActiveAccountID = &b.ID
					if err := store.WriteLiveAuth(*b, testNow); err != nil {
						t.Error(err)
					}
				case "fail", "stale":
					return
				}
				if err := store.Save(current); err != nil {
					t.Error(err)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				id := r.Header.Get("ChatGPT-Account-Id")
				if id == "b" {
					switch r.URL.Path {
					case "/usage":
						checks++
						if redeemed != "" {
							mutate("verify")
						} else {
							mutate("/usage")
						}
					case "/resets":
						if tc.pooled || checks > 1 {
							mutate("/resets")
						}
					case "/resets/consume":
						mutate("/resets/consume")
					}
				}
				switch r.URL.Path {
				case "/usage":
					if changed && tc.change == "fail" {
						w.WriteHeader(503)
						return
					}
					five, week := 10, 15
					if id == "a" || id == "c" && !backup {
						five = 100
					} else if tc.reset && (!strings.Contains(redeemed, id) || tc.change == "stale") {
						week = 99
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800}}}`, five, week)
				case "/resets":
					io.WriteString(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
				case "/resets/consume":
					if tc.change == "fresh" && r.Header.Get("Authorization") != "Bearer new" {
						t.Error("stale credentials submitted")
					}
					redeemed += id
					io.WriteString(w, `{"code":"reset","windows_reset":2}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			app, out, _ := env.app("")
			app.JSON = true
			app.CodexStore = store
			app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
			if tc.when == "stop" || strings.HasPrefix(tc.change, "active") {
				app.CodexOps.Inspect = func() codex.ProcessSummary { return codex.ProcessSummary{CLIPIDs: []int{777777}} }
				app.CodexOps.StopCLI = func([]int) error {
					mu.Lock()
					defer mu.Unlock()
					stops++
					mutate("stop")
					return nil
				}
			}
			app.CodexUsage = codex.NewUsageClient()
			app.CodexUsage.Now = app.Now
			app.CodexUsage.OAuth = codex.OAuthConfig{Issuer: srv.URL, ClientID: "test"}
			app.CodexUsage.UsageURL, app.CodexUsage.ResetCreditsURL = srv.URL+"/usage", srv.URL+"/resets"
			outcome := app.rotateCodexWithOptions(true, false, !tc.pooled, true, false)
			current, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			live, err := store.ReadLiveAuth()
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			doc := decodeTestEnvelope(t, out)
			rotated := tc.wantActive != "a" && tc.change != "activeExpired"
			if !changed || redeemed != tc.wantRedeemed || outcome.Rotated != rotated || outcome.ResetRedeemed != (tc.wantRedeemed != "") ||
				*current.ActiveAccountID != tc.wantActive || *live.Tokens.AccountID != tc.wantActive {
				t.Fatalf("changed=%t redeemed=%q result=%+v stored=%s live=%s", changed, redeemed, outcome, *current.ActiveAccountID, *live.Tokens.AccountID)
			}
			wantStops := 0
			if tc.when == "stop" || tc.change == "activeHealthy" {
				wantStops = 1
			}
			if stops != wantStops || tc.change == "fresh" && live.Tokens.AccessToken != "new" {
				t.Errorf("stops=%d or credentials stale", stops)
			}
			if !tc.pooled && (outcome.ExitCode == 0) != rotated {
				t.Errorf("exit=%d rotated=%t", outcome.ExitCode, rotated)
			}
			if !tc.pooled && (rotated || redeemed != "") {
				var got struct {
					Rotated       bool
					ResetRedeemed bool `json:"reset_redeemed"`
					Account       struct{ ID string }
				}
				if err := json.Unmarshal(doc.Data, &got); err != nil {
					t.Fatal(err)
				}
				want := tc.wantActive
				if redeemed != "" {
					want = redeemed
				}
				if got.Rotated != rotated || got.ResetRedeemed != (redeemed != "") || got.Account.ID != want {
					t.Errorf("unexpected rotation report %+v", got)
				}
			}
		})
	}
}
