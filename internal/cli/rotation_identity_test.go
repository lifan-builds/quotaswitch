// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func rotationSeat(t *testing.T, id string) codex.StoredAccount {
	t.Helper()
	return codex.StoredAccount{ID: id, Name: id, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{
		AccountID: &id, AccessToken: "access-" + id, RefreshToken: "refresh-" + id, IDToken: makeCodexIDTokenAt(t, "user@example.com", id, id, "team", testNow.Add(time.Hour)),
	}}
}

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
		{"unknown consume outcome", false, true, "/resets/consume", "lost", "a", ""},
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
			seat := func(id string) codex.StoredAccount { return rotationSeat(t, id) }
			active := "a"
			data := &codex.AccountsStore{ActiveAccountID: &active, Accounts: []codex.StoredAccount{seat("a"), seat("b")}}
			backup := tc.change == "drop" || tc.change == "substitute" || tc.change == "fail" || tc.change == "stale" || tc.change == "lost"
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
			checks, stops, attempts := 0, 0, 0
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
				case "fail", "stale", "lost":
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
					attempts++
					if tc.change == "lost" {
						io.WriteString(w, "{")
						return
					}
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
			if tc.change == "lost" && attempts != 1 {
				t.Fatalf("consume attempts=%d after unknown outcome", attempts)
			}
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
					Reason        string
					Errors        []ErrorDoc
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
				if !rotated && (attempts != 1 || len(got.Errors) != 1 || got.Reason != got.Errors[0].Code || tc.change == "fail" && got.Reason != "quota_error") {
					t.Errorf("unreported partial failure after %d attempts: %+v", attempts, got)
				}
			}
		})
	}
}

func TestCodexSwitchInterleavedChanges(t *testing.T) {
	for _, tc := range []struct{ at, change, wantOps, wantActive string }{
		{"capture", "remove", "C", "a"},
		{"quit", "remove", "CQD", "a"},
		{"stop", "remove", "CQSD", "a"},
		{"stop", "sign-in", "CQSD", "c"},
		{"stop", "failed", "CQSD", "a"},
		{"stop", "deny-store", "CQSD", "a"},
		{"stop", "deny-auth", "CQSD", "a"},
		{"stop", "reorder", "CQSADR", "b"},
	} {
		t.Run(tc.at+"-"+tc.change, func(t *testing.T) {
			env := newTestEnv(t, false)
			app, out, _ := env.app("")
			store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
			app.JSON, app.CodexStore = true, store
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			a, b, c := rotationSeat(t, "a"), rotationSeat(t, "b"), rotationSeat(t, "c")
			must(store.Save(&codex.AccountsStore{ActiveAccountID: &a.ID, Accounts: []codex.StoredAccount{a, b, c}}))
			must(store.WriteLiveAuth(a, testNow))
			events := ""
			change := func(at string) {
				if tc.at != at {
					return
				}
				data, err := store.Load()
				must(err)
				switch tc.change {
				case "remove":
					data.Accounts = []codex.StoredAccount{a, c}
				case "sign-in":
					data.ActiveAccountID = &c.ID
					must(store.WriteLiveAuth(c, testNow))
				case "deny-auth", "deny-store":
					dir := store.CodexHome
					if tc.change == "deny-store" {
						dir = store.SwitcherDir
					}
					must(os.Chmod(dir, 0500))
					t.Cleanup(func() { must(os.Chmod(dir, 0700)) })
					if f, err := os.CreateTemp(dir, "permission"); err == nil {
						f.Close()
						t.Skip("filesystem permits writes to read-only directory")
					}
					return
				case "reorder":
					data.Accounts = []codex.StoredAccount{a, c, b}
				case "failed":
					return
				}
				must(store.Save(data))
			}
			app.CodexOps = &codex.ProcessOps{
				Inspect: func() codex.ProcessSummary {
					return codex.ProcessSummary{DesktopPIDs: []int{1}, CLIPIDs: []int{2}, AppServerPIDs: []int{3}, DesktopBundles: []string{"mock"}}
				},
				CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget {
					events += "C"
					change("capture")
					return []codex.RecoveryTarget{{SessionID: "mock"}}
				},
				QuitDesktop: func([]string, []int) error { events += "Q"; change("quit"); return nil },
				StopCLI: func([]int) error {
					events += "S"
					change("stop")
					if tc.change == "failed" {
						return errors.New("simulated stop failure")
					}
					return nil
				},
				ReopenDesktop:     func([]string) error { events += "D"; return nil },
				RestartAppServers: func([]int) int { events += "A"; return 1 },
				ResumeRecovery:    func(string, []codex.RecoveryTarget) []string { events += "R"; return nil },
			}
			code := app.cmdCodexSwitch([]string{"b", "--relaunch"})
			doc := decodeTestEnvelope(t, out)
			data, err := store.Load()
			must(err)
			auth, err := store.ReadLiveAuth()
			must(err)
			success := tc.wantActive == "b"
			if (code == 0) != success || (doc.Error == nil) != success || events != tc.wantOps || *data.ActiveAccountID != tc.wantActive || *auth.Tokens.AccountID != tc.wantActive {
				t.Fatalf("code=%d error=%+v ops=%s stored=%s live=%s", code, doc.Error, events, *data.ActiveAccountID, *auth.Tokens.AccountID)
			}
			if tc.change == "deny-auth" && (doc.Error.Code != "codex_write_error" || data.ByID("b").LastUsedAt != nil) {
				t.Errorf("incorrect rollback after failed auth write: %+v", doc.Error)
			}
		})
	}
}

func TestCodexRotationPreservesNewSignIn(t *testing.T) {
	for _, stage := range []string{"/credits", "/credits/consume"} {
		t.Run(stage, func(t *testing.T) {
			env := newTestEnv(t, false)
			app, out, _ := env.app("")
			store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
			a, b, c := rotationSeat(t, "a"), rotationSeat(t, "b"), rotationSeat(t, "c")
			if err := store.Save(&codex.AccountsStore{ActiveAccountID: &a.ID, Accounts: []codex.StoredAccount{a, b, c}}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(a, testNow); err != nil {
				t.Fatal(err)
			}
			app.JSON, app.CodexStore = true, store
			app.CodexOps = &codex.ProcessOps{
				Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{CLIPIDs: []int{123456}} },
				StopCLI: func([]int) error { t.Error("stopped a newer sign-in"); return nil },
				CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget {
					return []codex.RecoveryTarget{{SessionID: "mock", QuotaStopped: true}}
				},
				ResumeRecovery: func(string, []codex.RecoveryTarget) []string { t.Error("resumed under a newer sign-in"); return nil },
			}
			consumed := ""
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				id := r.Header.Get("ChatGPT-Account-Id")
				if id == "a" && r.URL.Path == stage {
					data, err := store.Load()
					if err != nil {
						t.Error(err)
						return
					}
					data.ActiveAccountID = &c.ID
					data.Accounts = data.Accounts[1:]
					if err := store.Save(data); err != nil {
						t.Error(err)
					}
					if err := store.WriteLiveAuth(c, testNow); err != nil {
						t.Error(err)
					}
				}
				switch r.URL.Path {
				case "/usage":
					used := 10
					if id == "a" && consumed == "" {
						used = 99
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800}}}`, used)
				case "/credits":
					io.WriteString(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
				case "/credits/consume":
					consumed += id
					io.WriteString(w, `{"code":"reset","windows_reset":2}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			app.CodexUsage = codex.NewUsageClient()
			app.CodexUsage.Now = app.Now
			app.CodexUsage.UsageURL, app.CodexUsage.ResetCreditsURL = srv.URL+"/usage", srv.URL+"/credits"
			app.CodexUsage.OAuth = codex.OAuthConfig{Issuer: srv.URL, ClientID: "test"}
			outcome := app.rotateCodexWithOptions(true, false, false, false, false)
			doc := decodeTestEnvelope(t, out)
			data, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			live, err := store.ReadLiveAuth()
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			want := ""
			if stage == "/credits/consume" {
				want = "a"
			}
			if consumed != want || outcome.Rotated || outcome.ResetRedeemed != (want != "") || (outcome.ExitCode == 0) != (want != "") || *data.ActiveAccountID != "c" || *live.Tokens.AccountID != "c" {
				t.Fatalf("outcome=%+v consumed=%q stored=%s live=%s", outcome, consumed, *data.ActiveAccountID, *live.Tokens.AccountID)
			}
			if want != "" {
				var got struct {
					Account  struct{ ID string }
					Redeemed bool `json:"reset_redeemed"`
				}
				if json.Unmarshal(doc.Data, &got) != nil || !got.Redeemed || got.Account.ID != "a" {
					t.Errorf("incorrect redemption report %+v", got)
				}
			}
		})
	}
}

// Released versions could save an unresolved request without a workspace
// binding or even a reset time. Leave it intact across CLI invocations.
func TestCodexRotateLegacyReset(t *testing.T) {
	for _, withEnd := range []bool{false, true} {
		t.Run(fmt.Sprintf("window=%t", withEnd), func(t *testing.T) {
			env := newTestEnv(t, false)
			dir, home := filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home")
			store := codex.NewStore(dir, home)
			a, b := rotationSeat(t, "a"), rotationSeat(t, "b")
			if err := store.Save(&codex.AccountsStore{ActiveAccountID: &a.ID, Accounts: []codex.StoredAccount{a, b}}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(a, testNow); err != nil {
				t.Fatal(err)
			}
			record := `{"request_id":"original","credit_id":"first"`
			end := testNow.Add(5 * time.Minute)
			if withEnd {
				record += fmt.Sprintf(`,"window_end":%q`, end.Format(time.RFC3339))
			}
			path := filepath.Join(dir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(a.ID))))
			record += "}"
			if err := os.WriteFile(path, []byte(record), 0600); err != nil {
				t.Fatal(err)
			}
			for _, step := range []struct {
				name                string
				usedA, usedB, fiveB int
				later               bool
				want                string
			}{
				{"healthy", 10, 100, 10, false, "a"},
				{"healthy after restart", 10, 100, 10, false, "a"},
				{"no eligible seat", 100, 100, 10, false, ""},
				{"healthy alternative", 100, 10, 10, false, "b"},
				{"return to recovered seat", 10, 10, 100, false, "a"},
				{"later healthy window", 10, 100, 10, true, "a"},
			} {
				t.Run(step.name, func(t *testing.T) {
					now := testNow
					if step.later {
						now = now.Add(10 * time.Minute)
					}
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						switch r.URL.Path {
						case "/usage":
							five, used := 10, step.usedA
							if r.Header.Get("ChatGPT-Account-Id") == "b" {
								five, used = step.fiveB, step.usedB
							}
							field := ""
							if withEnd || step.later {
								field = fmt.Sprintf(`,"reset_at":%d`, now.Add(5*time.Minute).Unix())
							}
							fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800%s}}}`, five, used, field)
						case "/credits":
							io.WriteString(w, `{"available_count":1,"credits":[{"id":"second","status":"available","is_supported_by_plan":true}]}`)
						default:
							t.Errorf("unexpected spend or refresh: %s", r.URL.Path)
							http.NotFound(w, r)
						}
					}))
					defer server.Close()
					app, out, _ := env.app("")
					app.Now = func() time.Time { return now }
					app.CodexStore = codex.NewStore(dir, home)
					app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
					app.CodexUsage = codex.NewUsageClient()
					app.CodexUsage.Now = app.Now
					app.CodexUsage.OAuth = codex.OAuthConfig{Issuer: server.URL, ClientID: "test"}
					app.CodexUsage.UsageURL, app.CodexUsage.ResetCreditsURL = server.URL+"/usage", server.URL+"/credits"
					code := app.Run([]string{"codex", "rotate", "--no-auto-continue", "--json"})
					doc := decodeTestEnvelope(t, out)
					got, err := store.Load()
					if err != nil {
						t.Fatal(err)
					}
					if step.want == "" {
						if code != 1 || doc.Error == nil || doc.Error.Code != "quota_error" || *got.ActiveAccountID != "a" {
							t.Fatalf("exit=%d error=%+v active=%s", code, doc.Error, *got.ActiveAccountID)
						}
					} else if code != 0 || doc.Error != nil || *got.ActiveAccountID != step.want {
						t.Fatalf("exit=%d error=%+v active=%s", code, doc.Error, *got.ActiveAccountID)
					}
					if raw, err := os.ReadFile(path); err != nil || string(raw) != record {
						t.Errorf("unresolved record changed: %v", err)
					}
				})
			}
		})
	}
}
