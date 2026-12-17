// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestResetUnknownWithStaleLimit(t *testing.T) {
	for _, shape := range []string{"short-due", "weekly"} {
		for _, poll := range []string{"manual", "native", "rotate", "verification"} {
			for _, phase := range []string{"expired", "exact"} {
				t.Run(shape+"/"+poll+"/"+phase, func(t *testing.T) {
					f := newResetFixture(t)
					f.shape, f.outcome = shape, "delayed-failed"
					if poll == "verification" {
						f.outcome = "delayed"
					}
					f.run("reset")
					f.checkMiss()
					preview := f.run("reset-pending", "slot")
					confirmed := f.now
					f.end = confirmed
					if phase == "expired" {
						f.end = confirmed.Add(-time.Minute)
					}
					if r := f.run("reset", "slot", "--retry", preview.confirm); r.outcome != "reset" {
						t.Fatal("expected first acceptance")
					}
					f.check("confirmed", 1)
					receipt := func(step string, unknown bool, end time.Time) string {
						t.Helper()
						raw, err := os.ReadFile(f.path)
						if err != nil {
							t.Fatal(err)
						}
						var saved struct {
							At      *time.Time `json:"confirmed_at"`
							End     *time.Time `json:"window_end"`
							Unknown bool       `json:"period_unknown"`
							Short   bool       `json:"five_hour"`
						}
						if json.Unmarshal(raw, &saved) != nil {
							t.Fatal("malformed marker")
						}
						status := f.run("reset-pending", "slot")
						match := strings.Contains(status.body, end.Format(time.RFC3339Nano))
						t.Logf("UNVERIFIED %s state=%s unknown=%t deadline_match=%t saved_end=%t short=%t original_confirmation=%t", step, status.state, saved.Unknown, match, saved.End != nil, saved.Short, saved.At != nil && saved.At.Equal(confirmed))
						if status.state != "redeemed" || saved.Unknown != unknown || !match || saved.End != nil || saved.At == nil || !saved.At.Equal(confirmed) || !unknown && saved.Short != (shape == "short-due") {
							t.Error("incorrect period, end or confirmation time")
						}
						return string(raw)
					}
					fallback := confirmed.Add(7 * 24 * time.Hour)
					original := receipt("after-retry", true, fallback)
					switch poll {
					case "native":
						if f.route(f.native()) != 429 {
							t.Error("invalid native decision")
						}
					case "rotate":
						f.run("rotate")
					}
					if marker := receipt("after-observation", true, fallback); marker != original {
						t.Error("stale observation changed marker")
					}
					f.run("reset")
					f.check("stale-manual", 1)
					if marker := receipt("after-reopen", true, fallback); marker != original {
						t.Error("stale manual request changed marker")
					}
					// Exercise the bounded fallback before and after the fresh reading.
					// The next valid observation may omit its end.
					f.now = confirmed.Add(time.Hour)
					end := fallback
					if shape == "short-due" {
						end = confirmed.Add(5 * time.Hour)
					}
					f.end = time.Time{}
					if phase == "exact" {
						f.end = end
					}
					f.run("reset")
					f.check("corrected", 1)
					receipt("fresh", false, end)
					f.now = end.Add(-time.Nanosecond)
					f.run("reset")
					f.check("before", 1)
					f.now = end
					f.end = end.Add(end.Sub(confirmed))
					f.run("reset")
					f.check("eligible", 2)
					f.run("reset")
					f.check("repeat", 2)
				})
			}
		}
	}
}

func TestResetOrderedRecovery(t *testing.T) {
	for _, poll := range []string{"native", "rotate", "verification"} {
		for _, intervening := range []bool{false, true} {
			t.Run(poll+map[bool]string{true: "/short", false: "/direct"}[intervening], func(t *testing.T) {
				f := newResetFixture(t)
				first, recovered := f.now.Add(time.Hour), f.now.Add(7*24*time.Hour)
				f.end = first
				if poll == "verification" {
					f.outcome = "delayed"
					f.run("reset")
					pending := f.run("reset-pending", "slot")
					f.checkMiss()
					f.healthy, f.end = true, recovered
					f.run("reset", "slot", "--retry", pending.confirm)
				} else {
					f.retryAfterMiss("weekly")
					f.healthy, f.end = true, recovered
					if poll == "native" {
						if f.route(f.native()) != 200 {
							t.Error("healthy quota blocked")
						}
					} else {
						f.run("rotate")
					}
				}
				f.check("healthy", 1)
				history := func(step string) {
					raw, err := os.ReadFile(f.path)
					if err != nil {
						t.Fatal(err)
					}
					var record struct {
						Short  bool       `json:"five_hour"`
						Window *time.Time `json:"window_end"`
						Weekly *time.Time `json:"weekly_observed_end"`
					}
					if json.Unmarshal(raw, &record) != nil {
						t.Fatal("malformed history")
					}
					if !record.Short && record.Window != nil {
						record.Weekly = record.Window
					}
					saved := record.Weekly != nil && record.Weekly.Equal(recovered)
					t.Logf("HISTORY %s preserved_weekly=%t", step, saved)
					if !saved {
						t.Error("newer weekly observation lost")
					}
				}
				history("recovered")
				want := 1
				if intervening {
					f.shape, f.end, f.healthy = "short", time.Time{}, false
					if f.run("reset").code != 0 {
						t.Error("deliberate short use blocked")
					}
					want++
					f.check("deliberate-short", want)
					f.healthy = true
					f.run("rotate")
					history("after-short")
				}
				f.shape, f.end, f.healthy = "weekly", first, false
				f.run("rotate")
				f.check("old-window", want)
				if f.route(f.native()) != 429 {
					t.Error("accepted depleted reading")
				}
				f.check("old-reopened", want)
				f.now = f.now.Add(time.Hour)
				f.end = recovered
				f.run("rotate")
				f.check("genuine-week", want+1)
				f.run("rotate")
				f.check("genuine-repeat", want+1)
			})
		}
	}
}

func TestResetUnverifiedFallbackDoesNotDateAStaleWindow(t *testing.T) {
	f := newResetFixture(t)
	f.retryAfterMiss("short-due")
	f.end = f.now
	f.now = f.now.Add(7 * 24 * time.Hour)
	f.run("reset")
	f.check("elapsed-stale", 1)
	if !strings.Contains(f.run("reset-pending", "slot").body, `"period_unknown": true`) {
		t.Error("identified a period from stale data")
	}
	f.end = f.now.Add(5 * time.Hour)
	f.run("reset")
	f.check("elapsed-fresh", 2)
}

func TestResetOrderedShortRecovery(t *testing.T) {
	f := newResetFixture(t)
	first, recovered := f.now.Add(time.Hour), f.now.Add(5*time.Hour)
	f.end = first
	f.retryAfterMiss("short-due")
	f.healthy, f.end = true, recovered
	f.run("rotate")
	f.check("both-healthy", 1)
	f.shape, f.healthy, f.end = "weekly-only", false, f.now.Add(6*24*time.Hour)
	f.run("rotate")
	f.check("weekly-eligible", 2)
	f.healthy, f.end = true, f.now.Add(7*24*time.Hour)
	f.run("rotate")
	f.shape, f.healthy, f.end = "short", false, first
	f.run("reset")
	f.check("old-short", 2)
	f.end = recovered
	f.run("reset")
	f.check("current-short", 3)
}
