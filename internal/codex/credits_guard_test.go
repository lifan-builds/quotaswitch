// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"path/filepath"
	"testing"
	"time"
)

func TestOfficialFreeCreditAllowedGuard(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	key := "sk-test-guard"
	official := StoredAccount{
		ID:       "official-org",
		Name:     "official-org",
		AuthMode: AuthModeAPIKey,
		AuthData: AuthData{Type: AuthModeAPIKey, Key: &key},
	}
	relay := StoredAccount{
		ID:       "relay-org",
		Name:     "relay-org",
		AuthMode: AuthModeAPIKey,
		AuthData: AuthData{Type: AuthModeAPIKey, Key: &key, BaseURL: "https://relay.example.invalid/v1"},
	}

	fresh := now.Add(-2 * time.Hour)
	stale := now.Add(-(CreditNoCardProofTTL + time.Minute))
	future := now.Add(5 * time.Minute)

	for _, tc := range []struct {
		name  string
		acct  StoredAccount
		entry CreditEntry
		want  bool
	}{
		{
			name:  "relay_always_allowed_even_without_proof",
			acct:  relay,
			entry: CreditEntry{GrantUSD: 50},
			want:  true,
		},
		{
			name:  "official_missing_proof_fails_closed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40},
			want:  false,
		},
		{
			name:  "official_verified_flag_without_timestamp_fails_closed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, NoCardVerified: true},
			want:  false,
		},
		{
			name:  "official_stale_proof_fails_closed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, NoCardVerified: true, NoCardVerifiedAt: &stale},
			want:  false,
		},
		{
			name:  "official_future_skew_proof_fails_closed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, NoCardVerified: true, NoCardVerifiedAt: &future},
			want:  false,
		},
		{
			name:  "official_card_on_file_fails_closed_even_if_flag_true",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, CardOnFile: true, NoCardVerified: true, NoCardVerifiedAt: &fresh},
			want:  false,
		},
		{
			name:  "official_fresh_no_card_verified_allowed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, NoCardVerified: true, NoCardVerifiedAt: &fresh},
			want:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.entry.OfficialFreeCreditAllowed(tc.acct, now); got != tc.want {
				t.Fatalf("OfficialFreeCreditAllowed = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCalibrateCreditNoCardGuardAndFloorHistoryPreservation(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	key := "sk-test-cal"
	exp := now.Add(15 * 24 * time.Hour)
	acct := StoredAccount{
		ID:                    "official-org",
		Name:                  "official-org",
		AuthMode:              AuthModeAPIKey,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &key},
		SubscriptionExpiresAt: &exp,
		CreatedAt:             now.Add(-24 * time.Hour),
	}

	grant := 40.0
	zero := 0.0
	// Unverified official org CANNOT lower safety floor below default (including 0).
	if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, SafetyFloorUSD: &zero}, now); err == nil {
		t.Fatal("expected error lowering floor to 0 on unverified official org")
	}

	// Conflicting card_on_file=true and no_card_verified=true MUST fail.
	trueVal := true
	if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, CardOnFile: &trueVal, NoCardVerified: &trueVal}, now); err == nil {
		t.Fatal("expected error setting both card_on_file and no_card_verified")
	}

	// Verified no-card official org can set grant + metered spend + floor.
	if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, UsedUSD: &zero, NoCardVerified: &trueVal}, now); err != nil {
		t.Fatalf("initial calibrate failed: %v", err)
	}
	if err := store.RecordCreditCall(acct, CreditCallDelta{
		Model:        "gpt-6.3-astra",
		CostUSD:      3.59,
		Requests:     5,
		InputTokens:  12000,
		CachedTokens: 3000,
		OutputTokens: 4500,
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordCreditCall failed: %v", err)
	}

	// Floor-only update (ResetMetered=false) MUST preserve metered_usd, tokens, requests, and spend_buckets.
	floor40 := 40.0
	entry, err := store.CalibrateCredit(acct, CreditCalibration{SafetyFloorUSD: &floor40, ResetMetered: false}, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("floor-only calibrate failed: %v", err)
	}
	if entry.CustomSafetyFloorUSD == nil || *entry.CustomSafetyFloorUSD != 40.0 {
		t.Fatalf("safety_floor_usd = %v, want 40", entry.CustomSafetyFloorUSD)
	}
	if entry.MeteredUSD != 3.59 {
		t.Fatalf("floor-only update wiped metered_usd: got %v, want 3.59", entry.MeteredUSD)
	}
	if entry.Requests != 5 || entry.InputTokens != 12000 || entry.CachedTokens != 3000 || entry.OutputTokens != 4500 {
		t.Fatalf("floor-only update altered counters: %+v", entry)
	}
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if len(ledger.SpendBuckets[acct.ID]) == 0 {
		t.Fatal("floor-only update wiped spend_buckets")
	}
	if usable := entry.UsableUSDForAccount(acct, now.Add(2*time.Minute)); usable != 0 {
		t.Fatalf("usable with floor=40 grant=40 = %v, want 0", usable)
	}

	// Setting card_on_file=true MUST clear no_card_verified and disallow floor=0.
	entry, err = store.CalibrateCredit(acct, CreditCalibration{CardOnFile: &trueVal}, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("marking card_on_file failed: %v", err)
	}
	if !entry.CardOnFile || entry.NoCardVerified || entry.NoCardVerifiedAt != nil {
		t.Fatalf("card_on_file should clear no_card_verified proof: %+v", entry)
	}
	if entry.OfficialFreeCreditAllowed(acct, now.Add(3*time.Minute)) {
		t.Fatal("card_on_file official org must not be allowed")
	}
	if _, err := store.CalibrateCredit(acct, CreditCalibration{SafetyFloorUSD: &zero}, now.Add(4*time.Minute)); err == nil {
		t.Fatal("expected error lowering floor to 0 on card-on-file official org")
	}
}
