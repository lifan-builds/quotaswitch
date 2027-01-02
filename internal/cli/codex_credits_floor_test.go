// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestPrepareSessionFailsClosedOnChangedKeyOrOrgAndLegacyProof(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(t *testing.T, store *codex.Store, data *codex.AccountsStore)
		wantBkt string
	}{
		{
			name:    "matching_verified_key_and_org_selected",
			mutate:  func(t *testing.T, store *codex.Store, data *codex.AccountsStore) {},
			wantBkt: "codex_api_credits",
		},
		{
			name: "changed_key_same_id_fails_closed",
			mutate: func(t *testing.T, store *codex.Store, data *codex.AccountsStore) {
				newKey := "sk-prep-rotated-paid"
				data.ByID("api-official-prep").AuthData.Key = &newKey
				if err := store.Save(data); err != nil {
					t.Fatal(err)
				}
			},
			wantBkt: "codex_oauth",
		},
		{
			name: "changed_org_same_id_fails_closed",
			mutate: func(t *testing.T, store *codex.Store, data *codex.AccountsStore) {
				newOrg := "org-prep-paid"
				data.ByID("api-official-prep").AuthData.AccountID = &newOrg
				if err := store.Save(data); err != nil {
					t.Fatal(err)
				}
			},
			wantBkt: "codex_oauth",
		},
		{
			name: "legacy_proof_without_identity_fails_closed",
			mutate: func(t *testing.T, store *codex.Store, data *codex.AccountsStore) {
				legacy := `{"version":1,"accounts":{"api-official-prep":{"account_id":"api-official-prep","grant_usd":40,"no_card_verified":true,"no_card_verified_at":"` + testNow.Add(-time.Hour).UTC().Format(time.RFC3339) + `"}}}`
				if err := os.WriteFile(store.CreditLedgerPath(), []byte(legacy), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantBkt: "codex_oauth",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, provider := sessionFixture(t)
			codexHome := filepath.Join(env.dir, "codex-home")
			t.Setenv("CODEX_HOME", codexHome)
			codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), codexHome)

			ws := "ws-prep-id"
			idTok := makeCodexIDToken(t, "seat-prep-id@example.com", "sub-prep-id", ws, "pro")
			if _, _, err := codexStore.UpsertTokens(codex.TokenData{
				IDToken:      idTok,
				AccessToken:  "tok-prep-id",
				RefreshToken: "ref-prep-id",
				AccountID:    &ws,
			}, "seat-prep-id", true, testNow); err != nil {
				t.Fatal(err)
			}
			data, err := codexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			exp := testNow.Add(48 * time.Hour).UTC()
			apiKey := "sk-prep-free-orig"
			orgID := "org-prep-free"
			officialAcct := codex.StoredAccount{
				ID:                    "api-official-prep",
				Name:                  "api-official-prep",
				SubscriptionExpiresAt: &exp,
				AuthMode:              codex.AuthModeAPIKey,
				AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey, AccountID: &orgID},
				CreatedAt:             testNow.Add(-24 * time.Hour),
			}
			data.Accounts = append(data.Accounts, officialAcct)
			if err := codexStore.Save(data); err != nil {
				t.Fatal(err)
			}
			grant, zero := 40.0, 0.0
			noCard := true
			if _, err := codexStore.CalibrateCredit(officialAcct, codex.CreditCalibration{
				GrantUSD: &grant, UsedUSD: &zero, NoCardVerified: &noCard,
			}, testNow.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}

			tc.mutate(t, codexStore, data)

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
			if resp.Data.Bucket != tc.wantBkt {
				t.Fatalf("%s: bucket=%q decision=%q, want %q", tc.name, resp.Data.Bucket, resp.Data.Decision, tc.wantBkt)
			}
		})
	}
}

func TestOpsRotateEnforcesOfficialFreeCreditGuard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		calArgs    []string
		mutateKey  bool
		wantAPIKey bool
	}{
		{
			name:       "card_on_file_refused",
			calArgs:    []string{"--grant", "40", "--used", "2", "--card-on-file", "true"},
			wantAPIKey: false,
		},
		{
			name:       "unverified_refused",
			calArgs:    []string{"--grant", "40", "--used", "2"},
			wantAPIKey: false,
		},
		{
			name:       "verified_then_key_changed_refused",
			calArgs:    []string{"--grant", "40", "--used", "2", "--no-card-verified", "true"},
			mutateKey:  true,
			wantAPIKey: false,
		},
		{
			name:       "verified_no_card_allowed",
			calArgs:    []string{"--grant", "40", "--used", "2", "--no-card-verified", "true"},
			wantAPIKey: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, true)
			codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

			ws := "ws-oauth-rot"
			if _, _, err := codexStore.UpsertTokens(codex.TokenData{
				IDToken:      makeCodexIDToken(t, "oauth@example.com", "sub-oauth", ws, "team"),
				AccessToken:  "tok-oauth",
				RefreshToken: "ref-oauth",
				AccountID:    &ws,
			}, "oauth-seat", true, testNow); err != nil {
				t.Fatal(err)
			}

			exp := testNow.Add(15 * 24 * time.Hour).UTC()
			key := "sk-rot-orig"
			data, err := codexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			data.Accounts = append(data.Accounts, codex.StoredAccount{
				ID:                    "api-rot",
				Name:                  "api-rot",
				SubscriptionExpiresAt: &exp,
				AuthMode:              codex.AuthModeAPIKey,
				AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key},
				CreatedAt:             testNow,
			})
			if err := codexStore.Save(data); err != nil {
				t.Fatal(err)
			}

			whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"plan_type": "team",
					"rate_limit": map[string]any{
						"primary_window": map[string]any{
							"used_percent":         100.0,
							"limit_window_seconds": 18000,
							"reset_at":             testNow.Add(time.Hour).Unix(),
						},
						"secondary_window": map[string]any{
							"used_percent":         20.0,
							"limit_window_seconds": 604800,
							"reset_at":             testNow.Add(24 * time.Hour).Unix(),
						},
					},
				})
			}))
			defer whamSrv.Close()

			usageClient := codex.NewUsageClient()
			usageClient.UsageURL = whamSrv.URL
			usageClient.Now = func() time.Time { return testNow }
			idleOps := &codex.ProcessOps{
				Inspect:         func() codex.ProcessSummary { return codex.ProcessSummary{} },
				CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
				ResumeRecovery:  func(string, []codex.RecoveryTarget) []string { return nil },
			}

			appCal, _, errCal := env.app("")
			appCal.CodexStore = codexStore
			appCal.CodexUsage = usageClient
			args := append([]string{"codex", "credits", "--set", "api-rot"}, tc.calArgs...)
			if code := appCal.Run(args); code != 0 {
				t.Fatalf("calibrate failed: %s", errCal.String())
			}
			if tc.mutateKey {
				d, err := codexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				newKey := "sk-rot-replaced"
				d.ByID("api-rot").AuthData.Key = &newKey
				if err := codexStore.Save(d); err != nil {
					t.Fatal(err)
				}
			}

			appRot, _, _ := env.app("")
			appRot.CodexStore = codexStore
			appRot.CodexUsage = usageClient
			appRot.CodexOps = idleOps
			code := appRot.Run([]string{"ops", "rotate", "--provider", "codex"})
			live, err := codexStore.ReadLiveAuth()
			if err != nil {
				t.Fatal(err)
			}
			gotAPIKey := live.OpenAIAPIKey != nil
			if gotAPIKey != tc.wantAPIKey {
				t.Fatalf("%s: ops rotate exit=%d live OpenAIAPIKey present=%t, want %t", tc.name, code, gotAPIKey, tc.wantAPIKey)
			}
		})
	}
}

func TestOpsRotateSyncMutationsAndExhaustedActive(t *testing.T) {
	for _, mode := range []string{"stable", "orgDuringSync", "cardDuringSync", "keyDuringSync", "exhaustedActive"} {
		t.Run(mode, func(t *testing.T) {
			env := newTestEnv(t, true)
			store := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
			ws := "ws-sync-mut"
			if _, _, err := store.UpsertTokens(codex.TokenData{
				IDToken:      makeCodexIDToken(t, "oauth@example.invalid", "sub-sync", ws, "team"),
				AccessToken:  "mock-access",
				RefreshToken: "mock-refresh",
				AccountID:    &ws,
			}, "oauth", true, testNow); err != nil {
				t.Fatal(err)
			}
			org, key, admin := "org-orig", "sk-orig", "sk-admin"
			exp := testNow.Add(24 * time.Hour)
			d, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			acct := codex.StoredAccount{
				ID:                    "official",
				Name:                  "official",
				AuthMode:              codex.AuthModeAPIKey,
				SubscriptionExpiresAt: &exp,
				AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key, AccountID: &org, AdminKey: &admin},
			}
			d.Accounts = append(d.Accounts, acct)
			if err := store.Save(d); err != nil {
				t.Fatal(err)
			}
			grant, yes := 40.0, true
			if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{GrantUSD: &grant, NoCardVerified: &yes}, testNow); err != nil {
				t.Fatal(err)
			}
			if mode == "exhaustedActive" {
				if _, err := store.ActivateAccount(acct, testNow); err != nil {
					t.Fatal(err)
				}
				if err := store.MarkCreditExhausted(acct, testNow); err != nil {
					t.Fatal(err)
				}
			}

			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/organization/costs" {
					cur, err := store.Load()
					if err != nil {
						t.Error(err)
						return
					}
					switch mode {
					case "orgDuringSync":
						rep := "org-replaced"
						cur.ByID("official").AuthData.AccountID = &rep
						_ = store.Save(cur)
					case "keyDuringSync":
						rep := "sk-replaced"
						cur.ByID("official").AuthData.Key = &rep
						_ = store.Save(cur)
					case "cardDuringSync":
						_, _ = store.CalibrateCredit(acct, codex.CreditCalibration{CardOnFile: &yes}, testNow)
					}
					_, _ = w.Write([]byte(`{"data":[],"has_more":false}`))
					return
				}
				_, _ = w.Write([]byte(`{"plan_type":"team","rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800}}}`))
			}))
			defer up.Close()

			usage := codex.NewUsageClient()
			usage.UsageURL = up.URL
			usage.OpenAIBaseURL = up.URL
			usage.ResetCreditsURL = up.URL + "/reset-credits"
			usage.Now = func() time.Time { return testNow }
			app, _, _ := env.app("")
			app.CodexStore = store
			app.CodexUsage = usage
			app.CodexOps = &codex.ProcessOps{
				Inspect:         func() codex.ProcessSummary { return codex.ProcessSummary{} },
				CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
				ResumeRecovery:  func(string, []codex.RecoveryTarget) []string { return nil },
			}
			code := app.Run([]string{"ops", "rotate", "--provider", "codex"})
			live, err := store.ReadLiveAuth()
			if err != nil {
				t.Fatal(err)
			}
			if mode == "stable" {
				if code != 0 || live.OpenAIAPIKey == nil {
					t.Fatalf("stable verified key not activated: code=%d liveAPI=%t", code, live.OpenAIAPIKey != nil)
				}
				return
			}
			if live.OpenAIAPIKey != nil && code == 0 {
				t.Fatalf("%s: unverified or exhausted identity stayed active with exit 0", mode)
			}
		})
	}
}
