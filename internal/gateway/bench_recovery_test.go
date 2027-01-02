// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2027 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexBenchClearRunningPool(t *testing.T) {
	now := time.Now().Add(time.Minute) // bench clock ahead of the CLI
	s, p, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, nil)
	seats, err := p.CodexCandidatesWithMode("", "oauth")
	if err != nil {
		t.Fatal(err)
	}
	for _, seat := range seats {
		s.coolCodexCandidate(seat, 429, errNoIncludedQuota)
	}
	p.markCodexRateLimited("seat-a", now.Add(time.Minute), time.Second, now)
	p.MarkCooldown(BackendAgy, "seat-a", time.Hour)
	if ok, err := ClearCodexBench(store.SwitcherDir, "seat-a"); err != nil || !ok {
		t.Fatalf("clear %v: %v", ok, err)
	}
	// An unrelated save must not resurrect an operator-cleared bench.
	p.recordCodexSessionBinding([]string{"session"}, sessionAffinityBinding{seatID: "seat-b", expiresAt: now.Add(time.Hour)})
	for _, pool := range []*Pool{p, NewPool(store, nil, nil, nil)} {
		got, err := pool.CodexCandidatesWithMode("", "oauth")
		if err != nil || len(got) != 1 || got[0].ID != "seat-a" || pool.isCoolingDown(BackendCodex, "seat-a", now) || !pool.isCodexBenched("seat-b", now) {
			t.Fatalf("expected only seat-a available: count=%d err=%v", len(got), err)
		}
		if pool.sessionAffinity["session"].seatID != "seat-b" {
			t.Fatal("lost unrelated binding")
		}
	}
	if !p.isCoolingDown(BackendAgy, "seat-a", now) {
		t.Fatal("cleared another provider")
	}
	now = now.Add(time.Minute)
	p.MarkCodexBenched("seat-a", time.Hour)
	if _, err := p.CodexCandidatesWithMode("", "oauth"); err != ErrCodexSeatsBenched {
		t.Fatalf("later bench lost: %v", err)
	}
}

func TestCodexBenchFreshRecovery(t *testing.T) {
	for _, mode := range []string{"login", "switch", "workspace"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now().UTC()
			_, p, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, nil)
			data, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			b := data.ByID("seat-b")
			b.AuthData.IDToken = makeSeatJWT(t, "", "subject", *b.AuthData.AccountID, "team", now.Add(time.Hour))
			if err := store.Save(data); err != nil {
				t.Fatal(err)
			}
			p.MarkCodexBenched("seat-a", time.Hour)
			p.markCodexBenched(b.ID, time.Hour, b.SeatDigest())
			setBenchGate(t, p, codex.OAuthCooldownKindQuotaReset)
			p = NewPool(store, nil, nil, nil)
			p.Now = func() time.Time { return now }
			now = now.Add(time.Minute)
			sampleTime := now
			body := availableWeeklyQuota
			client := codex.NewUsageClient()
			client.Now = func() time.Time { return sampleTime }
			calls := 0
			status := http.StatusOK
			client.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			sync := func(wantBenched bool) {
				t.Helper()
				p.SyncSeatHeadroom(t.Context(), client)
				if p.isCodexBenched(b.ID, now) != wantBenched || p.isCoolingDown(BackendCodex, b.ID, now) != wantBenched || !p.isCodexBenched("seat-a", now) {
					t.Fatal("unexpected bench/cooldown")
				}
			}
			p.UpdateCodexSeatHeadroom(b.ID, 95, true)
			sync(true)
			if calls != 0 {
				t.Fatal("polled unchanged bench")
			}
			now = now.Add(time.Minute)
			switch mode {
			case "login":
				acct, added, err := store.UpsertTokens(codex.TokenData{IDToken: b.AuthData.IDToken, AccessToken: "new-access", RefreshToken: "new-refresh", AccountID: b.AuthData.AccountID}, "", false, now)
				if err != nil || added || acct.ID != b.ID {
					t.Fatalf("relogin: %v", err)
				}
			case "switch":
				if _, err := store.ActivateAccount(*b, now); err != nil {
					t.Fatal(err)
				}
			case "workspace":
				ws := "workspace-new"
				b.AuthData.AccountID = &ws
				if err := store.Save(data); err != nil {
					t.Fatal(err)
				}
				sampleTime = now.Add(-time.Hour)
			}
			for _, lock := range []string{codex.OAuthCooldownKindDowngrade, codex.OAuthCooldownKindBanWave} {
				setBenchGate(t, p, lock)
				sync(true)
				if calls != 0 {
					t.Fatalf("polled under %s", lock)
				}
			}
			setBenchGate(t, p, codex.OAuthCooldownKindQuotaReset)
			sync(true) // Sample predates the login or bench.
			for _, body = range []string{`{}`, exhaustedCodexQuota, `{"rate_limit":{"limit_reached":true,"secondary_window":{"used_percent":3}}}`} {
				now = now.Add(5 * time.Minute)
				sampleTime = now
				before := calls
				sync(true)
				now = now.Add(time.Minute)
				sync(true)
				if calls != before+1 {
					t.Fatalf("exhausted sampler calls %d", calls-before)
				}
			}
			now = now.Add(5 * time.Minute)
			sampleTime = now
			body = availableWeeklyQuota
			status = http.StatusUnauthorized
			before := calls
			sync(true)
			now = now.Add(time.Minute)
			sync(true)
			if calls != before+1 {
				t.Fatal("repolled rejected login")
			}
			current, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ActivateAccount(*current.ByID(b.ID), now); err != nil {
				t.Fatal(err)
			}
			sampleTime = now.Add(time.Second)
			status = http.StatusOK
			sync(false)
			if _, status := store.OAuthGate(now); status != codex.OAuthPoolStatusFull {
				t.Fatal("quota_reset gate still closed")
			}
			if got, ok := p.SeatHeadroom(BackendCodex, b.ID); !ok || got != 90 {
				t.Fatalf("headroom %d known=%v", got, ok)
			}
			if NewPool(store, nil, nil, nil).isCodexBenched(b.ID, now) {
				t.Fatal("bench survived recovery")
			}
		})
	}
}

func setBenchGate(t *testing.T, p *Pool, kind string) {
	t.Helper()
	gate := new(codex.OAuthPoolGate)
	now := p.now()
	gate.DisableWithPolicy(now, now.Add(4*time.Hour), "fixture", "", kind, kind == codex.OAuthCooldownKindQuotaReset)
	if err := p.CodexStore.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}
}

func TestCodexBenchClearFirstRequest(t *testing.T) {
	for _, first := range []string{"ws", "healthz", "routing"} {
		t.Run(first, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			p := s.Pool
			p.MarkCodexBenched("acc-1", time.Hour)
			p.MarkCodexBenched("acc-2", time.Hour)
			setBenchGate(t, p, codex.OAuthCooldownKindQuotaReset)
			if ok, err := ClearCodexBench(p.CodexStore.SwitcherDir, "acc-1"); err != nil || !ok {
				t.Fatalf("clear %v %v", ok, err)
			}
			switch first {
			case "ws":
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					c, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					c.Close()
				}))
				defer up.Close()
				s.CodexResponsesURL = up.URL
				gw := httptest.NewServer(s)
				defer gw.Close()
				ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
				if err != nil {
					t.Fatal(err)
				}
				defer ws.Close()
				if resp.Header.Get("X-Quotaswitch-Account-ID") != "acc-1" {
					t.Fatal("first WS bypassed cleared OAuth seat")
				}
			case "healthz":
				req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				var status map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || status["codex_oauth_disabled"] != false {
					t.Fatal("stale health")
				}
			case "routing":
				r, _, err := p.RoutingSummary(s.CodexHome, nil)
				if err != nil || r.CodexOAuthDisabled || r.OAuthCandidates != 1 {
					t.Fatalf("stale routing %v", err)
				}
			}
		})
	}
}

func TestCodexBenchStateErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	if ok, err := ClearCodexBench(dir, "unknown"); err != nil || ok {
		t.Fatalf("empty clear %v %v", ok, err)
	}
	s := nativeCreditServer(t, 7, availableWeeklyQuota)
	p := s.Pool
	p.Now = func() time.Time { return time.Now().Add(-7 * time.Hour) }
	p.MarkCodexBenched("acc-1", time.Hour)
	if ok, err := ClearCodexBench(p.CodexStore.SwitcherDir, "acc-1"); err != nil || ok {
		t.Fatalf("expired clear %v %v", ok, err)
	}
	p.Now = time.Now
	p.MarkCodexBenched("acc-2", time.Hour)
	if err := os.WriteFile(p.CodexPoolStateFilePath(), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	p.SyncSeatHeadroom(t.Context(), s.CodexUsage)
	if _, ok := p.SeatHeadroom(BackendCodex, "acc-1"); !ok {
		t.Fatal("quota sampling aborted")
	}
	if _, err := ClearCodexBench(p.CodexStore.SwitcherDir, "acc-2"); err == nil {
		t.Fatal("overwrote unreadable state")
	}
	cands, err := p.CodexCandidatesWithMode("", "auto")
	if err != nil || len(cands) < 2 || cands[0].ID != "acc-1" || cands[1].ID != "first" {
		t.Fatalf("lost in-memory selection: %v", err)
	}
}
