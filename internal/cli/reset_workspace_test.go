// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestResetUndatedRecovery(t *testing.T) {
	for _, shape := range []string{"short", "weekly-only"} {
		t.Run(shape, func(t *testing.T) {
			f := newResetFixture(t)
			end := f.now.Add(5 * time.Hour)
			if shape == "weekly-only" {
				end = f.now.Add(6 * 24 * time.Hour)
			}
			f.shape, f.end = shape, end
			f.run("reset")
			f.check("confirmed", 1)
			if f.run("reset-pending", "slot").state != "redeemed" {
				t.Fatal("missing confirmed receipt")
			}
			f.healthy, f.end = true, time.Time{}
			code := f.route(f.native())
			state := f.run("reset-pending", "slot").state
			short, week := f.observedEnds()
			known := short
			if shape == "weekly-only" {
				known = week
			}
			t.Logf("UNDATED status=%d state=%s retained=%t", code, state, known.Equal(end))
			if code != 200 || state != "none" || !known.Equal(end) {
				t.Error("undated recovery lost the known period")
			}
			f.checkObservationEligibility(shape, end)
		})
	}
}

func TestResetNativeCompanion(t *testing.T) {
	testNativeWorkspace(t, "mixed")
}

func TestResetNativeUnconfirmed(t *testing.T) {
	testNativeWorkspace(t, "pending")
}

func TestResetNativeRebind(t *testing.T) {
	testNativeWorkspace(t, "rebind")
}

func testNativeWorkspace(t *testing.T, mode string) {
	f := newResetFixture(t)
	now := f.now
	short, week := now.Add(5*time.Hour), now.Add(6*24*time.Hour)
	var confirmation string
	switch mode {
	case "mixed":
		f.retryAfterMiss("short")
	case "pending":
		f.shape, f.outcome = "short", "delayed-failed"
		f.run("reset")
		f.checkMiss()
		confirmation = f.run("reset-pending", "slot").confirm
		if confirmation == "" {
			t.Fatal("missing retry confirmation")
		}
	case "rebind":
		f.shape, f.end = "short", short
		f.run("reset")
		f.check("confirmed", 1)
	}
	receipt := func() []byte {
		t.Helper()
		b, err := os.ReadFile(f.path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	before := receipt()
	var reads, sends atomic.Int32
	var restored atomic.Bool
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reads.Add(1)
		end, used := now.Add(time.Hour), 10.0
		if restored.Load() {
			end = short
		} else if mode != "rebind" && n == 1 {
			end, used = short, 98.75
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%.2f,"limit_window_seconds":18000,"reset_at":%d}`, used, end.Unix())
		if mode == "mixed" {
			fmt.Fprintf(w, `,"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":%d}`, week.Unix())
		}
		fmt.Fprint(w, "}}")
	}))
	defer usage.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	}))
	defer up.Close()
	s := f.native()
	s.CodexUsage.UsageURL, s.CodexResponsesURL = usage.URL, up.URL
	check := func(step string, want, pct int, lookups, forwarded int32) {
		t.Helper()
		r, n := reads.Load(), sends.Load()
		code := f.route(s)
		headroom, ok := s.Pool.SeatHeadroom(gateway.BackendCodex, "slot")
		gets, posts := reads.Load()-r, sends.Load()-n
		t.Logf("NATIVE %s status=%d pct=%d reads=%d forwarded=%d", step, code, headroom, gets, posts)
		if code != want || !ok || headroom != pct || gets != lookups || posts != forwarded {
			t.Error("wrong workspace admission or cached quota")
		}
	}
	check("first", 429, 0, 2, 0)
	check("repeat", 429, 0, 0, 0)
	if mode == "rebind" {
		f.signIn("b")
		check("replacement", 200, 90, 1, 1)
		f.signIn("a")
		if _, err := s.Pool.CodexCandidatesWithMode("", ""); err != nil {
			t.Error(err)
		}
		if pct, known := s.Pool.SeatHeadroom(gateway.BackendCodex, "slot"); known && pct == 90 {
			t.Error("replacement headroom leaked on return")
		}
		check("return", 429, 0, 2, 0)
	}
	if mode == "mixed" {
		a, b := f.observedEnds()
		t.Logf("MIXED short=%t weekly=%t", a.Equal(short), b.Equal(week))
		if !a.Equal(short) || !b.Equal(week) || f.run("reset-pending", "slot").state != "redeemed" {
			t.Error("lost history or cleared confirmed operation")
		}
	} else if !bytes.Equal(before, receipt()) {
		t.Error("changed the original receipt")
	}
	restored.Store(true)
	f.now = now.Add(11 * time.Minute)
	check("restored", 200, 90, 2, 1)
	status := f.run("reset-pending", "slot")
	if mode == "pending" {
		f.checkMiss()
		same := bytes.Equal(before, receipt()) && status.confirm == confirmation
		t.Logf("PENDING state=%s same=%t attempts=%d operations=%d debits=%d", status.state, same, f.attempts, len(f.ops), len(f.debits))
		if !same || status.state != "retry_pending" {
			t.Error("changed unresolved request")
		}
	} else {
		if status.state != "none" {
			t.Error("current observation did not recover quota")
		}
		f.check("restored", 1)
	}
}
