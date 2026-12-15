// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/devin"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

type stubDevinProvider struct {
	status devin.Status
}

type slowDevinProvider struct {
	fn func() devin.Status
}

func (s slowDevinProvider) FetchStatus(_ context.Context, _ bool) devin.Status {
	return s.fn()
}

func (s *stubDevinProvider) FetchStatus(_ context.Context, includeUsage bool) devin.Status {
	st := s.status
	if st.Provider == "" {
		st.Provider = "devin"
	}
	if !includeUsage {
		st.Daily = nil
		st.Weekly = nil
		st.RemainingPercent = nil
		st.Usable = false
		if st.Authenticated {
			st.State = devin.StateUnavailable
			st.UsageError = "usage_skipped"
		}
	}
	return st
}

func usableDevinMaxStatus(now time.Time, pct int) devin.Status {
	reset := now.Add(5*24*time.Hour + 7*time.Hour).UTC()
	return devin.Status{
		Provider:         "devin",
		State:            devin.StateUsable,
		Installed:        true,
		Authenticated:    true,
		Usable:           pct > 0,
		AuthMethod:       "devin",
		Account:          "devin_max_seat",
		Email:            "devin-owner@example.com",
		Tier:             "Devin Max",
		Plan:             "Max",
		Weekly:           &usage.Window{RemainingPercent: pct, ResetsAt: &reset, Group: "Devin Weekly"},
		RemainingPercent: &pct,
		ResetsAt:         &reset,
		ResetIn:          "5d 7h",
		UpdatedAt:        now.UTC(),
	}
}

func setupCodexPoolFixture(t *testing.T, env *testEnv, oauthPct int, promoUSD float64) (*codex.Store, *codex.UsageClient, string, func()) {
	t.Helper()
	codexHome := filepath.Join(env.dir, "codex-home")
	t.Setenv("CODEX_HOME", codexHome)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), codexHome)

	ws := "ws-codex-1"
	idTok := makeCodexIDToken(t, "codex-seat@example.com", "sub-codex-1", ws, "pro")
	accessTok := "codex-live-oauth-token"
	if _, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      idTok,
		AccessToken:  accessTok,
		RefreshToken: "ref-codex-1",
		AccountID:    &ws,
	}, "codex_primary", true, testNow); err != nil {
		t.Fatal(err)
	}

	if promoUSD > 0 {
		data, err := codexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		exp := testNow.Add(48 * time.Hour).UTC()
		apiKey := "promo-api-fixture"
		promoAcct := codex.StoredAccount{
			ID:                    "api-promo-1",
			Name:                  "promo_org",
			SubscriptionExpiresAt: &exp,
			AuthMode:              codex.AuthModeAPIKey,
			AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
			CreatedAt:             testNow,
		}
		data.Accounts = append(data.Accounts, promoAcct)
		if err := codexStore.Save(data); err != nil {
			t.Fatal(err)
		}
		zero := 0.0
		if _, err := codexStore.CalibrateCredit(promoAcct, codex.CreditCalibration{GrantUSD: &promoUSD, UsedUSD: &zero}, testNow); err != nil {
			t.Fatal(err)
		}
	}

	wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reset-credits" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"credits":[]}`))
			return
		}
		used := 100 - oauthPct
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":` + jsonInt(used) + `,"reset_at":1792588800},"secondary_window":{"used_percent":` + jsonInt(used) + `,"reset_at":1793107200}}}`))
	}))
	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = wham.URL + "/usage"
	codexUsage.ResetCreditsURL = wham.URL + "/reset-credits"
	codexUsage.Now = func() time.Time { return testNow }

	pool := gateway.NewPool(codexStore, nil, nil, nil)
	pool.Now = func() time.Time { return testNow }
	if data, err := codexStore.Load(); err == nil {
		for _, acct := range data.Accounts {
			if acct.AuthMode == codex.AuthModeChatGPT {
				pool.UpdateSeatHeadroom(gateway.BackendCodex, acct.ID, oauthPct)
			}
		}
	}
	gwSrv := gateway.NewServer(pool, codexHome, gateway.DefaultAPIKey)
	liveGW := httptest.NewServer(gwSrv)
	if err := codex.EnableCodexPool(codexHome, liveGW.URL); err != nil {
		wham.Close()
		liveGW.Close()
		t.Fatal(err)
	}
	u, err := url.Parse(liveGW.URL)
	if err != nil {
		wham.Close()
		liveGW.Close()
		t.Fatal(err)
	}
	cleanup := func() {
		liveGW.Close()
		wham.Close()
	}
	return codexStore, codexUsage, u.Host, cleanup
}

func jsonInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestDevinCLIUsageDashAndSeparateMetering(t *testing.T) {
	env, codexStore := newDashEnv(t)
	closedAddr := closedGatewayAddr(t)

	cases := []struct {
		name      string
		status    devin.Status
		wantState string
		wantText  string
	}{
		{
			name:      "missing",
			status:    devin.Status{State: devin.StateMissing, UsageError: "cli_missing", UpdatedAt: testNow},
			wantState: "missing",
			wantText:  "CLI not installed",
		},
		{
			name:      "logged_out",
			status:    devin.Status{State: devin.StateLoggedOut, Installed: true, UsageError: "logged_out", UpdatedAt: testNow},
			wantState: "logged_out",
			wantText:  "installed · logged out",
		},
		{
			name:      "unavailable",
			status:    devin.Status{State: devin.StateUnavailable, Installed: true, Authenticated: true, Plan: "Max", UsageError: "quota_unavailable", UpdatedAt: testNow},
			wantState: "unavailable",
			wantText:  "Max · quota unavailable (quota_unavailable)",
		},
		{
			name: "stale",
			status: func() devin.Status {
				st := usableDevinMaxStatus(testNow.Add(-5*time.Minute), 74)
				return st.WithFreshness(testNow, devin.MaxSessionAge)
			}(),
			wantState: "stale",
			wantText:  "Max · stale (74%*)",
		},
		{
			name: "exhausted",
			status: func() devin.Status {
				st := usableDevinMaxStatus(testNow, 0)
				st.State = devin.StateExhausted
				st.Usable = false
				st.OverageBlocked = true
				st.UsageError = "quota_exhausted"
				return st
			}(),
			wantState: "exhausted",
			wantText:  "Max · exhausted (0% remaining) · overage blocked",
		},
		{
			name:      "usable",
			status:    usableDevinMaxStatus(testNow, 88),
			wantState: "usable",
			wantText:  "Max · 88% remaining · next reset in 5d 7h",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app, out, errOut := env.app("")
			app.CodexStore = codexStore
			app.Devin = &stubDevinProvider{status: tc.status}
			app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
			app.GatewayListenAddr = closedAddr
			app.Width = 110

			if code := app.Run([]string{"--json", "devin", "usage"}); code != 0 {
				t.Fatalf("devin usage exit %d: %s", code, errOut)
			}
			var usageDoc struct {
				Command string       `json:"command"`
				Data    devin.Status `json:"data"`
			}
			if err := json.Unmarshal(out.Bytes(), &usageDoc); err != nil {
				t.Fatalf("decode devin usage: %v\n%s", err, out)
			}
			if usageDoc.Command != "devin.usage" || usageDoc.Data.State != tc.wantState {
				t.Fatalf("got command=%s state=%s, want devin.usage / %s", usageDoc.Command, usageDoc.Data.State, tc.wantState)
			}

			// Verify dashboard surfaces Devin separately and NEVER counts Devin as Codex OAuth.
			dashApp, dashOut, dashErr := env.app("")
			dashApp.CodexStore = codexStore
			dashApp.Devin = &stubDevinProvider{status: tc.status}
			dashApp.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
			dashApp.GatewayListenAddr = closedAddr
			if code := dashApp.Run([]string{"--json", "dash"}); code != 0 {
				t.Fatalf("dash json exit %d: %s", code, dashErr)
			}
			var dashDoc struct {
				Data dashReport `json:"data"`
			}
			if err := json.Unmarshal(dashOut.Bytes(), &dashDoc); err != nil {
				t.Fatalf("decode dash: %v", err)
			}
			if dashDoc.Data.Devin == nil || dashDoc.Data.Devin.State != tc.wantState {
				t.Fatalf("dash devin = %+v, want state %s", dashDoc.Data.Devin, tc.wantState)
			}
			if dashDoc.Data.Codex.OAuth.Seats != 0 || len(dashDoc.Data.CodexSeats) != 0 || dashDoc.Data.Routing.OAuthCandidates != 0 {
				t.Fatalf("Devin leaked into Codex OAuth counts: %+v / routing=%+v", dashDoc.Data.Codex.OAuth, dashDoc.Data.Routing)
			}

			txtApp, txtOut, txtErr := env.app("")
			txtApp.CodexStore = codexStore
			txtApp.Devin = &stubDevinProvider{status: tc.status}
			txtApp.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
			txtApp.GatewayListenAddr = closedAddr
			txtApp.Width = 110
			if code := txtApp.Run([]string{"dash"}); code != 0 {
				t.Fatalf("dash text exit %d: %s", code, txtErr)
			}
			if !strings.Contains(txtOut.String(), tc.wantText) {
				t.Fatalf("dash text missing %q:\n%s", tc.wantText, txtOut.String())
			}
		})
	}
}

func TestPrepareSessionExplicitDevinAndNoSpendGuards(t *testing.T) {
	env, provider := sessionFixture(t)

	runPrepare := func(st devin.Status, extraArgs ...string) (int, sessionDecision, string) {
		app, out, errOut := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.Devin = &stubDevinProvider{status: st}
		code := app.cmdPrepareSession(append([]string{"--agent", "devin", "--session", "secret-job-id"}, extraArgs...), func() int { return 0 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		_ = json.Unmarshal(out.Bytes(), &resp)
		if strings.Contains(out.String(), "@") || strings.Contains(out.String(), "secret-job-id") {
			t.Fatalf("leaked sensitive email or session id in output: %s", out.String())
		}
		return code, resp.Data, errOut.String()
	}

	// Devin encodes effort in --model (e.g. claude-opus-5-5-high); --effort and invalid --model must fail with exit 2.
	for _, bad := range [][]string{{"--effort", "high"}, {"--model", "claude-opus-5-5-high", "--effort", "high"}, {"--model", "bad model!"}} {
		app, _, _ := env.app("")
		app.JSON = true
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 90)}
		if code := app.cmdPrepareSession(append([]string{"--agent", "devin"}, bad...), func() int { return 0 }); code != 2 {
			t.Fatalf("expected usage exit 2 for devin %v, got %d", bad, code)
		}
	}

	// Every non-usable Devin state must refuse launch (exit 1) and never authorize paid/unknown spend.
	blocked := []struct {
		st   devin.Status
		want string
	}{
		{devin.Status{State: devin.StateMissing, UpdatedAt: testNow}, "devin_missing"},
		{devin.Status{State: devin.StateLoggedOut, Installed: true, UpdatedAt: testNow}, "devin_logged_out"},
		{devin.Status{State: devin.StateUnavailable, Installed: true, Authenticated: true, Plan: "Max", UsageError: "quota_unavailable", UpdatedAt: testNow}, "devin_unavailable"},
		{devin.Status{State: devin.StateUnavailable, Installed: true, Authenticated: true, Plan: "Max", OverageBlocked: true, UsageError: "overage_only", UpdatedAt: testNow}, "devin_unavailable"},
		{usableDevinMaxStatus(testNow.Add(-3*time.Minute), 80), "devin_stale"},
		{func() devin.Status {
			st := usableDevinMaxStatus(testNow, 0)
			st.State = devin.StateExhausted
			st.Usable = false
			st.OverageBlocked = true
			return st
		}(), "devin_exhausted"},
	}
	for _, tc := range blocked {
		code, d, _ := runPrepare(tc.st)
		if code != 1 || d.Decision != tc.want {
			t.Fatalf("state %s: got code=%d decision=%q, want 1/%q", tc.st.State, code, d.Decision, tc.want)
		}
	}

	// Usable Devin Max subscription succeeds without touching Antigravity lease or credentials.
	code, d, _ := runPrepare(usableDevinMaxStatus(testNow, 84))
	if code != 0 || d.Decision != "devin" || d.Agent != "devin" || d.Bucket != "devin" || d.Lease != "" {
		t.Fatalf("usable devin failed: code=%d decision=%+v", code, d)
	}
	if d.Weekly == nil || *d.Weekly != 84 || d.ResetAt == nil || !reflect.DeepEqual(d.OrcaArgs, []string{"--agent", "devin"}) {
		t.Fatalf("unexpected devin decision fields: %+v", d)
	}

	// Regression: a slow (>6s) live probe advancing the clock during FetchStatus must remain usable, not false-stale.
	clock := testNow
	slowApp, slowOut, _ := env.app("")
	slowApp.JSON = true
	slowApp.Now = func() time.Time { return clock }
	slowApp.Devin = slowDevinProvider{fn: func() devin.Status {
		clock = clock.Add(7 * time.Second)
		return usableDevinMaxStatus(clock, 100)
	}}
	if slowCode := slowApp.cmdPrepareSession([]string{"--agent", "devin", "--readonly"}, func() int { return 0 }); slowCode != 0 || !strings.Contains(slowOut.String(), `"decision": "devin"`) {
		t.Fatalf("slow live probe falsely marked stale: code=%d out=%s", slowCode, slowOut.String())
	}
}

func TestPrepareSessionAutoWaterfallAndExplicitModelPins(t *testing.T) {
	// 1. Gemini healthy -> selects Antigravity Gemini (`gemini-4-neon` high) first.
	t.Run("gemini primary selected when healthy", func(t *testing.T) {
		env, provider := sessionFixture(t)
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 90, 50)
		defer cleanup()

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 95)}

		for _, work := range []string{"coding", "creative"} {
			out.Reset()
			code := app.cmdPrepareSession([]string{"--auto", "--work", work, "--session", "s1-" + work, "--readonly"}, func() int { return 0 })
			var resp struct {
				Data sessionDecision `json:"data"`
			}
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 0 {
				t.Fatalf("auto gemini (%s) failed: code=%d err=%v out=%s", work, code, err, out)
			}
			if resp.Data.Agent != "antigravity" || resp.Data.Model != "gemini-4-neon" || resp.Data.Effort != "high" || resp.Data.Bucket != "gemini" {
				t.Fatalf("work=%s expected antigravity gemini-4-neon high, got %+v", work, resp.Data)
			}
		}
	})

	// 2. Gemini unavailable (0% on Ultra & Free) -> falls back to pooled GPT (`codex` `gpt-6.3-astra` high).
	t.Run("falls back from Gemini to pooled GPT for coding work", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for k, full := range provider.byID {
			full.Groups = sessionGroups(0, 100) // Gemini exhausted, 3P still 100% (separate buckets!)
			provider.byID[k] = full
		}
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 75, 50)
		defer cleanup()

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 95)}

		code := app.cmdPrepareSession([]string{"--auto", "--work", "coding", "--session", "s2"}, func() int { return 2 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 0 {
			t.Fatalf("auto fallback_codex failed: code=%d err=%v out=%s", code, err, out)
		}
		if resp.Data.Decision != "fallback_codex" || resp.Data.Agent != "codex" || resp.Data.Model != "gpt-6.3-astra" || resp.Data.Effort != "high" {
			t.Fatalf("expected fallback_codex gpt-6.3-astra high, got %+v", resp.Data)
		}
		if !reflect.DeepEqual(resp.Data.OrcaArgs, []string{"--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"}) {
			t.Fatalf("unexpected codex orca_args: %+v", resp.Data.OrcaArgs)
		}

		// Creative/research work skips pooled GPT and falls straight through to native Devin.
		out.Reset()
		var respCreative struct {
			Data sessionDecision `json:"data"`
		}
		codeCreative := app.cmdPrepareSession([]string{"--auto", "--work", "creative", "--session", "s2b"}, func() int { return 2 })
		if err := json.Unmarshal(out.Bytes(), &respCreative); err != nil || codeCreative != 0 {
			t.Fatalf("auto creative fallback failed: code=%d err=%v out=%s", codeCreative, err, out)
		}
		if respCreative.Data.Decision != "fallback_devin" || respCreative.Data.Agent != "devin" || respCreative.Data.Model != "" || strings.Contains(out.String(), `"model"`) {
			t.Fatalf("expected creative work to skip GPT and pick devin without model, got %+v", respCreative.Data)
		}
	})

	// 3. Gemini unavailable + pooled Codex OAuth exhausted (even with $50 API promo credits!) -> falls back to native Devin without touching API credits!
	t.Run("falls back to native Devin when Gemini and Codex OAuth are exhausted without using API credits", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for k, full := range provider.byID {
			full.Groups = sessionGroups(0, 0)
			provider.byID[k] = full
		}
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 0, 50.0)
		defer cleanup()

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 91)}

		code := app.cmdPrepareSession([]string{"--auto", "--session", "s3"}, func() int { return 0 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 0 {
			t.Fatalf("auto fallback_devin failed: code=%d err=%v out=%s", code, err, out)
		}
		if resp.Data.Decision != "fallback_devin" || resp.Data.Agent != "devin" || resp.Data.Model != "" || resp.Data.Effort != "" {
			t.Fatalf("expected fallback_devin with empty model/effort, got %+v", resp.Data)
		}
		if !reflect.DeepEqual(resp.Data.OrcaArgs, []string{"--agent", "devin"}) {
			t.Fatalf("unexpected devin orca_args: %+v", resp.Data.OrcaArgs)
		}
		if len(resp.Data.Fallback) != 3 || resp.Data.Fallback[0].Available || resp.Data.Fallback[1].Available || !resp.Data.Fallback[2].Available {
			t.Fatalf("unexpected fallback trace: %+v", resp.Data.Fallback)
		}

		// When Devin is ALSO unknown/exhausted, --auto pauses (exit 1) and never uses the $50 API credits.
		out.Reset()
		app.Devin = &stubDevinProvider{status: devin.Status{State: devin.StateUnavailable, Installed: true, Authenticated: true, Plan: "Max", UsageError: "quota_unavailable", UpdatedAt: testNow}}
		codePause := app.cmdPrepareSession([]string{"--auto", "--session", "s4"}, func() int { return 0 })
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || codePause != 1 || resp.Data.Decision != "pause" {
			t.Fatalf("expected pause when all subscription pools unavailable, got code=%d decision=%+v", codePause, resp.Data)
		}
	})

	// 4. Explicit model pins stay strictly on their own bucket and never fall back across providers.
	t.Run("explicit model pins preserve exact bucket and never fall back", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for k, full := range provider.byID {
			full.Groups = sessionGroups(0, 0) // Both Gemini and 3P exhausted
			provider.byID[k] = full
		}
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 90, 0)
		defer cleanup()

		for _, pinned := range []string{"gemini-4-carbon", "claude-opus-5-5"} {
			app, out, _ := env.app("")
			app.JSON = true
			app.UsageFull = provider
			app.CodexStore = codexStore
			app.CodexUsage = codexUsage
			app.GatewayListenAddr = gwAddr
			app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 100)}
			code := app.cmdPrepareSession([]string{"--model", pinned, "--session", "pin-" + pinned}, func() int { return 0 })
			if code != 1 {
				t.Fatalf("pinned model %s unexpectedly fell back to another provider: %s", pinned, out.String())
			}
		}
	})
}

func TestPrepareSessionLaunchOrcaRoutingAndNoDuplicateExecution(t *testing.T) {
	env, provider := sessionFixture(t)
	for k, full := range provider.byID {
		full.Groups = sessionGroups(0, 0) // Gemini exhausted
		provider.byID[k] = full
	}
	codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 0, 25.0) // Codex OAuth exhausted, $25 API credits untouched
	defer cleanup()

	var invocations [][]string
	orcaExit := 0
	orcaStdout := `{"ok":true,"result":{"dispatchId":"ctx_test_1","agent":"devin"}}`
	orcaStderr := ""

	newLaunchApp := func() (*App, *strings.Builder) {
		app, _, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 89)}
		app.OrcaExec = func(args []string) (string, string, int, error) {
			cp := append([]string{}, args...)
			invocations = append(invocations, cp)
			return orcaStdout, orcaStderr, orcaExit, nil
		}
		buf := &strings.Builder{}
		app.Out = buf
		return app, buf
	}

	// 1. Eligible unpinned Orca worker-start falls back Gemini -> pooled GPT -> native Devin without --model.
	app1, out1 := newLaunchApp()
	code := app1.Run([]string{
		"--json", "prepare-session", "launch", "--session", "job-unique-1", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Run smoke check", "--json",
	})
	if code != 0 || len(invocations) != 1 {
		t.Fatalf("launch exit=%d invocations=%d out=%s", code, len(invocations), out1.String())
	}
	wantArgs := []string{"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Run smoke check", "--json", "--agent", "devin"}
	if !reflect.DeepEqual(invocations[0], wantArgs) {
		t.Fatalf("unexpected Orca argv:\n got: %v\nwant: %v", invocations[0], wantArgs)
	}

	// 2. Repeating launch with the same --session is blocked before spawning a duplicate job.
	appDup, outDup := newLaunchApp()
	codeDup := appDup.Run([]string{
		"--json", "prepare-session", "launch", "--session", "job-unique-1", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Run smoke check", "--json",
	})
	if codeDup != 1 || len(invocations) != 1 || !strings.Contains(outDup.String(), `"duplicate_session"`) {
		t.Fatalf("duplicate session was not blocked: code=%d invocations=%d out=%s", codeDup, len(invocations), outDup.String())
	}

	// 3. When Gemini is healthy and Orca fails mid-launch, Orca is invoked ONCE (never retried on GPT/Devin) and lease rolls back when no agy is running.
	for k, full := range provider.byID {
		if full.Snapshot.Plan == "Free" {
			full.Groups = sessionGroups(95, 95)
		} else {
			full.Groups = sessionGroups(5, 5) // Ultra <10%, Free >=20% -> switches CLI to spare Free under lease
		}
		provider.byID[k] = full
	}
	invocations = nil
	orcaExit = 1
	orcaStdout = `{"ok":false,"error":{"code":"outcome_unknown"}}`
	orcaStderr = "launch outcome unknown"

	appFail, outFail := newLaunchApp()
	codeFail := appFail.Run([]string{
		"--json", "prepare-session", "launch", "--session", "job-fail-once", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Test once", "--json",
	})
	if codeFail != 1 || len(invocations) != 1 {
		t.Fatalf("expected single Orca invocation without post-launch fallback, got code=%d invocations=%d out=%s", codeFail, len(invocations), outFail.String())
	}
	if _, err := os.Stat(filepath.Join(env.storeDir, "session.json")); !os.IsNotExist(err) {
		t.Fatalf("expected lease to be rolled back and removed after pre-process failure")
	}
}

func TestPrepareSessionDevinModelAliasesAndConfigSafety(t *testing.T) {
	env, provider := sessionFixture(t)
	cfgPath := filepath.Join(env.dir, "devin", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	seedCfg := `{"version":1,"devin":{"org_id":"org-test"},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/bin/true"}]}]}}`
	if err := os.WriteFile(cfgPath, []byte(seedCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. --readonly normalizes alias and previews without mutating Devin config.json.
	appRO, outRO, _ := env.app("")
	appRO.JSON = true
	appRO.UsageFull = provider
	appRO.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 92)}
	if code := appRO.cmdPrepareSession([]string{"--agent", "devin", "--model", "opus-5.5-high", "--readonly"}, func() int { return 0 }); code != 0 {
		t.Fatalf("readonly devin model failed: code=%d out=%s", code, outRO.String())
	}
	var respRO struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal(outRO.Bytes(), &respRO); err != nil {
		t.Fatal(err)
	}
	if respRO.Data.Model != devin.DefaultHardModel || respRO.Data.ModelConfigApplied == nil || *respRO.Data.ModelConfigApplied {
		t.Fatalf("unexpected readonly devin model decision: %+v", respRO.Data)
	}
	if !reflect.DeepEqual(respRO.Data.OrcaArgs, []string{"--agent", "devin"}) {
		t.Fatalf("devin orca_args must omit --model for Orca compatibility: %+v", respRO.Data.OrcaArgs)
	}
	if cur, err := devin.ReadConfiguredModel(cfgPath); err != nil || cur != "" {
		t.Fatalf("readonly mutated Devin config: model=%q err=%v", cur, err)
	}

	// 2. Exhausted/overage Devin refuses launch and NEVER mutates config.json.
	exhausted := usableDevinMaxStatus(testNow, 0)
	exhausted.State = devin.StateExhausted
	exhausted.Usable = false
	exhausted.OverageBlocked = true
	appEx, outEx, _ := env.app("")
	appEx.JSON = true
	appEx.Devin = &stubDevinProvider{status: exhausted}
	if code := appEx.cmdPrepareSession([]string{"--agent", "devin", "--model", "opus55-high"}, func() int { return 0 }); code != 1 {
		t.Fatalf("exhausted devin should exit 1, got %d: %s", code, outEx.String())
	}
	if cur, err := devin.ReadConfiguredModel(cfgPath); err != nil || cur != "" {
		t.Fatalf("exhausted devin mutated config: model=%q err=%v", cur, err)
	}

	// 3. Usable Devin atomically writes agent.model while preserving hooks/org_id and 0600 permissions.
	appLive, outLive, _ := env.app("")
	appLive.JSON = true
	appLive.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 92)}
	if code := appLive.cmdPrepareSession([]string{"--agent", "devin", "--model", "opus55-high"}, func() int { return 0 }); code != 0 {
		t.Fatalf("live devin model failed: code=%d out=%s", code, outLive.String())
	}
	var respLive struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal(outLive.Bytes(), &respLive); err != nil {
		t.Fatal(err)
	}
	if respLive.Data.Model != devin.DefaultHardModel || respLive.Data.ModelConfigApplied == nil || !*respLive.Data.ModelConfigApplied {
		t.Fatalf("expected applied model config, got %+v", respLive.Data)
	}
	if cur, err := devin.ReadConfiguredModel(cfgPath); err != nil || cur != devin.DefaultHardModel {
		t.Fatalf("expected configured model %q, got %q (%v)", devin.DefaultHardModel, cur, err)
	}
	rawCfg, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(rawCfg), "org-test") || !strings.Contains(string(rawCfg), "/bin/true") {
		t.Fatalf("config update dropped existing hooks/org_id:\n%s", rawCfg)
	}

	// 4. `quotaswitch devin status` and `quotaswitch devin model` inspect/update/clear cleanly.
	appStatus, outStatus, errStatus := env.app("")
	appStatus.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 92)}
	if code := appStatus.Run([]string{"devin", "status"}); code != 0 {
		t.Fatalf("devin status failed: %d %s", code, errStatus.String())
	}
	if !strings.Contains(outStatus.String(), "Model:         "+devin.DefaultHardModel) {
		t.Fatalf("devin status missing configured model:\n%s", outStatus.String())
	}

	appClr, outClr, errClr := env.app("")
	if code := appClr.Run([]string{"--json", "devin", "model", "--clear"}); code != 0 {
		t.Fatalf("devin model --clear failed: %d %s", code, errClr.String())
	}
	if !strings.Contains(outClr.String(), `"default": true`) {
		t.Fatalf("unexpected devin model --clear output: %s", outClr.String())
	}
	if cur, err := devin.ReadConfiguredModel(cfgPath); err != nil || cur != "" {
		t.Fatalf("devin model --clear left model %q (%v)", cur, err)
	}
}

func TestPrepareSessionWorkHardRoutingAndFallback(t *testing.T) {
	// 1. Healthy Devin Max -> --work hard selects Devin claude-opus-5-5-high FIRST even when Gemini & Codex are healthy.
	t.Run("prefers Devin claude-opus-5-5-high first when weekly headroom is healthy", func(t *testing.T) {
		env, provider := sessionFixture(t)
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 90, 50)
		defer cleanup()

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 88)}

		code := app.cmdPrepareSession([]string{"--auto", "--work", "hard", "--session", "hard-1"}, func() int { return 0 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 0 {
			t.Fatalf("auto hard failed: code=%d err=%v out=%s", code, err, out.String())
		}
		if resp.Data.Decision != "primary_devin" || resp.Data.Agent != "devin" || resp.Data.Model != devin.DefaultHardModel || resp.Data.Work != "hard" {
			t.Fatalf("expected primary_devin claude-opus-5-5-high, got %+v", resp.Data)
		}
		if !reflect.DeepEqual(resp.Data.OrcaArgs, []string{"--agent", "devin"}) {
			t.Fatalf("unexpected hard devin orca_args: %+v", resp.Data.OrcaArgs)
		}
		if cur, err := devin.ReadConfiguredModel(app.DevinConfigPath); err != nil || cur != devin.DefaultHardModel {
			t.Fatalf("expected Devin config updated to %q, got %q (%v)", devin.DefaultHardModel, cur, err)
		}
	})

	// 2. Devin weekly headroom at/below 5% reserve -> --work hard falls back to Antigravity gemini-4-neon high without touching Devin config.
	t.Run("falls back to Antigravity gemini-4-neon when Devin headroom is at or below reserve", func(t *testing.T) {
		env, provider := sessionFixture(t)
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 90, 50)
		defer cleanup()

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 5)}

		code := app.cmdPrepareSession([]string{"--auto", "--work", "hard", "--session", "hard-2", "--readonly"}, func() int { return 0 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 0 {
			t.Fatalf("hard fallback_gemini failed: code=%d err=%v out=%s", code, err, out.String())
		}
		if resp.Data.Decision != "fallback_gemini" || resp.Data.Agent != "antigravity" || resp.Data.Model != defaultOrcaGeminiModel || resp.Data.Effort != defaultOrcaEffort {
			t.Fatalf("expected fallback_gemini gemini-4-neon high, got %+v", resp.Data)
		}
		if len(resp.Data.Fallback) != 2 || resp.Data.Fallback[0].Reason != "devin_low_headroom" || !resp.Data.Fallback[1].Available {
			t.Fatalf("unexpected fallback trace: %+v", resp.Data.Fallback)
		}
		if cur, err := devin.ReadConfiguredModel(app.DevinConfigPath); err != nil || cur != "" {
			t.Fatalf("low-headroom fallback should not mutate Devin config: %q (%v)", cur, err)
		}
	})

	// 3. Devin exhausted + Gemini exhausted -> --work hard falls back to pooled Codex OAuth gpt-6.3-astra high.
	t.Run("falls back to pooled Codex OAuth when Devin and Gemini are exhausted", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for k, full := range provider.byID {
			full.Groups = sessionGroups(0, 100) // Gemini exhausted
			provider.byID[k] = full
		}
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 72, 50)
		defer cleanup()

		exhaustedDevin := usableDevinMaxStatus(testNow, 0)
		exhaustedDevin.State = devin.StateExhausted
		exhaustedDevin.Usable = false
		exhaustedDevin.OverageBlocked = true

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: exhaustedDevin}

		code := app.cmdPrepareSession([]string{"--auto", "--work", "hard", "--session", "hard-3"}, func() int { return 0 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 0 {
			t.Fatalf("hard fallback_codex failed: code=%d err=%v out=%s", code, err, out.String())
		}
		if resp.Data.Decision != "fallback_codex" || resp.Data.Agent != "codex" || resp.Data.Model != defaultOrcaCodexModel || resp.Data.Effort != defaultOrcaEffort {
			t.Fatalf("expected fallback_codex gpt-6.3-astra high, got %+v", resp.Data)
		}
		if len(resp.Data.Fallback) != 3 || resp.Data.Fallback[0].Reason != "devin_exhausted" || resp.Data.Fallback[1].Available || !resp.Data.Fallback[2].Available {
			t.Fatalf("unexpected fallback trace: %+v", resp.Data.Fallback)
		}
	})

	// 4. All three subscription pools exhausted (even with $50 API credits) -> pauses without paid spend.
	t.Run("pauses when Devin, Gemini, and Codex OAuth are all unavailable", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for k, full := range provider.byID {
			full.Groups = sessionGroups(0, 0)
			provider.byID[k] = full
		}
		codexStore, codexUsage, gwAddr, cleanup := setupCodexPoolFixture(t, env, 0, 50.0)
		defer cleanup()

		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.Devin = &stubDevinProvider{status: devin.Status{State: devin.StateUnavailable, Installed: true, Authenticated: true, Plan: "Max", OverageBlocked: true, UsageError: "overage_only", UpdatedAt: testNow}}

		code := app.cmdPrepareSession([]string{"--auto", "--work", "hard", "--session", "hard-4"}, func() int { return 0 })
		var resp struct {
			Data sessionDecision `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 1 || resp.Data.Decision != "pause" {
			t.Fatalf("expected pause when all subscription pools exhausted, got code=%d resp=%+v", code, resp.Data)
		}
	})
}

func TestPrepareSessionLaunchDevinModelStrippingAndRollback(t *testing.T) {
	env, provider := sessionFixture(t)
	cfgPath := filepath.Join(env.dir, "devin", "config.json")
	if _, err := devin.SetConfiguredModel(cfgPath, "swe-2-high"); err != nil {
		t.Fatal(err)
	}

	var invocations [][]string
	orcaExit := 0
	orcaStdout := `{"ok":true,"result":{"dispatchId":"ctx_devin_1","agent":"devin"}}`

	newApp := func() (*App, *strings.Builder) {
		app, _, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.Devin = &stubDevinProvider{status: usableDevinMaxStatus(testNow, 95)}
		app.OrcaExec = func(args []string) (string, string, int, error) {
			invocations = append(invocations, append([]string{}, args...))
			return orcaStdout, "", orcaExit, nil
		}
		buf := &strings.Builder{}
		app.Out = buf
		return app, buf
	}

	// 1. Launch with --work hard updates Devin config to claude-opus-5-5-high and omits --model from Orca argv.
	app1, out1 := newApp()
	code := app1.Run([]string{
		"--json", "prepare-session", "launch", "--auto", "--work", "hard", "--session", "hard-launch-1", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Hard task", "--json",
	})
	if code != 0 || len(invocations) != 1 {
		t.Fatalf("hard launch failed: code=%d invocations=%d out=%s", code, len(invocations), out1.String())
	}
	wantArgs := []string{"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Hard task", "--json", "--agent", "devin"}
	if !reflect.DeepEqual(invocations[0], wantArgs) {
		t.Fatalf("unexpected Orca argv:\n got: %v\nwant: %v", invocations[0], wantArgs)
	}
	if cur, err := devin.ReadConfiguredModel(cfgPath); err != nil || cur != devin.DefaultHardModel {
		t.Fatalf("expected Devin config persisted to %q after success, got %q (%v)", devin.DefaultHardModel, cur, err)
	}

	// 2. Passing --agent devin --model opus55-high after `--` strips --model for Orca and rolls back config on Orca failure.
	if _, err := devin.SetConfiguredModel(cfgPath, "swe-2-high"); err != nil {
		t.Fatal(err)
	}
	invocations = nil
	orcaExit = 1
	orcaStdout = `{"ok":false,"error":{"code":"launch_failed"}}`

	app2, out2 := newApp()
	code2 := app2.Run([]string{
		"--json", "prepare-session", "launch", "--session", "hard-launch-fail", "--",
		"orchestration", "worker-start", "--agent", "devin", "--model", "opus55-high", "--spec", "Fail test", "--json",
	})
	if code2 != 1 || len(invocations) != 1 {
		t.Fatalf("expected failed launch with single invocation: code=%d invocations=%d out=%s", code2, len(invocations), out2.String())
	}
	wantFailArgs := []string{"orchestration", "worker-start", "--spec", "Fail test", "--json", "--agent", "devin"}
	if !reflect.DeepEqual(invocations[0], wantFailArgs) {
		t.Fatalf("expected --model stripped from Orca argv:\n got: %v\nwant: %v", invocations[0], wantFailArgs)
	}
	if cur, err := devin.ReadConfiguredModel(cfgPath); err != nil || cur != "swe-2-high" {
		t.Fatalf("expected Devin config rolled back to swe-2-high on Orca failure, got %q (%v)", cur, err)
	}
}
