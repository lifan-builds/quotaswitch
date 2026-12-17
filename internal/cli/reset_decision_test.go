// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

type resetFixture struct {
	t                         *testing.T
	store                     *codex.Store
	now                       time.Time
	url, path, shape, outcome string
	healthy, dated            bool
	mu                        sync.Mutex
	attempts                  int
	ops                       map[string]string
	debits                    map[string]bool
	before                    func(string, string, int)
	beforeSave                []byte
}

func newResetFixture(t *testing.T) *resetFixture {
	f := &resetFixture{t: t, store: codex.NewStore(t.TempDir(), t.TempDir()), now: testNow, ops: map[string]string{}, debits: map[string]bool{}}
	f.path = filepath.Join(f.store.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte("slot"))))
	f.signIn("a")
	srv := httptest.NewServer(http.HandlerFunc(f.respond))
	f.url = srv.URL
	t.Cleanup(srv.Close)
	return f
}

func (f *resetFixture) signIn(ws string) {
	a := codex.StoredAccount{ID: "slot", Name: "slot", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccountID: &ws, AccessToken: "fixture", RefreshToken: "unused", IDToken: makeCodexIDTokenAt(f.t, "user@invalid.test", ws, ws, "team", testNow.Add(40*24*time.Hour))}}
	if err := f.store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{a}, ActiveAccountID: &a.ID}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.WriteLiveAuth(a, f.now); err != nil {
		f.t.Fatal(err)
	}
}

func (f *resetFixture) respond(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.Trim(r.URL.Path, "/"), "/", 2)
	if len(parts) != 2 {
		f.t.Error("unexpected request")
		http.NotFound(w, r)
		return
	}
	who, method := parts[0], parts[1]
	f.mu.Lock()
	n := f.attempts
	credit := fmt.Sprintf("credit-%d", len(f.debits)+1)
	if who == "waiting" {
		credit = "credit-2"
	}
	healthy := f.healthy || who == "first" && n > 0
	var outcome string
	if method == "credits/consume" {
		var req map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			f.t.Error(err)
		}
		id, c := req["redeem_request_id"], req["credit_id"]
		if id == "" || c == "" {
			f.t.Error("empty operation")
		}
		f.attempts++
		n = f.attempts
		prior, retry := f.ops[id]
		key := r.Header.Get("ChatGPT-Account-Id") + "/" + c
		if retry && prior != key {
			f.t.Error("credit or workspace changed")
		}
		f.ops[id] = key
		if n == 1 && (f.outcome == "reject" || f.outcome == "reject_http" || f.outcome == "uncertain") {
			outcome = "no_credit"
			if f.outcome == "uncertain" {
				outcome = "unknown"
			}
		} else {
			f.debits[key] = true
			outcome = "reset"
		}
		if retry {
			outcome = "already_redeemed"
		}
	}
	f.mu.Unlock()
	if f.before != nil && who == "waiting" {
		// Publish the sampled data before releasing the in-flight POST.
		defer func() {
			w.(http.Flusher).Flush()
			f.before(who, method, n)
		}()
	} else if f.before != nil {
		f.before(who, method, n)
	}
	switch method {
	case "usage":
		used := 100
		if healthy {
			used = 0
		}
		at := ""
		if f.dated {
			at = fmt.Sprintf(`,"reset_at":%d`, f.now.Add(time.Hour).Unix())
		}
		if f.shape == "short" {
			fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000%s}}}`, used, at)
			return
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800%s}}}`, used, at)
	case "credits":
		fmt.Fprintf(w, `{"available_count":1,"credits":[{"id":%q,"status":"available","is_supported_by_plan":true}]}`, credit)
	case "credits/consume":
		if n == 1 && f.outcome == "lost" {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				f.t.Error(err)
				return
			}
			conn.Close()
			return
		}
		if n == 1 && f.outcome == "reject_http" {
			w.WriteHeader(http.StatusConflict)
		}
		if n == 1 && f.outcome == "write" {
			raw, err := os.ReadFile(f.path)
			var pending struct {
				RequestID string `json:"request_id"`
				Seat      string
				Redeemed  bool
			}
			if err != nil || json.Unmarshal(raw, &pending) != nil || pending.RequestID == "" || pending.Seat == "" || pending.Redeemed {
				f.t.Error("operation was not bound before consume")
			}
			f.mu.Lock()
			f.beforeSave = raw
			f.mu.Unlock()
			if err := os.Chmod(f.store.SwitcherDir, 0500); err != nil {
				f.t.Error(err)
			}
		}
		fmt.Fprintf(w, `{"code":%q,"windows_reset":2}`, outcome)
	default:
		f.t.Error("unexpected refresh")
		http.NotFound(w, r)
	}
}

type resetResult struct {
	code                    int
	body                    string
	state, confirm, outcome string
}

func (f *resetFixture) command(who string, args ...string) func() resetResult {
	if args[0] == "rotate" {
		args = append(args, "--no-auto-continue")
	}
	a, out, _ := newTestEnv(f.t, false).app("")
	a.CodexStore = codex.NewStore(f.store.SwitcherDir, f.store.CodexHome)
	a.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
	a.Now = func() time.Time { return f.now }
	a.CodexUsage = codex.NewUsageClient()
	a.CodexUsage.Now = a.Now
	a.CodexUsage.OAuth = codex.OAuthConfig{Issuer: f.url, ClientID: "test"}
	a.CodexUsage.UsageURL, a.CodexUsage.ResetCreditsURL = f.url+"/"+who+"/usage", f.url+"/"+who+"/credits"
	return func() resetResult {
		code := a.Run(append(append([]string{"codex"}, args...), "--json"))
		var doc struct {
			Data struct{ State, Confirmation, Outcome string }
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			f.t.Error("expected one JSON document")
		}
		return resetResult{code, out.String(), doc.Data.State, doc.Data.Confirmation, doc.Data.Outcome}
	}
}

func (f *resetFixture) run(args ...string) resetResult { return f.command("run", args...)() }

func (f *resetFixture) check(label string, want int) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t.Logf("CHECK %s attempts=%d operations=%d debits=%d", label, f.attempts, len(f.ops), len(f.debits))
	if len(f.debits) != want || len(f.ops) != want {
		f.t.Errorf("%s: expected %d operations", label, want)
	}
}

func TestResetDecisionOvertaken(t *testing.T) {
	for _, order := range []string{"rotate/reset", "reset/rotate", "reset/reset", "rotate/rotate"} {
		for _, dated := range []bool{false, true} {
			for _, during := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/end=%t/during=%t", order, dated, during), func(t *testing.T) {
					f := newResetFixture(t)
					f.dated = dated
					commands := strings.Split(order, "/")
					first := f.command("first", commands[0])
					second := f.command("waiting", commands[1])
					entered, proceed, sampled, answer := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2), make(chan struct{})
					var once sync.Once
					f.before = func(who, method string, n int) {
						if who == "first" && method == "credits/consume" && n == 1 {
							close(entered)
							<-proceed
						}
						if who == "first" && method == "usage" && n == 1 {
							once.Do(func() { t.Log("TRACE first verification healthy") })
						}
						if who == "waiting" && method != "credits/consume" && n < 2 {
							select {
							case <-answer:
								return
							default:
							}
							t.Logf("TRACE waiting %s sampled depleted or next credit with attempts=%d", method, n)
							sampled <- struct{}{}
							if !during {
								<-answer
							}
						}
					}
					one, two := make(chan resetResult, 1), make(chan resetResult, 1)
					wait := func(c chan struct{}) {
						select {
						case <-c:
						case <-time.After(3 * time.Second):
							close(proceed)
							close(answer)
							t.Fatal("order not observed")
						}
					}
					if during {
						go func() { one <- first() }()
						wait(entered)
					}
					go func() { two <- second() }()
					wait(sampled)
					if commands[1] == "reset" {
						wait(sampled)
					}
					if !during {
						go func() { one <- first() }()
						wait(entered)
					}
					close(proceed)
					r1 := <-one
					close(answer)
					r2 := <-two
					t.Logf("TRACE exits %d,%d", r1.code, r2.code)
					f.check("overtaken", 1)
					f.healthy = true
					f.run("rotate")
					f.check("restart", 1)
					f.shape = "short"
					f.healthy = false
					if f.run("reset").code != 0 {
						t.Error("later deliberate five-hour reset rejected")
					}
					f.check("deliberate", 2)
				})
			}
		}
	}
}

func TestResetWorkspaceOwnership(t *testing.T) {
	for _, spend := range []bool{false, true} {
		t.Run(fmt.Sprintf("other-spend=%t", spend), func(t *testing.T) {
			f := newResetFixture(t)
			f.run("rotate")
			f.check("original", 1)
			original, _ := os.ReadFile(f.path)
			f.signIn("b")
			status := f.run("reset-pending", "slot")
			t.Log("other status", status.state)
			if status.outcome == "confirmed" {
				t.Error("misattributed operation")
			}
			if spend {
				if f.run("reset").code != 0 {
					t.Error("independent reset blocked")
				}
			} else {
				f.healthy = true
				f.run("rotate")
			}
			held, _ := os.ReadFile(f.path)
			if string(held) != string(original) {
				t.Error("original receipt overwritten")
			}
			f.healthy = false
			f.signIn("a")
			f.run("rotate")
			want := 1
			if spend {
				want++
			}
			f.check("restored", want)
		})
	}
}

func TestResetConfirmedWithoutEnd(t *testing.T) {
	for _, first := range []string{"rotate", "reset"} {
		for _, next := range []string{"rotate", "reset", "pool"} {
			for _, dated := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/later-end=%t", first, next, dated), func(t *testing.T) {
					f := newResetFixture(t)
					f.run(first)
					f.check("confirmed", 1)
					if next == "pool" {
						if err := codex.EnableCodexPool(f.store.CodexHome, gateway.DefaultGatewayURL); err != nil {
							t.Fatal(err)
						}
					}
					check := next
					if next == "pool" {
						check = "rotate"
					}
					f.run(check)
					f.check("stale", 1)
					f.now = f.now.Add(7*24*time.Hour - time.Nanosecond)
					f.run("reset-pending", "slot")
					f.run(check)
					f.check("before", 1)
					f.now = f.now.Add(time.Nanosecond)
					f.dated = dated
					f.run(check)
					f.check("later", 2)
					f.run(check)
					f.check("later-stale", 2)
				})
			}
		}
	}
}

func TestUndatedConfirmedResetUpgrade(t *testing.T) {
	f := newResetFixture(t)
	if err := os.WriteFile(f.path, []byte(`{"request_id":"old","credit_id":"old","redeemed":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	status := f.run("reset-pending", "slot")
	if status.confirm == "" || status.outcome != "confirmed" || status.state != "confirmed_undated" {
		t.Fatal("missing recovery for undated confirmation")
	}
	if f.run("reset", "slot", "--retry", status.confirm).code == 0 {
		t.Fatal("retried a confirmed operation")
	}
	for _, advance := range []time.Duration{0, 7*24*time.Hour - time.Nanosecond} {
		f.now = testNow.Add(advance)
		r := f.run("reset-pending", "slot", "--retire", status.confirm)
		if r.code != 0 || r.outcome != "confirmed" || r.state != "retired" {
			t.Fatal("lost confirmed status during retirement")
		}
		f.run("rotate")
		f.run("reset")
		f.check("held", 0)
	}
	f.now = f.now.Add(time.Nanosecond)
	f.run("rotate")
	f.check("new period", 1)
}

func TestResetShortWindow(t *testing.T) {
	for _, outcome := range []string{"ok", "lost", "write"} {
		for _, dated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/end=%t", outcome, dated), func(t *testing.T) {
				f := newResetFixture(t)
				f.shape = "short"
				f.dated = dated
				f.outcome = outcome
				result := f.run("reset")
				if err := os.Chmod(f.store.SwitcherDir, 0700); err != nil {
					t.Fatal(err)
				}
				f.check("first", 1)
				status := f.run("reset-pending", "slot")
				t.Logf("TRACE first exit=%d state=%s retry=%t", result.code, status.state, status.confirm != "")
				if outcome == "write" {
					var receipt struct {
						Data struct {
							Redeemed bool
							Errors   []ErrorDoc
						}
					}
					raw, err := os.ReadFile(f.path)
					f.mu.Lock()
					same := string(raw) == string(f.beforeSave)
					f.mu.Unlock()
					if result.code != 1 || err != nil || !same || json.Unmarshal([]byte(result.body), &receipt) != nil || !receipt.Data.Redeemed || len(receipt.Data.Errors) != 1 || receipt.Data.Errors[0].Code != "reset_state_error" {
						t.Fatal("lost confirmation or overwritten pending record")
					}
					t.Log("WRITE first bound, confirmation save denied, stored bytes unchanged, single JSON exit=1 redeemed=true reset_state_error")
				}
				f.run("rotate")
				f.run("reset")
				f.check("immediate", 1)
				if outcome != "ok" {
					if status.state != "retry_pending" || status.confirm == "" {
						t.Error("no accessible retry")
						return
					}
					f.signIn("b")
					if f.run("reset", "slot", "--retry", status.confirm).code == 0 {
						t.Error("cross-workspace retry")
					}
					f.signIn("a")
					if res := f.run("reset", "slot", "--retry", status.confirm); res.code != 0 || res.outcome != "already_redeemed" {
						t.Error("retry failed")
					}
					if f.run("reset", "slot", "--retry", status.confirm).code == 0 {
						t.Error("confirmation reused")
					}
					f.check("retry", 1)
					if f.attempts != 2 {
						t.Error("incorrect retry count")
					}
				}
				f.now = f.now.Add(5 * time.Hour)
				f.run("reset")
				f.check("later", 2)
			})
		}
	}
}

func TestResetRejectionAndUncertainty(t *testing.T) {
	for _, outcome := range []string{"reject", "reject_http", "uncertain"} {
		t.Run(outcome, func(t *testing.T) {
			f := newResetFixture(t)
			f.shape = "short"
			f.outcome = outcome
			result := f.run("reset")
			state := f.run("reset-pending", "slot")
			t.Logf("RESPONSE %s exit=%d outcome=%s state=%s attempts=%d operations=%d debits=%d", outcome, result.code, result.outcome, state.state, f.attempts, len(f.ops), len(f.debits))
			if result.code != 1 || f.attempts != 1 || len(f.debits) != 0 {
				t.Fatal("rejection created a debit")
			}
			if outcome == "uncertain" {
				if state.state != "retry_pending" || state.confirm == "" {
					t.Fatal("unverified response discarded")
				}
				f.now = f.now.Add(8 * 24 * time.Hour)
				f.run("reset")
				if f.attempts != 1 {
					t.Fatal("unknown operation expired")
				}
				return
			}
			if state.state != "none" || result.outcome != "no_credit" {
				t.Fatal("unavailable credit left an unknown operation")
			}
			if f.run("reset", "slot", "--retry=").code == 0 || f.attempts != 1 {
				t.Fatal("empty retry created a spend")
			}
			if f.run("reset", "slot", "--credit", "separate").code != 0 || f.attempts != 2 || len(f.ops) != 2 || len(f.debits) != 1 {
				t.Fatal("deliberate new operation blocked")
			}
		})
	}
}
