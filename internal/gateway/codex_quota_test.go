// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestNativeQuotaBurst(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int32
		want     int
	}{
		{"recovered", 1, 200},
		{"unreachable", 2, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var weekly, team, posts atomic.Int32
			s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected quota endpoint") })
			var logs []string
			s.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			s.Pool.UpdateCodexSeatHeadroom("acc-1", 66, false)
			s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
			s.CodexUsage.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				body := availableWeeklyQuota
				if r.Header.Get("Authorization") == "Bearer test-token-2" {
					team.Add(1)
					body = `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":100,"limit_window_seconds":18000},"secondary_window":{"used_percent":50,"limit_window_seconds":604800}}}`
				} else if weekly.Add(1) <= tc.failures {
					return nil, errors.New("temporary network failure")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-token-1" {
					t.Error("wrong seat")
				}
				posts.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, completedCodexTestStream)
			}))
			defer upstream.Close()
			s.CodexResponsesURL = upstream.URL
			rec := nativeResetTestRequest(s)
			t.Logf("client=%d weekly checks=%d depleted checks=%d inference calls=%d", rec.Code, weekly.Load(), team.Load(), posts.Load())
			if rec.Code != tc.want || weekly.Load() != 2 || team.Load() != 0 || posts.Load() != 2-tc.failures {
				t.Fatal("quota failure masked or retried incorrectly")
			}
			if !strings.Contains(strings.Join(logs, " "), fmt.Sprintf("quota_skips=%d upstream_429=0 final_status=%d", tc.failures, tc.want)) {
				t.Fatalf("misclassified quota checks: %v", logs)
			}
			if tc.want == 503 && !strings.Contains(rec.Body.String(), "quota_unavailable") {
				t.Error("network failure reported as exhaustion")
			}
		})
	}
}

func TestNativeQuotaReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(2 * time.Hour)
	var checks atomic.Int32
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer test-token-2" {
			io.WriteString(w, availableWeeklyQuota)
			return
		}
		used := 100
		if checks.Add(1) > 1 {
			used = 10
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":43,"limit_window_seconds":604800}}}`, used, reset.Unix())
	})
	s.Pool.Now = func() time.Time { return now }
	s.Pool.SyncSeatHeadroom(t.Context(), s.CodexUsage)
	now = reset.Add(-time.Second)
	s.Pool.SyncSeatHeadroom(t.Context(), s.CodexUsage)
	s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, false)
	before := nativeResetTestRequest(s)
	t.Logf("before reset client=%d team probes=%d", before.Code, checks.Load())
	if before.Code != 429 || checks.Load() != 1 {
		t.Error("retried before five-hour reset")
	}
	now = reset
	after := nativeResetTestRequest(s)
	if after.Code != 200 || checks.Load() != 2 || after.Header().Get(HeaderAccount) != "account 1" {
		t.Errorf("after reset got %d, probes=%d", after.Code, checks.Load())
	}
}

func TestNativeQuotaRetryAfter(t *testing.T) {
	for _, kind := range []string{"seconds", "date", "json", "event", "nested", "invalid"} {
		t.Run(kind, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			retry := now.Add(7 * time.Hour)
			if kind == "invalid" {
				retry = now.Add(unknownResetBenchDuration)
			}
			retrySecs := int(retry.Sub(now) / time.Second)
			var checks, attempts, healthy atomic.Int32
			s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer test-token-1" {
					checks.Add(1)
				}
				io.WriteString(w, availableWeeklyQuota)
			})
			s.Pool.Now = func() time.Time { return now }
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if r.Header.Get("Authorization") == "Bearer test-token-1" {
					if attempts.Add(1) == 1 {
						switch kind {
						case "seconds":
							w.Header().Set("Retry-After", fmt.Sprintf("%d", retrySecs))
						case "date":
							w.Header().Set("Retry-After", retry.Format(http.TimeFormat))
						case "json":
							w.WriteHeader(429)
							fmt.Fprintf(w, `{"error":{"type":"usage_limit_reached","resets_at":%d}}`, retry.Unix())
							return
						case "event":
							fmt.Fprintf(w, "data: {\"type\":\"error\",\"code\":\"usage_limit_reached\",\"resets_in_seconds\":%d}\n\n", retrySecs)
							return
						case "nested":
							fmt.Fprintf(w, `data: {"type":"response.failed","response":{"error":{"type":"usage_limit_reached","resets_in_seconds":%d}}}`+"\n\n", retrySecs)
							return
						case "invalid":
							w.Header().Set("Retry-After", "99999999999999999")
							w.WriteHeader(429)
							io.WriteString(w, `{"error":{"type":"usage_limit_reached","resets_at":1}}`)
							return
						}
						w.WriteHeader(429)
						io.WriteString(w, `{"error":{"type":"usage_limit_reached"}}`)
						return
					}
				} else {
					healthy.Add(1)
				}
				io.WriteString(w, completedCodexTestStream)
			}))
			defer up.Close()
			s.CodexResponsesURL = up.URL
			var logs []string
			s.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
			if rec := nativeResetTestRequest(s); rec.Code != 200 || healthy.Load() != 1 {
				t.Fatalf("first failover %d", rec.Code)
			}
			s.Logf = nil
			if kind == "seconds" && !strings.Contains(strings.Join(logs, " "), "upstream_429=1 final_status=200") {
				t.Errorf("upstream and client status: %v", logs)
			}
			// Concurrent late successes, stream updates and sampler reads cannot cancel a newer 429.
			s.Pool.MarkHealthy(BackendCodex, "acc-1")
			s.Pool.UpdateCodexSeatHeadroom("acc-1", 99, true)
			now = retry.Add(-time.Second)
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if rec := nativeResetTestRequest(s); rec.Code != 200 {
						t.Errorf("status=%d", rec.Code)
					}
				}()
			}
			wg.Wait()
			t.Logf("during hold upstream attempts=%d checks=%d healthy calls=%d", attempts.Load(), checks.Load(), healthy.Load())
			if attempts.Load() != 1 || checks.Load() != 1 || healthy.Load() != 9 {
				t.Error("stale success reopened limited seat")
			}
			now = retry
			s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, false)
			if rec := nativeResetTestRequest(s); rec.Code != 200 || attempts.Load() != 2 {
				t.Errorf("seat did not recover at retry: %d, attempts=%d", rec.Code, attempts.Load())
			}
		})
	}
}

func TestNativeQuotaConcurrentExhaustion(t *testing.T) {
	var checks atomic.Int32
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`)
	})
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rec := nativeResetTestRequest(s); rec.Code != 429 {
				t.Errorf("status=%d", rec.Code)
			}
		}()
	}
	wg.Wait()
	if checks.Load() != 2 {
		t.Fatalf("got %d checks for two exhausted seats", checks.Load())
	}
}

func TestNativeQuotaRelativeReset(t *testing.T) {
	now := time.Now()
	var checks atomic.Int32
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if checks.Add(1) == 1 {
			http.Error(w, "busy", 503)
			return
		}
		io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000,"reset_after_seconds":15}}}`)
	})
	s.Pool.Now = func() time.Time { return now }
	s.CodexUsage.Now = s.Pool.Now
	s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
	if rec := nativeResetTestRequest(s); rec.Code != 429 || checks.Load() != 2 {
		t.Fatalf("status=%d checks=%d", rec.Code, checks.Load())
	}
	if !s.Pool.isCoolingDown(BackendCodex, "acc-1", now.Add(14*time.Second)) || s.Pool.isCoolingDown(BackendCodex, "acc-1", now.Add(15*time.Second)) {
		t.Fatal("relative quota reset ignored")
	}
}

func TestNativeWeeklyQuotaRecovery(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(2 * 24 * time.Hour)
	var weekly, inventory atomic.Int32
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/credits" {
			inventory.Add(1)
			io.WriteString(w, `{"available_count":0,"credits":[]}`)
			return
		}
		if r.Header.Get("Authorization") == "Bearer test-token-2" {
			io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`)
			return
		}
		if weekly.Add(1) > 3 {
			io.WriteString(w, availableWeeklyQuota)
			return
		}
		fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":604800,"reset_at":%d}}}`, end.Unix())
	})
	s.Pool.Now = func() time.Time { return now }
	s.CodexUsage.Now = s.Pool.Now
	s.Pool.SyncSeatHeadroom(t.Context(), s.CodexUsage)
	if rec := nativeResetTestRequest(s); rec.Code != 429 || inventory.Load() != 1 {
		t.Fatalf("weekly reset inventory skipped, status=%d checks=%d", rec.Code, inventory.Load())
	}
	now = end.Add(-time.Second)
	if rec := nativeResetTestRequest(s); rec.Code != 429 || weekly.Load() != 3 {
		t.Fatalf("premature weekly retry, status=%d checks=%d", rec.Code, weekly.Load())
	}
	now = end
	if rec := nativeResetTestRequest(s); rec.Code != 200 || weekly.Load() != 4 {
		t.Fatalf("weekly seat did not recover, status=%d checks=%d", rec.Code, weekly.Load())
	}
}

func TestNativeQuotaWorkspaceOverlap(t *testing.T) {
	for _, first := range []int{0, 1} {
		t.Run(fmt.Sprintf("first=%d", first), func(t *testing.T) {
			started := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			resume := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				i := 0
				if r.Header.Get("ChatGPT-Account-Id") == "second" {
					i = 1
				}
				close(started[i])
				select {
				case <-resume[i]:
				case <-r.Context().Done():
					return
				}
				fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000}}}`, 10+i*90)
			})
			done := [2]chan int{make(chan int, 1), make(chan int, 1)}
			for i, workspace := range []string{"first", "second"} {
				acct := codex.StoredAccount{ID: "acc-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "test-token-1", AccountID: &workspace}}
				go func() {
					q, err := s.nativeQuota(t.Context(), buildCodexCandidate(acct, true))
					if err != nil {
						t.Error(err)
					}
					done[i] <- q.MinRemainingPercent()
				}()
				select {
				case <-started[i]:
				case <-time.After(3 * time.Second):
					close(resume[0])
					close(resume[1])
					t.Fatal("a replacement workspace shared another quota check")
				}
			}
			for _, i := range []int{first, 1 - first} {
				close(resume[i])
				if got := <-done[i]; got != 90-i*90 {
					t.Errorf("lookup %d returned %d", i, got)
				}
			}
			pct, ok := s.Pool.SeatHeadroom(BackendCodex, "acc-1")
			t.Logf("OVERLAP first=%d cached=%t pct=%d", first, ok, pct)
			if !ok || pct != 0 {
				t.Error("earlier workspace displaced the replacement denial")
			}
		})
	}
}

func TestNativeQuotaConcurrentDenialDuringCheck(t *testing.T) {
	started, resume := make(chan struct{}), make(chan struct{})
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer test-token-1" {
			close(started)
			<-resume
		}
		io.WriteString(w, availableWeeklyQuota)
	})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- nativeResetTestRequest(s) }()
	<-started
	s.coolCodexCandidate(CodexCandidate{ID: "acc-1", AuthMode: codex.AuthModeChatGPT}, 429, errors.New("rate limit"))
	close(resume)
	if rec := <-done; rec.Code != 200 || rec.Header().Get(HeaderAccount) != "account 2" {
		t.Fatal("stale in-flight sample reopened a denied seat")
	}
}

func TestNativeExplicitOAuthNeverUsesGrants(t *testing.T) {
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`)
	})
	store := s.Pool.CodexStore
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, name := range []string{"unknown", "expired", "stale", "tiny", "fresh"} {
		expiry := now.Add(time.Hour)
		if name == "expired" {
			expiry = now.Add(-time.Minute)
		}
		acct := codex.StoredAccount{ID: name, Name: name, AuthMode: codex.AuthModeAPIKey, SubscriptionExpiresAt: &expiry, AuthData: codex.AuthData{Key: &name}}
		data.Accounts = append(data.Accounts, acct)
		if name == "unknown" {
			continue
		}
		grant, at := 90.82, now
		if name == "tiny" {
			grant = 0.000001
		}
		if name == "stale" {
			at = now.Add(-30 * 24 * time.Hour)
		}
		if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{GrantUSD: &grant, Synced: true}, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	var posts atomic.Int32
	s.HTTPClient.Transport = codexEndpointTransport(func(*http.Request) (*http.Response, error) {
		posts.Add(1)
		return nil, errors.New("unexpected inference request")
	})
	var wg sync.WaitGroup
	for _, body := range []string{
		`{"model":"gpt-6.3-astra","stream":true,"previous_response_id":"prior"}`,
		`{"model":"gpt-6.3-astra","input":"test","max_output_tokens":16}`,
		`{"model":"gpt-6.3-astra","input":"test","max_output_tokens":1000000}`,
	} {
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(body))
				r.RemoteAddr = "127.0.0.1:5000"
				r.Header.Set("Authorization", "Bearer test-token-1")
				r.Header.Set(HeaderAuth, "oauth")
				r.Header.Set(HeaderTier, TierBackground)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, r)
				if rec.Code != 429 {
					t.Errorf("status=%d", rec.Code)
				}
			}()
		}
	}
	wg.Wait()
	if posts.Load() != 0 {
		t.Fatalf("sent %d requests without an included seat", posts.Load())
	}
}

// A seat whose sign-in was revoked must not hide that the rest of the
// pool is exhausted behind a generic "could not verify" 503.
func TestNativeQuotaSignInExpiredReportsExhaustion(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(30 * time.Minute)
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token-1" {
			t.Errorf("unexpected quota check for %s", r.Header.Get("Authorization"))
		}
		http.Error(w, "invalidated oauth token", http.StatusUnauthorized)
	})
	s.Pool.Now = func() time.Time { return now }
	s.Pool.CodexRunning = func() bool { return true } // never refresh the live seat
	s.Pool.updateSeatHeadroom(BackendCodex, "acc-2", seatHeadroomEntry{remainingPct: 0, retryAt: reset})
	var posts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { posts.Add(1) }))
	defer upstream.Close()
	s.CodexResponsesURL = upstream.URL

	rec := nativeResetTestRequest(s)
	body := rec.Body.String()
	t.Logf("status=%d retry-after=%s body=%s", rec.Code, rec.Header().Get("Retry-After"), body)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(body, "quota_exhausted") {
		t.Fatalf("want 429 quota_exhausted, got %d", rec.Code)
	}
	for _, want := range []string{"1 ChatGPT seat is out of included quota", "next reset in 30m (", "account 1 needs sign-in", "quotaswitch login codex"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if got := rec.Header().Get("Retry-After"); got != "1800" {
		t.Errorf("Retry-After=%q, want 1800", got)
	}
	if posts.Load() != 0 {
		t.Errorf("sent %d inference requests", posts.Load())
	}
}

func TestWriteCodexQuotaErrorClampsNonPositiveRetryAfter(t *testing.T) {
	base := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	reset := base.Add(2 * time.Second)
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, availableWeeklyQuota)
	})
	var calls atomic.Int32
	// Call 1 (updateSeatHeadroom): base; Call 2 (codexExhaustedSeats): base;
	// Call 3 (writeCodexQuotaError): reset + 5s (clock crossed reset boundary).
	s.Pool.Now = func() time.Time {
		if calls.Add(1) <= 2 {
			return base
		}
		return reset.Add(5 * time.Second)
	}
	s.Pool.updateSeatHeadroom(BackendCodex, "acc-1", seatHeadroomEntry{remainingPct: 0, retryAt: reset})

	rec := httptest.NewRecorder()
	if !s.writeCodexQuotaError(rec, http.StatusTooManyRequests, errNoIncludedQuota) {
		t.Fatal("expected writeCodexQuotaError to handle errNoIncludedQuota")
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
}
