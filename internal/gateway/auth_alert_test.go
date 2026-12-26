// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func readAlert(t *testing.T, path string) authAlert {
	t.Helper()
	var e authAlert
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &e) != nil || e.Timestamp.IsZero() || strings.Contains(string(raw), "private") || !strings.Contains(string(raw), "remaining_pct") {
		t.Fatalf("invalid alert %q: %v", raw, err)
	}
	return e
}

func TestAuthAlertUpstream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "private", 401) }))
	defer up.Close()
	for _, tc := range []struct{ pool, reason, action string }{
		{BackendCodex, "401_unauthorized", "quotaswitch-relogin"},
		{BackendAgy, "401_unauthorized", "quotaswitch-relogin"},
		{apiPool, "401_unauthorized", "rotate"},
		{BackendCodex, "refresh_failed", "quotaswitch-relogin"},
	} {
		t.Run(tc.pool+tc.reason, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events", "auth-alert.json")
			t.Setenv("QUOTASWITCH_AUTH_ALERT", path)
			p := NewPool(nil, nil, nil, nil)
			p.StartAuthAlerts(t.Context())
			s := NewServer(p, "", "")
			s.CodexResponsesURL = up.URL
			s.AgyEndpoint = up.URL
			switch {
			case tc.reason == "refresh_failed":
				p.observeSeat("seat", BackendCodex, errors.Join(usage.ErrRefresh, errors.New("private")), false)
			case tc.pool == BackendAgy:
				_, _, _ = s.doAgyStreamRequest(t.Context(), "seat", "", nil)
			default:
				c := CodexCandidate{ID: "id", Account: codex.StoredAccount{Name: "seat"}, AuthMode: codex.AuthModeChatGPT}
				if tc.pool == apiPool {
					c.AuthMode = codex.AuthModeAPIKey
				}
				_, _, _ = s.doCodexResponsesRequest(httptest.NewRequest("POST", "/", nil), c, nil)
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(path); err == nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
			e := readAlert(t, path)
			if e.Pool != tc.pool || e.Seat != "seat" || e.Reason != tc.reason || e.Action != tc.action || e.Remaining != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestAuthAlertCooldown(t *testing.T) {
	p := NewPool(nil, nil, nil, nil)
	path := filepath.Join(t.TempDir(), "auth-alert.json")
	p.alerts = make(chan authAlert, 1)
	now := time.Now().UTC()
	p.Now = func() time.Time { return now }
	last := map[string]time.Time{}
	send := func(seat, pool string, status int, err error) {
		t.Helper()
		p.alertAuth(pool, seat, status, err)
		if len(p.alerts) != 1 {
			t.Fatal("missing alert")
		}
		p.writeAlert(path, last, <-p.alerts)
	}
	send("first", BackendAgy, 401, nil)
	now = now.Add(30*time.Minute - time.Second)
	send("second", BackendAgy, 401, nil)
	if readAlert(t, path).Seat != "first" {
		t.Fatal("cooldown keyed by seat")
	}
	send("third", BackendCodex, 401, nil)
	if readAlert(t, path).Seat != "third" {
		t.Fatal("another pool was suppressed")
	}
	send("fourth", BackendCodex, 403, errors.New("token_expired"))
	if readAlert(t, path).Reason != "refresh_failed" {
		t.Fatal("another reason was suppressed")
	}
	now = now.Add(time.Second)
	send("second", BackendAgy, 401, nil)
	if readAlert(t, path).Seat != "second" {
		t.Fatal("cooldown did not expire")
	}
	p.observeSeat("fifth", BackendCodex, usage.ErrNetwork, false)
	if len(p.alerts) != 0 {
		t.Fatal("network error classified as expired auth")
	}
	for range 1000 {
		p.alertAuth(BackendAgy, "seat", 401, nil)
	}
}

func TestAuthAlertCreditPool(t *testing.T) {
	p := NewPool(nil, nil, nil, nil)
	p.alerts = make(chan authAlert, 1)
	report := &CreditsReport{Accounts: []AccountCreditStatus{
		{Alias: "old", Expired: true, RemainingPercent: 50},
		{Alias: "soon", GrantUSD: 100, RemainingPercent: 4},
		{Alias: "later", GrantUSD: 100, RemainingPercent: 10},
	}}
	p.alertCredits(report)
	if len(p.alerts) != 0 {
		t.Fatal("triggered with healthy credit")
	}
	report.Accounts[2].RemainingPercent = 8
	p.alertCredits(report)
	if len(p.alerts) != 1 {
		t.Fatal("missing credit warning")
	}
	e := <-p.alerts
	if e.Pool != apiPool || e.Seat != "later" || e.Reason != "low_headroom" || *e.Remaining != 8 {
		t.Fatal(e)
	}
}

func TestAuthAlertHeadroom(t *testing.T) {
	for _, pool := range []string{BackendCodex, BackendAgy} {
		t.Run(pool, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth-alert.json")
			p := NewPool(nil, nil, nil, nil)
			p.alerts = make(chan authAlert, 8)
			last := map[string]time.Time{}
			drain := func() {
				for len(p.alerts) > 0 {
					p.writeAlert(path, last, <-p.alerts)
				}
			}
			p.setAlertSeats(pool, map[string]string{"a": "one", "b": "two"})
			p.UpdateSeatHeadroom(pool, "a", 0)
			drain()
			p.UpdateSeatHeadroom(pool, "b", 10)
			p.UpdateSeatHeadroom(pool, "a", 5)
			drain()
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("unknown or exactly 10% triggered alert")
			}
			p.UpdateSeatHeadroom(pool, "b", 9)
			drain()
			e := readAlert(t, path)
			if e.Pool != pool || e.Seat != "two" || e.Reason != "low_headroom" || e.Action != "rotate" || e.Remaining == nil || *e.Remaining != 9 {
				t.Fatal(e)
			}
			p.UpdateSeatHeadroom(pool, "b", 1)
			drain()
			if readAlert(t, path).Seat != "two" {
				t.Fatal("low headroom not deduplicated")
			}
		})
	}
}

func TestAuthAlertCreditPoolSuppressedWhenCodexOAuthHealthy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth-alert.json")
	p := NewPool(nil, nil, nil, nil)
	p.alerts = make(chan authAlert, 8)
	last := map[string]time.Time{}
	drain := func() {
		for len(p.alerts) > 0 {
			p.writeAlert(path, last, <-p.alerts)
		}
	}

	p.setAlertSeats(BackendCodex, map[string]string{"oauth-1": "team-1", "oauth-2": "team-2"})
	p.UpdateSeatHeadroom(BackendCodex, "oauth-1", 100)
	p.UpdateSeatHeadroom(BackendCodex, "oauth-2", 100)
	drain()

	exhaustedCredits := &CreditsReport{Accounts: []AccountCreditStatus{
		{Alias: "api-expired", Expired: true, Exhausted: true, GrantUSD: 40, RemainingPercent: 0},
		{Alias: "api-clfgpt3-exp1229", GrantUSD: 40, RemainingUSD: 0, RemainingPercent: 0},
		{Alias: "api-exhausted", Exhausted: true, GrantUSD: 99, RemainingUSD: 0, RemainingPercent: 0},
		{Alias: "bin-gpt", IsRelay: true, GrantUSD: 5, RemainingUSD: 0, RemainingPercent: 0},
	}}
	p.alertCredits(exhaustedCredits)
	if len(p.alerts) != 0 {
		t.Fatalf("emitted api_credits alert while Codex OAuth is healthy: %+v", <-p.alerts)
	}

	// Partial OAuth headroom (one seat exhausted, another at 10%) still suppresses api_credits alerts.
	p.UpdateSeatHeadroom(BackendCodex, "oauth-1", 0)
	p.UpdateSeatHeadroom(BackendCodex, "oauth-2", 10)
	drain()
	p.alertCredits(exhaustedCredits)
	if len(p.alerts) != 0 {
		t.Fatalf("emitted api_credits alert while an OAuth seat has >=10%% headroom: %+v", <-p.alerts)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected auth-alert.json written while Codex OAuth is healthy")
	}
}

func TestAuthAlertCreditPoolEmitsWhenCodexOAuthExhausted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		oauthPct int
		accounts []AccountCreditStatus
		wantSeat string
		wantPct  int
	}{
		{
			name:     "exhausted oauth and metered zero api credit",
			oauthPct: 0,
			accounts: []AccountCreditStatus{
				{Alias: "api-expired", Expired: true, Exhausted: true, GrantUSD: 40, RemainingPercent: 0},
				{Alias: "api-clfgpt3-exp1229", GrantUSD: 40, RemainingUSD: 0, RemainingPercent: 0},
				{Alias: "bin-gpt", IsRelay: true, GrantUSD: 5, RemainingUSD: 0, RemainingPercent: 0},
			},
			wantSeat: "api-clfgpt3-exp1229",
			wantPct:  0,
		},
		{
			name:     "low oauth and explicitly exhausted api credits",
			oauthPct: 5,
			accounts: []AccountCreditStatus{
				{Alias: "bin-gpt", IsRelay: true, GrantUSD: 5, RemainingUSD: 0, RemainingPercent: 0},
				{Alias: "api-lifanbuilds-exp1230", Exhausted: true, GrantUSD: 99, RemainingUSD: 0, RemainingPercent: 0},
			},
			wantSeat: "api-lifanbuilds-exp1230",
			wantPct:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth-alert.json")
			p := NewPool(nil, nil, nil, nil)
			p.alerts = make(chan authAlert, 8)
			last := map[string]time.Time{}
			drain := func() {
				for len(p.alerts) > 0 {
					p.writeAlert(path, last, <-p.alerts)
				}
			}

			p.setAlertSeats(BackendCodex, map[string]string{"oauth-1": "team-1"})
			p.UpdateSeatHeadroom(BackendCodex, "oauth-1", tc.oauthPct)
			drain()

			p.alertCredits(&CreditsReport{Accounts: tc.accounts})
			if len(p.alerts) != 1 {
				t.Fatalf("expected 1 api_credits alert, got %d", len(p.alerts))
			}
			drain()
			e := readAlert(t, path)
			if e.Pool != apiPool || e.Seat != tc.wantSeat || e.Reason != "low_headroom" || e.Action != "rotate" || e.Remaining == nil || *e.Remaining != tc.wantPct {
				t.Fatalf("unexpected alert: %+v", e)
			}
		})
	}
}

func TestAuthAlertLowHeadroomDoesNotBumpUnchangedExhausted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth-alert.json")
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	p := NewPool(nil, nil, nil, nil)
	p.Now = func() time.Time { return now }
	p.alerts = make(chan authAlert, 8)
	last := map[string]time.Time{}
	drain := func() {
		for len(p.alerts) > 0 {
			p.writeAlert(path, last, <-p.alerts)
		}
	}

	p.setAlertSeats(BackendCodex, map[string]string{"oauth-1": "team-1"})
	p.UpdateSeatHeadroom(BackendCodex, "oauth-1", 0)
	drain()

	report := &CreditsReport{Accounts: []AccountCreditStatus{
		{Alias: "api-clfgpt3-exp1229", GrantUSD: 40, RemainingUSD: 0, RemainingPercent: 0},
	}}
	p.alertCredits(report)
	drain()
	first := readAlert(t, path)
	if first.Pool != apiPool || !first.Timestamp.Equal(now) {
		t.Fatalf("unexpected initial alert: %+v", first)
	}

	// Past the 30m cooldown with the exact same exhausted condition: timestamp must not bump.
	now = now.Add(31 * time.Minute)
	p.UpdateSeatHeadroom(BackendCodex, "oauth-1", 0)
	p.alertCredits(report)
	drain()
	if got := readAlert(t, path); !got.Timestamp.Equal(first.Timestamp) {
		t.Fatalf("timestamp bumped for unchanged exhausted condition: first=%s got=%s", first.Timestamp, got.Timestamp)
	}

	// Recover via healthy Codex OAuth, then drop back to exhausted after cooldown: must re-emit.
	now = now.Add(5 * time.Minute)
	p.UpdateSeatHeadroom(BackendCodex, "oauth-1", 100)
	p.setAlertSeats(BackendCodex, map[string]string{"oauth-1": "team-1"})
	p.alertCredits(report)
	drain()

	now = now.Add(31 * time.Minute)
	p.UpdateSeatHeadroom(BackendCodex, "oauth-1", 0)
	p.alertCredits(report)
	drain()
	if got := readAlert(t, path); got.Pool != apiPool || !got.Timestamp.Equal(now) {
		t.Fatalf("expected fresh alert after recovery, got %+v", got)
	}

	// Simulate gateway restart while auth-alert.json already records the exhausted api_credits state.
	restartedAt := now.Add(45 * time.Minute)
	t.Setenv("QUOTASWITCH_AUTH_ALERT", path)
	p2 := NewPool(nil, nil, nil, nil)
	p2.Now = func() time.Time { return restartedAt }
	p2.StartAuthAlerts(t.Context())
	p2.alertCredits(report)
	time.Sleep(50 * time.Millisecond)
	if got := readAlert(t, path); got.Pool != apiPool || !got.Timestamp.Equal(now) {
		t.Fatalf("restart bumped timestamp for unchanged exhausted api_credits alert: want=%s got=%+v", now, got)
	}

	// Simulate gateway restart while auth-alert.json records an exhausted codex OAuth state.
	codexPath := filepath.Join(t.TempDir(), "codex-auth-alert.json")
	t.Setenv("QUOTASWITCH_AUTH_ALERT", codexPath)
	p3 := NewPool(nil, nil, nil, nil)
	p3.Now = func() time.Time { return now }
	p3.alerts = make(chan authAlert, 8)
	last3 := map[string]time.Time{}
	p3.setAlertSeats(BackendCodex, map[string]string{"oauth-1": "team-1"})
	p3.UpdateSeatHeadroom(BackendCodex, "oauth-1", 0)
	for len(p3.alerts) > 0 {
		p3.writeAlert(codexPath, last3, <-p3.alerts)
	}
	if got := readAlert(t, codexPath); got.Pool != BackendCodex || !got.Timestamp.Equal(now) {
		t.Fatalf("unexpected codex alert: %+v", got)
	}
	p4 := NewPool(nil, nil, nil, nil)
	p4.Now = func() time.Time { return restartedAt }
	p4.StartAuthAlerts(t.Context())
	p4.setAlertSeats(BackendCodex, map[string]string{"oauth-1": "team-1"})
	p4.UpdateSeatHeadroom(BackendCodex, "oauth-1", 0)
	time.Sleep(50 * time.Millisecond)
	if got := readAlert(t, codexPath); got.Pool != BackendCodex || !got.Timestamp.Equal(now) {
		t.Fatalf("restart bumped timestamp for unchanged exhausted codex alert: want=%s got=%+v", now, got)
	}
}
