// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResetUnknownRegressingRead(t *testing.T) {
	for _, kind := range []string{"weekly-only", "short"} {
		for _, order := range []string{"later-first", "older-first", "unavailable", "expired"} {
			t.Run(kind+"/"+order, func(t *testing.T) {
				f := newResetFixture(t)
				f.shape, f.outcome, f.dated = kind, "delayed-failed", true
				if kind == "weekly-only" {
					f.shape = "weekly"
				}
				f.run("reset")
				f.checkMiss()
				f.now = f.now.Add(time.Hour + time.Minute)
				preview := f.run("reset-pending", "slot")
				if r := f.run("reset", "slot", "--retry", preview.confirm); r.outcome != "reset" {
					t.Fatal("first confirmation missing")
				}
				if !strings.Contains(f.run("reset-pending", "slot").body, `"period_unknown": true`) {
					t.Fatal("period must start unknown")
				}
				f.check("unknown", 1)
				f.shape = kind
				period, seconds, action := 7*24*time.Hour, 604800, "rotate"
				if kind == "short" {
					period, seconds, action = 5*time.Hour, 18000, "reset"
				}
				early, future := f.now.Add(time.Hour), f.now.Add(period)
				var reads atomic.Int32
				savedURL := f.url
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.HasSuffix(r.URL.Path, "/usage") {
						t.Error("unexpected reset during observation")
						http.Error(w, "", 500)
						return
					}
					n := reads.Add(1)
					end := future
					if n == 2 && order == "unavailable" {
						http.Error(w, "unavailable", 503)
						return
					}
					if n == 2 && order == "expired" {
						end = f.now
					} else if (n == 1) == (order == "older-first") {
						end = early
					}
					fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":%d,"reset_at":%d}}}`, seconds, end.Unix())
				}))
				defer srv.Close()
				f.url = srv.URL
				f.run("rotate")
				f.url = savedURL
				short, week := f.observedEnds()
				got, other := week, short
				if kind == "short" {
					got, other = short, week
				}
				t.Logf("UNKNOWN reads=%d latest=%t other_empty=%t", reads.Load(), got.Equal(future), other.IsZero())
				if reads.Load() != 2 || !got.Equal(future) || !other.IsZero() {
					t.Error("wrong observed limits")
				}
				if order != "older-first" && !strings.Contains(f.run("reset-pending", "slot").body, `"period_unknown": true`) {
					t.Error("regressing or unavailable verification identified a historical period")
				}
				f.end = early
				f.run(action)
				f.check("unknown-stale", 1)
				f.end, f.healthy = future, true
				f.run("rotate")
				f.check("current-healthy", 1)
				if f.run("reset-pending", "slot").state != "none" {
					t.Error("current healthy usage did not recover the receipt")
				}
				f.healthy = false
				f.run(action)
				f.check("current-due", 2)
				f.run(action)
				f.check("current-repeat", 2)
				if f.attempts != 3 {
					t.Error("unexpected retry")
				}
			})
		}
	}
}

// The initial and locked preflight can disagree about the other limit
// even before this workspace has its first receipt.
func TestResetFirstObservation(t *testing.T) {
	for _, order := range []string{"later-first", "older-first"} {
		t.Run(order, func(t *testing.T) {
			f := newResetFixture(t)
			short, week := f.now.Add(5*time.Hour), f.now.Add(6*24*time.Hour)
			var reads atomic.Int32
			original := f.url
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/usage") {
					f.respond(w, r)
					return
				}
				n := reads.Add(1)
				if n > 2 {
					fmt.Fprintf(w, `{"rate_limit":{"secondary_window":{"limit_window_seconds":604800,"used_percent":10,"reset_at":%d}}}`, week.Unix())
					return
				}
				end := short
				if (n == 1) == (order == "older-first") {
					end = f.now.Add(time.Hour)
				}
				fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"limit_window_seconds":18000,"used_percent":10,"reset_at":%d},"secondary_window":{"limit_window_seconds":604800,"used_percent":100,"reset_at":%d}}}`, end.Unix(), week.Unix())
			}))
			defer srv.Close()
			f.url = srv.URL
			if f.run("rotate").code != 0 {
				t.Fatal("initial weekly reset failed")
			}
			f.url = original
			f.check("first-week", 1)
			gotShort, gotWeek := f.observedEnds()
			t.Logf("FIRST reads=%d newest_short=%t newest_week=%t", reads.Load(), gotShort.Equal(short), gotWeek.Equal(week))
			if reads.Load() != 3 || !gotShort.Equal(short) || !gotWeek.Equal(week) {
				t.Error("initial weekly operation lost an observed limit")
			}
			f.checkObservationEligibility("short", short)
		})
	}
}
