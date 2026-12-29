// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestOAuthPoolGateLifecycle72hCooldownCanaryConfirm(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	t0 := time.Date(2026, 12, 28, 19, 0, 0, 0, time.FixedZone("PST", -8*3600))
	cooldownEnd := t0.Add(72 * time.Hour) // 2026-12-31T19:00:00-08:00

	seatA := StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: AuthModeChatGPT}
	seatB := StoredAccount{ID: "seat-b", Name: "seat-b", AuthMode: AuthModeChatGPT}
	apiSeat := StoredAccount{ID: "api-1", Name: "api-1", AuthMode: AuthModeAPIKey}

	// Default (no gate file): full mode.
	if gate, status := store.OAuthGate(t0); status != OAuthPoolStatusFull || gate != nil {
		t.Fatalf("default gate = (%v, %q), want (nil, full)", gate, status)
	}

	// Disable for 72h cooldown.
	gate := &OAuthPoolGate{}
	gate.Disable(t0, cooldownEnd, "Item 633 P0 72h cooldown", "633")
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	loaded, status := store.OAuthGate(t0.Add(time.Hour))
	if status != OAuthPoolStatusDisabled || !loaded.IsDisabled(t0.Add(time.Hour)) {
		t.Fatalf("during cooldown status = %q, want disabled", status)
	}
	if loaded.AllowsSeat(seatA, t0.Add(time.Hour)) || loaded.AllowsSeat(seatB, t0.Add(time.Hour)) {
		t.Fatal("disabled gate must block all OAuth seats")
	}
	if !loaded.AllowsSeat(apiSeat, t0.Add(time.Hour)) {
		t.Fatal("API key seat should not be blocked by OAuth gate")
	}

	// Cannot start canary before T+72h cooldown ends.
	if err := loaded.StartCanary(cooldownEnd.Add(-time.Minute), seatA.ID, seatA.Name, 20*time.Minute); !errors.Is(err, ErrCooldownActive) {
		t.Fatalf("early StartCanary err = %v, want ErrCooldownActive", err)
	}

	// Confirm delay must be in [15m, 30m].
	if err := loaded.StartCanary(cooldownEnd, seatA.ID, seatA.Name, 5*time.Minute); err == nil {
		t.Fatal("expected error for confirm delay < 15m")
	}
	if err := loaded.StartCanary(cooldownEnd, seatA.ID, seatA.Name, 45*time.Minute); err == nil {
		t.Fatal("expected error for confirm delay > 30m")
	}

	// At T+72h, enable strictly 1 canary seat with 20m confirmation window.
	if err := loaded.StartCanary(cooldownEnd, seatA.ID, seatA.Name, 20*time.Minute); err != nil {
		t.Fatalf("StartCanary at T+72h failed: %v", err)
	}
	if err := store.SaveOAuthPoolGate(loaded); err != nil {
		t.Fatal(err)
	}

	canaryNow := cooldownEnd.Add(5 * time.Minute)
	loaded, status = store.OAuthGate(canaryNow)
	if status != OAuthPoolStatusCanary || loaded.MaxSeats != 1 {
		t.Fatalf("canary status = %q max_seats=%d, want canary max_seats=1", status, loaded.MaxSeats)
	}
	if !loaded.AllowsSeat(seatA, canaryNow) || loaded.AllowsSeat(seatB, canaryNow) {
		t.Fatal("canary mode must allow strictly the 1 designated canary seat")
	}

	// Cannot confirm to full before the 20m confirmation delay elapses.
	if err := loaded.ConfirmFull(cooldownEnd.Add(19*time.Minute), true); !errors.Is(err, ErrCanaryNotReady) {
		t.Fatalf("early ConfirmFull err = %v, want ErrCanaryNotReady", err)
	}

	// Cannot confirm to full if the second confirmation check is unhealthy.
	if err := loaded.ConfirmFull(cooldownEnd.Add(20*time.Minute), false); err == nil {
		t.Fatal("unhealthy canary must not flip to full")
	}

	// After 20m with healthy second check, flip to full.
	if err := loaded.ConfirmFull(cooldownEnd.Add(20*time.Minute), true); err != nil {
		t.Fatalf("ConfirmFull after 20m failed: %v", err)
	}
	if err := store.SaveOAuthPoolGate(loaded); err != nil {
		t.Fatal(err)
	}

	loaded, status = store.OAuthGate(cooldownEnd.Add(21 * time.Minute))
	if status != OAuthPoolStatusFull || !loaded.AllowsSeat(seatA, cooldownEnd.Add(21*time.Minute)) || !loaded.AllowsSeat(seatB, cooldownEnd.Add(21*time.Minute)) {
		t.Fatalf("after confirm status = %q, want full allowing all seats", status)
	}
}

func TestOAuthPoolGateEnvOverrideForcesDisabled(t *testing.T) {
	t.Setenv(envCodexOAuthDisabled, "1")
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Now().UTC()
	if !store.OAuthGateDisabled(now) {
		t.Fatal("expected env override to force Codex OAuth pool disabled")
	}
}
