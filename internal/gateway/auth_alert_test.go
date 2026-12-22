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
