// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestResetNativeConfirmedWindow(t *testing.T) {
	for _, shape := range []string{"short", "weekly-only"} {
		for _, access := range []string{"readable", "denied"} {
			t.Run(shape+"/"+access, func(t *testing.T) { testNativeAdmission(t, shape, access) })
		}
	}
	t.Run("other-workspace", func(t *testing.T) { testNativeAdmission(t, "short", "other-workspace") })
}

func TestResetNativeOvertaken(t *testing.T) {
	for _, mode := range []string{"advanced", "unchanged", "expired", "equal"} {
		t.Run(mode, func(t *testing.T) { testNativeAdmission(t, "short", mode) })
	}
}

func TestResetNativeRegressing(t *testing.T) {
	for _, mode := range []string{"regressing", "protected"} {
		t.Run(mode, func(t *testing.T) { testNativeAdmission(t, "short", mode) })
	}
}

// Exercise the actual native handler. Count the upstream independently of
// the HTTP status and inspect headroom after each request.
func testNativeAdmission(t *testing.T, shape, mode string) {
	f := newResetFixture(t)
	start := f.now
	current, seconds := start.Add(5*time.Hour), 18000
	if shape == "weekly-only" {
		current, seconds = start.Add(6*24*time.Hour), 604800
	}
	older := start.Add(time.Hour)
	known := mode == "readable" || mode == "denied" || mode == "other-workspace"
	regression := mode == "regressing" || mode == "protected"
	competing := mode == "advanced" || mode == "unchanged" || mode == "equal"
	switch {
	case known:
		f.shape, f.end = shape, current
		f.run("reset")
	case regression:
		f.retryAfterMiss("short")
	default:
		f.shape, f.healthy, f.end = "weekly-only", true, start.Add(7*24*time.Hour)
		f.run("reset")
		if mode == "unchanged" {
			f.shape, f.end = "short", older
			f.run("rotate")
		}
	}
	f.check("seed", 1)
	receipt := func() []byte {
		t.Helper()
		b, err := os.ReadFile(f.path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := receipt()
	if mode == "other-workspace" {
		f.signIn("b")
	}
	if known {
		var r struct {
			Redeemed bool
			Short    bool      `json:"five_hour"`
			End      time.Time `json:"window_end"`
			Week     time.Time `json:"weekly_observed_end"`
			Five     time.Time `json:"short_observed_end"`
		}
		if json.Unmarshal(before, &r) != nil || !r.Redeemed || r.Short != (shape == "short") || !r.End.Equal(current) || !r.Week.IsZero() || !r.Five.IsZero() {
			t.Fatal("expected known confirmed window without observed history")
		}
	}
	var reads, forwards atomic.Int32
	var restored, expired atomic.Bool
	arrived, release := make(chan struct{}), make(chan struct{})
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reads.Add(1)
		end, used := older, 10.0
		switch {
		case restored.Load():
			end = current
		case mode == "denied" && n == 1:
			if err := os.Chmod(f.path, 0); err != nil {
				t.Error(err)
			}
		case competing:
			if n == 1 {
				close(arrived)
				select {
				case <-release:
				case <-time.After(5 * time.Second):
					t.Error("blocked quota lookup")
				}
			}
			if mode == "equal" {
				end = current
			}
		case regression && (n == 1 || mode == "protected"):
			end, used = current, 98.75
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%.2f,"limit_window_seconds":%d,"reset_at":%d}}}`, used, seconds, end.Unix())
	}))
	defer usage.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forwards.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	}))
	defer up.Close()
	s := f.native()
	s.CodexUsage.UsageURL, s.CodexResponsesURL = usage.URL, up.URL
	if mode == "expired" {
		// Hold the real operation lock across the first lookup. Advance the
		// clock between the preliminary check and locked reconciliation.
		unlock, err := filelock.Acquire(f.path + ".lock")
		if err != nil {
			t.Fatal(err)
		}
		var signaled atomic.Bool
		s.CodexUsage.Now = func() time.Time {
			if reads.Load() > 0 && signaled.CompareAndSwap(false, true) {
				close(arrived)
				return start
			}
			if expired.Load() {
				return older
			}
			return start
		}
		go func() {
			select {
			case <-arrived:
				expired.Store(true)
			case <-time.After(5 * time.Second):
				t.Error("missing preliminary check")
			}
			unlock()
		}()
	}
	check := func(step string, code int, last int32) {
		t.Helper()
		pct, hit := s.Pool.SeatHeadroom(gateway.BackendCodex, "slot")
		sent := forwards.Load() - last
		t.Logf("ADMISSION %s status=%d cache=%t pct=%d forwarded=%d reads=%d", step, code, hit, pct, sent, reads.Load())
		want, headroom, posts := 429, 0, int32(0)
		if step == "restored" || mode == "equal" || mode == "other-workspace" {
			want, headroom, posts = 200, 90, 1
		} else if mode == "protected" {
			headroom = 1
		}
		if code != want || !hit || pct != headroom || sent != posts {
			t.Error("wrong native response, cached headroom or upstream count")
		}
	}
	var first int
	if competing {
		f.shape, f.end, f.healthy = "short", current, true
		rotate := f.command("first", "rotate")
		done := make(chan int, 1)
		go func() { done <- f.route(s) }()
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("missing native usage GET")
		}
		if rotate().code != 0 {
			t.Error("competing rotation failed")
		}
		before = receipt()
		close(release)
		first = <-done
	} else {
		first = f.route(s)
	}
	check("first", first, 0)
	sent := forwards.Load()
	firstReads := reads.Load()
	check("repeat", f.route(s), sent)
	if mode != "protected" && mode != "equal" && mode != "other-workspace" && reads.Load() != firstReads {
		t.Error("blocked repeat bypassed the cached refusal")
	}
	if mode == "denied" {
		_, err := os.ReadFile(f.path)
		if err := os.Chmod(f.path, 0600); err != nil {
			t.Fatal(err)
		}
		if err == nil {
			t.Skip("host can read mode-000 files")
		} else if !os.IsPermission(err) {
			t.Fatal("receipt read denial unavailable")
		}
	}
	after := receipt()
	short, _ := f.observedEnds()
	same := bytes.Equal(before, after)
	t.Logf("RECEIPT same=%t newest_short=%t", same, short.Equal(current))
	if !regression && !same || (regression || competing) && !short.Equal(current) {
		t.Error("lost confirmed receipt or newest observed date")
	}
	if mode == "regressing" && f.run("reset-pending", "slot").state != "redeemed" {
		t.Error("stale sample cleared the confirmed receipt")
	}
	f.check("before-recovery", 1)
	if mode == "other-workspace" {
		f.signIn("a")
	}
	f.now = start.Add(11 * time.Minute)
	if mode == "expired" {
		f.now = older.Add(11 * time.Minute)
		s.CodexUsage.Now = s.Pool.Now
	}
	restored.Store(true)
	sent = forwards.Load()
	check("restored", f.route(s), sent)
	if f.run("reset-pending", "slot").state != "none" {
		t.Error("current sample did not recover quota")
	}
	f.check("restored", 1)
}
