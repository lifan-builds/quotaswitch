// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2027 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexBenchClearRunningPool(t *testing.T) {
	now := time.Now()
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
			p = NewPool(store, nil, nil, nil)
			p.Now = func() time.Time { return now }
			now = now.Add(time.Minute)
			sampleTime := now
			body := availableWeeklyQuota
			client := codex.NewUsageClient()
			client.Now = func() time.Time { return sampleTime }
			calls := 0
			client.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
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
			sync(true) // Sample predates the login or bench.
			sampleTime = now.Add(time.Second)
			for _, body = range []string{`{}`, exhaustedCodexQuota, `{"rate_limit":{"limit_reached":true,"secondary_window":{"used_percent":3}}}`} {
				sync(true)
			}
			body = availableWeeklyQuota
			sync(false)
			if got, ok := p.SeatHeadroom(BackendCodex, b.ID); !ok || got != 90 {
				t.Fatalf("headroom %d known=%v", got, ok)
			}
			if NewPool(store, nil, nil, nil).isCodexBenched(b.ID, now) {
				t.Fatal("bench survived recovery")
			}
		})
	}
}
