// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexSeatSampleFreshSkipsOnlyIdleSeatsWithRecentHeadroom(t *testing.T) {
	now := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	p := NewPool(nil, nil, nil, nil)
	p.Now = func() time.Time { return now }
	acct := codex.StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: codex.AuthModeChatGPT}

	if p.codexSeatSampleFresh(acct, now) {
		t.Fatal("seat without a headroom observation must be sampled")
	}
	p.updateSeatHeadroom(BackendCodex, acct.ID, seatHeadroomEntry{remainingPct: 1})
	if p.codexSeatSampleFresh(acct, now) {
		t.Fatal("low headroom must be sampled even while idle")
	}
	p.updateSeatHeadroom(BackendCodex, acct.ID, seatHeadroomEntry{remainingPct: 80})
	now = now.Add(time.Minute)
	if !p.codexSeatSampleFresh(acct, now) {
		t.Fatal("idle seat with a 1-minute-old observation should skip the poll")
	}

	release, err := p.acquireCodexSeatSlot(context.Background(), acct.ID, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.codexSeatSampleFresh(acct, now) {
		t.Fatal("seat with an in-flight request must be sampled")
	}
	release()
	if p.codexSeatSampleFresh(acct, now) {
		t.Fatal("seat used since its last observation must be sampled")
	}

	p.updateSeatHeadroom(BackendCodex, acct.ID, seatHeadroomEntry{remainingPct: 70})
	now = now.Add(codexIdleSampleInterval)
	if p.codexSeatSampleFresh(acct, now) {
		t.Fatal("idle seat must be re-sampled once codexIdleSampleInterval elapses")
	}
}
