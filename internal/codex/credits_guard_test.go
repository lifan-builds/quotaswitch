// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
			name:  "official_legacy_missing_identity_fails_closed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, NoCardVerified: true, NoCardVerifiedAt: &fresh},
			want:  false,
		},
		{
			name:  "official_fresh_no_card_verified_allowed",
			acct:  official,
			entry: CreditEntry{GrantUSD: 40, NoCardVerified: true, NoCardVerifiedAt: &fresh, NoCardVerifiedIdentity: official.NoCardProofIdentity()},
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

func TestNoCardProofBoundToOrgAndKeyIdentity(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	origKey := "sk-free-secret-original-999"
	newKey := "sk-paid-secret-rotated-888"
	origOrg := "org-free-alpha"
	newOrg := "org-paid-beta"
	exp := now.Add(15 * 24 * time.Hour)

	acct := StoredAccount{
		ID:                    "same-local-id",
		Name:                  "official-free",
		AuthMode:              AuthModeAPIKey,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &origKey, AccountID: &origOrg},
		SubscriptionExpiresAt: &exp,
		CreatedAt:             now.Add(-24 * time.Hour),
	}

	grant, zero := 40.0, 0.0
	trueVal := true
	entry, err := store.CalibrateCredit(acct, CreditCalibration{
		GrantUSD:       &grant,
		UsedUSD:        &zero,
		SafetyFloorUSD: &zero,
		NoCardVerified: &trueVal,
	}, now)
	if err != nil {
		t.Fatalf("calibrate verified org: %v", err)
	}
	if !entry.OfficialFreeCreditAllowed(acct, now.Add(time.Minute)) {
		t.Fatal("verified org should be allowed for its exact key and org")
	}
	if got := entry.EffectiveSafetyFloorUSD(acct); got != 0 {
		t.Fatalf("verified org floor = %v, want 0", got)
	}

	// Raw secrets must never be persisted to credit_ledger.json.
	rawLedger, err := os.ReadFile(store.CreditLedgerPath())
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if strings.Contains(string(rawLedger), origKey) {
		t.Fatalf("credit_ledger.json leaked raw API key!")
	}

	// 1. Legacy/missing identity proof (booleans + fresh timestamp only) MUST fail closed.
	fresh := now.Add(-time.Hour)
	legacyEntry := CreditEntry{GrantUSD: 40, NoCardVerified: true, NoCardVerifiedAt: &fresh}
	if legacyEntry.OfficialFreeCreditAllowed(acct, now) {
		t.Fatal("legacy proof without identity binding must fail closed")
	}
	if got := legacyEntry.EffectiveSafetyFloorUSD(acct); got < CreditSafetyFloorUSD {
		t.Fatalf("legacy proof floor = %v, want >= %v", got, CreditSafetyFloorUSD)
	}

	// 2. Changed API key under the same local store ID MUST lose authorization and revert floor >= $3.
	changedKeyAcct := acct
	changedKeyAcct.AuthData.Key = &newKey
	if entry.OfficialFreeCreditAllowed(changedKeyAcct, now.Add(time.Minute)) {
		t.Fatal("changed API key under same local store ID must lose authorization")
	}
	if got := entry.EffectiveSafetyFloorUSD(changedKeyAcct); got < CreditSafetyFloorUSD {
		t.Fatalf("changed key floor = %v, want >= %v", got, CreditSafetyFloorUSD)
	}

	// 3. Changed billing org under the same local store ID MUST lose authorization.
	changedOrgAcct := acct
	changedOrgAcct.AuthData.AccountID = &newOrg
	if entry.OfficialFreeCreditAllowed(changedOrgAcct, now.Add(time.Minute)) {
		t.Fatal("changed org under same local store ID must lose authorization")
	}

	// 4. Cleared billing org under the same local store ID MUST lose authorization.
	clearedOrgAcct := acct
	clearedOrgAcct.AuthData.AccountID = nil
	if entry.OfficialFreeCreditAllowed(clearedOrgAcct, now.Add(time.Minute)) {
		t.Fatal("cleared org under same local store ID must lose authorization")
	}

	// 5. Higher manual floor (e.g. $40) MUST still be preserved even after key/org change.
	floor40 := 40.0
	entry40, err := store.CalibrateCredit(acct, CreditCalibration{SafetyFloorUSD: &floor40, ResetMetered: false}, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("set manual floor 40: %v", err)
	}
	if got := entry40.EffectiveSafetyFloorUSD(changedKeyAcct); got != 40.0 {
		t.Fatalf("manual floor 40 after key change = %v, want 40", got)
	}
}

func TestRelayOfficialHostAndUsageHasCreditsGuard(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, bad := range []string{
		"https://api.openai.com/v1",
		"https://api.openai.com./v1",
		"https://API.OPENAI.COM./v1",
		"https://chatgpt.com/v1",
		"https://chatgpt.com./v1",
		"https://sub.openai.com/v1",
	} {
		if _, err := NormalizeRelayBaseURL(bad); err == nil {
			t.Errorf("NormalizeRelayBaseURL(%q) succeeded, want error", bad)
		}
		key := "sk-fake-relay"
		acct := StoredAccount{
			ID:       "bad-relay",
			Name:     "bad-relay",
			AuthMode: AuthModeAPIKey,
			AuthData: AuthData{Type: AuthModeAPIKey, Key: &key, BaseURL: bad},
		}
		if acct.IsRelay() {
			t.Errorf("IsRelay() = true for official host %q, want false", bad)
		}
	}
	goodKey := "sk-real-relay"
	realRelay := StoredAccount{
		ID:       "real-relay",
		Name:     "real-relay",
		AuthMode: AuthModeAPIKey,
		AuthData: AuthData{Type: AuthModeAPIKey, Key: &goodKey, BaseURL: "https://relay.invalid/v1"},
	}
	if _, err := NormalizeRelayBaseURL(realRelay.AuthData.BaseURL); err != nil {
		t.Fatalf("NormalizeRelayBaseURL(realRelay): %v", err)
	}
	if !realRelay.IsRelay() {
		t.Fatal("realRelay.IsRelay() = false, want true")
	}

	// UsageClient.FetchUsage must report HasCredits=false for card-on-file, unverified, or changed-key official orgs.
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	exp := now.Add(14 * 24 * time.Hour)
	key1, key2 := "sk-usage-orig", "sk-usage-rotated"
	official := StoredAccount{
		ID:                    "official-usage",
		Name:                  "official-usage",
		AuthMode:              AuthModeAPIKey,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &key1},
		SubscriptionExpiresAt: &exp,
		CreatedAt:             now.Add(-time.Hour),
	}
	grant, used := 40.0, 2.0
	cardTrue := true
	if _, err := store.CalibrateCredit(official, CreditCalibration{GrantUSD: &grant, UsedUSD: &used, CardOnFile: &cardTrue}, now); err != nil {
		t.Fatal(err)
	}
	client := NewUsageClient()
	client.Now = func() time.Time { return now }
	snap, err := client.FetchUsage(context.Background(), store, official, false)
	if err != nil {
		t.Fatal(err)
	}
	if snap.HasCredits {
		t.Fatal("card-on-file official account reported HasCredits=true")
	}

	cardFalse, noCardTrue := false, true
	if _, err := store.CalibrateCredit(official, CreditCalibration{CardOnFile: &cardFalse, NoCardVerified: &noCardTrue}, now); err != nil {
		t.Fatal(err)
	}
	snap, err = client.FetchUsage(context.Background(), store, official, false)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.HasCredits {
		t.Fatal("verified no-card official account reported HasCredits=false")
	}

	rotated := official
	rotated.AuthData.Key = &key2
	snap, err = client.FetchUsage(context.Background(), store, rotated, false)
	if err != nil {
		t.Fatal(err)
	}
	if snap.HasCredits {
		t.Fatal("changed-key official account reported HasCredits=true")
	}
}

func TestEmptyOrgCostsSyncPreservesConfirmedExhaustion(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	key, admin, org := "sk-sync-key", "sk-admin-key", "org-sync-1"
	exp := now.Add(14 * 24 * time.Hour)
	acct := StoredAccount{
		ID:                    "api-sync-exh",
		Name:                  "api-sync-exh",
		AuthMode:              AuthModeAPIKey,
		SubscriptionExpiresAt: &exp,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &key, AdminKey: &admin, AccountID: &org},
		CreatedAt:             now.Add(-time.Hour),
	}
	if err := store.Save(&AccountsStore{Accounts: []StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	grant, yes := 40.0, true
	if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, NoCardVerified: &yes}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkCreditExhausted(acct, now); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[],"has_more":false}`)
	}))
	defer srv.Close()

	client := NewUsageClient()
	client.Now = func() time.Time { return now }
	client.OpenAIBaseURL = srv.URL
	snap, err := client.FetchUsage(context.Background(), store, acct, false)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := ledger.Lookup(acct)
	if !entry.Exhausted || snap.HasCredits {
		t.Fatalf("empty org costs sync reopened confirmed exhaustion: exhausted=%t hasCredits=%t", entry.Exhausted, snap.HasCredits)
	}
}

func TestOrgCostsSyncReconciliationPreservesSpendWithoutDoubleCounting(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	key, admin, org := "sk-reconcile-key", "sk-reconcile-admin", "org-reconcile-1"
	exp := now.Add(14 * 24 * time.Hour)
	acct := StoredAccount{
		ID:                    "api-reconcile",
		Name:                  "api-reconcile",
		AuthMode:              AuthModeAPIKey,
		SubscriptionExpiresAt: &exp,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &key, AdminKey: &admin, AccountID: &org},
		CreatedAt:             now.Add(-time.Hour),
	}
	if err := store.Save(&AccountsStore{Accounts: []StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	grant, baseUsed, floor, yes := 10.0, 0.45, 9.05, true
	if _, err := store.CalibrateCredit(acct, CreditCalibration{
		GrantUSD:       &grant,
		UsedUSD:        &baseUsed,
		SafetyFloorUSD: &floor,
		NoCardVerified: &yes,
		ResetMetered:   true,
	}, now); err != nil {
		t.Fatal(err)
	}
	// Record $0.50 local spend -> total $0.95 (at $9.05 floor, usable = $0.00).
	if err := store.RecordCreditCall(acct, CreditCallDelta{Model: "gpt-6.3-astra", CostUSD: 0.50, Requests: 1, OutputTokens: 12500}, now); err != nil {
		t.Fatal(err)
	}

	var nextSynced float64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if nextSynced <= 0 {
			_, _ = io.WriteString(w, `{"data":[],"has_more":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"results":[{"amount":{"value":`+strconv.FormatFloat(nextSynced, 'f', 4, 64)+`}}]}],"has_more":false}`)
	}))
	defer srv.Close()

	client := NewUsageClient()
	client.OpenAIBaseURL = srv.URL

	// 1. Empty lagging sync ($0.00) must preserve $0.45 baseline + $0.50 metered = $0.95 (usable = $0).
	nextSynced = 0
	client.Now = func() time.Time { return now.Add(2 * time.Minute) }
	e1, err := client.SyncOrgCosts(context.Background(), store, acct, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(e1.UsedUSD()-0.95) > 1e-6 || math.Abs(e1.MeteredUSD-0.50) > 1e-6 || e1.UsableUSDForAccount(acct, now.Add(2*time.Minute)) > 1e-6 {
		t.Fatalf("empty sync erased local spend: %+v", e1)
	}

	// 2. Partial catch-up sync ($0.60) absorbs $0.15 of metered without double counting -> total stays $0.95.
	nextSynced = 0.60
	e2, err := client.SyncOrgCosts(context.Background(), store, acct, now.Add(4*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(e2.BaselineUsedUSD-0.60) > 1e-6 || math.Abs(e2.MeteredUSD-0.35) > 1e-6 || math.Abs(e2.UsedUSD()-0.95) > 1e-6 {
		t.Fatalf("partial sync double-counted or dropped spend: %+v", e2)
	}

	// 3. Authoritative higher sync ($1.20) advances baseline to $1.20 and clears absorbed metered to $0.
	nextSynced = 1.20
	e3, err := client.SyncOrgCosts(context.Background(), store, acct, now.Add(6*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(e3.BaselineUsedUSD-1.20) > 1e-6 || math.Abs(e3.MeteredUSD) > 1e-6 || math.Abs(e3.UsedUSD()-1.20) > 1e-6 {
		t.Fatalf("higher authoritative sync mismatch: %+v", e3)
	}

	// 4. Subsequent local call ($0.10) accumulates cleanly on top of $1.20 -> $1.30.
	if err := store.RecordCreditCall(acct, CreditCallDelta{Model: "gpt-6.3-astra", CostUSD: 0.10, Requests: 1, OutputTokens: 2500}, now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	ledger, _ := store.LoadCreditLedger()
	e4, _ := ledger.Lookup(acct)
	if math.Abs(e4.UsedUSD()-1.30) > 1e-6 {
		t.Fatalf("post-sync local call total = %.6f, want 1.30", e4.UsedUSD())
	}

	// 5. Explicit manual calibration (Synced: false) still resets when operator overrides.
	manualUsed := 0.25
	e5, err := store.CalibrateCredit(acct, CreditCalibration{UsedUSD: &manualUsed, ResetMetered: true}, now.Add(8*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(e5.BaselineUsedUSD-0.25) > 1e-6 || math.Abs(e5.MeteredUSD) > 1e-6 {
		t.Fatalf("manual calibration did not reset: %+v", e5)
	}
}
