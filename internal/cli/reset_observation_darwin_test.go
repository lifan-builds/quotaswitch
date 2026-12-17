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
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"golang.org/x/sys/unix"
)

// A file flag denies replacement of just the active receipt, leaving the
// slot lock, peer receipt and the roster writable throughout the command.
func TestResetObservationSaveError(t *testing.T) {
	testResetHistoryFailure(t, false)
}

func TestResetObservationRereadError(t *testing.T) {
	testResetHistoryFailure(t, true)
}

func testResetHistoryFailure(t *testing.T, reread bool) {
	for _, mode := range []string{"rotate", "native", "confirmed", "usage-error", "depleted", "pending-write"} {
		t.Run(mode, func(t *testing.T) {
			f := newResetFixture(t)
			f.shape = "short"
			f.run("reset")
			f.healthy = true
			if mode != "confirmed" {
				f.run("rotate")
			}
			f.check("seed", 1)
			f.now = f.now.Add(5 * time.Hour)
			data, err := f.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			b := rotationSeat(t, "b")
			b.AuthData.IDToken = makeCodexIDTokenAt(t, "peer@invalid.test", "b", "b", "team", f.now.Add(24*time.Hour))
			data.Accounts = append(data.Accounts, b)
			if err = f.store.Save(data); err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(f.path)
			if err != nil {
				t.Fatal(err)
			}
			if !reread {
				err = unix.Chflags(f.path, unix.UF_IMMUTABLE)
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := unix.Chflags(f.path, 0); err != nil {
					t.Error(err)
				}
			})
			peer := filepath.Join(f.store.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte("b"))))
			if err = backup.WriteFileAtomic(peer, []byte(`{"request_id":""}`), 0600); err != nil {
				t.Fatal("peer must remain writable")
			}
			if !reread {
				if err = backup.WriteFileAtomic(f.path, []byte("{}"), 0600); err == nil {
					t.Fatal("active history must be immutable")
				}
			}
			var denyRead sync.Once
			var mu sync.Mutex
			var attempts, stops int
			ops, debits := map[string]bool{}, map[string]bool{}
			future := f.now.Add(6 * 24 * time.Hour)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				id := r.Header.Get("ChatGPT-Account-Id")
				switch {
				case strings.HasSuffix(r.URL.Path, "/usage"):
					if id == "a" && reread {
						denyRead.Do(func() {
							if e := os.Chmod(f.path, 0); e != nil {
								t.Error(e)
							}
							if _, e := os.ReadFile(f.path); !os.IsPermission(e) {
								t.Error("reread should be denied")
							}
							if e := backup.WriteFileAtomic(peer, []byte(`{"request_id":""}`), 0600); e != nil {
								t.Error(e)
							}
						})
					}
					if id == "a" && mode == "usage-error" {
						http.Error(w, "unavailable", 503)
						return
					}
					week := 10
					if id == "b" && !debits["b"] || id == "a" && (mode == "depleted" || mode == "pending-write") {
						week = 100
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":10},"secondary_window":{"limit_window_seconds":604800,"used_percent":%d,"reset_at":%d}}}`, week, future.Unix())
				case strings.HasSuffix(r.URL.Path, "/credits"):
					fmt.Fprint(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
				case strings.HasSuffix(r.URL.Path, "/consume"):
					var req map[string]string
					if json.NewDecoder(r.Body).Decode(&req) != nil || req["redeem_request_id"] == "" {
						t.Error("missing request")
					}
					attempts++
					ops[req["redeem_request_id"]] = true
					debits[id] = true
					fmt.Fprint(w, `{"code":"reset","windows_reset":2}`)
				default:
					t.Error("unexpected request")
				}
			}))
			defer srv.Close()
			f.url = srv.URL
			warned := false
			call := func() int {
				warned = false
				if mode == "native" || mode == "usage-error" || mode == "depleted" {
					s := f.native()
					s.Logf = func(format string, _ ...any) {
						if strings.Contains(format, "reset_history_update_failed") {
							warned = true
						}
					}
					s.Pool.UpdateCodexSeatHeadroom("b", 0, true)
					return f.route(s)
				}
				if mode == "pending-write" {
					return f.run("reset").code
				}
				a, out, stderr := newTestEnv(t, false).app("")
				a.JSON = true
				a.Now = func() time.Time { return f.now }
				a.CodexStore = codex.NewStore(f.store.SwitcherDir, f.store.CodexHome)
				a.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{CLIPIDs: []int{777777}} }, StopCLI: func([]int) error { stops++; return nil }}
				a.CodexUsage = codex.NewUsageClient()
				a.CodexUsage.Now = a.Now
				a.CodexUsage.OAuth = codex.OAuthConfig{Issuer: srv.URL, ClientID: "test"}
				a.CodexUsage.UsageURL, a.CodexUsage.ResetCreditsURL = srv.URL+"/usage", srv.URL+"/credits"
				result := a.rotateCodexWithOptions(true, false, false, true, false)
				warned = strings.Contains(stderr.String(), "could not update local reset history")
				if !strings.Contains(out.String(), "active_healthy") || result.Rotated || result.ResetRedeemed {
					t.Error("healthy active seat was bypassed")
				}
				return result.ExitCode
			}
			code := call()
			healthy := mode == "rotate" || mode == "native" || mode == "confirmed"
			if reread {
				if healthy && warned {
					again := call()
					t.Logf("DENIED-REPEAT %s code=%d reported=%t", mode, again, warned)
					if again != code || !warned {
						t.Error("an unreadable receipt displaced the healthy observation on repeat")
					}
				}
				if _, e := os.ReadFile(f.path); !os.IsPermission(e) {
					t.Fatal("active history was not denied throughout")
				}
				if err = os.Chmod(f.path, 0600); err != nil {
					t.Fatal(err)
				}
			}
			saved, err := os.ReadFile(f.path)
			if err != nil || string(saved) != string(original) {
				t.Fatal("failed replacement changed history")
			}
			data, err = f.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			active := data.ActiveAccountID != nil && *data.ActiveAccountID == "slot"
			want := map[string]int{"rotate": 0, "native": 200, "confirmed": 0, "usage-error": 503, "depleted": 503, "pending-write": 1}[mode]
			mu.Lock()
			t.Logf("DENIED %s code=%d active=%t stops=%d attempts=%d operations=%d debits=%d peer_writable=true", mode, code, active, stops, attempts, len(ops), len(debits))
			t.Logf("WARNING %s reported=%t", mode, warned)
			if code != want || !active || stops != 0 || attempts != 0 || warned != healthy {
				t.Error("wrong result under write failure")
			}
			mu.Unlock()
			if err = unix.Chflags(f.path, 0); err != nil {
				t.Fatal(err)
			}
			if healthy {
				if call() != want || warned {
					t.Error("second healthy observation failed")
				}
				_, week := f.observedEnds()
				t.Logf("RESTORED %s weekly_saved=%t", mode, week.Equal(future))
				if !week.Equal(future) {
					t.Error("observation not retried")
				}
			}
		})
	}
}

func TestResetNativeReceiptDenied(t *testing.T) {
	for _, access := range []string{"readable", "denied"} {
		for _, kind := range []string{"future", "exact", "expired", "undated", "older"} {
			t.Run(access+"/"+kind, func(t *testing.T) {
				f := newResetFixture(t)
				f.retryAfterMiss("short")
				f.healthy = true
				latest := f.now.Add(5 * time.Hour)
				switch kind {
				case "future":
					f.end = f.now.Add(time.Second)
				case "exact":
					f.end = f.now
				case "expired":
					f.end = f.now.Add(-time.Second)
				case "older":
					// A failed recheck leaves a confirmed unknown period with
					// an independent, verified five-hour observation.
					var n atomic.Int32
					seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						if n.Add(1) == 1 {
							fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":5,"reset_at":%d}}}`, latest.Unix())
							return
						}
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
					}))
					defer seed.Close()
					original := f.url
					f.url = seed.URL
					f.run("rotate")
					f.url = original
					if n.Load() != 2 {
						t.Fatal("expected failed locked check")
					}
					short, _ := f.observedEnds()
					if !short.Equal(latest) {
						t.Fatal("missing earlier observation")
					}
					f.end = f.now.Add(time.Hour)
				}
				before, err := os.ReadFile(f.path)
				if err != nil {
					t.Fatal(err)
				}
				var reads, forwards, warnings atomic.Int32
				deny := access == "denied"
				f.before = func(who, method string, _ int) {
					if who == "native" && method == "usage" && reads.Add(1) == 1 && deny {
						if err := os.Chmod(f.path, 0); err != nil {
							t.Error(err)
						}
					}
				}
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					forwards.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
				}))
				defer up.Close()
				s := f.native()
				check := func(step string, allow, cached bool) {
					t.Helper()
					s.CodexResponsesURL = up.URL
					s.Logf = func(format string, _ ...any) {
						if strings.Contains(format, "reset_history_update_failed") {
							warnings.Add(1)
						}
					}
					r, u, w := reads.Load(), forwards.Load(), warnings.Load()
					code := f.route(s)
					left, hit := s.Pool.SeatHeadroom(gateway.BackendCodex, "slot")
					got, sent, warned := reads.Load()-r, forwards.Load()-u, warnings.Load()-w
					t.Logf("FRESH %s code=%d cached=%t headroom=%d reads=%d forwarded=%d warnings=%d", step, code, hit, left, got, sent, warned)
					if !hit || (got == 0) != cached || allow && (code != 200 || left <= 0 || sent != 1) || !allow && (code != 429 || left != 0 || sent != 0) {
						t.Error("incorrect native route or cache")
					}
					if allow && (warned == 1) != (deny && step != "restored") {
						t.Error("incorrect history warning")
					}
				}
				allow := kind == "future" || kind == "undated"
				check("first", allow, false)
				check("repeat", allow, !allow)
				if kind == "future" {
					// A cached positive check must not outlive the actual limit.
					f.now = f.end
					check("crossed", false, false)
					check("crossed-repeat", false, true)
					allow = false
				}
				if deny {
					if _, e := os.ReadFile(f.path); !os.IsPermission(e) {
						t.Fatal("receipt should be unreadable")
					}
					if kind != "older" {
						s = f.native()
						check("reopen", allow, false)
					}
					if err := os.Chmod(f.path, 0600); err != nil {
						t.Fatal(err)
					}
					after, err := os.ReadFile(f.path)
					if err != nil || string(before) != string(after) {
						t.Fatal("receipt changed under read denial")
					}
				}
				f.now = f.now.Add(11 * time.Minute)
				f.end = f.now.Add(5 * time.Hour)
				check("restored", true, false)
				if f.run("reset-pending", "slot").state != "none" {
					t.Error("current quota did not recover receipt")
				}
				f.check("fresh-repeat", 1)
			})
		}
	}
}
