// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func closedGatewayAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func newDashEnv(t *testing.T) (*testEnv, *codex.Store) {
	t.Helper()
	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "personal"}); code != 0 {
		t.Fatalf("add failed: %s", errOut)
	}
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
	exp := testNow.Add(20 * time.Hour).UTC()
	key := "sk-dash"
	if err := codexStore.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{{
		ID: "api-1", Name: "api-exp", SubscriptionExpiresAt: &exp, AuthMode: codex.AuthModeAPIKey,
		AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key}, CreatedAt: testNow,
	}}}); err != nil {
		t.Fatal(err)
	}
	cal, _, calErr := env.app("")
	cal.CodexStore = codexStore
	if code := cal.Run([]string{"codex", "credits", "--set", "api-exp", "--grant", "20", "--used", "5", "--no-card-verified", "true"}); code != 0 {
		t.Fatalf("calibrate failed: %s", calErr)
	}
	return env, codexStore
}

func TestDashChecksLedgerBeforeColdImport(t *testing.T) {
	for _, kind := range []string{"absent", "empty", "late"} {
		t.Run(kind, func(t *testing.T) {
			env := newTestEnv(t, false)
			store := codex.NewStore(t.TempDir(), t.TempDir())
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			if kind != "absent" {
				must(store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{}}))
			}
			key := "fixture"
			must(store.WriteLiveAuth(codex.StoredAccount{AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Key: &key}}, testNow))
			must(os.WriteFile(store.CreditLedgerPath(), []byte("{"), 0600))
			before, _ := os.ReadFile(store.AccountsPath())
			for step := 0; step < 3; step++ {
				app, out, _ := env.app("")
				app.CodexStore = store
				app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
				app.GatewayListenAddr = closedGatewayAddr(t)
				app.GatewaySettingsPath = filepath.Join(env.dir, "settings")
				if kind == "late" && step == 1 {
					// The first credit snapshot has succeeded when routing imports
					// the first seat. Fail only the later routing ledger read.
					var once sync.Once
					app.Now = func() time.Time {
						if data, err := store.Load(); err == nil && len(data.Accounts) != 0 {
							once.Do(func() {
								if err := os.WriteFile(store.CreditLedgerPath(), []byte("{"), 0600); err != nil {
									t.Error(err)
								}
							})
						}
						return testNow
					}
				}
				code := app.Run([]string{"quota", "--json"})
				doc := decodeTestEnvelope(t, out)
				if step == 0 {
					after, err := os.ReadFile(store.AccountsPath())
					if code != 1 || doc.Error == nil || doc.Error.Code != "registry_error" || string(before) != string(after) || (kind == "absent") != os.IsNotExist(err) {
						t.Fatal("dashboard imported a seat before reporting the bad ledger")
					}
					must(os.Remove(store.CreditLedgerPath()))
					continue
				}
				var report dashReport
				must(json.Unmarshal(doc.Data, &report))
				data, err := store.Load()
				must(err)
				primary, background := "unavailable", "unavailable"
				if kind == "late" && step == 1 {
					must(os.Remove(store.CreditLedgerPath()))
				}
				if code != 0 || len(report.CreditGrants) != step-1 || report.Codex.APICredits.Orgs != step-1 || len(data.Accounts) != 1 || data.ActiveAccountID == nil ||
					report.Routing.Primary.Mode != primary || report.Routing.Background.Mode != background {
					t.Fatalf("unexpected cold dashboard frame %d", step)
				}
			}
		})
	}
}

func TestCodexRoutingInDashAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		seats    int
		days     int
		promoUSD float64
		want     string
	}{
		{"expiring soon stays OAuth first", 85, 2, 9.55, "OAuth first · credit fallback -> promo_org (gpt-6.3-astra)"},
		{"standby", 85, 21, 9.55, "OAuth first · credit fallback -> promo_org (gpt-6.3-astra)"},
		{"fallback when OAuth exhausted", 0, 21, 9.55, "OAuth exhausted -> promo_org (gpt-6.3-astra)"},
		{"safety floor stops fallback", 0, 2, 2.50, "no available seats or credits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, _ := sessionFixture(t)
			store, usage, addr := setupCodexPoolFixture(t, env, tc.seats, tc.promoUSD)
			data, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			end := testNow.Add(time.Duration(tc.days) * 24 * time.Hour)
			data.Accounts[1].SubscriptionExpiresAt = &end
			if err := store.Save(data); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"quota"}, {"gateway", "status", "--listen", addr}} {
				app, out, stderr := env.app("")
				app.CodexStore, app.CodexUsage, app.GatewayListenAddr = store, usage, addr
				app.Width = 150
				if code := app.Run(args); code != 0 || !strings.Contains(out.String(), tc.want) {
					t.Fatalf("%v exit=%d missing %q: %s %s", args, code, tc.want, out, stderr)
				}
			}
		})
	}
}

func TestDashJSONContract(t *testing.T) {
	env, codexStore := newDashEnv(t)
	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	app.GatewayListenAddr = closedGatewayAddr(t)
	if code := app.Run([]string{"--json", "quota"}); code != 0 {
		t.Fatalf("dash exit %d: %s", code, errOut)
	}
	var envelope struct {
		Command string     `json:"command"`
		Data    dashReport `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	d := envelope.Data
	if envelope.Command != "quota" || len(d.Antigravity) != 1 || !d.Antigravity[0].Active || d.Antigravity[0].Alias != "personal" {
		t.Fatalf("unexpected antigravity rows: %s", out)
	}
	if len(d.CodexSeats) != 0 || len(d.CreditGrants) != 1 || d.CreditGrants[0].RemainingUSD != 15 {
		t.Fatalf("unexpected codex data: %s", out)
	}
	if e := d.Codex.APICredits.EarliestExpiry; e == nil || e.Name != "api-exp" || e.ExpiresInHours != 20 {
		t.Fatalf("unexpected earliest expiry: %s", out)
	}
	if d.Gateway.Listen == "" || d.Gateway.SettingsActive {
		t.Fatalf("unexpected gateway status: %+v", d.Gateway)
	}
}

func TestDashTextAndWatchRepaint(t *testing.T) {
	env, codexStore := newDashEnv(t)
	closedAddr := closedGatewayAddr(t)
	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	app.GatewayListenAddr = closedAddr
	app.Width = 100
	if code := app.Run([]string{"quota"}); code != 0 {
		t.Fatalf("dash exit %d: %s", code, errOut)
	}
	text := out.String()
	for _, want := range []string{"Antigravity  1 account(s) · active personal (user@example.com)", "Codex OAuth  0/0 with headroom", "API credits  $15.00 across 1/1 active org(s) · next expiry api-exp in 20h", "WARNING: $15.00 expiring <5d (api-exp in 20h)", "api-exp", "$15.00", "in 20h !", "Gateway  down on http://" + closedAddr} {
		if !strings.Contains(text, want) {
			t.Errorf("dash output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\x1b[") {
		t.Errorf("non-watch, non-TTY output contains ANSI escapes:\n%q", text)
	}

	out.Reset()
	var frame []string
	if code := app.dashOnce(&frame); code != 0 {
		t.Fatalf("first frame exit %d: %s", code, errOut)
	}
	if !strings.HasPrefix(out.String(), "\x1b[H\x1b[2J") || len(frame) == 0 {
		t.Fatalf("first frame should clear the screen: %q", out.String())
	}
	out.Reset()
	if code := app.dashOnce(&frame); code != 0 {
		t.Fatalf("second frame exit %d: %s", code, errOut)
	}
	if got := out.String(); got != "" {
		t.Fatalf("unchanged frame repaint = %q, want no output", got)
	}

	out.Reset()
	app.Height = 5
	if code := app.dashOnce(&frame); code != 0 {
		t.Fatalf("clipped frame exit %d: %s", code, errOut)
	}
	if len(frame) != 5 || !strings.Contains(frame[4], "more line(s)") || !strings.Contains(out.String(), "\x1b[6;1H\x1b[K") {
		t.Fatalf("clipped frame = %q, output %q", frame, out.String())
	}
}

func TestDashCreditExpiryWarningThresholds(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
	expSoon := testNow.Add(91*time.Hour + 30*time.Minute).UTC()   // 3d 19h (<5d)
	expSoon2 := testNow.Add(115*time.Hour + 30*time.Minute).UTC() // 4d 19h (<5d)
	expBoundary := testNow.Add(5 * 24 * time.Hour).UTC()          // exactly 5d (not <5d)
	expLater := testNow.Add(14 * 24 * time.Hour).UTC()            // 14d
	expExhausted := testNow.Add(48 * time.Hour).UTC()             // 2d but exhausted
	k1, k2, k3, k4, k5 := "sk-1", "sk-2", "sk-3", "sk-4", "sk-5"
	if err := codexStore.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{
		{ID: "api-1", Name: "api-soon", SubscriptionExpiresAt: &expSoon, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k1}, CreatedAt: testNow},
		{ID: "api-1b", Name: "api-soon2", SubscriptionExpiresAt: &expSoon2, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k5}, CreatedAt: testNow},
		{ID: "api-2", Name: "api-5d", SubscriptionExpiresAt: &expBoundary, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k2}, CreatedAt: testNow},
		{ID: "api-3", Name: "api-later", SubscriptionExpiresAt: &expLater, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k3}, CreatedAt: testNow},
		{ID: "api-4", Name: "api-empty", SubscriptionExpiresAt: &expExhausted, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k4}, CreatedAt: testNow},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"codex", "credits", "--set", "api-soon", "--grant", "94", "--remaining", "55.43"},
		{"codex", "credits", "--set", "api-soon2", "--grant", "120", "--remaining", "119.93"},
		{"codex", "credits", "--set", "api-5d", "--grant", "40", "--remaining", "40"},
		{"codex", "credits", "--set", "api-later", "--grant", "40", "--remaining", "40"},
		{"codex", "credits", "--set", "api-empty", "--grant", "40", "--used", "40", "--exhausted", "true"},
	} {
		cal, _, calErr := env.app("")
		cal.CodexStore = codexStore
		if code := cal.Run(args); code != 0 {
			t.Fatalf("calibrate %v failed: %s", args, calErr)
		}
	}

	closedAddr := closedGatewayAddr(t)
	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	app.GatewayListenAddr = closedAddr
	app.Width = 100
	if code := app.Run([]string{"quota"}); code != 0 {
		t.Fatalf("dash exit %d: %s", code, errOut)
	}
	plain := out.String()
	if !strings.Contains(plain, "WARNING: $175.36 expiring <5d (2 orgs; next api-soon in 3d 19h)") {
		t.Fatalf("missing <5d warning banner:\n%s", plain)
	}
	if !strings.Contains(plain, "in 3d 19h !") || !strings.Contains(plain, "in 4d 19h !") {
		t.Fatalf("expiring rows missing '!' marker:\n%s", plain)
	}
	if strings.Contains(plain, "in 5d !") || strings.Contains(plain, "in 14d !") {
		t.Fatalf("non-expiring row unexpectedly flagged:\n%s", plain)
	}

	// Verify ANSI color highlight on TTY: yellow for <5d (>24h), red for <=24h.
	out.Reset()
	app.OutTTY = true
	if code := app.Run([]string{"quota"}); code != 0 {
		t.Fatalf("tty dash exit %d: %s", code, errOut)
	}
	colored := out.String()
	if !strings.Contains(colored, "\x1b[1m\x1b[33mWARNING: $175.36 expiring <5d") {
		t.Fatalf("expected bold yellow warning for 3d19h expiry:\n%q", colored)
	}
	if !strings.Contains(colored, "\x1b[1m\x1b[33mapi-soon\x1b[0m\x1b[0m") || !strings.Contains(colored, "\x1b[1m\x1b[33min 3d 19h !\x1b[0m\x1b[0m") {
		t.Fatalf("expected bold yellow row highlight for api-soon:\n%q", colored)
	}
	if !strings.Contains(colored, "\x1b[1m\x1b[33mapi-soon2\x1b[0m\x1b[0m") || !strings.Contains(colored, "\x1b[1m\x1b[33min 4d 19h !\x1b[0m\x1b[0m") {
		t.Fatalf("expected bold yellow row highlight for api-soon2:\n%q", colored)
	}

	// Verify <=24h escalates to bold red.
	envRed, storeRed := newDashEnv(t)
	appRed, outRed, errRed := envRed.app("")
	appRed.CodexStore = storeRed
	appRed.GatewaySettingsPath = filepath.Join(envRed.dir, "settings.json")
	appRed.GatewayListenAddr = closedAddr
	appRed.Width = 100
	appRed.OutTTY = true
	if code := appRed.Run([]string{"quota"}); code != 0 {
		t.Fatalf("red tty dash exit %d: %s", code, errRed)
	}
	if !strings.Contains(outRed.String(), "\x1b[1m\x1b[31mWARNING: $15.00 expiring <5d (api-exp in 20h)\x1b[0m\x1b[0m") {
		t.Fatalf("expected bold red warning for 20h expiry:\n%q", outRed.String())
	}

	// Verify no warning when all active grants have >=5d remaining.
	codexStoreSafe := codex.NewStore(filepath.Join(env.dir, "codex-safe"), filepath.Join(env.dir, "codex-home-safe"))
	if err := codexStoreSafe.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{
		{ID: "api-safe", Name: "api-later", SubscriptionExpiresAt: &expLater, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k3}, CreatedAt: testNow},
	}}); err != nil {
		t.Fatal(err)
	}
	calSafe, _, calSafeErr := env.app("")
	calSafe.CodexStore = codexStoreSafe
	if code := calSafe.Run([]string{"codex", "credits", "--set", "api-later", "--grant", "40", "--remaining", "40"}); code != 0 {
		t.Fatalf("calibrate safe failed: %s", calSafeErr)
	}
	appSafe, outSafe, errSafe := env.app("")
	appSafe.CodexStore = codexStoreSafe
	appSafe.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	appSafe.GatewayListenAddr = closedAddr
	appSafe.Width = 100
	if code := appSafe.Run([]string{"quota"}); code != 0 {
		t.Fatalf("safe dash exit %d: %s", code, errSafe)
	}
	if strings.Contains(outSafe.String(), "WARNING:") {
		t.Fatalf("unexpected warning for >=5d credit:\n%s", outSafe.String())
	}
}

func TestTruncateStyledKeepsEscapesOutOfWidth(t *testing.T) {
	got := truncateStyled("\x1b[1mGateway\x1b[0m  running on http://127.0.0.1:18455", 12)
	if visibleWidth(got) != 12 || !strings.HasPrefix(got, "\x1b[1mGateway\x1b[0m  ") || !strings.HasSuffix(got, "…\x1b[0m") {
		t.Fatalf("truncateStyled = %q (width %d)", got, visibleWidth(got))
	}
	if got := truncateStyled("short", 12); got != "short" {
		t.Fatalf("short value changed: %q", got)
	}
}

func TestDashBurnRateExpiryForecastAndLiveGatewayRouting(t *testing.T) {
	env := newTestEnv(t, true)
	seedApp, _, seedErr := env.app("")
	if code := seedApp.Run([]string{"account", "add", "--alias", "primary-agy"}); code != 0 {
		t.Fatalf("add failed: %s", seedErr)
	}

	codexHome := filepath.Join(env.dir, "codex-home")
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), codexHome)
	expSoon := testNow.Add(48 * time.Hour).UTC() // 2.0d
	k1 := "test-dash-promo-key"
	acctPromo := codex.StoredAccount{
		ID:                    "api-promo",
		Name:                  "promo-org",
		SubscriptionExpiresAt: &expSoon,
		AuthMode:              codex.AuthModeAPIKey,
		AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k1},
		CreatedAt:             testNow.Add(-4 * 24 * time.Hour),
	}
	if err := codexStore.Save(&codex.AccountsStore{
		Version:  1,
		Accounts: []codex.StoredAccount{acctPromo},
	}); err != nil {
		t.Fatal(err)
	}

	// Calibrate $40 grant, $0 baseline, then meter $2 over 12h ($4.00/d -> at risk of leaving $30 unspent over 2.0d).
	grant, zero := 40.0, 0.0
	noCard := true
	if _, err := codexStore.CalibrateCredit(acctPromo, codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &zero, NoCardVerified: &noCard, ResetMetered: true}, testNow.Add(-12*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := codexStore.RecordCreditCall(acctPromo, codex.CreditCallDelta{Model: "gpt-5.4-mini", CostUSD: 2.00, Requests: 10}, testNow.Add(-12*time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Spin up an isolated live gateway server with real routing counters and wire settings.json to it.
	pool := gateway.NewPool(codexStore, seedApp.Store, seedApp.Storage, nil)
	pool.Now = func() time.Time { return testNow }
	gwSrv := gateway.NewServer(pool, codexHome, "dash-gw-key")
	gwSrv.Stats.PrimaryRequests.Store(7)
	gwSrv.Stats.BackgroundRequests.Store(19)
	gwSrv.Stats.PromoCreditRequests.Store(17)
	gwSrv.Stats.PromoFallbackRequests.Store(2)
	liveGW := httptest.NewServer(gwSrv)
	defer liveGW.Close()

	settingsPath := filepath.Join(env.dir, "settings.json")
	if _, err := gateway.EnableAntigravitySettings(settingsPath, liveGW.URL, "dash-gw-key", "", codexHome); err != nil {
		t.Fatal(err)
	}

	// 1. Check --json dash contract for burn-rate, days-until-expiry, forecast, and live routing summary.
	jsonApp, jsonOut, jsonErr := env.app("")
	jsonApp.CodexStore = codexStore
	jsonApp.GatewaySettingsPath = settingsPath
	if code := jsonApp.Run([]string{"--json", "quota"}); code != 0 {
		t.Fatalf("--json dash exit %d: %s", code, jsonErr)
	}
	var envDoc struct {
		Data dashReport `json:"data"`
	}
	if err := json.Unmarshal(jsonOut.Bytes(), &envDoc); err != nil {
		t.Fatalf("decode json dash: %v\n%s", err, jsonOut.String())
	}
	d := envDoc.Data
	if d.Codex.APICredits.BurnRateUSDPerDay != 4 || d.Codex.APICredits.EarliestExpiry == nil || d.Codex.APICredits.EarliestExpiry.ExpiresInDays != 2 {
		t.Fatalf("unexpected api_credits summary: %+v", d.Codex.APICredits)
	}
	if len(d.CreditGrants) != 1 || d.CreditGrants[0].ForecastStatus != "at_risk" || d.CreditGrants[0].ProjectedUnspentUSD != 30 {
		t.Fatalf("unexpected credit grant forecast: %+v", d.CreditGrants)
	}
	if d.Routing.Primary.Model != gateway.DefaultAgyPrimaryModel || d.Routing.Primary.Mode != "oauth_headroom_first" {
		t.Fatalf("unexpected primary routing model (strict subscription-first must prefer OAuth): %+v", d.Routing.Primary)
	}
	if d.Routing.AutopilotState != "oauth_first_credit_fallback" || d.Routing.Background.Mode != "oauth_first" {
		t.Fatalf("unexpected routing summary: %+v", d.Routing)
	}
	if d.Routing.CodexCredit == nil || d.Routing.CodexCredit.Account != "promo-org" || d.Routing.CodexCredit.Mode != gateway.CreditFallback || d.Routing.CodexCredit.UsableUSD != 35 || d.Routing.CodexCredit.SafetyFloorUSD != codex.CreditSafetyFloorUSD {
		t.Fatalf("unexpected fallback codex credit summary: %+v", d.Routing.CodexCredit)
	}
	if d.Routing.PrimaryRequests != 7 || d.Routing.BackgroundRequests != 19 || d.Routing.PromoCreditRequests != 17 || d.Routing.PromoFallbackRequests != 2 {
		t.Fatalf("unexpected live gateway routing stats: %+v", d.Routing)
	}

	// 2. Check human text output and --watch incremental repaint when burn accelerates to on_track!
	txtApp, txtOut, txtErr := env.app("")
	txtApp.CodexStore = codexStore
	txtApp.GatewaySettingsPath = settingsPath
	txtApp.Width = 120
	var frame []string
	if code := txtApp.dashOnce(&frame); code != 0 {
		t.Fatalf("dashOnce frame 1 exit %d: %s", code, txtErr)
	}
	firstFrame := strings.Join(frame, "\n")
	for _, want := range []string{
		"Burn $4.00/d · soonest 2.0d · need $19.00/d · ~$30.00 at risk",
		"BURN",
		"FORECAST",
		"$4.00/d",
		"2.0d · -$30",
		"$35.00 usable ($3/org floor)",
		"Routing  primary -> primary-agy (gemini-4-neon-high) · bg -> primary-agy (flash gemini-3.8-flash-low)",
		"Traffic  primary=7 · background=19 · total promo=17, fallback=2",
	} {
		if !strings.Contains(firstFrame, want) {
			t.Errorf("frame 1 missing %q:\n%s", want, firstFrame)
		}
	}

	// Simulate background autopilot burning another $12 in the window ($14 over 12h = $28.00/d -> on track to finish $26 in 0.9d < 2.0d!).
	if err := codexStore.RecordCreditCall(acctPromo, codex.CreditCallDelta{Model: "gpt-5.4-mini", CostUSD: 12.00, Requests: 40}, testNow); err != nil {
		t.Fatal(err)
	}
	gwSrv.Stats.BackgroundRequests.Store(59)
	gwSrv.Stats.PromoCreditRequests.Store(57)

	txtOut.Reset()
	if code := txtApp.dashOnce(&frame); code != 0 {
		t.Fatalf("dashOnce frame 2 exit %d: %s", code, txtErr)
	}
	if txtOut.Len() == 0 {
		t.Fatalf("expected watch diff repaint when burn rate and router counters changed")
	}
	secondFrame := strings.Join(frame, "\n")
	for _, want := range []string{
		"Burn $28.00/d · soonest 2.0d · on track (0 in 0.9d)",
		"0 in 0.9d",
		"Traffic  primary=7 · background=59 · total promo=57, fallback=2",
	} {
		if !strings.Contains(secondFrame, want) {
			t.Errorf("frame 2 missing %q:\n%s", want, secondFrame)
		}
	}
}

func TestQuotaRejectsCorruptCodexRoster(t *testing.T) {
	app, out, _ := newTestEnv(t, false).app("")
	app.GatewayListenAddr = closedGatewayAddr(t)
	app.CodexStore = codex.NewStore(t.TempDir(), t.TempDir())
	if err := os.WriteFile(app.CodexStore.AccountsPath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if code := app.Run([]string{"quota", "--json"}); code != 1 {
		t.Fatalf("corrupt roster: exit %d", code)
	}
	env := decodeTestEnvelope(t, out)
	if env.Command != "quota" || env.Error == nil || env.Error.Code != "registry_error" {
		t.Fatalf("wrong failure: %+v", env)
	}
}
