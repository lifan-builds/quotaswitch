// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func (f *resetFixture) native() *gateway.Server {
	pool := gateway.NewPool(codex.NewStore(f.store.SwitcherDir, f.store.CodexHome), nil, nil, nil)
	pool.Now = func() time.Time { return f.now }
	pool.CodexRunning = func() bool { return false }
	pool.CodexOAuth = codex.OAuthConfig{Issuer: f.url, ClientID: "test"}
	s := gateway.NewServer(pool, f.store.CodexHome, "")
	s.CodexUsage = codex.NewUsageClient()
	s.CodexUsage.Now = pool.Now
	s.CodexUsage.OAuth = pool.CodexOAuth
	s.CodexUsage.UsageURL, s.CodexUsage.ResetCreditsURL = f.url+"/native/usage", f.url+"/native/credits"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":3}}}\n\n")
	}))
	f.t.Cleanup(up.Close)
	s.CodexResponsesURL = up.URL
	return s
}

func (f *resetFixture) route(s *gateway.Server) int {
	req := httptest.NewRequest("POST", codex.NativePoolPath+"/responses", strings.NewReader(`{"model":"gpt-test","stream":true}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer fixture")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code
}

func (f *resetFixture) retryAfterMiss(shape string) {
	f.shape, f.outcome = shape, "delayed-failed"
	f.run("reset")
	pending := f.run("reset-pending", "slot")
	retry := f.run("reset", "slot", "--retry", pending.confirm)
	if retry.code != 0 || retry.outcome != "reset" {
		f.t.Fatal("first success not confirmed")
	}
	f.check("usage-503", 1)
}

func TestResetNativeObservation(t *testing.T) {
	for _, kind := range []string{"short", "weekly-only", "exhausted", "absent", "expired", "protected-weekly", "elapsed-weekly", "retired"} {
		t.Run(kind, func(t *testing.T) {
			f := newResetFixture(t)
			var reads atomic.Int32
			f.before = func(who, method string, _ int) {
				if who == "native" && method == "usage" {
					reads.Add(1)
				}
			}
			wantOps := 1
			switch kind {
			case "retired":
				wantOps = 0
				if err := os.WriteFile(f.path, []byte(`{"request_id":"legacy","credit_id":"old","redeemed":true}`), 0600); err != nil {
					t.Fatal(err)
				}
				preview := f.run("reset-pending", "slot")
				if f.run("reset-pending", "slot", "--retire", preview.confirm).code != 0 {
					t.Fatal("retirement failed")
				}
				f.now = f.now.Add(7 * 24 * time.Hour)
			case "protected-weekly", "elapsed-weekly":
				f.shape, f.dated = "weekly-only", true
				f.run("rotate")
				if kind == "elapsed-weekly" {
					f.now = f.now.Add(time.Hour)
				}
			default:
				f.retryAfterMiss("short")
			}
			f.shape, f.healthy, f.dated = "short", true, false
			if kind == "weekly-only" || kind == "absent" {
				f.shape = kind
			}
			if kind == "exhausted" {
				f.healthy = false
			}
			if kind == "expired" {
				f.end = f.now.Add(-time.Second)
			}
			allow := kind != "absent" && kind != "expired" && kind != "exhausted"
			s := f.native()
			for _, step := range []string{"first", "cached", "expiry", "reopen", "week"} {
				switch step {
				case "expiry":
					f.now = f.now.Add(11 * time.Minute)
				case "reopen":
					s = f.native()
				case "week":
					f.now = f.now.Add(7 * 24 * time.Hour)
				}
				before, hit := s.Pool.SeatHeadroom(gateway.BackendCodex, "slot")
				start := reads.Load()
				code := f.route(s)
				used := reads.Load() - start
				after, cached := s.Pool.SeatHeadroom(gateway.BackendCodex, "slot")
				state := f.run("reset-pending", "slot").state
				t.Logf("NATIVE %s code=%d before=%d/%t after=%d/%t reads=%d state=%s", step, code, before, hit, after, cached, used, state)
				if allow && (code != 200 || !cached || after <= 0 || used == 0) || !allow && (code != 429 || !cached || after != 0) {
					t.Error("incorrect native quota decision or cache")
				}
				if step == "cached" && (!hit || !allow && used != 0) || step != "cached" && hit {
					t.Error("incorrect cache lifetime")
				}
				if kind == "protected-weekly" && state != "redeemed" || kind == "retired" && state != "hold_elapsed" {
					t.Error("healthy short reading discarded unrelated history")
				}
				f.check(step, wantOps)
			}
		})
	}
}

func TestResetShortReceiptObservation(t *testing.T) {
	for _, poll := range []string{"native", "rotate"} {
		t.Run(poll, func(t *testing.T) {
			f := newResetFixture(t)
			f.retryAfterMiss("short-due")
			if poll == "native" {
				if code := f.route(f.native()); code != 429 {
					t.Errorf("depleted seat returned %d", code)
				}
			} else {
				f.run("rotate")
			}
			f.check("polled", 1)
			deadline := f.now.Add(5 * time.Hour)
			status := f.run("reset-pending", "slot")
			t.Logf("OBSERVED caller=%s state=%s short=%t", poll, status.state, strings.Contains(status.body, deadline.Format(time.RFC3339Nano)))
			if status.state != "redeemed" || !strings.Contains(status.body, deadline.Format(time.RFC3339Nano)) {
				t.Error("healthy weekly limit cleared a short receipt")
			}
			f.run("reset")
			f.check("observed-reopen", 1)
			f.now = deadline
			f.run("reset")
			f.check("observed-next", 2)
		})
	}
}

func TestResetAttemptPeriod(t *testing.T) {
	for _, inverse := range []bool{false, true} {
		for _, dated := range []bool{false, true} {
			t.Run(fmt.Sprintf("inverse=%t/end=%t", inverse, dated), func(t *testing.T) {
				f := newResetFixture(t)
				f.shape, f.dated, f.outcome = "weekly-only", true, "delayed-lost"
				next, duration := "short-due", 5*time.Hour
				if inverse {
					f.shape, next, duration = "short", "weekly", 7*24*time.Hour
				}
				f.run("reset")
				f.checkMiss()
				f.now = f.now.Add(2 * time.Hour)
				f.shape, f.dated = next, false
				deadline := f.now.Add(duration)
				if dated {
					deadline = f.now.Add(duration - 2*time.Hour)
					f.end = deadline
				}
				f.run("reset")
				if inverse {
					// Ordinary short retries already require explicit confirmation.
					f.checkMiss()
					status := f.run("reset-pending", "slot")
					f.run("reset", "slot", "--retry", status.confirm)
				}
				f.check("lost-again", 1)
				raw, err := os.ReadFile(f.path)
				if err != nil {
					t.Fatal(err)
				}
				var marker struct {
					Short   bool       `json:"five_hour"`
					End     *time.Time `json:"attempt_window_end"`
					Attempt *struct {
						Short bool       `json:"five_hour"`
						End   *time.Time `json:"window_end"`
					} `json:"attempt"`
				}
				if json.Unmarshal(raw, &marker) != nil {
					t.Fatal("malformed marker")
				}
				if marker.Attempt != nil {
					marker.Short, marker.End = marker.Attempt.Short, marker.Attempt.End
				}
				t.Logf("ATTEST paired=%t stored_short=%t stored_end=%t", marker.Attempt != nil, marker.Short, marker.End != nil && marker.End.Equal(deadline))
				if !inverse && (marker.Attempt == nil || !marker.Short || (marker.End != nil) != dated || dated && !marker.End.Equal(deadline)) {
					t.Error("attempt type did not follow effective limit")
				}
				pending := f.run("reset-pending", "slot")
				if r := f.run("reset", "slot", "--retry", pending.confirm); r.outcome != "already_redeemed" {
					t.Fatal("expected original operation")
				}
				f.check("resolved-mixed", 1)
				status := f.run("reset-pending", "slot")
				t.Logf("MIXED state=%s correct_end=%t", status.state, strings.Contains(status.body, deadline.Format(time.RFC3339Nano)))
				if status.state != "redeemed" || !strings.Contains(status.body, deadline.Format(time.RFC3339Nano)) {
					t.Error("lost effective period")
				}
				f.run("reset")
				f.check("mixed-reopen", 1)
				f.now = deadline.Add(-time.Nanosecond)
				f.run("reset")
				f.check("mixed-before", 1)
				f.now = deadline
				f.end = f.now.Add(duration)
				f.run("reset")
				f.check("mixed-next", 2)
			})
		}
	}
}

func (f *resetFixture) checkMiss() {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attempts != 1 || len(f.ops) != 1 || len(f.debits) != 0 {
		f.t.Fatal("first operation reached a debit or was replaced")
	}
}

func TestResetUntypedAttempt(t *testing.T) {
	f := newResetFixture(t)
	f.shape, f.outcome = "short-due", "lost"
	f.run("reset")
	f.check("missed-confirmation", 1)
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	// The untyped format could pair a short end with the original
	// operation's weekly flag. Neither establishes the effective limit.
	var old map[string]any
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	delete(old, "attempt")
	delete(old, "five_hour")
	old["attempt_window_end"] = f.now.Add(-time.Hour)
	raw, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(f.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	pending := f.run("reset-pending", "slot")
	if r := f.run("reset", "slot", "--retry", pending.confirm); r.outcome != "already_redeemed" {
		t.Fatal("old request changed")
	}
	f.run("reset")
	f.check("untyped-reopen", 1)
	f.now = f.now.Add(5 * time.Hour)
	f.run("reset")
	f.check("untyped-next", 2)
}
