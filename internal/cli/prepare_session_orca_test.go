// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func setupCodexPoolFixture(t *testing.T, env *testEnv, oauthPct int, promoUSD float64) (*codex.Store, *codex.UsageClient, string) {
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
		noCard := true
		if _, err := codexStore.CalibrateCredit(promoAcct, codex.CreditCalibration{GrantUSD: &promoUSD, UsedUSD: &zero, NoCardVerified: &noCard}, testNow); err != nil {
			t.Fatal(err)
		}
	}

	wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reset-credits" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"credits":[]}`))
			return
		}
		used := strconv.Itoa(100 - oauthPct)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":` + used + `,"reset_at":1792588800},"secondary_window":{"used_percent":` + used + `,"reset_at":1793107200}}}`))
	}))
	t.Cleanup(wham.Close)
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
	t.Cleanup(liveGW.Close)
	if err := codex.EnableCodexPool(codexHome, liveGW.URL); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(liveGW.URL)
	if err != nil {
		t.Fatal(err)
	}
	return codexStore, codexUsage, u.Host
}

func TestPrepareSessionCodexCredits(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		oauth                              int
		expiry                             time.Duration
		model, effort, wantModel, decision string
	}{
		// Strict subscription-first: even 48h-expiring credits never pre-empt healthy OAuth.
		{"expiring soon stays OAuth first", 93, 48 * time.Hour, "", "xhigh", "gpt-6.3-astra", "primary_codex"},
		{"exhausted falls back to expiring credits", 0, 48 * time.Hour, "", "high", "gpt-6.3-astra", "fallback_api_credits"},
		{"OAuth first", 93, 21 * 24 * time.Hour, "", "high", "gpt-6.3-astra", "primary_codex"},
		{"exhausted fallback", 0, 21 * 24 * time.Hour, "", "high", "gpt-6.3-astra", "fallback_api_credits"},
		{"reserve fallback", 1, 21 * 24 * time.Hour, "", "high", "gpt-6.3-astra", "fallback_api_credits"},
		{"explicit Astra exhausted OAuth", 0, 21 * 24 * time.Hour, "gpt-6.3-astra", "xhigh", "gpt-6.3-astra", "fallback_api_credits"},
		{"explicit platform model with healthy OAuth stays OAuth", 88, 48 * time.Hour, "gpt-fixture", "medium", "gpt-6.3-astra", "codex_oauth"},
		{"explicit platform model exhausted OAuth falls back", 0, 48 * time.Hour, "gpt-fixture", "medium", "gpt-6.3-astra", "fallback_api_credits"},
		{"mapped pin exhausted OAuth falls back", 0, 48 * time.Hour, "gpt-fixture-alt", "high", "gpt-6.3-astra", "fallback_api_credits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, provider := sessionFixture(t)
			store, usage, _ := setupCodexPoolFixture(t, env, tc.oauth, 9.55)
			data, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			expires := testNow.Add(tc.expiry)
			data.Accounts[1].SubscriptionExpiresAt = &expires
			if err := store.Save(data); err != nil {
				t.Fatal(err)
			}
			for _, launch := range []bool{false, true} {
				app, out, stderr := env.app("")
				app.CodexStore, app.CodexUsage, app.UsageFull = store, usage, provider
				args := []string{"ops", "prepare-session"}
				if launch {
					args = append(args, "launch")
				} else {
					args = append(args, "--readonly")
				}
				if tc.model == "" {
					args = append(args, "--auto")
				} else {
					args = append(args, "--agent", "codex", "--model", tc.model)
				}
				args = append(args, "--work", "coding", "--effort", tc.effort, "--json")
				if launch {
					args = append(args, "--", "orchestration", "worker-start")
				}
				var calls [][]string
				app.OrcaExec = func(a []string) (string, string, int, error) {
					calls = append(calls, a)
					return `{"ok":true}`, "", 0, nil
				}
				var resp struct{ Data sessionDecision }
				if code := app.Run(args); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
					t.Fatalf("%v exit=%d %s %s", args, code, out, stderr)
				}
				d := resp.Data
				wantArgs := []string{"--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"}
				if d.Decision != tc.decision || d.Work != "coding" || d.Model != tc.wantModel || d.Effort != "high" || !reflect.DeepEqual(d.OrcaArgs, wantArgs) || d.Lease != "" {
					t.Fatalf("unexpected decision %+v", d)
				}
				if launch && (len(calls) != 1 || !reflect.DeepEqual(calls[0], append([]string{"orchestration", "worker-start"}, wantArgs...))) || !launch && len(calls) > 0 {
					t.Fatalf("launch=%t invocations=%v", launch, calls)
				}
				if tc.decision == "primary_codex" || tc.decision == "codex_oauth" {
					if d.Bucket != "codex_oauth" || d.Five == nil || *d.Five != tc.oauth || d.CreditUSD != nil {
						t.Fatalf("OAuth %+v", d)
					}
					continue
				}
				if d.Alias != "promo_org" || d.Bucket != "codex_api_credits" || d.Provider != "openai-api-key" || d.CreditUSD == nil || *d.CreditUSD != 9.55 || d.CreditUsableUSD == nil || *d.CreditUsableUSD != 6.55 || d.CreditFloorUSD == nil || *d.CreditFloorUSD != codex.CreditSafetyFloorUSD || d.CreditExpiry == nil || !d.CreditExpiry.Equal(expires) || d.Five != nil || d.Weekly != nil || d.ResetAt != nil {
					t.Fatalf("wrong account or quota %+v", d)
				}
				wantTrace := []sessionPoolAttempt{
					{Pool: "codex_oauth", Agent: "codex", Eligible: true, Reason: "codex_exhausted"},
					{Pool: "codex_api_credits", Agent: "codex", Eligible: true, Available: true},
				}
				if !reflect.DeepEqual(d.Fallback, wantTrace) {
					t.Fatalf("trace=%+v", d.Fallback)
				}
			}
		})
	}
}

func TestCodexCreditUnavailable(t *testing.T) {
	t.Run("exhausted API org falls back to Gemini", func(t *testing.T) {
		env, provider := sessionFixture(t)
		store, usage, _ := setupCodexPoolFixture(t, env, 0, 9.55)
		data, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if err := store.MarkCreditExhausted(data.Accounts[1], testNow); err != nil {
			t.Fatal(err)
		}
		app, out, stderr := env.app("")
		app.CodexStore, app.CodexUsage, app.UsageFull = store, usage, provider
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || !strings.Contains(out.String(), "fallback_gemini") {
			t.Fatalf("empty pools exit=%d %s %s", code, out, stderr)
		}
	})

	t.Run("API org at safety floor falls back to Gemini", func(t *testing.T) {
		env, provider := sessionFixture(t)
		store, usage, _ := setupCodexPoolFixture(t, env, 0, 40.0)
		data, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		// Leave $2.90 remaining (below $3.00 safety floor).
		grant, used := 40.0, 37.10
		if _, err := store.CalibrateCredit(data.Accounts[1], codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &used, ResetMetered: true}, testNow); err != nil {
			t.Fatal(err)
		}
		app, out, stderr := env.app("")
		app.CodexStore, app.CodexUsage, app.UsageFull = store, usage, provider
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || !strings.Contains(out.String(), "fallback_gemini") {
			t.Fatalf("safety-floor pool exit=%d %s %s", code, out, stderr)
		}
	})

	t.Run("soonest org at safety floor skips to next healthy API org", func(t *testing.T) {
		env, provider := sessionFixture(t)
		store, usage, _ := setupCodexPoolFixture(t, env, 0, 40.0)
		data, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		// Put soonest org (promo_org) at $3.00 safety floor and add a later healthy org.
		grant, used := 40.0, 37.00
		if _, err := store.CalibrateCredit(data.Accounts[1], codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &used, ResetMetered: true}, testNow); err != nil {
			t.Fatal(err)
		}
		laterExp := testNow.Add(96 * time.Hour).UTC()
		laterKey := "promo-api-later"
		laterAcct := codex.StoredAccount{
			ID:                    "api-promo-2",
			Name:                  "promo_later",
			SubscriptionExpiresAt: &laterExp,
			AuthMode:              codex.AuthModeAPIKey,
			AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &laterKey},
			CreatedAt:             testNow,
		}
		data.Accounts = append(data.Accounts, laterAcct)
		if err := store.Save(data); err != nil {
			t.Fatal(err)
		}
		laterGrant, zero := 50.0, 0.0
		noCard := true
		if _, err := store.CalibrateCredit(laterAcct, codex.CreditCalibration{GrantUSD: &laterGrant, UsedUSD: &zero, NoCardVerified: &noCard, ResetMetered: true}, testNow); err != nil {
			t.Fatal(err)
		}
		app, out, stderr := env.app("")
		app.CodexStore, app.CodexUsage, app.UsageFull = store, usage, provider
		var resp struct{ Data sessionDecision }
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
			t.Fatalf("skip floor org exit=%d %s %s", code, out, stderr)
		}
		if resp.Data.Decision != "fallback_api_credits" || resp.Data.Alias != "promo_later" || resp.Data.CreditUsableUSD == nil || *resp.Data.CreditUsableUSD != 47.0 {
			t.Fatalf("expected promo_later fallback with $47 usable, got %+v", resp.Data)
		}
	})
}

func TestPrepareSessionAutoWaterfall(t *testing.T) {
	gemini := sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Available: true}
	oauth := sessionPoolAttempt{Pool: "codex_oauth", Agent: "codex", Eligible: true, Available: true}
	emptyGemini := sessionPoolAttempt{Pool: "gemini", Agent: "antigravity", Eligible: true, Reason: "pause"}
	emptyOAuth := sessionPoolAttempt{Pool: "codex_oauth", Agent: "codex", Eligible: true, Reason: "codex_exhausted"}
	reservedOAuth := sessionPoolAttempt{Pool: "codex_oauth", Agent: "codex", Eligible: true, Reason: "codex_exhausted"}
	for _, tc := range []struct {
		name, work          string
		geminiPct, oauthPct int
		decision            string
		trace               []sessionPoolAttempt
	}{
		{"hard prefers Gemini", "hard", 90, 90, "primary", []sessionPoolAttempt{gemini}},
		{"hard falls back to Codex", "hard", 0, 90, "fallback_codex", []sessionPoolAttempt{emptyGemini, oauth}},
		{"coding prefers Codex", "coding", 90, 90, "primary_codex", []sessionPoolAttempt{oauth}},
		{"coding falls back to Gemini", "coding", 90, 0, "fallback_gemini", []sessionPoolAttempt{emptyOAuth, gemini}},
		{"coding at Codex reserve", "coding", 90, 1, "fallback_gemini", []sessionPoolAttempt{reservedOAuth, gemini}},
		{"hard exhausted", "hard", 0, 0, "pause", []sessionPoolAttempt{emptyGemini, emptyOAuth}},
		{"coding exhausted", "coding", 0, 0, "pause", []sessionPoolAttempt{emptyOAuth, emptyGemini}},
		{"creative", "creative", 90, 90, "primary", []sessionPoolAttempt{gemini}},
		{"research", "research", 90, 90, "primary", []sessionPoolAttempt{gemini}},
		{"coordination", "coordination", 90, 90, "primary", []sessionPoolAttempt{gemini}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, provider := sessionFixture(t)
			for id, full := range provider.byID {
				full.Groups = sessionGroups(tc.geminiPct, 100)
				provider.byID[id] = full
			}
			app, out, stderr := env.app("")
			app.UsageFull = provider
			app.CodexStore, app.CodexUsage, app.GatewayListenAddr = setupCodexPoolFixture(t, env, tc.oauthPct, 0)
			code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", tc.work, "--readonly", "--json"})
			var resp struct{ Data sessionDecision }
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatalf("decode preview: %v, stderr=%s", err, stderr)
			}
			d := resp.Data
			if d.Work != tc.work || d.Decision != tc.decision || !reflect.DeepEqual(d.Fallback, tc.trace) {
				t.Fatalf("got %s %s %+v, want %s %s %+v", d.Work, d.Decision, d.Fallback, tc.work, tc.decision, tc.trace)
			}
			if tc.decision == "pause" {
				if code != 1 || d.Agent != "" || d.Provider != "" || len(d.OrcaArgs) != 0 {
					t.Fatalf("expected pause without a launch target, exit=%d data=%+v", code, d)
				}
				return
			}
			want := tc.trace[len(tc.trace)-1]
			providerID, model, effort := "agy", "gemini-4-neon", "high"
			if want == oauth {
				providerID, model, effort = "codex", "gpt-6.3-astra", "high"
			}
			args := []string{"--agent", want.Agent, "--model", model, "--effort", effort}
			if code != 0 || d.Provider != providerID || d.Agent != want.Agent || d.Bucket != want.Pool || d.Model != model || d.Effort != effort || !reflect.DeepEqual(d.OrcaArgs, args) {
				t.Fatalf("unexpected selection, exit=%d data=%+v", code, d)
			}
		})
	}
}

func TestPrepareSessionGeminiOnlyWorkPausesBeforeLaunch(t *testing.T) {
	env, provider := sessionFixture(t)
	for id, full := range provider.byID {
		full.Groups = sessionGroups(0, 100)
		provider.byID[id] = full
	}
	store, usage, addr := setupCodexPoolFixture(t, env, 90, 50)
	for _, work := range []string{"creative", "research", "coordination"} {
		app, out, stderr := env.app("")
		app.UsageFull = provider
		app.CodexStore, app.CodexUsage, app.GatewayListenAddr = store, usage, addr
		app.OrcaExec = func(args []string) (string, string, int, error) {
			t.Fatalf("unexpected %s launch: %v", work, args)
			return "", "", 1, nil
		}
		code := app.Run([]string{"ops", "prepare-session", "launch", "--auto", "--work", work, "--json", "--", "orchestration", "worker-start"})
		var resp struct{ Data sessionDecision }
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || code != 1 || resp.Data.Decision != "pause" {
			t.Fatalf("%s exit=%d err=%v out=%s stderr=%s", work, code, err, out, stderr)
		}
		want := []sessionPoolAttempt{
			{Pool: "gemini", Agent: "antigravity", Eligible: true, Reason: "pause"},
			{Pool: "codex_oauth", Agent: "codex", Reason: "ineligible_for_" + work},
		}
		if !reflect.DeepEqual(resp.Data.Fallback, want) {
			t.Errorf("%s fallback=%+v, want %+v", work, resp.Data.Fallback, want)
		}
	}
}

func TestPrepareSessionAutoLeaseError(t *testing.T) {
	env, provider := sessionFixture(t)
	app, out, _ := env.app("")
	app.UsageFull = provider
	app.CodexStore, app.CodexUsage, app.GatewayListenAddr = setupCodexPoolFixture(t, env, 90, 0)
	if err := os.WriteFile(filepath.Join(env.storeDir, "session.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	app.OrcaExec = func(args []string) (string, string, int, error) {
		t.Fatalf("launched despite a broken lease: %v", args)
		return "", "", 1, nil
	}
	code := app.Run([]string{"ops", "prepare-session", "launch", "--work", "hard", "--json", "--", "orchestration", "worker-start"})
	doc := decodeTestEnvelope(t, out)
	if code != 1 || doc.Error == nil || doc.Error.Code != "lease_error" {
		t.Fatalf("expected lease error, exit=%d out=%s", code, out)
	}
}

func TestPrepareSessionExplicitModelPins(t *testing.T) {
	env, provider := sessionFixture(t)
	for k, full := range provider.byID {
		full.Groups = sessionGroups(0, 0) // Both Gemini and 3P exhausted
		provider.byID[k] = full
	}
	codexStore, codexUsage, gwAddr := setupCodexPoolFixture(t, env, 90, 0)

	for _, pinned := range []string{"gemini-4-carbon", "claude-opus-5-5"} {
		app, out, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.GatewayListenAddr = gwAddr
		code := app.cmdPrepareSession([]string{"--model", pinned, "--session", "pin-" + pinned}, func() int { return 0 })
		if code != 1 {
			t.Fatalf("pinned model %s unexpectedly fell back to another provider: %s", pinned, out.String())
		}
	}
}

func TestPrepareSessionAutoEffort(t *testing.T) {
	for _, tc := range []struct {
		name, work, effort  string
		codexPct, geminiPct int
		agent, model, want  string
	}{
		{"coding", "coding", "high", 90, 90, "codex", "gpt-6.3-astra", "high"},
		{"astra max", "coding", "max", 90, 90, "codex", "gpt-6.3-astra", "high"},
		{"default", "coding", "", 90, 90, "codex", "gpt-6.3-astra", "high"},
		{"codex fallback", "hard", "low", 90, 0, "codex", "gpt-6.3-astra", "high"},
		{"gemini fallback", "coding", "medium", 0, 90, "antigravity", "gemini-4-neon", "medium"},
		{"gemini maximum", "coding", "high", 0, 90, "antigravity", "gemini-4-neon", "high"},
		{"gemini first", "research", "low", 90, 90, "antigravity", "gemini-4-neon", "low"},
		{"hard default", "hard", "", 90, 90, "antigravity", "gemini-4-neon", "high"},
		{"hard fallback", "hard", "", 90, 0, "codex", "gpt-6.3-astra", "high"},
		{"creative default", "creative", "", 90, 90, "antigravity", "gemini-4-neon", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, provider := sessionFixture(t)
			for id, full := range provider.byID {
				full.Groups = sessionGroups(tc.geminiPct, 0)
				provider.byID[id] = full
			}
			app, out, stderr := env.app("")
			app.UsageFull = provider
			app.CodexStore, app.CodexUsage, app.GatewayListenAddr = setupCodexPoolFixture(t, env, tc.codexPct, 0)
			app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
			var got []string
			app.OrcaExec = func(args []string) (string, string, int, error) {
				got = args
				return "", "", 0, nil
			}

			opts := []string{"--auto", "--work", tc.work, "--json"}
			preview := append([]string{"ops", "prepare-session", "--readonly"}, opts...)
			if tc.effort != "" {
				preview = append(preview, "--effort", tc.effort)
			}
			var resp struct {
				Data sessionDecision `json:"data"`
			}
			if code := app.Run(preview); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil || resp.Data.Effort != tc.want {
				t.Errorf("preview exit=%d effort=%q, want %q, stderr=%s", code, resp.Data.Effort, tc.want, stderr)
			}
			launch := append([]string{"ops", "prepare-session", "launch"}, opts...)
			orca := []string{"orchestration", "worker-start", "--environment", "local"}
			if tc.effort != "" {
				// Exercise both sources of the merged effort.
				if tc.work == "coding" {
					launch = append(launch, "--effort", tc.effort)
				} else {
					orca = append(orca, "--effort="+tc.effort)
				}
			}
			launch = append(append(launch, "--"), orca...)
			want := []string{"orchestration", "worker-start", "--environment", "local", "--agent", tc.agent, "--model", tc.model, "--effort", tc.want}
			if code := app.Run(launch); code != 0 || !reflect.DeepEqual(got, want) {
				t.Errorf("launch exit=%d argv=%q, want %q, stderr=%s", code, got, want, stderr)
			}
		})
	}
}

func TestPrepareSessionLaunchOrcaRoutingAndNoDuplicateExecution(t *testing.T) {
	env, provider := sessionFixture(t)
	codexStore, codexUsage, gwAddr := setupCodexPoolFixture(t, env, 0, 0)

	var invocations [][]string
	orcaExit := 0
	orcaStdout := `{"ok":true,"result":{"dispatchId":"ctx_test_1","agent":"antigravity"}}`
	orcaStderr := ""

	newLaunchApp := func() (*App, *strings.Builder) {
		app, _, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.OrcaExec = func(args []string) (string, string, int, error) {
			cp := append([]string{}, args...)
			invocations = append(invocations, cp)
			return orcaStdout, orcaStderr, orcaExit, nil
		}
		buf := &strings.Builder{}
		app.Out = buf
		return app, buf
	}

	// Default coding work falls back to Gemini when Codex OAuth is exhausted.
	app1, out1 := newLaunchApp()
	code := app1.Run([]string{
		"--json", "ops", "prepare-session", "launch", "--session", "job-unique-1", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Run smoke check", "--json",
	})
	if code != 0 || len(invocations) != 1 {
		t.Fatalf("launch exit=%d invocations=%d out=%s", code, len(invocations), out1.String())
	}
	wantArgs := []string{"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Run smoke check", "--json", "--agent", "antigravity", "--model", "gemini-4-neon", "--effort", "high"}
	if !reflect.DeepEqual(invocations[0], wantArgs) {
		t.Fatalf("unexpected Orca argv:\n got: %v\nwant: %v", invocations[0], wantArgs)
	}

	// Repeating launch with the same --session is blocked before spawning a duplicate job.
	appDup, outDup := newLaunchApp()
	codeDup := appDup.Run([]string{
		"--json", "ops", "prepare-session", "launch", "--session", "job-unique-1", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Run smoke check", "--json",
	})
	if codeDup != 1 || len(invocations) != 1 || !strings.Contains(outDup.String(), `"duplicate_session"`) {
		t.Fatalf("duplicate session was not blocked: code=%d invocations=%d out=%s", codeDup, len(invocations), outDup.String())
	}

	// A failed launch must release the lease without invoking Orca again.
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
	codeFail := appFail.cmdPrepareSession([]string{
		"launch", "--session", "job-fail-once", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Test once", "--json",
	}, func() int { return 0 })
	if codeFail != 1 || len(invocations) != 1 {
		t.Fatalf("expected single Orca invocation without post-launch fallback, got code=%d invocations=%d out=%s", codeFail, len(invocations), outFail.String())
	}
	if _, err := os.Stat(filepath.Join(env.storeDir, "session.json")); !os.IsNotExist(err) {
		t.Fatalf("expected lease to be rolled back and removed after pre-process failure")
	}
}

func TestPrepareSessionCodexFiveHourPreferenceAndEffort(t *testing.T) {
	env, provider := sessionFixture(t)
	codexHome := filepath.Join(env.dir, "codex-home")
	t.Setenv("CODEX_HOME", codexHome)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), codexHome)

	wsWeekly := "ws-weekly-only"
	wsTeamLow := "ws-team-low"
	wsTeamHigh := "ws-team-high"
	for _, s := range []struct {
		email, alias, ws, plan string
		active                 bool
	}{
		{"weekly@example.com", "ws-4970df", wsWeekly, "self_serve", true},
		{"teamlow@example.com", "team-low", wsTeamLow, "team", false},
		{"teamhigh@example.com", "team-high", wsTeamHigh, "team", false},
	} {
		ws := s.ws
		if _, _, err := codexStore.UpsertTokens(codex.TokenData{
			IDToken:      makeCodexIDToken(t, s.email, ws, ws, s.plan),
			AccessToken:  "tok-" + ws,
			RefreshToken: "ref-" + ws,
			AccountID:    &ws,
		}, s.alias, s.active, testNow); err != nil {
			t.Fatal(err)
		}
	}

	teamLowPct := 55
	teamHighPct := 88
	weeklyPct := 100
	wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/reset-credits" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"credits":[]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("ChatGPT-Account-Id") {
		case wsWeekly:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "self_serve",
				"rate_limit": map[string]any{
					"primary_window": map[string]any{"used_percent": float64(100 - weeklyPct), "limit_window_seconds": 604800, "reset_at": testNow.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		case wsTeamLow:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": float64(100 - teamLowPct), "limit_window_seconds": 18000, "reset_at": testNow.Add(2 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 10.0, "limit_window_seconds": 604800, "reset_at": testNow.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		case wsTeamHigh:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": float64(100 - teamHighPct), "limit_window_seconds": 18000, "reset_at": testNow.Add(2 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 5.0, "limit_window_seconds": 604800, "reset_at": testNow.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		}
	}))
	defer wham.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = wham.URL + "/usage"
	codexUsage.ResetCreditsURL = wham.URL + "/reset-credits"
	codexUsage.Now = func() time.Time { return testNow }

	pool := gateway.NewPool(codexStore, nil, nil, nil)
	pool.Now = func() time.Time { return testNow }
	pool.SyncSeatHeadroom(t.Context(), codexUsage)
	gwSrv := gateway.NewServer(pool, codexHome, gateway.DefaultAPIKey)
	liveGW := httptest.NewServer(gwSrv)
	defer liveGW.Close()
	if err := codex.EnableCodexPool(codexHome, liveGW.URL); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(liveGW.URL)
	if err != nil {
		t.Fatal(err)
	}

	newApp := func() (*App, *strings.Builder) {
		app, _, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = u.Host
		buf := &strings.Builder{}
		app.Out = buf
		return app, buf
	}

	// 1. 5H-limited team seat strictly beats active weekly-only seat at 100%, and higher headroom wins within the 5H tier.
	app1, out1 := newApp()
	if code := app1.cmdPrepareSession([]string{"--auto", "--work", "coding", "--readonly"}, func() int { return 0 }); code != 0 {
		t.Fatalf("auto coding failed: code=%d out=%s", code, out1.String())
	}
	var resp1 struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal([]byte(out1.String()), &resp1); err != nil {
		t.Fatal(err)
	}
	if resp1.Data.Decision != "primary_codex" || resp1.Data.Alias != "team-high" || resp1.Data.Agent != "codex" || resp1.Data.Model != "gpt-6.3-astra" || resp1.Data.Effort != "high" {
		t.Fatalf("expected team-high codex gpt-6.3-astra high, got %+v", resp1.Data)
	}
	if resp1.Data.Five == nil || *resp1.Data.Five != 88 || resp1.Data.Weekly == nil || *resp1.Data.Weekly != 95 {
		t.Fatalf("unexpected quota windows: five=%v weekly=%v", resp1.Data.Five, resp1.Data.Weekly)
	}
	if !reflect.DeepEqual(resp1.Data.OrcaArgs, []string{"--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"}) {
		t.Fatalf("unexpected orca_args: %+v", resp1.Data.OrcaArgs)
	}

	// 2. prepare-session launch passes --agent codex --model gpt-6.3-astra --effort high.
	var launchedArgs []string
	appLaunch, outLaunch := newApp()
	appLaunch.OrcaExec = func(args []string) (string, string, int, error) {
		launchedArgs = append([]string{}, args...)
		return `{"ok":true}`, "", 0, nil
	}
	if code := appLaunch.Run([]string{
		"--json", "ops", "prepare-session", "launch", "--auto", "--work", "coding", "--session", "coding-launch-1", "--",
		"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Code task", "--json",
	}); code != 0 {
		t.Fatalf("coding launch failed: code=%d out=%s", code, outLaunch.String())
	}
	wantLaunch := []string{"orchestration", "worker-start", "--environment", "local", "--worktree", "current", "--spec", "Code task", "--json", "--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"}
	if !reflect.DeepEqual(launchedArgs, wantLaunch) {
		t.Fatalf("launch argv:\n got: %v\nwant: %v", launchedArgs, wantLaunch)
	}

	// 3. Explicit --agent codex defaults to high and normalizes explicit --effort pins.
	appExp, outExp := newApp()
	if code := appExp.cmdPrepareSession([]string{"--agent", "codex", "--readonly"}, func() int { return 0 }); code != 0 {
		t.Fatalf("explicit codex failed: code=%d out=%s", code, outExp.String())
	}
	var respExp struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal([]byte(outExp.String()), &respExp); err != nil {
		t.Fatal(err)
	}
	if respExp.Data.Effort != "high" || respExp.Data.Alias != "team-high" {
		t.Fatalf("explicit codex expected team-high high, got %+v", respExp.Data)
	}

	appPin, outPin := newApp()
	if code := appPin.cmdPrepareSession([]string{"--agent", "codex", "--effort", "medium", "--readonly"}, func() int { return 0 }); code != 0 {
		t.Fatalf("explicit codex effort pin failed: code=%d out=%s", code, outPin.String())
	}
	var respPin struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal([]byte(outPin.String()), &respPin); err != nil {
		t.Fatal(err)
	}
	if respPin.Data.Effort != "high" || !reflect.DeepEqual(respPin.Data.OrcaArgs, []string{"--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"}) {
		t.Fatalf("explicit codex effort pin not normalized: %+v", respPin.Data)
	}

	// 4. When all 5H seats are depleted (<=1% reserve), cleanly fall back to weekly-only ws-4970df.
	teamLowPct = 0
	teamHighPct = 1
	appFallbackWeekly, outFallbackWeekly := newApp()
	if code := appFallbackWeekly.cmdPrepareSession([]string{"--auto", "--work", "coding", "--readonly"}, func() int { return 0 }); code != 0 {
		t.Fatalf("weekly-only fallback failed: code=%d out=%s", code, outFallbackWeekly.String())
	}
	var respWeekly struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal([]byte(outFallbackWeekly.String()), &respWeekly); err != nil {
		t.Fatal(err)
	}
	if respWeekly.Data.Decision != "primary_codex" || respWeekly.Data.Alias != "ws-4970df" || respWeekly.Data.Five != nil || respWeekly.Data.Weekly == nil || *respWeekly.Data.Weekly != 100 || respWeekly.Data.Effort != "high" {
		t.Fatalf("expected fallback to weekly-only ws-4970df with nil five_hour_pct, got %+v", respWeekly.Data)
	}

	// 5. When weekly-only seat is also depleted, --work coding cleanly falls back to Antigravity Gemini high.
	weeklyPct = 1
	appFallbackGem, outFallbackGem := newApp()
	if code := appFallbackGem.cmdPrepareSession([]string{"--auto", "--work", "coding", "--readonly"}, func() int { return 0 }); code != 0 {
		t.Fatalf("gemini fallback failed: code=%d out=%s", code, outFallbackGem.String())
	}
	var respGem struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal([]byte(outFallbackGem.String()), &respGem); err != nil {
		t.Fatal(err)
	}
	if respGem.Data.Decision != "fallback_gemini" || respGem.Data.Agent != "antigravity" || respGem.Data.Model != "gemini-4-neon" || respGem.Data.Effort != "high" {
		t.Fatalf("expected fallback_gemini gemini-4-neon high, got %+v", respGem.Data)
	}
}

func TestInspectOrcaLaunchArgs(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		wantStrip   []string
		wantErrSubs string
	}{
		{
			name:      "bare orchestration worker-start",
			args:      []string{"orchestration", "worker-start", "--worktree", "current", "--json"},
			wantStrip: []string{"orchestration", "worker-start", "--worktree", "current", "--json"},
		},
		{
			name:      "leading orca token",
			args:      []string{"orca", "orchestration", "worker-start", "--worktree", "current", "--json"},
			wantStrip: []string{"orchestration", "worker-start", "--worktree", "current", "--json"},
		},
		{
			name:      "leading full path orca token with agent launch",
			args:      []string{"/opt/homebrew/bin/orca", "agent", "launch", "--name", "worker", "--effort=high"},
			wantStrip: []string{"agent", "launch", "--name", "worker"},
		},
		{
			name:      "leading orca-ide token with worktree create",
			args:      []string{"orca-ide", "worktree", "create", "--branch", "feat"},
			wantStrip: []string{"worktree", "create", "--branch", "feat"},
		},
		{
			name:        "unsupported subcommand after orca",
			args:        []string{"orca", "bot", "list"},
			wantErrSubs: "prepare-session launch supports Orca",
		},
		{
			name:        "unsupported non-orca command",
			args:        []string{"echo", "hi"},
			wantErrSubs: "prepare-session launch supports Orca",
		},
		{
			name:        "empty args",
			args:        nil,
			wantErrSubs: "expected an Orca launch command",
		},
		{
			name:        "bare executable token only",
			args:        []string{"orca"},
			wantErrSubs: "expected an Orca launch command",
		},
		{
			name:        "duplicate leading orca tokens rejected",
			args:        []string{"orca", "orca", "orchestration", "worker-start"},
			wantErrSubs: "prepare-session launch supports Orca",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, errMsg := inspectOrcaLaunchArgs(tc.args)
			if tc.wantErrSubs != "" {
				if !strings.Contains(errMsg, tc.wantErrSubs) {
					t.Fatalf("inspectOrcaLaunchArgs(%q) err=%q, want substring %q", tc.args, errMsg, tc.wantErrSubs)
				}
				return
			}
			if errMsg != "" {
				t.Fatalf("inspectOrcaLaunchArgs(%q) unexpected err=%q", tc.args, errMsg)
			}
			if !reflect.DeepEqual(got.stripped, tc.wantStrip) {
				t.Fatalf("inspectOrcaLaunchArgs(%q) stripped=%q, want %q", tc.args, got.stripped, tc.wantStrip)
			}
		})
	}
}

func TestPrepareSessionLaunchLeadingOrcaExecutableToken(t *testing.T) {
	env, provider := sessionFixture(t)
	codexStore, codexUsage, gwAddr := setupCodexPoolFixture(t, env, 90, 0)

	newLaunchApp := func(calls *[][]string) (*App, *strings.Builder, *strings.Builder) {
		app, _, _ := env.app("")
		app.JSON = true
		app.UsageFull = provider
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.GatewayListenAddr = gwAddr
		app.OrcaExec = func(args []string) (string, string, int, error) {
			*calls = append(*calls, append([]string{}, args...))
			return `{"ok":true}`, "", 0, nil
		}
		out, stderr := &strings.Builder{}, &strings.Builder{}
		app.Out, app.Err = out, stderr
		return app, out, stderr
	}

	routedFlags := []string{"--agent", "codex", "--model", "gpt-6.3-astra", "--effort", "high"}

	for _, tc := range []struct {
		name     string
		tail     []string
		wantArgs []string
	}{
		{
			name:     "bare orchestration worker-start",
			tail:     []string{"orchestration", "worker-start", "--worktree", "current", "--spec", "Fix bug"},
			wantArgs: append([]string{"orchestration", "worker-start", "--worktree", "current", "--spec", "Fix bug"}, routedFlags...),
		},
		{
			name:     "leading orca token",
			tail:     []string{"orca", "orchestration", "worker-start", "--worktree", "current", "--spec", "Fix bug"},
			wantArgs: append([]string{"orchestration", "worker-start", "--worktree", "current", "--spec", "Fix bug"}, routedFlags...),
		},
		{
			name:     "leading absolute orca path with agent launch",
			tail:     []string{"/opt/homebrew/bin/orca", "agent", "launch", "--worktree", "current"},
			wantArgs: append([]string{"agent", "launch", "--worktree", "current"}, routedFlags...),
		},
		{
			name:     "leading orca-ide token with worktree create",
			tail:     []string{"orca-ide", "worktree", "create", "--branch", "demo"},
			wantArgs: append([]string{"worktree", "create", "--branch", "demo"}, routedFlags...),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			app, out, stderr := newLaunchApp(&calls)
			argv := append([]string{"ops", "prepare-session", "launch", "--auto", "--work", "coding", "--"}, tc.tail...)
			if code := app.Run(argv); code != 0 {
				t.Fatalf("Run(%q) exit=%d out=%s stderr=%s", argv, code, out.String(), stderr.String())
			}
			if len(calls) != 1 || !reflect.DeepEqual(calls[0], tc.wantArgs) {
				t.Fatalf("OrcaExec calls=%q, want single call %q", calls, tc.wantArgs)
			}
		})
	}

	for _, tc := range []struct {
		name string
		tail []string
	}{
		{name: "unsupported orca subcommand", tail: []string{"orca", "bot", "list"}},
		{name: "unsupported shell command", tail: []string{"echo", "hi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			app, out, stderr := newLaunchApp(&calls)
			argv := append([]string{"ops", "prepare-session", "launch", "--auto", "--work", "coding", "--"}, tc.tail...)
			code := app.Run(argv)
			if code == 0 {
				t.Fatalf("Run(%q) unexpectedly succeeded: out=%s stderr=%s", argv, out.String(), stderr.String())
			}
			if len(calls) != 0 {
				t.Fatalf("Run(%q) unexpectedly invoked OrcaExec: %q", argv, calls)
			}
			if !strings.Contains(out.String(), "prepare-session launch supports Orca") {
				t.Fatalf("Run(%q) missing expected error message, out=%s stderr=%s", argv, out.String(), stderr.String())
			}
		})
	}
}

func TestPrepareSessionAutoSpilloverOnLowHeadroomLoadAndRelay(t *testing.T) {
	t.Run("low_headroom_below_20_spills_to_gemini_neon", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for id, full := range provider.byID {
			full.Groups = sessionGroups(85, 95)
			provider.byID[id] = full
		}
		store, usage, addr := setupCodexPoolFixture(t, env, 15, 0)
		app, out, stderr := env.app("")
		app.UsageFull = provider
		app.CodexStore, app.CodexUsage, app.GatewayListenAddr = store, usage, addr

		var resp struct{ Data sessionDecision }
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
			t.Fatalf("low headroom spillover exit=%d out=%s stderr=%s", code, out, stderr)
		}
		d := resp.Data
		if d.Decision != "fallback_gemini" || d.Agent != "antigravity" || d.Model != "gemini-4-neon" || d.Effort != "high" {
			t.Fatalf("expected fallback_gemini to Gemini Neon, got %+v", d)
		}
		if len(d.Fallback) < 2 || d.Fallback[0].Pool != "codex_oauth" || d.Fallback[0].Reason != "low_headroom" {
			t.Fatalf("expected codex_oauth low_headroom trace, got %+v", d.Fallback)
		}
	})

	t.Run("low_headroom_codex_still_used_when_gemini_exhausted", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for id, full := range provider.byID {
			full.Groups = sessionGroups(0, 0)
			provider.byID[id] = full
		}
		store, usage, addr := setupCodexPoolFixture(t, env, 15, 0)
		app, out, stderr := env.app("")
		app.UsageFull = provider
		app.CodexStore, app.CodexUsage, app.GatewayListenAddr = store, usage, addr

		var resp struct{ Data sessionDecision }
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
			t.Fatalf("last-resort codex exit=%d out=%s stderr=%s", code, out, stderr)
		}
		if resp.Data.Decision != "fallback_codex" || resp.Data.Agent != "codex" {
			t.Fatalf("expected last-resort fallback_codex when Gemini is exhausted, got %+v", resp.Data)
		}
	})

	t.Run("exhausted_oauth_with_relay_prefers_healthy_gemini_in_auto", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for id, full := range provider.byID {
			full.Groups = sessionGroups(85, 95)
			provider.byID[id] = full
		}
		store, usage, addr := setupCodexPoolFixture(t, env, 0, 0)
		relayKey := "relay-auto-key"
		if _, _, err := store.UpsertRelay(codex.RelayConfig{
			Alias:   "openhands",
			BaseURL: "https://llm-proxy.app.all-hands.dev/v1",
			APIKey:  &relayKey,
			Models:  []string{"gpt-6.3-astra"},
		}, testNow); err != nil {
			t.Fatal(err)
		}

		app, out, stderr := env.app("")
		app.UsageFull = provider
		app.CodexStore, app.CodexUsage, app.GatewayListenAddr = store, usage, addr
		var resp struct{ Data sessionDecision }
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
			t.Fatalf("auto relay spillover exit=%d out=%s stderr=%s", code, out, stderr)
		}
		if resp.Data.Decision != "fallback_gemini" || resp.Data.Agent != "antigravity" || resp.Data.Model != "gemini-4-neon" {
			t.Fatalf("expected --auto to prefer healthy Gemini Neon over relay, got %+v", resp.Data)
		}

		// When Gemini is also exhausted, --auto falls back to the relay as last resort.
		for id, full := range provider.byID {
			full.Groups = sessionGroups(0, 0)
			provider.byID[id] = full
		}
		app2, out2, stderr2 := env.app("")
		app2.UsageFull = provider
		app2.CodexStore, app2.CodexUsage, app2.GatewayListenAddr = store, usage, addr
		var resp2 struct{ Data sessionDecision }
		if code := app2.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || json.Unmarshal(out2.Bytes(), &resp2) != nil {
			t.Fatalf("auto last-resort relay exit=%d out=%s stderr=%s", code, out2, stderr2)
		}
		if resp2.Data.Decision != "fallback_relay" || resp2.Data.Alias != "openhands" {
			t.Fatalf("expected last-resort fallback_relay when Gemini is also exhausted, got %+v", resp2.Data)
		}
	})

	t.Run("saturated_codex_load_spills_to_gemini_neon", func(t *testing.T) {
		env, provider := sessionFixture(t)
		for id, full := range provider.byID {
			full.Groups = sessionGroups(85, 95)
			provider.byID[id] = full
		}
		codexHome := filepath.Join(env.dir, "codex-home-sat")
		t.Setenv("CODEX_HOME", codexHome)
		store := codex.NewStore(filepath.Join(env.dir, "codex-switcher-sat"), codexHome)
		ws := "ws-codex-sat"
		idTok := makeCodexIDToken(t, "sat@example.com", "sub-sat", ws, "pro")
		if _, _, err := store.UpsertTokens(codex.TokenData{
			IDToken: idTok, AccessToken: "tok-sat", RefreshToken: "ref-sat", AccountID: &ws,
		}, "codex_sat", true, testNow); err != nil {
			t.Fatal(err)
		}
		wham := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":20,"reset_at":1792588800},"secondary_window":{"used_percent":20,"reset_at":1793107200}}}`))
		}))
		t.Cleanup(wham.Close)
		usage := codex.NewUsageClient()
		usage.UsageURL = wham.URL + "/usage"
		usage.Now = func() time.Time { return testNow }

		// Stub gateway reporting 1 ready Codex seat (capacity 2) with 2 active slots in use.
		liveGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.Header().Set("X-Quotaswitch-Native-Codex", "1")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/health" {
				_, _ = w.Write([]byte(`{"ok":true,"native_codex":true,"service":"quotaswitch-gateway"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(gateway.RoutingSummary{
				CodexOAuthStatus:  codex.OAuthPoolStatusFull,
				OAuthCandidates:   1,
				OAuthActiveLoad:   2,
				OAuthSlotCapacity: 2,
			})
		}))
		t.Cleanup(liveGW.Close)
		if err := codex.EnableCodexPool(codexHome, liveGW.URL); err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(liveGW.URL)

		app, out, stderr := env.app("")
		app.UsageFull = provider
		app.CodexStore, app.CodexUsage, app.GatewayListenAddr = store, usage, u.Host
		var resp struct{ Data sessionDecision }
		if code := app.Run([]string{"ops", "prepare-session", "--auto", "--work", "coding", "--readonly", "--json"}); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
			t.Fatalf("saturated spillover exit=%d out=%s stderr=%s", code, out, stderr)
		}
		if resp.Data.Decision != "fallback_gemini" || resp.Data.Agent != "antigravity" || resp.Data.Model != "gemini-4-neon" {
			t.Fatalf("expected saturated Codex to spill to Gemini Neon, got %+v", resp.Data)
		}
		if len(resp.Data.Fallback) < 2 || resp.Data.Fallback[0].Reason != "codex_saturated" {
			t.Fatalf("expected codex_saturated trace, got %+v", resp.Data.Fallback)
		}
	})
}
