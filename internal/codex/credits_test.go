// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestAstraStandardCost(t *testing.T) {
	for _, tc := range []struct {
		input int
		want  float64
	}{
		{272000, 1.6 + 0.0288 + 0.04},
		{272001, 3.200016 + 0.0576 + 0.06},
	} {
		got := EstimateTokenCostUSD("gpt-6.3-astra", tc.input, 72000, 1000, false)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("input=%d cost=%f, want %f", tc.input, got, tc.want)
		}
	}
}

func TestCreditLedgerAndOrgCostsSync(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2026, 11, 15, 19, 0, 0, 0, time.UTC)
	exp := time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC)
	key := "test-api-key-alpha"
	email := "builder@example.com"

	acct := StoredAccount{
		ID:                    "acct-api-1",
		Name:                  "api-builder-exp1130",
		Email:                 &email,
		SubscriptionExpiresAt: &exp,
		AuthMode:              AuthModeAPIKey,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &key},
		CreatedAt:             now,
	}

	grant := 120.0
	used := 10.0
	noCard := true
	entry, err := store.CalibrateCredit(acct, CreditCalibration{
		GrantUSD:       &grant,
		UsedUSD:        &used,
		NoCardVerified: &noCard,
		ResetMetered:   true,
	}, now)
	if err != nil {
		t.Fatalf("CalibrateCredit: %v", err)
	}
	if math.Abs(entry.RemainingUSD(now, &exp)-110.0) > 1e-6 {
		t.Fatalf("remaining = %.4f, want 110.0", entry.RemainingUSD(now, &exp))
	}

	// Meter a call with 1M input (500k cached) and 200k output on gpt-5.4:
	// uncached 500k * $2.50/M = $1.25; cached 500k * $0.625/M = $0.3125; out 200k * $10/M = $2.00 => $3.5625
	cost := EstimateTokenCostUSD("gpt-5.4", 1_000_000, 500_000, 200_000, false)
	if math.Abs(cost-3.5625) > 1e-6 {
		t.Fatalf("EstimateTokenCostUSD = %.6f, want 3.5625", cost)
	}
	if err := store.RecordCreditCall(acct, CreditCallDelta{
		Model:        "gpt-5.4",
		CostUSD:      cost,
		Requests:     1,
		InputTokens:  1_000_000,
		CachedTokens: 500_000,
		OutputTokens: 200_000,
	}, now); err != nil {
		t.Fatalf("RecordCreditCall: %v", err)
	}

	client := NewUsageClient()
	client.Now = func() time.Time { return now }
	snap, err := client.FetchUsage(context.Background(), store, acct, false)
	if err != nil {
		t.Fatalf("FetchUsage: %v", err)
	}
	if !snap.HasCredits || snap.CreditBalance != "$106.44/$120" {
		t.Fatalf("unexpected CreditBalance: has=%v bal=%q", snap.HasCredits, snap.CreditBalance)
	}
	if snap.Weekly == nil || snap.Weekly.RemainingPercent != 89 {
		t.Fatalf("unexpected Weekly snapshot: %+v", snap.Weekly)
	}
	uSnap := snap.ToUsageSnapshot()
	if uSnap.LimitGroup() != "Credits $106.44/$120" {
		t.Fatalf("LimitGroup = %q, want Credits $106.44/$120", uSnap.LimitGroup())
	}

	// Verify optional sk-admin-... HTTP org costs sync (with pagination + string/float values)
	// advances baseline monotonically without double-counting local metered spend.
	costsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-admin-key-alpha" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.URL.Query().Get("page") == "p2" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"results": []map[string]any{{"amount": map[string]any{"value": "2.57"}}}},
				},
				"has_more": false,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"results": []map[string]any{{"amount": map[string]any{"value": 12.50}}}},
			},
			"has_more":  true,
			"next_page": "p2",
		})
	}))
	defer costsSrv.Close()

	adminKey := "test-admin-key-alpha"
	acct.AuthData.AdminKey = &adminKey
	client.OpenAIBaseURL = costsSrv.URL
	client.HTTPClient = costsSrv.Client()

	syncedSnap, err := client.FetchUsage(context.Background(), store, acct, false)
	if err != nil {
		t.Fatalf("FetchUsage with AdminKey: %v", err)
	}
	if syncedSnap.CreditBalance != "$104.93/$120" {
		t.Fatalf("synced CreditBalance = %q, want $104.93/$120", syncedSnap.CreditBalance)
	}
}

func TestCreditLedgerKeepsReusedAliasAccountsSeparate(t *testing.T) {
	const alias = "API Key account"
	oldAccount := StoredAccount{ID: "old-seat", Name: alias}
	replacement := StoredAccount{ID: "new-seat", Name: alias}
	for _, key := range []string{oldAccount.ID, alias} {
		t.Run(key, func(t *testing.T) {
			oldEntry := CreditEntry{AccountID: oldAccount.ID, Alias: alias, GrantUSD: 100, Exhausted: true}
			ledger := &CreditLedger{Accounts: map[string]CreditEntry{key: oldEntry}}
			if _, ok := ledger.Lookup(replacement); ok {
				t.Error("replacement inherited the old account's credit entry")
			}
			ledger.upsert(replacement, CreditEntry{Requests: 1})
			if entry, ok := ledger.Lookup(oldAccount); !ok || entry != oldEntry {
				t.Error("writing the replacement's credit entry changed the old account's entry")
			}
			if entry, ok := ledger.Lookup(replacement); !ok || entry.AccountID != replacement.ID || entry.Requests != 1 || entry.Exhausted {
				t.Errorf("replacement credit entry = %+v, found = %t", entry, ok)
			}
		})
	}
}

func TestCreditLedgerLegacyNameMatchingAccountID(t *testing.T) {
	owner := StoredAccount{ID: "seat-id", Name: "owner"}
	legacy := StoredAccount{Name: owner.ID}
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	for _, key := range []string{owner.ID, owner.Name} {
		t.Run(key, func(t *testing.T) {
			store := NewStore(t.TempDir(), "")
			ownerEntry := CreditEntry{AccountID: owner.ID, Alias: owner.Name, GrantUSD: 100, MeteredUSD: 2}
			prefixedAlias := StoredAccount{Name: "alias:" + legacy.Name}
			seed := CreditLedger{
				Accounts: map[string]CreditEntry{
					key:                ownerEntry,
					prefixedAlias.Name: {GrantUSD: 20},
				},
				SpendBuckets: map[string][]CreditSpendBucket{
					key: {{HourUnix: now.Unix(), CostUSD: 2, Requests: 1}},
				},
			}
			if err := store.saveCreditLedgerUnlocked(&seed); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordCreditCall(legacy, CreditCallDelta{CostUSD: 3}, now); err != nil {
				t.Fatal(err)
			}
			ledger, err := store.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := ledger.Lookup(owner); !ok || got != ownerEntry {
				t.Errorf("owner entry = %+v, found = %t", got, ok)
			}
			if got, ok := ledger.Lookup(prefixedAlias); !ok || got.GrantUSD != 20 {
				t.Errorf("literal alias entry = %+v, found = %t", got, ok)
			}
			if got, ok := ledger.Lookup(legacy); !ok || got.AccountID != "" || got.GrantUSD != 0 || got.MeteredUSD != 3 {
				t.Errorf("name-only entry = %+v, found = %t", got, ok)
			}
			if got := ledger.Trailing24hBurnRateUSDPerDay(legacy, now); got != 3*24 {
				t.Errorf("name-only burn rate = %g, want %d", got, 3*24)
			}
			if _, err := store.CalibrateCredit(legacy, CreditCalibration{ResetMetered: true}, now); err != nil {
				t.Fatal(err)
			}
			ledger, err = store.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			if got := ledger.Trailing24hBurnRateUSDPerDay(legacy, now); got != 0 {
				t.Errorf("name-only burn rate after reset = %g, want 0", got)
			}
			if got := ledger.Trailing24hBurnRateUSDPerDay(owner, now); got != 2*24 {
				t.Errorf("owner burn rate after name-only reset = %g, want %d", got, 2*24)
			}
		})
	}
}

func TestCreditLedgerMigratesNameOnlySpendToItsOwnID(t *testing.T) {
	owner := StoredAccount{ID: "seat-id", Name: "owner"}
	legacy := StoredAccount{Name: owner.ID}
	promoted := StoredAccount{ID: "assigned-id", Name: legacy.Name}
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	store := NewStore(t.TempDir(), "")
	seed := CreditLedger{
		Accounts: map[string]CreditEntry{legacy.Name: {GrantUSD: 100, MeteredUSD: 2}},
		SpendBuckets: map[string][]CreditSpendBucket{
			legacy.Name: {{HourUnix: now.Unix(), CostUSD: 2, Requests: 1}},
		},
	}
	if err := store.saveCreditLedgerUnlocked(&seed); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(owner, CreditCallDelta{CostUSD: 3}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(promoted, CreditCallDelta{CostUSD: 5}, now); err != nil {
		t.Fatal(err)
	}
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := ledger.Lookup(promoted); !ok || got.AccountID != promoted.ID || got.GrantUSD != 100 || got.MeteredUSD != 7 {
		t.Errorf("migrated entry = %+v, found = %t", got, ok)
	}
	if _, ok := ledger.Lookup(legacy); ok {
		t.Error("name-only row still exists after promotion")
	}
	if got := ledger.Trailing24hBurnRateUSDPerDay(promoted, now); got != 7*24 {
		t.Errorf("migrated burn rate = %g, want %d", got, 7*24)
	}
	if _, err := store.CalibrateCredit(promoted, CreditCalibration{ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	ledger, err = store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := ledger.Lookup(owner); !ok || got.AccountID != owner.ID || got.GrantUSD != 0 || got.MeteredUSD != 3 {
		t.Errorf("owner entry = %+v, found = %t", got, ok)
	}
	if got := ledger.Trailing24hBurnRateUSDPerDay(owner, now); got != 3*24 {
		t.Errorf("owner burn rate after migration and reset = %g, want %d", got, 3*24)
	}
}

func TestCreditLedgerConcurrentGoroutines(t *testing.T) {
	const workers = 16
	store := NewStore(t.TempDir(), "")
	account := StoredAccount{ID: "shared-api-account"}
	now := time.Unix(0, 0)
	start := make(chan struct{})
	errs := make(chan error, workers)
	for range workers {
		go func() {
			<-start
			errs <- store.RecordCreditCall(account, CreditCallDelta{}, now)
		}()
	}
	close(start)
	for range workers {
		if err := <-errs; err != nil {
			t.Errorf("RecordCreditCall: %v", err)
		}
	}
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if entry, _ := ledger.Lookup(account); entry.Requests != workers {
		t.Errorf("metered requests = %d, want %d", entry.Requests, workers)
	}
}

func TestCreditLedgerConcurrentProcesses(t *testing.T) {
	const workers = 4
	const calls = 24
	const grant = 100.0
	account := StoredAccount{ID: "shared-api-account"}
	now := time.Unix(0, 0)
	delta := CreditCallDelta{CostUSD: 0.125, InputTokens: 17}
	if dir := concurrentStoreWorkerDir(t); dir != "" {
		store := NewStore(dir, "")
		for range calls {
			if err := store.RecordCreditCall(account, delta, now); err != nil {
				t.Fatal(err)
			}
		}
		grantUSD := grant
		if _, err := store.CalibrateCredit(account, CreditCalibration{GrantUSD: &grantUSD}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.MarkCreditExhausted(account, now); err != nil {
			t.Fatal(err)
		}
		return
	}
	store := NewStore(filepath.Join(t.TempDir(), "switcher"), "")
	runConcurrentStoreWorkers(t, t.Name(), store.SwitcherDir, workers)
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := ledger.Lookup(account)
	if entry.Requests != workers*calls || entry.InputTokens != workers*calls*delta.InputTokens || entry.MeteredUSD != workers*calls*delta.CostUSD {
		t.Errorf("metered totals = %d requests, %d input tokens, $%.2f", entry.Requests, entry.InputTokens, entry.MeteredUSD)
	}
	if entry.GrantUSD != grant || !entry.Exhausted {
		t.Errorf("grant = $%.2f, exhausted = %v", entry.GrantUSD, entry.Exhausted)
	}
}

const concurrentStoreWorkerEnv = "QUOTASWITCH_TEST_STORE_DIR"

func concurrentStoreWorkerDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv(concurrentStoreWorkerEnv)
	if dir != "" {
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runConcurrentStoreWorkers(t *testing.T, testName, storeDir string, workers int) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started := make(chan struct{}, workers)
	results := make(chan error, workers)
	for range workers {
		go func() {
			cmd := exec.CommandContext(ctx, binary, "-test.run=^"+testName+"$")
			cmd.Env = append(cmd.Environ(), concurrentStoreWorkerEnv+"="+storeDir)
			cmd.Stdin = reader
			var output bytes.Buffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			err := cmd.Start()
			started <- struct{}{}
			if err == nil {
				err = cmd.Wait()
			}
			if err != nil {
				err = fmt.Errorf("store worker: %w\n%s", err, output.Bytes())
			}
			results <- err
		}()
	}
	for range workers {
		<-started
	}
	if err := writer.Close(); err != nil {
		t.Error(err)
	}
	for range workers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func TestFetchOpenAIOrgCostsTruncatedPaginationErrors(t *testing.T) {
	t.Run("exceeds max page budget with has_more=true", func(t *testing.T) {
		var pages int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pages++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"results": []map[string]any{{"amount": map[string]any{"value": 1.25}}}},
				},
				"has_more":  true,
				"next_page": "p" + strconv.Itoa(pages+1),
			})
		}))
		defer srv.Close()

		got, err := FetchOpenAIOrgCosts(context.Background(), srv.Client(), srv.URL, "sk-admin-test", 1700000000)
		if !errors.Is(err, ErrOrgCostsTruncated) {
			t.Fatalf("got (%.2f, %v), want ErrOrgCostsTruncated", got, err)
		}
		if pages != maxOrgCostPages {
			t.Fatalf("fetched %d pages, want %d", pages, maxOrgCostPages)
		}
	})

	t.Run("has_more=true with empty next_page", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"results": []map[string]any{{"amount": map[string]any{"value": 2.50}}}},
				},
				"has_more":  true,
				"next_page": "",
			})
		}))
		defer srv.Close()

		got, err := FetchOpenAIOrgCosts(context.Background(), srv.Client(), srv.URL, "sk-admin-test", 1700000000)
		if !errors.Is(err, ErrOrgCostsTruncated) {
			t.Fatalf("got (%.2f, %v), want ErrOrgCostsTruncated", got, err)
		}
	})

	t.Run("has_more=true with stuck next_page cursor", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"results": []map[string]any{{"amount": map[string]any{"value": 3.00}}}},
				},
				"has_more":  true,
				"next_page": "stuck-cursor",
			})
		}))
		defer srv.Close()

		got, err := FetchOpenAIOrgCosts(context.Background(), srv.Client(), srv.URL, "sk-admin-test", 1700000000)
		if !errors.Is(err, ErrOrgCostsTruncated) {
			t.Fatalf("got (%.2f, %v), want ErrOrgCostsTruncated", got, err)
		}
	})

	t.Run("SyncOrgCosts preserves ledger when pagination is truncated", func(t *testing.T) {
		dir := t.TempDir()
		store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
		now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		adminKey := "sk-admin-trunc"
		apiKey := "sk-api-trunc"
		acct := StoredAccount{
			ID:       "acct-trunc",
			Name:     "trunc-seat",
			AuthMode: AuthModeAPIKey,
			AuthData: AuthData{Type: AuthModeAPIKey, Key: &apiKey, AdminKey: &adminKey},
		}
		grant, used := 100.0, 25.0
		if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, UsedUSD: &used, ResetMetered: true}, now); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"results": []map[string]any{{"amount": map[string]any{"value": 1.00}}}},
				},
				"has_more":  true,
				"next_page": "",
			})
		}))
		defer srv.Close()

		client := NewUsageClient()
		client.OpenAIBaseURL = srv.URL
		client.HTTPClient = srv.Client()
		if _, err := client.SyncOrgCosts(context.Background(), store, acct, now); !errors.Is(err, ErrOrgCostsTruncated) {
			t.Fatalf("SyncOrgCosts err = %v, want ErrOrgCostsTruncated", err)
		}
		ledger, err := store.LoadCreditLedger()
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := ledger.Lookup(acct)
		if !ok || math.Abs(entry.BaselineUsedUSD-25.0) > 1e-6 {
			t.Fatalf("ledger modified on truncated sync: ok=%t entry=%+v", ok, entry)
		}
	})
}

func TestCreditBurnRateRollingWindowAndBaselineFallback(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	k1, k2 := "test-burn-key-1", "test-burn-key-2"

	// 1. Baseline fallback: created 4 days ago, $20 used -> $5.00/day.
	acctHist := StoredAccount{
		ID:        "burn-hist",
		Name:      "burn-hist",
		AuthMode:  AuthModeAPIKey,
		AuthData:  AuthData{Type: AuthModeAPIKey, Key: &k1},
		CreatedAt: now.Add(-4 * 24 * time.Hour),
	}
	grant, used := 100.0, 20.0
	if _, err := store.CalibrateCredit(acctHist, CreditCalibration{GrantUSD: &grant, UsedUSD: &used, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := ledger.BurnRateUSDPerDay(acctHist, now); math.Abs(got-5.0) > 1e-6 {
		t.Fatalf("historical burn rate = %.4f, want 5.0", got)
	}

	// 2. Live metered spend over 6 hours: $6.00 over 0.25d -> $24.00/day.
	acctLive := StoredAccount{
		ID:        "burn-live",
		Name:      "burn-live",
		AuthMode:  AuthModeAPIKey,
		AuthData:  AuthData{Type: AuthModeAPIKey, Key: &k2},
		CreatedAt: now.Add(-5 * 24 * time.Hour),
	}
	zero := 0.0
	if _, err := store.CalibrateCredit(acctLive, CreditCalibration{GrantUSD: &grant, UsedUSD: &zero, ResetMetered: true}, now.Add(-6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(acctLive, CreditCallDelta{Model: "gpt-5.4-mini", CostUSD: 2.50, Requests: 5}, now.Add(-6*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordCreditCall(acctLive, CreditCallDelta{Model: "gpt-5.4-mini", CostUSD: 3.50, Requests: 7}, now); err != nil {
		t.Fatal(err)
	}
	ledger, err = store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := ledger.BurnRateUSDPerDay(acctLive, now); math.Abs(got-24.0) > 1e-6 {
		t.Fatalf("6h live burn rate = %.4f, want 24.0", got)
	}

	// 3. ResetMetered clears rolling spend buckets.
	if _, err := store.CalibrateCredit(acctLive, CreditCalibration{GrantUSD: &grant, UsedUSD: &zero, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	ledger, err = store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := ledger.BurnRateUSDPerDay(acctLive, now); got != 0 {
		t.Fatalf("burn rate after reset = %.4f, want 0", got)
	}
}

func TestCreditBurnRateExact24HourlyBuckets(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	key := "test-24h-buckets"
	acct := StoredAccount{
		ID:        "burn-24h",
		Name:      "burn-24h",
		AuthMode:  AuthModeAPIKey,
		AuthData:  AuthData{Type: AuthModeAPIKey, Key: &key},
		CreatedAt: now.Add(-5 * 24 * time.Hour),
	}
	grant, zero := 200.0, 0.0
	if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, UsedUSD: &zero, ResetMetered: true}, now.Add(-30*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Seed 30 consecutive hourly buckets at $1/hour (now-29h .. now) plus 1 future bucket (now+1h).
	for h := 29; h >= 0; h-- {
		if err := store.RecordCreditCall(acct, CreditCallDelta{Model: "gpt-5.4-mini", CostUSD: 1.0, Requests: 1}, now.Add(-time.Duration(h)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RecordCreditCall(acct, CreditCallDelta{Model: "gpt-5.4-mini", CostUSD: 99.0, Requests: 1}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	ledger, err := store.LoadCreditLedger()
	if err != nil {
		t.Fatal(err)
	}
	if got := ledger.BurnRateUSDPerDay(acct, now); math.Abs(got-24.0) > 1e-6 {
		t.Fatalf("24-bucket burn rate = %.4f, want 24.0 (not 25.0 or including future bucket)", got)
	}
	if got := ledger.Trailing24hBurnRateUSDPerDay(acct, now); math.Abs(got-24.0) > 1e-6 {
		t.Fatalf("Trailing24hBurnRateUSDPerDay = %.4f, want 24.0", got)
	}
}

func TestCreditSafetyFloorAndUsableUSD(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	future := now.Add(48 * time.Hour)
	past := now.Add(-time.Hour)

	for _, tc := range []struct {
		name      string
		entry     CreditEntry
		expires   *time.Time
		wantFloor float64
		wantRem   float64
		wantUse   float64
	}{
		{"uncalibrated", CreditEntry{}, &future, 0, 0, 0},
		{"grant below floor", CreditEntry{GrantUSD: 2.0}, &future, 2.0, 2.0, 0},
		{"at exact floor", CreditEntry{GrantUSD: 40.0, BaselineUsedUSD: 37.0}, &future, 3.0, 3.0, 0},
		{"below floor", CreditEntry{GrantUSD: 40.0, BaselineUsedUSD: 38.5}, &future, 3.0, 1.5, 0},
		{"above floor", CreditEntry{GrantUSD: 40.0, BaselineUsedUSD: 35.0}, &future, 3.0, 5.0, 2.0},
		{"exhausted flag", CreditEntry{GrantUSD: 40.0, Exhausted: true}, &future, 3.0, 0, 0},
		{"expired", CreditEntry{GrantUSD: 40.0}, &past, 3.0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.entry.SafetyFloorUSD(); math.Abs(got-tc.wantFloor) > 1e-9 {
				t.Fatalf("SafetyFloorUSD = %.2f, want %.2f", got, tc.wantFloor)
			}
			if got := tc.entry.RemainingUSD(now, tc.expires); math.Abs(got-tc.wantRem) > 1e-9 {
				t.Fatalf("RemainingUSD = %.2f, want %.2f", got, tc.wantRem)
			}
			if got := tc.entry.UsableUSD(now, tc.expires); math.Abs(got-tc.wantUse) > 1e-9 {
				t.Fatalf("UsableUSD = %.2f, want %.2f", got, tc.wantUse)
			}
		})
	}

	// Verify UsageClient marks an API-key org at/below safety floor as HasCredits=false.
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	key := "sk-floor-check"
	acct := StoredAccount{
		ID:                    "acct-floor",
		Name:                  "api-floor",
		SubscriptionExpiresAt: &future,
		AuthMode:              AuthModeAPIKey,
		AuthData:              AuthData{Type: AuthModeAPIKey, Key: &key},
		CreatedAt:             now,
	}
	grant, used := 40.0, 37.50
	if _, err := store.CalibrateCredit(acct, CreditCalibration{GrantUSD: &grant, UsedUSD: &used, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	client := NewUsageClient()
	client.Now = func() time.Time { return now }
	snap, err := client.FetchUsage(context.Background(), store, acct, false)
	if err != nil {
		t.Fatal(err)
	}
	if snap.HasCredits {
		t.Fatalf("expected HasCredits=false at $2.50 remaining (below $3.00 floor), got %+v", snap)
	}
}
