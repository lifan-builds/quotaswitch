// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/usage"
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

func TestAgySeatSampleFreshSkipsOnlyIdleStandbySeats(t *testing.T) {
	now := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	p := NewPool(nil, nil, nil, nil)
	p.Now = func() time.Time { return now }

	const seatID = "acct_standby"
	// Active Agy seat must ALWAYS be sampled so external Desktop/agy acp usage is detected promptly.
	p.updateSeatHeadroom(BackendAgy, seatID, seatHeadroomEntry{remainingPct: 95})
	now = now.Add(time.Minute)
	if p.agySeatSampleFresh(seatID, "standby", true, now) {
		t.Fatal("active Agy seat must never skip polling")
	}

	// Standby Agy seat with healthy recent headroom skips redundant 60s polls.
	if !p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("healthy idle standby Agy seat with 1m-old sample should skip poll")
	}

	// Low headroom standby seat must be sampled every tick.
	p.updateSeatHeadroom(BackendAgy, seatID, seatHeadroomEntry{remainingPct: usage.LowHeadroomPercent - 1})
	if p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("low-headroom standby Agy seat must not skip poll")
	}

	// Restore high headroom, then simulate gateway traffic on this standby seat -> must re-poll.
	p.updateSeatHeadroom(BackendAgy, seatID, seatHeadroomEntry{remainingPct: 85})
	now = now.Add(time.Minute)
	if !p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("expected standby seat fresh before gateway use")
	}
	p.recordAgySeatUsed(seatID)
	if p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("standby Agy seat used by gateway since last sample must re-poll")
	}

	// Fresh sample after gateway use skips again until codexIdleSampleInterval elapses.
	now = now.Add(time.Second)
	p.updateSeatHeadroom(BackendAgy, seatID, seatHeadroomEntry{remainingPct: 80})
	now = now.Add(time.Minute)
	if !p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("standby Agy seat should skip after fresh post-use sample")
	}
	now = now.Add(codexIdleSampleInterval)
	if p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("standby Agy seat must re-sample once codexIdleSampleInterval elapses")
	}

	// Standby seat with an active auth incident must re-poll to detect recovery.
	p.updateSeatHeadroom(BackendAgy, seatID, seatHeadroomEntry{remainingPct: 80})
	p.health.dir = t.TempDir()
	p.health.active = map[string]HealthEvent{}
	p.health.transition(HealthEvent{Alias: "standby", Bucket: BackendAgy, Class: "refresh_failed", State: "retrying", At: now})
	if p.agySeatSampleFresh(seatID, "standby", false, now) {
		t.Fatal("auth-failing standby Agy seat must not skip poll")
	}
}
