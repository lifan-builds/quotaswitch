// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
			if tc.change == "reorder" {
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
			replacement := seat("d")
			var mu sync.Mutex
			changed, redeemed := false, ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				id := r.Header.Get("ChatGPT-Account-Id")
				if id == "b" && r.URL.Path == tc.when && !changed {
					current, err := store.Load()
					if err != nil {
						t.Error(err)
						return
					}
					switch tc.change {
					case "reorder":
						current.Accounts[1], current.Accounts[2] = current.Accounts[2], current.Accounts[1]
					case "replace":
						current.Accounts[1] = replacement
					case "remove":
						current.Accounts = current.Accounts[:1]
					}
					if err := store.Save(current); err != nil {
						t.Error(err)
					}
					changed = true
				}
				switch r.URL.Path {
				case "/usage":
					five, week := 10, 15
					if id == "a" || id == "c" {
						five = 100
					} else if tc.reset && redeemed == "" {
						week = 99
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800}}}`, five, week)
				case "/resets":
					io.WriteString(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
				case "/resets/consume":
					redeemed += id
					io.WriteString(w, `{"code":"reset","windows_reset":2}`)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			app, _, stderr := env.app("")
			app.CodexStore = store
			app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
			if tc.when == "stop" {
				app.CodexOps.Inspect = func() codex.ProcessSummary { return codex.ProcessSummary{CLIPIDs: []int{1}} }
				app.CodexOps.StopCLI = func([]int) error {
					current, err := store.Load()
					if err != nil {
						t.Fatal(err)
					}
					current.Accounts = current.Accounts[:1]
					if err := store.Save(current); err != nil {
						t.Fatal(err)
					}
					changed = true
					return nil
				}
			}
			app.CodexUsage = codex.NewUsageClient()
			app.CodexUsage.Now = app.Now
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
			if !changed || redeemed != tc.wantRedeemed || outcome.Rotated != (tc.wantActive == "b") || *current.ActiveAccountID != tc.wantActive || *live.Tokens.AccountID != tc.wantActive {
				t.Errorf("changed=%t redeemed=%q rotated=%t stored=%s live=%s stderr=%s", changed, redeemed, outcome.Rotated, *current.ActiveAccountID, *live.Tokens.AccountID, stderr)
			}
		})
	}
}
