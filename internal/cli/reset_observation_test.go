// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func (f *resetFixture) observedEnds() (short, week time.Time) {
	f.t.Helper()
	raw, err := os.ReadFile(f.path)
	var h struct {
		Short time.Time `json:"short_observed_end"`
		Week  time.Time `json:"weekly_observed_end"`
	}
	if err != nil || json.Unmarshal(raw, &h) != nil {
		f.t.Fatal("missing reset history")
	}
	return h.Short, h.Week
}

// A poll can advance one limit even if the other reading is out of date.
func TestResetMixedObservation(t *testing.T) {
	testMixedObservation(t, "rotate", "native", "native-depleted")
}

func TestResetMixedBoundary(t *testing.T) {
	testMixedObservation(t, "exact", "expired")
}

func testMixedObservation(t *testing.T, modes ...string) {
	for _, advance := range []string{"weekly-only", "short"} {
		for _, via := range modes {
			t.Run(advance+"/"+via, func(t *testing.T) {
				f := newResetFixture(t)
				short, week := f.now.Add(5*time.Hour), f.now.Add(6*24*time.Hour)
				f.shape, f.end, f.healthy = "short", short, true
				future := week
				if advance == "short" {
					f.shape, f.end, future = "weekly-only", week, short
				}
				f.run("reset")
				f.check("seed", 1)
				early := f.now.Add(time.Hour)
				used, want := 10, 200
				if via != "rotate" && via != "native" {
					f.healthy, used, want = false, 100, 429
				}
				switch via {
				case "expired":
					early = f.now.Add(-time.Minute)
				case "exact":
					early = f.now
				}
				original := f.url
				if advance == "weekly-only" {
					f.shape, f.end = "short-due", early
				} else {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !strings.HasSuffix(r.URL.Path, "/usage") {
							t.Error("unexpected send")
							http.Error(w, "", 500)
							return
						}
						fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":%d}}}`, short.Unix(), used, early.Unix())
					}))
					defer srv.Close()
					f.url = srv.URL
				}
				observe := func() {
					if via != "rotate" {
						if code := f.route(f.native()); code != want {
							t.Errorf("mixed usage returned %d, want %d", code, want)
						}
					} else if f.run("rotate").code != 0 {
						t.Error("healthy rotation failed")
					}
				}
				observe()
				f.checkObservationRepeat(observe, short, week)
				f.url = original
				f.checkObservationEligibility(advance, future)
			})
		}
	}
}

func (f *resetFixture) checkObservationRepeat(repeat func(), wantShort, wantWeek time.Time) {
	f.t.Helper()
	before, err := os.Stat(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	repeat()
	after, err := os.Stat(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	short, week := f.observedEnds()
	f.t.Logf("OBSERVATION short_match=%t weekly_match=%t same_file=%t", short.Equal(wantShort), week.Equal(wantWeek), os.SameFile(before, after))
	if !short.Equal(wantShort) || !week.Equal(wantWeek) || !os.SameFile(before, after) {
		f.t.Error("newest observations lost or identical data rewritten")
	}
}

func (f *resetFixture) checkObservationEligibility(shape string, end time.Time) {
	f.t.Helper()
	action := "rotate"
	if shape == "short" {
		action = "reset"
	}
	f.shape, f.healthy, f.end = shape, false, f.now.Add(time.Hour)
	f.run(action)
	f.check("older-reopened", 1)
	f.end = end
	f.run(action)
	f.check("genuine", 2)
	f.run(action)
	f.check("genuine-repeat", 2)
}

func TestResetOverlappingObservations(t *testing.T) {
	testResetOverlap(t, true, false)
}

func TestResetConfirmedOverlap(t *testing.T) {
	testResetOverlap(t, false, false)
}

func TestResetRegressingSecondRead(t *testing.T) {
	testResetOverlap(t, false, true)
}

func testResetOverlap(t *testing.T, completed, regress bool) {
	for _, advance := range []string{"weekly-only", "short"} {
		for _, order := range []string{"older-first", "later-first"} {
			t.Run(advance+"/"+order, func(t *testing.T) {
				f := newResetFixture(t)
				f.shape = "short"
				elapsed, duration, seconds := 5*time.Hour, 7*24*time.Hour, 604800
				if advance == "short" {
					f.shape, elapsed, duration, seconds = "weekly-only", duration, elapsed, 18000
				}
				f.run("reset")
				f.healthy = true
				if completed {
					f.run("rotate")
				}
				f.now = f.now.Add(elapsed)
				f.check("initial", 1)
				state := f.run("reset-pending", "slot").state
				if completed && state != "none" || !completed && state != "redeemed" {
					t.Fatal("wrong starting receipt")
				}
				early, future := f.now.Add(time.Hour), f.now.Add(duration)
				ends := [2]time.Time{early, future}
				if order == "later-first" {
					ends[0], ends[1] = future, early
				}
				both := make(chan struct{}, 2)
				release := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
				original := f.url
				var reads [2]atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					i := 0
					if r.URL.Path == "/second/usage" {
						i = 1
					} else if r.URL.Path != "/first/usage" {
						t.Error("unexpected send")
						http.Error(w, "", 500)
						return
					}
					if reads[i].Add(1) == 1 {
						both <- struct{}{}
					}
					select {
					case <-release[i]:
					case <-r.Context().Done():
						return
					case <-time.After(5 * time.Second):
						t.Error("observation blocked")
						return
					}
					end := ends[i]
					if regress && reads[i].Load() > 1 {
						end = early
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":%d,"reset_at":%d}}}`, seconds, end.Unix())
				}))
				defer srv.Close()
				f.url = srv.URL
				done := [2]chan resetResult{make(chan resetResult, 1), make(chan resetResult, 1)}
				for i, run := range []func() resetResult{f.command("first", "rotate"), f.command("second", "rotate")} {
					go func() { done[i] <- run() }()
				}
				for range 2 {
					select {
					case <-both:
					case <-time.After(3 * time.Second):
						t.Fatal("poll did not reach usage lookup")
					}
				}
				for i := range 2 {
					close(release[i])
					if (<-done[i]).code != 0 {
						t.Error("healthy poll failed")
					}
					short, week := f.observedEnds()
					saved := week
					if advance == "short" {
						saved = short
					}
					want := future
					if i == 0 {
						want = ends[0]
					}
					t.Logf("OVERLAP response=%d latest_saved=%t reads=%d prior=%s", i+1, saved.Equal(want), reads[i].Load(), state)
					if !completed && i == 0 && reads[i].Load() != 2 {
						t.Error("expected under-lock quota verification")
					}
					if !saved.Equal(want) {
						t.Error("lost newer observation")
					}
				}
				f.url = original
				f.shape, f.end = advance, future
				var short, week time.Time
				if advance == "short" {
					short = future
				} else {
					week = future
				}
				// Reopening with an equal or older healthy sample must not repair or
				// replace the file before checking stale depletion.
				f.checkObservationRepeat(func() { f.end = early; f.run("rotate") }, short, week)
				f.checkObservationEligibility(advance, future)
			})
		}
	}
}

func TestResetObservationOvertaken(t *testing.T) {
	testResetOvertaken(t, "completed", "confirmed", "pending", "workspace")
}

func TestResetMixedWorkspaceChanged(t *testing.T) {
	testResetOvertaken(t, "mixed", "mixed-expired")
}

func testResetOvertaken(t *testing.T, changes ...string) {
	for _, change := range changes {
		t.Run(change, func(t *testing.T) {
			f := newResetFixture(t)
			f.shape, f.healthy = "short", true
			mixed := strings.HasPrefix(change, "mixed")
			if mixed {
				f.shape, f.end = "weekly-only", f.now.Add(6*24*time.Hour)
			}
			f.run("reset")
			data, err := f.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			account := data.Accounts[0]
			entered, resume := make(chan struct{}, 1), make(chan struct{})
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if reads.Add(1) == 1 {
					entered <- struct{}{}
				}
				select {
				case <-resume:
				case <-r.Context().Done():
					return
				}
				if mixed {
					end := f.now.Add(time.Hour)
					if change == "mixed-expired" {
						end = f.now.Add(-time.Minute)
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_at":%d}}}`, f.now.Add(5*time.Hour).Unix(), end.Unix())
				} else {
					fmt.Fprintf(w, `{"rate_limit":{"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":%d}}}`, f.now.Add(7*24*time.Hour).Unix())
				}
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := codex.NewUsageClient()
			client.Now = func() time.Time { return f.now }
			client.UsageURL, client.ResetCreditsURL = srv.URL, srv.URL
			client.OAuth = codex.OAuthConfig{Issuer: srv.URL, ClientID: "test"}
			done := make(chan error, 1)
			go func() {
				_, _, err := client.FetchUsageWithAutoReset(ctx, codex.NewStore(f.store.SwitcherDir, f.store.CodexHome), account, false)
				done <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("initial observation missing")
			}
			f.healthy = change == "completed"
			if change == "pending" {
				f.outcome = "delayed-lost"
			}
			if change == "workspace" || mixed {
				f.signIn("b")
			}
			f.run("reset")
			f.check("replacement", 2)
			files, err := filepath.Glob(f.path + "*")
			if err != nil {
				t.Fatal(err)
			}
			before := map[string]string{}
			for _, name := range files {
				if strings.HasSuffix(name, ".lock") {
					continue
				}
				b, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				before[name] = string(b)
			}
			if (change == "workspace" || mixed) && (len(before) != 2 || before[f.path] == "") {
				t.Fatal("expected both workspace receipts")
			}
			close(resume)
			if err := <-done; err != nil {
				t.Error(err)
			}
			unchanged := true
			for name, raw := range before {
				b, err := os.ReadFile(name)
				if err != nil || raw != string(b) {
					unchanged = false
					t.Error("overtaken observation changed a receipt")
				}
			}
			f.check("after-stale-return", 2)
			t.Logf("OVERTAKEN %s unchanged=%t reads=%d receipts=%d", change, unchanged, reads.Load(), len(before))
			if mixed {
				if reads.Load() != 2 {
					t.Error("missing second usage sample")
				}
				f.signIn("a")
				short, week := f.observedEnds()
				if !short.IsZero() || !week.Equal(f.end) {
					t.Error("returned workspace retained stale observation")
				}
				f.shape = "short"
				f.end = f.now.Add(time.Hour)
				f.run("reset")
				f.check("return-to-original", 3)
				f.run("reset")
				f.check("return-repeat", 3)
			}
		})
	}
}
