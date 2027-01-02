// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCodexAddRelayCreditsFloorAndRelayTestCLI(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	relaySecret := "relay-cli-secret-token-4455"
	officialKey := "official-cli-key-1122"

	// Seed an official API key account to verify its $3.00 floor cannot be lowered.
	if err := codexStore.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{{
			ID:        "official-1",
			Name:      "official-org",
			AuthMode:  codex.AuthModeAPIKey,
			AuthData:  codex.AuthData{Type: codex.AuthModeAPIKey, Key: &officialKey},
			CreatedAt: testNow,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Official account defaults to $3.00 floor, rejects --floor 0 without no-card verification, allows it when verified, and rejects negative floors.
	appFloorUnverified, _, _ := env.app("")
	appFloorUnverified.CodexStore = codexStore
	if code := appFloorUnverified.Run([]string{"--json", "codex", "credits", "--set", "official-org", "--grant", "10", "--remaining", "2.50", "--floor", "0"}); code == 0 {
		t.Fatal("expected unverified official --floor 0 to be rejected")
	}
	appFloorZero, outFloorZero, errFloorZero := env.app("")
	appFloorZero.CodexStore = codexStore
	if code := appFloorZero.Run([]string{"--json", "codex", "credits", "--set", "official-org", "--grant", "10", "--remaining", "2.50", "--no-card-verified", "true", "--floor", "0"}); code != 0 {
		t.Fatalf("official --floor 0 failed: code=%d err=%s", code, errFloorZero.String())
	}
	if !strings.Contains(outFloorZero.String(), `"safety_floor_usd": 0`) || !strings.Contains(outFloorZero.String(), `"usable_usd": 2.5`) {
		t.Fatalf("unexpected official --floor 0 output: %s", outFloorZero.String())
	}
	appFloorNeg, _, _ := env.app("")
	appFloorNeg.CodexStore = codexStore
	if code := appFloorNeg.Run([]string{"codex", "credits", "--set", "official-org", "--floor", "-1"}); code == 0 {
		t.Fatal("expected negative --floor to be rejected")
	}

	// Mock relay upstream.
	var failProbe bool
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failProbe {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"rejected key `+relaySecret+`"}}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+relaySecret || r.Header.Get("X-Custom-Tag") != "orca" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gpt-6.3-astra"}]}`)
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\"}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer relaySrv.Close()

	// Add relay via CLI with stdin secret, extra header, allowlist, and $0 default floor.
	appAdd, outAdd, errAdd := env.app(relaySecret + "\n")
	appAdd.CodexStore = codexStore
	if code := appAdd.Run([]string{
		"--json", "codex", "add-relay", "keyruo",
		"--base-url", relaySrv.URL + "/v1",
		"--api-key-stdin",
		"--header", "X-Custom-Tag: orca",
		"--models", "gpt-6.3-astra,gpt-fixture-mini",
		"--grant", "10",
		"--used", "9.50",
	}); code != 0 {
		t.Fatalf("add-relay failed exit=%d stderr=%s stdout=%s", code, errAdd.String(), outAdd.String())
	}
	if strings.Contains(outAdd.String(), relaySecret) || strings.Contains(errAdd.String(), relaySecret) {
		t.Fatalf("add-relay echoed raw API key: %s %s", outAdd.String(), errAdd.String())
	}
	doc := decodeTestEnvelope(t, outAdd)
	var addData struct {
		Alias          string   `json:"alias"`
		BaseURL        string   `json:"base_url"`
		UsableUSD      float64  `json:"usable_usd"`
		SafetyFloorUSD float64  `json:"safety_floor_usd"`
		Models         []string `json:"models"`
	}
	if err := json.Unmarshal(doc.Data, &addData); err != nil {
		t.Fatal(err)
	}
	if addData.Alias != "keyruo" || addData.BaseURL != relaySrv.URL+"/v1" || addData.SafetyFloorUSD != 0 || addData.UsableUSD != 0.50 || len(addData.Models) != 2 {
		t.Fatalf("unexpected add-relay JSON: %+v", addData)
	}

	// Update custom floor on relay via codex credits --set.
	appCal, outCal, errCal := env.app("")
	appCal.CodexStore = codexStore
	if code := appCal.Run([]string{"--json", "codex", "credits", "--set", "keyruo", "--floor", "1.00"}); code != 0 {
		t.Fatalf("relay floor update failed: %s", errCal.String())
	}
	if !strings.Contains(outCal.String(), `"safety_floor_usd": 1`) || !strings.Contains(outCal.String(), `"usable_usd": 0`) {
		t.Fatalf("unexpected relay calibration JSON: %s", outCal.String())
	}

	// Test `codex relay-test keyruo --json` (healthy).
	usageClient := codex.NewUsageClient()
	usageClient.HTTPClient = relaySrv.Client()
	appProbe, outProbe, errProbe := env.app("")
	appProbe.CodexStore = codexStore
	appProbe.CodexUsage = usageClient
	if code := appProbe.Run([]string{"--json", "codex", "relay-test", "keyruo", "--model", "gpt-6.3-astra"}); code != 0 {
		t.Fatalf("relay-test failed exit=%d stderr=%s stdout=%s", code, errProbe.String(), outProbe.String())
	}
	if strings.Contains(outProbe.String(), relaySecret) {
		t.Fatalf("relay-test leaked secret: %s", outProbe.String())
	}
	probeDoc := decodeTestEnvelope(t, outProbe)
	var probeRes codex.RelayTestResult
	if err := json.Unmarshal(probeDoc.Data, &probeRes); err != nil {
		t.Fatal(err)
	}
	if !probeRes.OK || !probeRes.ModelsProbe.OK || !probeRes.ResponsesProbe.OK || probeRes.ModelsProbe.StatusCode != 200 || probeRes.ResponsesProbe.StatusCode != 200 {
		t.Fatalf("unexpected relay-test result: %+v", probeRes)
	}

	// Test `codex relay-test keyruo` (failure + secret redaction).
	failProbe = true
	appProbeFail, outProbeFail, errProbeFail := env.app("")
	appProbeFail.CodexStore = codexStore
	appProbeFail.CodexUsage = usageClient
	if code := appProbeFail.Run([]string{"codex", "relay-test", "keyruo"}); code == 0 {
		t.Fatal("expected relay-test to exit non-zero on 401")
	}
	combined := outProbeFail.String() + errProbeFail.String()
	if strings.Contains(combined, relaySecret) {
		t.Fatalf("failed relay-test leaked secret key: %s", combined)
	}
	if !strings.Contains(combined, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in failed relay-test output: %s", combined)
	}

	// Reject invalid URL/header at CLI boundary.
	appBad, _, _ := env.app(relaySecret + "\n")
	appBad.CodexStore = codexStore
	if code := appBad.Run([]string{"codex", "add-relay", "bad", "--base-url", "https://api.openai.com/v1", "--api-key-stdin"}); code == 0 {
		t.Fatal("expected api.openai.com to be rejected for add-relay")
	}
	appBadHdr, _, _ := env.app(relaySecret + "\n")
	appBadHdr.CodexStore = codexStore
	if code := appBadHdr.Run([]string{"codex", "add-relay", "bad2", "--base-url", "https://relay.example/v1", "--api-key-stdin", "--header", "Authorization: Bearer x"}); code == 0 {
		t.Fatal("expected Authorization header to be rejected for add-relay")
	}
}

func TestPrepareSessionAndDashStrictThreeTierOrdering(t *testing.T) {
	env, provider := sessionFixture(t)
	// OAuth exhausted (0%) and official promo at $2.50 (below $3.00 safety floor).
	store, usage, addr := setupCodexPoolFixture(t, env, 0, 2.50)

	relayKey := "relay-session-fixture-key"
	if _, _, err := store.UpsertRelay(codex.RelayConfig{
		Alias:   "binzzz",
		BaseURL: "https://api.binzzz.xyz/v1",
		APIKey:  &relayKey,
		Models:  []string{"gpt-6.3-astra"},
	}, testNow); err != nil {
		t.Fatal(err)
	}

	// 1. prepare-session falls back to tier-3 relay when OAuth is exhausted and official API is at $3.00 floor.
	app, out, stderr := env.app("")
	app.CodexStore, app.CodexUsage, app.UsageFull = store, usage, provider
	if code := app.Run([]string{"ops", "prepare-session", "--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high", "--readonly", "--json"}); code != 0 {
		t.Fatalf("prepare-session relay fallback failed exit=%d out=%s err=%s", code, out, stderr)
	}
	var resp struct{ Data sessionDecision }
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	d := resp.Data
	if d.Decision != "fallback_relay" || d.Bucket != "codex_relay" || d.Provider != "codex-relay" || d.Alias != "binzzz" || d.RelayBaseURL != "https://api.binzzz.xyz/v1" || d.Model != "gpt-6.3-astra" {
		t.Fatalf("unexpected relay prepare-session decision: %+v", d)
	}
	if strings.Contains(out.String(), relayKey) {
		t.Fatalf("prepare-session leaked relay key: %s", out.String())
	}

	// 2. prepare-session rejects model disallowed by relay allowlist.
	updateRelay := func(model string) {
		t.Helper()
		if _, _, err := store.UpsertRelay(codex.RelayConfig{Alias: "binzzz", BaseURL: "https://api.binzzz.xyz/v1", APIKey: &relayKey, Models: []string{model}}, testNow); err != nil {
			t.Fatal(err)
		}
	}
	updateRelay("gpt-fixture")
	appDisallowed, outDisallowed, _ := env.app("")
	appDisallowed.CodexStore, appDisallowed.CodexUsage, appDisallowed.UsageFull = store, usage, provider
	if code := appDisallowed.Run([]string{"ops", "prepare-session", "--agent", "codex", "--model", "gpt-6.3-astra", "--readonly", "--json"}); code == 0 {
		t.Fatalf("expected disallowed model to fail, got %s", outDisallowed.String())
	}
	var disallowedResp struct{ Data sessionDecision }
	if err := json.Unmarshal(outDisallowed.Bytes(), &disallowedResp); err != nil || disallowedResp.Data.Decision != "codex_exhausted" {
		t.Fatalf("expected codex_exhausted, got %s", outDisallowed.String())
	}

	updateRelay(codex.GPTModel)
	// 3. When official API credits are above the $3.00 floor, official API MUST precede the relay!
	grant20 := 20.0
	zero := 0.0
	noCard := true
	data, _ := store.Load()
	for _, acct := range data.Accounts {
		if acct.Name == "promo_org" {
			exp := testNow.Add(5 * 24 * time.Hour)
			acct.SubscriptionExpiresAt = &exp
			if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{GrantUSD: &grant20, UsedUSD: &zero, NoCardVerified: &noCard, ResetMetered: true}, testNow); err != nil {
				t.Fatal(err)
			}
		}
	}
	appOfficial, outOfficial, errOfficial := env.app("")
	appOfficial.CodexStore, appOfficial.CodexUsage, appOfficial.UsageFull = store, usage, provider
	if code := appOfficial.Run([]string{"ops", "prepare-session", "--agent", "codex", "--model", "gpt-6.3-astra", "--readonly", "--json"}); code != 0 {
		t.Fatalf("prepare-session official API failed: %s %s", outOfficial, errOfficial)
	}
	var offResp struct{ Data sessionDecision }
	if err := json.Unmarshal(outOfficial.Bytes(), &offResp); err != nil {
		t.Fatal(err)
	}
	if offResp.Data.Decision != "fallback_api_credits" || offResp.Data.Alias != "promo_org" {
		t.Fatalf("expected official API credits to precede relay, got %+v", offResp.Data)
	}

	// 4. dash & account status --provider codex show strict 3-tier order (Codex OAuth -> API credits -> Relays) and never leak key.
	appDash, outDash, errDash := env.app("")
	appDash.CodexStore, appDash.CodexUsage, appDash.GatewayListenAddr = store, usage, addr
	appDash.Width = 150
	if code := appDash.Run([]string{"quota"}); code != 0 {
		t.Fatalf("dash failed: %s", errDash)
	}
	dashText := outDash.String()
	idxOAuth := strings.Index(dashText, "Codex OAuth")
	idxCredits := strings.Index(dashText, "API credits")
	idxRelays := strings.Index(dashText, "Relays")
	if idxOAuth < 0 || idxCredits <= idxOAuth || idxRelays <= idxCredits {
		t.Fatalf("expected strict OAuth -> API credits -> Relays order in dash:\n%s", dashText)
	}
	if !strings.Contains(dashText, "binzzz") || strings.Contains(dashText, relayKey) {
		t.Fatalf("unexpected dash relay rendering:\n%s", dashText)
	}

	appStatus, outStatus, errStatus := env.app("")
	appStatus.CodexStore = store
	if code := appStatus.Run([]string{"account", "status", "--provider", "codex"}); code != 0 {
		t.Fatalf("account status --provider codex failed: %s", errStatus)
	}
	if !strings.Contains(outStatus.String(), "1 OAuth -> 1 API-key -> 1 relay") || strings.Contains(outStatus.String(), relayKey) {
		t.Fatalf("unexpected account status --provider codex output:\n%s", outStatus.String())
	}
}
