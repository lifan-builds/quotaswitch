// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestCodexLegacyResetRetirement(t *testing.T) {
	for _, kind := range []string{"without", "with", "later"} {
		t.Run(kind, func(t *testing.T) {
			env := newTestEnv(t, false)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			store := codex.NewStore(t.TempDir(), t.TempDir())
			a, b := rotationSeat(t, "a"), rotationSeat(t, "b")
			for _, seat := range []*codex.StoredAccount{&a, &b} {
				seat.AuthData.IDToken = makeCodexIDTokenAt(t, "person@invalid.test", seat.ID, seat.ID, "team", testNow.Add(30*24*time.Hour))
			}
			selectSeat := func(seat codex.StoredAccount, accounts ...codex.StoredAccount) {
				must(store.Save(&codex.AccountsStore{Accounts: accounts, ActiveAccountID: &seat.ID}))
				must(store.WriteLiveAuth(seat, testNow))
			}
			selectSeat(a, a)
			record := []byte(`{"request_id":"old","credit_id":"old-credit"}`)
			end := testNow.Add(7 * 24 * time.Hour)
			if kind != "without" {
				known := testNow.Add(24 * time.Hour)
				if kind == "later" {
					known = end.Add(48 * time.Hour)
					end = known
				}
				record = []byte(fmt.Sprintf(`{"request_id":"old","credit_id":"old-credit","window_end":%q}`, known.Format(time.RFC3339)))
			}
			path := filepath.Join(store.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(a.ID))))
			must(os.WriteFile(path, record, 0600))
			var previous struct {
				Request string `json:"request_id"`
			}
			must(json.Unmarshal(record, &previous))
			now := testNow
			var sends, otherSends, requests atomic.Int32
			run := func(mode string, want int, args ...string) string {
				t.Helper()
				before := requests.Load()
				clock := now
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					id := r.Header.Get("ChatGPT-Account-Id")
					switch r.URL.Path {
					case "/usage":
						used := 100
						if mode == "healthy" || id == "b" && (mode != "other" || otherSends.Load() > 0) || sends.Load() > 0 {
							used = 10
						}
						if mode == "missing" {
							io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`)
							return
						}
						reset := clock.Add(time.Hour)
						if mode == "stale" {
							reset = clock.Add(-time.Second)
						}
						fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":%d}}}`, used, reset.Unix())
					case "/credits":
						if mode == "no-credit" {
							io.WriteString(w, `{"available_count":0}`)
							return
						}
						io.WriteString(w, `{"available_count":1,"credits":[{"id":"next","status":"available","is_supported_by_plan":true}]}`)
					case "/credits/consume":
						var req map[string]string
						err := json.NewDecoder(r.Body).Decode(&req)
						validSeat := mode == "ready" && id == "a" && sends.Add(1) == 1 ||
							mode == "other" && id == "b" && otherSends.Add(1) == 1
						if !validSeat || err != nil || req["credit_id"] != "next" || req["redeem_request_id"] == "" || req["redeem_request_id"] == previous.Request {
							t.Error("unexpected redemption or replay")
						}
						io.WriteString(w, `{"code":"reset","windows_reset":2}`)
					default:
						t.Error("unexpected refresh or request")
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				app, out, stderr := env.app("")
				app.Now = func() time.Time { return clock }
				app.CodexStore = codex.NewStore(store.SwitcherDir, store.CodexHome)
				app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
				app.CodexUsage = codex.NewUsageClient()
				app.CodexUsage.Now = app.Now
				app.CodexUsage.OAuth = codex.OAuthConfig{Issuer: server.URL, ClientID: "test"}
				app.CodexUsage.UsageURL, app.CodexUsage.ResetCreditsURL = server.URL+"/usage", server.URL+"/credits"
				code := app.Run(append([]string{"codex"}, args...))
				if code != want {
					t.Fatalf("%s %s: exit=%d want %d", mode, args[0], code, want)
				}
				if args[0] == "reset-pending" && (before != requests.Load() || shouldCheckForUpdates("codex", args)) {
					t.Error("offline recovery attempted network access")
				}
				if args[len(args)-1] == "--json" {
					doc := decodeTestEnvelope(t, out)
					if (doc.Error != nil) != (want != 0) {
						t.Fatalf("incorrect envelope for %s %s", mode, args[0])
					}
					return string(doc.Data)
				}
				return out.String() + stderr.String()
			}
			if help := run("offline", 0, "reset-pending", "--help"); !strings.Contains(help, "--retire") {
				t.Error("missing retirement help")
			}
			text := run("offline", 0, "reset-pending", "a")
			var status codex.ResetStatus
			must(json.Unmarshal([]byte(run("offline", 0, "reset-pending", "a", "--json")), &status))
			if status.Outcome != "unknown" || status.State != "unbound" || status.Scope != "manual_and_automatic" || status.Confirmation == "" || !status.ProposedUntil.Equal(end) || !strings.Contains(text, "unknown") || !strings.Contains(text, status.Confirmation) || !strings.Contains(text, end.Format(time.RFC3339)) {
				t.Fatal("missing preview details")
			}
			run("before", 1, "reset", "a", "--json")
			run("offline", 1, "reset-pending", "a", "--retire", "wrong", "--json")
			changed := a
			workspace := "different"
			changed.AuthData.AccountID = &workspace
			selectSeat(changed, changed)
			run("offline", 1, "reset-pending", "a", "--retire", status.Confirmation, "--json")
			selectSeat(a, a)
			original, err := os.ReadFile(path)
			must(err)
			if string(original) != string(record) {
				t.Fatal("preview or failed confirmation changed the record")
			}
			text = run("offline", 0, "reset-pending", "a", "--retire", status.Confirmation)
			if !strings.Contains(text, end.Format(time.RFC3339)) || !strings.Contains(text, "unknown") {
				t.Fatal("missing actual deadline")
			}
			retired, err := os.ReadFile(path)
			must(err)
			now = now.Add(time.Hour)
			var repeated codex.ResetStatus
			must(json.Unmarshal([]byte(run("offline", 0, "reset-pending", "a", "--retire", status.Confirmation, "--json")), &repeated))
			if repeated.State != "retired" || repeated.Outcome != "unknown" || !repeated.HoldUntil.Equal(end) {
				t.Fatal("repeat extended hold")
			}
			now = end.Add(-time.Second)
			run("held", 1, "reset", "a", "--json")
			run("held", 1, "rotate", "--no-auto-continue", "--json")
			run("healthy", 0, "rotate", "--no-auto-continue", "--json")
			selectSeat(a, a, b)
			run("alternative", 0, "rotate", "--no-auto-continue", "--json")
			current, err := store.Load()
			must(err)
			if *current.ActiveAccountID != "b" {
				t.Fatal("healthy alternative blocked")
			}
			run("forced", 1, "rotate", "--force", "--no-auto-continue", "--json")
			selectSeat(a, a, b)
			run("other", 0, "rotate", "--no-auto-continue", "--json")
			if otherSends.Load() != 1 {
				t.Fatal("retirement blocked a different seat's reset")
			}
			must(codex.EnableCodexPool(store.CodexHome, gateway.DefaultGatewayURL))
			run("pool", 0, "rotate", "--no-auto-continue", "--json")
			selectSeat(a, a)
			now = end
			if !strings.Contains(run("offline", 0, "reset-pending", "a", "--json"), "hold_elapsed") {
				t.Fatal("expired hold not reported")
			}
			for _, mode := range []string{"missing", "stale", "no-credit"} {
				run(mode, 0, "rotate", "--no-auto-continue", "--json")
			}
			after, err := os.ReadFile(path)
			must(err)
			if string(retired) != string(after) || sends.Load() != 0 {
				t.Fatal("retirement or invalid quota allowed a spend")
			}
			now = now.Add(time.Second)
			run("ready", 0, "rotate", "--no-auto-continue", "--json")
			run("healthy", 0, "rotate", "--no-auto-continue", "--json")
			run("offline", 1, "reset-pending", "a", "--retire", status.Confirmation, "--json")
			if sends.Load() != 1 {
				t.Fatalf("expected one new request after hold, got %d", sends.Load())
			}
		})
	}
}
