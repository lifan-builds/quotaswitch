// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestCodexCreditsCLIFloorPreservesMeteredAndNoCardGuard(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	codexStore := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	key := "sk-cli-floor-test"
	exp := now.Add(14 * 24 * time.Hour)
	official := codex.StoredAccount{
		ID:                    "official-b",
		Name:                  "official-b",
		AuthMode:              codex.AuthModeAPIKey,
		AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key},
		SubscriptionExpiresAt: &exp,
		CreatedAt:             now.Add(-24 * time.Hour),
	}
	relay := codex.StoredAccount{
		ID:       "relay-x",
		Name:     "relay-x",
		AuthMode: codex.AuthModeAPIKey,
		AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key, BaseURL: "https://relay.example.invalid/v1"},
	}
	if err := codexStore.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{official, relay}}); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	app := &App{
		CodexStore: codexStore,
		Now:        func() time.Time { return now },
		Out:        &stdout,
		Err:        &stderr,
		JSON:       true,
	}

	// 1. Unverified official org MUST reject --floor 0.
	if code := app.cmdCodexCredits([]string{"--set", "official-b", "--grant", "40", "--floor", "0"}); code == 0 {
		t.Fatal("expected --floor 0 to fail on unverified official org")
	}

	// 2. Relay MUST reject --no-card-verified (explicit relay vs official distinction).
	if code := app.cmdCodexCredits([]string{"--set", "relay-x", "--no-card-verified=true"}); code == 0 {
		t.Fatal("expected --no-card-verified to be rejected on third-party relay")
	}

	// 3. Conflicting --card-on-file + --no-card-verified MUST fail.
	if code := app.cmdCodexCredits([]string{"--set", "official-b", "--grant", "40", "--card-on-file=true", "--no-card-verified=true"}); code == 0 {
		t.Fatal("expected conflicting --card-on-file and --no-card-verified to fail")
	}

	// 4. Verified no-card official org succeeds and records metered usage.
	stdout.Reset()
	stderr.Reset()
	if code := app.cmdCodexCredits([]string{"--set", "official-b", "--grant", "40", "--used", "0.67", "--no-card-verified=true"}); code != 0 {
		t.Fatalf("verified set failed (code=%d): %s", code, stderr.String())
	}
	if err := codexStore.RecordCreditCall(official, codex.CreditCallDelta{
		Model:        "gpt-6.3-astra",
		CostUSD:      3.59,
		Requests:     4,
		InputTokens:  552074,
		CachedTokens: 191360,
		OutputTokens: 391,
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordCreditCall failed: %v", err)
	}

	// 5. Floor-only CLI update (`codex credits --set official-b --floor 40`) MUST NOT wipe metered_usd or spend_buckets!
	stdout.Reset()
	stderr.Reset()
	if code := app.cmdCodexCredits([]string{"--set", "official-b", "--floor", "40"}); code != 0 {
		t.Fatalf("floor-only CLI set failed (code=%d): %s", code, stderr.String())
	}
	ledger, err := codexStore.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := ledger.Lookup(official)
	if !ok {
		t.Fatal("missing ledger entry for official-b")
	}
	if entry.MeteredUSD != 3.59 {
		t.Fatalf("floor-only CLI set wiped metered_usd = %v, want 3.59", entry.MeteredUSD)
	}
	if len(ledger.SpendBuckets[official.ID]) == 0 {
		t.Fatal("floor-only CLI set wiped spend_buckets")
	}
	if entry.CustomSafetyFloorUSD == nil || *entry.CustomSafetyFloorUSD != 40 {
		t.Fatalf("safety_floor_usd = %v, want 40", entry.CustomSafetyFloorUSD)
	}
	if entry.UsableUSDForAccount(official, now.Add(2*time.Minute)) != 0 {
		t.Fatalf("usable = %v, want 0", entry.UsableUSDForAccount(official, now.Add(2*time.Minute)))
	}
}

func TestPrepareSessionFailsClosedOnUnverifiedOrCardOnFileOfficialAPIOrg(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cardOnFile     bool
		noCardVerified bool
		proofAge       time.Duration
		wantBucket     string
	}{
		{
			name:           "unverified_official_org_never_selected",
			cardOnFile:     false,
			noCardVerified: false,
			wantBucket:     "codex_oauth", // fails closed, never selects codex_api_credits
		},
		{
			name:           "stale_proof_official_org_never_selected",
			cardOnFile:     false,
			noCardVerified: true,
			proofAge:       codex.CreditNoCardProofTTL + time.Hour,
			wantBucket:     "codex_oauth",
		},
		{
			name:           "card_on_file_official_org_never_selected",
			cardOnFile:     true,
			noCardVerified: false,
			wantBucket:     "codex_oauth",
		},
		{
			name:           "fresh_verified_no_card_official_org_selected",
			cardOnFile:     false,
			noCardVerified: true,
			proofAge:       time.Hour,
			wantBucket:     "codex_api_credits",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, provider := sessionFixture(t)
			codexHome := filepath.Join(env.dir, "codex-home")
			t.Setenv("CODEX_HOME", codexHome)
			codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), codexHome)

			ws := "ws-prep-1"
			idTok := makeCodexIDToken(t, "seat-prep@example.com", "sub-prep-1", ws, "pro")
			if _, _, err := codexStore.UpsertTokens(codex.TokenData{
				IDToken:      idTok,
				AccessToken:  "tok-prep",
				RefreshToken: "ref-prep",
				AccountID:    &ws,
			}, "seat-prep", true, testNow); err != nil {
				t.Fatal(err)
			}
			data, err := codexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			exp := testNow.Add(48 * time.Hour).UTC()
			apiKey := "sk-prep-official"
			officialAcct := codex.StoredAccount{
				ID:                    "api-official-prep",
				Name:                  "api-official-prep",
				SubscriptionExpiresAt: &exp,
				AuthMode:              codex.AuthModeAPIKey,
				AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
				CreatedAt:             testNow.Add(-24 * time.Hour),
			}
			data.Accounts = append(data.Accounts, officialAcct)
			if err := codexStore.Save(data); err != nil {
				t.Fatal(err)
			}

			grant := 40.0
			zero := 0.0
			calAt := testNow.Add(-tc.proofAge)
			cal := codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &zero}
			if tc.cardOnFile {
				v := true
				cal.CardOnFile = &v
			}
			if tc.noCardVerified {
				v := true
				cal.NoCardVerified = &v
			}
			if _, err := codexStore.CalibrateCredit(officialAcct, cal, calAt); err != nil {
				t.Fatal(err)
			}

			// Exhaust OAuth seat so prepare-session evaluates API credit fallback.
			pool := gateway.NewPool(codexStore, nil, nil, nil)
			pool.Now = func() time.Time { return testNow }
			for _, acct := range data.Accounts {
				if acct.AuthMode == codex.AuthModeChatGPT {
					pool.UpdateSeatHeadroom(gateway.BackendCodex, acct.ID, 0)
				}
			}
			gwSrv := gateway.NewServer(pool, codexHome, gateway.DefaultAPIKey)
			ts := httptest.NewServer(gwSrv)
			t.Cleanup(ts.Close)
			if err := codex.EnableCodexPool(codexHome, ts.URL); err != nil {
				t.Fatal(err)
			}

			app, out, stderr := env.app("")
			app.CodexStore = codexStore
			app.UsageFull = provider
			app.Now = func() time.Time { return testNow }
			_ = app.Run([]string{"ops", "prepare-session", "--readonly", "--agent", "codex", "--model", "gpt-6.3-astra", "--work", "coding", "--effort", "high", "--json"})

			var resp struct {
				Data sessionDecision `json:"data"`
			}
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatalf("parse prepare-session output %q (stderr=%q): %v", out.String(), stderr.String(), err)
			}
			if resp.Data.Bucket != tc.wantBucket {
				t.Fatalf("%s: bucket=%q decision=%q, want bucket=%q", tc.name, resp.Data.Bucket, resp.Data.Decision, tc.wantBucket)
			}
		})
	}
}
