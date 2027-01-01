// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestCodexAllRejectsQueryBeforeStoreAccess(t *testing.T) {
	app, _, stderr := newTestEnv(t, false).app("")
	code := app.Run([]string{"account", "usage", "--provider", "codex", "--all", "work"})
	if code != 2 || !strings.Contains(stderr.String(), "--all does not take a query") {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
}

type staticFullUsageProvider struct {
	full usage.Full
}

func (s staticFullUsageProvider) FetchFull(_ context.Context, _ string, _ *agy.TokenFile) (usage.Full, error) {
	return s.full, nil
}

func makeCodexIDToken(t *testing.T, email, sub, ws, plan string) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"email": email,
		"sub":   sub,
		"exp":   testNow.Add(2 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": ws,
			"chatgpt_plan_type":  plan,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestCodexRotateAndMultiProviderRotate(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	ws1 := "ws-1"
	ws2 := "ws-2"
	_, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "c1@example.com", "sub-1", ws1, "team"),
		AccessToken:  "tok-exhausted",
		RefreshToken: "ref-1",
		AccountID:    &ws1,
	}, "CodexOne", true, testNow)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "c2@example.com", "sub-2", ws2, "team"),
		AccessToken:  "tok-healthy",
		RefreshToken: "ref-2",
		AccountID:    &ws2,
	}, "CodexTwo", false, testNow)
	if err != nil {
		t.Fatal(err)
	}

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used := 15.0
		if r.Header.Get("Authorization") == "Bearer tok-exhausted" {
			used = 100.0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         used,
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

	resumedCalled := false
	nopOps := &codex.ProcessOps{
		Inspect: func() codex.ProcessSummary {
			return codex.ProcessSummary{DesktopPIDs: []int{4242}, DesktopBundles: []string{"/Applications/Codex.app"}}
		},
		QuitDesktop:       func([]string, []int) error { return nil },
		StopCLI:           func([]int) error { return nil },
		RestartAppServers: func([]int) int { return 0 },
		ReopenDesktop:     func([]string) error { return nil },
		CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget {
			return []codex.RecoveryTarget{{SessionID: "thr-99", Path: "/tmp/x.jsonl", Size: 128}}
		},
		ResumeRecovery: func(_ string, targets []codex.RecoveryTarget) []string {
			resumedCalled = true
			return []string{targets[0].SessionID}
		},
	}

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	// Seed Antigravity store so `--provider=all` exercises both providers cleanly.
	appAdd, _, _ := env.app("")
	if code := appAdd.Run([]string{"account", "add", "--alias", "agy-one"}); code != 0 {
		t.Fatalf("agy add failed: %d", code)
	}

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	app.CodexOps = nopOps
	app.UsageFull = staticFullUsageProvider{
		full: usage.Full{
			Snapshot: usage.Snapshot{
				Plan:      "Pro",
				FiveHour:  &usage.Window{RemainingPercent: 80, Group: "Claude and GPT models"},
				UpdatedAt: testNow,
			},
			Groups: makePriorityGroups(80, 100, 100),
		},
	}

	args := []string{"ops", "rotate", "--provider=all", "--relaunch"}
	if err := codex.EnableCodexPool(codexStore.CodexHome, gateway.DefaultGatewayURL); err != nil {
		t.Fatal(err)
	}
	if code := app.Run(args); code != 0 || !resumedCalled || !strings.Contains(out.String(), "rotated login to CodexTwo") {
		t.Fatalf("pooled rotation: code=%d resumed=%v stderr=%s stdout=%s", code, resumedCalled, errOut, out)
	}
	resumedCalled = false
	if err := codex.DisableCodexPool(codexStore.CodexHome); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := app.Run(args); code != 0 {
		t.Fatalf("rotate --provider=all failed: code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	if !strings.Contains(out.String(), "Active Codex account") || !strings.Contains(out.String(), "no switch needed") {
		t.Fatalf("expected healthy active Codex output, got %q", out.String())
	}

	loaded, err := codexStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || !strings.Contains(out.String(), "c2@example.com") {
		t.Fatalf("unexpected post-rotate state: active=%v out=%s", loaded.ActiveAccountID, out.String())
	}

	// Verify `quotaswitch account list --provider=all` lists both sections.
	appList, listOut, listErr := env.app("")
	appList.CodexStore = codexStore
	appList.CodexUsage = codexUsage
	appList.CodexOps = nopOps
	if code := appList.Run([]string{"account", "list", "--provider=all", "--no-usage"}); code != 0 {
		t.Fatalf("list --provider=all failed: %d (%s)", code, listErr.String())
	}
	if !strings.Contains(listOut.String(), "Antigravity (agy)") || !strings.Contains(listOut.String(), "OpenAI Codex (codex)") {
		t.Fatalf("expected both provider headers in list --provider=all: %s", listOut.String())
	}
}

func TestCodexSplitBrainSyncAndResume(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	ws := "ws-healthy"
	_, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "healthy@example.com", "sub-1", ws, "team"),
		AccessToken:  "tok-healthy",
		RefreshToken: "ref-healthy",
		AccountID:    &ws,
	}, "Glf22", true, testNow)
	if err != nil {
		t.Fatal(err)
	}

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         0.0,
					"limit_window_seconds": 18000,
					"reset_at":             testNow.Add(time.Hour).Unix(),
				},
				"secondary_window": map[string]any{
					"used_percent":         0.0,
					"limit_window_seconds": 604800,
					"reset_at":             testNow.Add(24 * time.Hour).Unix(),
				},
			},
		})
	}))
	defer whamSrv.Close()

	quitCalled := false
	reopenCalled := false
	resumedCalled := false
	ops := &codex.ProcessOps{
		Inspect: func() codex.ProcessSummary {
			return codex.ProcessSummary{
				DesktopPIDs:       []int{1484},
				DesktopHelperPIDs: []int{2033},
				DesktopBundles:    []string{"/Applications/ChatGPT.app"},
			}
		},
		QuitDesktop: func(_ []string, pids []int) error {
			quitCalled = len(pids) == 2
			return nil
		},
		StopCLI:           func([]int) error { return nil },
		RestartAppServers: func([]int) int { return 0 },
		ReopenDesktop: func(bundles []string) error {
			reopenCalled = len(bundles) == 1 && bundles[0] == "/Applications/ChatGPT.app"
			return nil
		},
		CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget {
			return []codex.RecoveryTarget{{SessionID: "thr-split", Path: "/tmp/split.jsonl", Size: 512, QuotaStopped: true}}
		},
		ResumeRecovery: func(_ string, targets []codex.RecoveryTarget) []string {
			resumedCalled = len(targets) == 1 && targets[0].SessionID == "thr-split"
			return []string{"thr-split"}
		},
	}

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	app.CodexOps = ops

	if code := app.Run([]string{"ops", "rotate", "--provider", "codex", "--relaunch"}); code != 0 {
		t.Fatalf("codex rotate --relaunch failed: code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	if !quitCalled || !reopenCalled || !resumedCalled {
		t.Fatalf("expected desktop quit+reopen+resume on split-brain, got quit=%v reopen=%v resume=%v", quitCalled, reopenCalled, resumedCalled)
	}
	if !strings.Contains(out.String(), "Synced running Codex session to active account Glf22") {
		t.Fatalf("unexpected output: %q", out.String())
	}
}

func makeCodexIDTokenAt(t *testing.T, email, sub, ws, plan string, exp time.Time) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"email": email,
		"sub":   sub,
		"exp":   exp.Unix(),
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": ws,
			"chatgpt_plan_type":  plan,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestCodexRotateSkipsInvalidRefreshAndPreservesSingleUseToken(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	wsActive := "ws-active"
	wsStale := "ws-stale"
	wsGood := "ws-good"

	// Candidate B: expired access_token + revoked refresh_token, even though /usage would return 100%.
	_, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDTokenAt(t, "stale@example.com", "sub-stale", wsStale, "team", testNow.Add(-time.Hour)),
		AccessToken:  makeCodexIDTokenAt(t, "stale@example.com", "sub-stale", wsStale, "team", testNow.Add(-time.Hour)),
		RefreshToken: "ref-revoked",
		AccountID:    &wsStale,
	}, "stale-acct", false, testNow)
	if err != nil {
		t.Fatal(err)
	}

	// Candidate C: expired access_token + single-use refresh_token ("ref-once-1" -> "ref-once-2").
	goodAcct, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDTokenAt(t, "good@example.com", "sub-good", wsGood, "team", testNow.Add(-time.Hour)),
		AccessToken:  makeCodexIDTokenAt(t, "good@example.com", "sub-good", wsGood, "team", testNow.Add(-time.Hour)),
		RefreshToken: "ref-once-1",
		AccountID:    &wsGood,
	}, "good-acct", false, testNow)
	if err != nil {
		t.Fatal(err)
	}

	// Active account: exhausted (0%).
	_, _, err = codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "active@example.com", "sub-active", wsActive, "team"),
		AccessToken:  "tok-active",
		RefreshToken: "ref-active",
		AccountID:    &wsActive,
	}, "active-acct", true, testNow)
	if err != nil {
		t.Fatal(err)
	}

	usedSingleUse := false
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		refreshTok := r.FormValue("refresh_token")
		if refreshTok == "ref-once-1" && !usedSingleUse {
			usedSingleUse = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id_token":      makeCodexIDTokenAt(t, "good@example.com", "sub-good", wsGood, "team", testNow.Add(2*time.Hour)),
				"access_token":  makeCodexIDTokenAt(t, "good@example.com", "sub-good", wsGood, "team", testNow.Add(48*time.Hour)),
				"refresh_token": "ref-once-2",
			})
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer oauthSrv.Close()

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usedPct := 10.0
		if r.Header.Get("ChatGPT-Account-Id") == wsActive {
			usedPct = 100.0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         usedPct,
					"limit_window_seconds": 18000,
					"reset_at":             testNow.Add(time.Hour).Unix(),
				},
				"secondary_window": map[string]any{
					"used_percent":         10.0,
					"limit_window_seconds": 604800,
					"reset_at":             testNow.Add(24 * time.Hour).Unix(),
				},
			},
		})
	}))
	defer whamSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.OAuth.Issuer = oauthSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	app.CodexOps = &codex.ProcessOps{
		Inspect:           func() codex.ProcessSummary { return codex.ProcessSummary{} },
		QuitDesktop:       func([]string, []int) error { return nil },
		StopCLI:           func([]int) error { return nil },
		RestartAppServers: func([]int) int { return 0 },
		ReopenDesktop:     func([]string) error { return nil },
		CaptureRecovery:   func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
		ResumeRecovery:    func(string, []codex.RecoveryTarget) []string { return nil },
	}

	if code := app.Run([]string{"ops", "rotate", "--provider", "codex", "--relaunch"}); code != 0 {
		t.Fatalf("codex rotate failed: code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}

	loaded, err := codexStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != goodAcct.ID {
		t.Fatalf("expected active account %s, got %v", goodAcct.ID, loaded.ActiveAccountID)
	}
	for _, a := range loaded.Accounts {
		if a.ID == goodAcct.ID && a.AuthData.RefreshToken != "ref-once-2" {
			t.Fatalf("expected rotated single-use refresh token ref-once-2 preserved, got %q", a.AuthData.RefreshToken)
		}
	}
}

func TestCodexListShowsManualResetCredits(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	ws := "ws-resets"
	_, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "resets@example.com", "sub-r", ws, "team"),
		AccessToken:  "tok-resets",
		RefreshToken: "ref-resets",
		AccountID:    &ws,
	}, "ResetSeat", true, testNow)
	if err != nil {
		t.Fatal(err)
	}

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         20.0,
					"limit_window_seconds": 18000,
					"reset_at":             testNow.Add(time.Hour).Unix(),
				},
				"secondary_window": map[string]any{
					"used_percent":         50.0,
					"limit_window_seconds": 604800,
					"reset_at":             testNow.Add(24 * time.Hour).Unix(),
				},
			},
		})
	}))
	defer whamSrv.Close()

	resetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available_count": 3,
			"credits": []map[string]any{
				{
					"id":         "RateLimitResetCredit_a",
					"status":     "available",
					"expires_at": "2026-11-30T20:06:00Z",
					"title":      "Full reset (Weekly + 5 hr)",
				},
			},
		})
	}))
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	if code := app.Run([]string{"account", "list", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex list failed: code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "RESETS") || !strings.Contains(out.String(), "3 (11-30)") {
		t.Fatalf("expected RESETS column with '3 (11-30)', got:\n%s", out.String())
	}

	appJSON, jsonOut, jsonErr := env.app("")
	appJSON.CodexStore = codexStore
	appJSON.CodexUsage = codexUsage
	if code := appJSON.Run([]string{"--json", "account", "list", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex list --json failed: code=%d stderr=%s", code, jsonErr.String())
	}
	if !strings.Contains(jsonOut.String(), `"available_count": 3`) {
		t.Fatalf("expected available_count in JSON output, got:\n%s", jsonOut.String())
	}
}

func TestCodexRotateRedeemsActiveResetCreditBeforeRotating(t *testing.T) {
	t.Run("native", func(t *testing.T) { testCodexActiveWeeklyReset(t, false) })
	t.Run("pending quota update", func(t *testing.T) { testCodexActiveWeeklyReset(t, true) })
}

func testCodexActiveWeeklyReset(t *testing.T, stale bool) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	ws1 := "ws-active-reset"
	ws2 := "ws-backup"
	acct1, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "active@example.com", "sub-1", ws1, "team"),
		AccessToken:  "tok-1",
		RefreshToken: "ref-1",
		AccountID:    &ws1,
	}, "ActiveSeat", true, testNow)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "backup@example.com", "sub-2", ws2, "team"),
		AccessToken:  "tok-2",
		RefreshToken: "ref-2",
		AccountID:    &ws2,
	}, "BackupSeat", false, testNow)
	if err != nil {
		t.Fatal(err)
	}

	redeemed := false
	var redeemedCreditID string
	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used := 10.0
		if r.Header.Get("ChatGPT-Account-Id") == ws1 && (!redeemed || stale) {
			used = 99.0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"credits":   map[string]any{"has_credits": true, "balance": "12.00"},
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         10.0,
					"limit_window_seconds": 18000,
					"reset_at":             testNow.Add(time.Hour).Unix(),
				},
				"secondary_window": map[string]any{
					"used_percent":         used,
					"limit_window_seconds": 604800,
					"reset_at":             testNow.Add(24 * time.Hour).Unix(),
				},
			},
		})
	}))
	defer whamSrv.Close()

	resetMux := http.NewServeMux()
	resetMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/consume" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			redeemedCreditID, _ = body["credit_id"].(string)
			redeemed = true
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "credit": map[string]any{"id": redeemedCreditID}})
			return
		}
		if r.Header.Get("ChatGPT-Account-Id") == ws1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": 2,
				"credits": []map[string]any{
					{"id": "credit-dec02", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(5 * 24 * time.Hour).UTC().Format(time.RFC3339)},
					{"id": "credit-nov30", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(3 * 24 * time.Hour).UTC().Format(time.RFC3339)},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"available_count": 0, "credits": []any{}})
	})
	resetSrv := httptest.NewServer(resetMux)
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	resumed := false
	app.CodexOps = &codex.ProcessOps{
		Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{DesktopPIDs: []int{42}} },
		CaptureRecovery: func(string, []int, time.Time) []codex.RecoveryTarget {
			return []codex.RecoveryTarget{{SessionID: "test-stopped", QuotaStopped: true}}
		},
		ResumeRecovery: func(string, []codex.RecoveryTarget) []string {
			resumed = true
			return []string{"test-stopped"}
		},
	}
	wantMessage := "Redeemed reset credit on active Codex account ActiveSeat"
	args := []string{"ops", "rotate", "--provider", "codex", "--relaunch"}
	if code := app.Run(args); code != 0 {
		t.Fatalf("codex rotate failed: code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	if !redeemed || redeemedCreditID != "credit-nov30" {
		t.Fatalf("expected soonest-expiring credit-nov30 to be redeemed, got redeemed=%v id=%q", redeemed, redeemedCreditID)
	}
	if !strings.Contains(out.String(), wantMessage) {
		t.Fatalf("unexpected output: %q", out.String())
	}
	if stale {
		if code := app.Run(args); code != 0 {
			t.Fatalf("pending weekly quota update: code=%d stderr=%s", code, errOut)
		}
	}
	if wantResume := !stale; resumed != wantResume {
		t.Fatalf("resumed=%v, want %v", resumed, wantResume)
	}
	loaded, err := codexStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != acct1.ID {
		t.Fatalf("expected active account to stay on %s after in-place reset, got %v", acct1.ID, loaded.ActiveAccountID)
	}
}

func TestPooledWatcherMaintainsEverySubscription(t *testing.T) {
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
	ids := make(map[string]string)
	for _, ws := range []string{"signed-in", "expired", "shared-login", "second", "five-hour-only"} {
		expires, refresh := testNow.Add(time.Hour), "private-refresh-"+ws
		if ws == "signed-in" || ws == "shared-login" {
			expires, refresh = testNow.Add(-time.Hour), "private-live-refresh"
		}
		acct, _, err := store.UpsertTokens(codex.TokenData{
			IDToken:     makeCodexIDTokenAt(t, "user@example.com", ws, ws, "team", expires),
			AccessToken: "private-access-" + ws, RefreshToken: refresh, AccountID: &ws,
		}, ws, ws == "signed-in", testNow)
		if err != nil {
			t.Fatal(err)
		}
		ids[ws] = acct.ID
	}
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	key := "private-api-key"
	data.Accounts = append(data.Accounts, codex.StoredAccount{ID: "api", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Key: &key}})
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	if err := codex.EnableCodexPool(store.CodexHome, gateway.DefaultGatewayURL); err != nil {
		t.Fatal(err)
	}
	liveBefore, err := os.ReadFile(store.LiveAuthPath())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen, redemptions := map[string]bool{}, map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		ws := r.Header.Get("ChatGPT-Account-Id")
		switch r.URL.Path {
		case "/usage":
			seen[ws] = true
			if ws == "expired" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			five, week := 10, 20
			if (ws == "signed-in" || ws == "second") && redemptions[ws] == 0 {
				week = 99
			}
			if ws == "five-hour-only" {
				five = 100
			}
			_, _ = fmt.Fprintf(w, `{"rate_limit":{"primary_window":{"used_percent":%d,"limit_window_seconds":18000},"secondary_window":{"used_percent":%d,"limit_window_seconds":604800}}}`, five, week)
		case "/oauth/token":
			if r.FormValue("refresh_token") != "private-refresh-expired" {
				t.Error("attempted to refresh a protected token")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"private-token-details"}`)
		case "/resets":
			if ws != "signed-in" && ws != "second" {
				t.Errorf("looked up banked resets for %s", ws)
			}
			_, _ = io.WriteString(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
		case "/resets/consume":
			redemptions[ws]++
			_, _ = io.WriteString(w, `{"code":"reset","windows_reset":2}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	app, out, stderr := env.app("")
	app.CodexStore = store
	app.CodexUsage = codex.NewUsageClient()
	app.CodexUsage.OAuth = codex.OAuthConfig{Issuer: server.URL, ClientID: "test"}
	app.CodexUsage.UsageURL, app.CodexUsage.ResetCreditsURL = server.URL+"/usage", server.URL+"/resets"
	app.CodexUsage.Now = func() time.Time { return testNow }
	app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{DesktopPIDs: []int{42}} }}
	if code := app.Run([]string{"ops", "rotate", "--provider", "codex", "--relaunch", "--json"}); code != 0 {
		t.Fatalf("partial check exited %d: %s", code, stderr)
	}
	var report struct {
		Checked     int
		Rotated     bool
		Redemptions []map[string]string
		Errors      []map[string]string
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, out).Data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Rotated || report.Checked != len(ids) || len(seen) != len(ids) || len(redemptions) != 2 ||
		redemptions["signed-in"] != 1 || redemptions["second"] != 1 || len(report.Redemptions) != 2 ||
		report.Redemptions[0]["account_id"] != ids["signed-in"] || report.Redemptions[1]["account_id"] != ids["second"] ||
		len(report.Errors) != 1 || report.Errors[0]["account_id"] != ids["expired"] {
		t.Fatalf("unexpected pooled report: %+v checks=%v redemptions=%v", report, seen, redemptions)
	}
	liveAfter, err := os.ReadFile(store.LiveAuthPath())
	if err != nil || string(liveAfter) != string(liveBefore) {
		t.Fatalf("live login changed: %v", err)
	}
	if strings.Contains(out.String()+stderr.String(), "private-") {
		t.Fatal("credential details appeared in status output")
	}
	clear(seen)
	app.Now = func() time.Time { return testNow.Add(time.Minute) }
	app.rotateCodexOnce(false, false, false, true)
	if len(seen) != 2 || !seen["signed-in"] || !seen["shared-login"] {
		t.Fatalf("between sweeps checked %v", seen)
	}
	clear(seen)
	app.Now = func() time.Time { return testNow.Add(pooledCodexSweepInterval) }
	app.rotateCodexOnce(false, false, false, true)
	if !seen["second"] || !seen["five-hour-only"] {
		t.Fatalf("full sweep missed idle seats: %v", seen)
	}
}

func TestCodexRotatePrioritizesSoonestExpiringResetSeats(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	wsActive := "ws-empty"
	wsDec02 := "ws-dec02"
	wsNov30High := "ws-nov30-high"
	wsNov30Low := "ws-nov30-low"
	for _, item := range []struct {
		email, alias, ws string
		active           bool
	}{
		{"a@example.com", "EmptySeat", wsActive, true},
		{"b@example.com", "Dec02Seat", wsDec02, false},
		{"c@example.com", "Nov30High", wsNov30High, false},
		{"d@example.com", "Nov30Low", wsNov30Low, false},
	} {
		ws := item.ws
		if _, _, err := codexStore.UpsertTokens(codex.TokenData{
			IDToken:      makeCodexIDToken(t, item.email, ws, ws, "team"),
			AccessToken:  "tok-" + ws,
			RefreshToken: "ref-" + ws,
			AccountID:    &ws,
		}, item.alias, item.active, testNow); err != nil {
			t.Fatal(err)
		}
	}

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used := 10.0
		switch r.Header.Get("ChatGPT-Account-Id") {
		case wsActive:
			used = 100.0
		case wsDec02:
			used = 5.0 // 95% left, expires later
		case wsNov30High:
			used = 22.0 // 78% left, expires Nov 30
		case wsNov30Low:
			used = 33.0 // 67% left, expires Nov 30 -> should drain first!
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window":   map[string]any{"used_percent": 0.0, "limit_window_seconds": 18000, "reset_at": testNow.Add(time.Hour).Unix()},
				"secondary_window": map[string]any{"used_percent": used, "limit_window_seconds": 604800, "reset_at": testNow.Add(24 * time.Hour).Unix()},
			},
		})
	}))
	defer whamSrv.Close()

	resetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("ChatGPT-Account-Id") {
		case wsDec02:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": 2,
				"credits":         []map[string]any{{"id": "c-dec", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(5 * 24 * time.Hour).UTC().Format(time.RFC3339)}},
			})
		case wsNov30High, wsNov30Low:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"available_count": 5,
				"credits":         []map[string]any{{"id": "c-nov", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(3 * 24 * time.Hour).UTC().Format(time.RFC3339)}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"available_count": 0, "credits": []any{}})
		}
	}))
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	app.CodexOps = &codex.ProcessOps{
		Inspect:           func() codex.ProcessSummary { return codex.ProcessSummary{} },
		CaptureRecovery:   func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
		ResumeRecovery:    func(string, []codex.RecoveryTarget) []string { return nil },
		RestartAppServers: func([]int) int { return 0 },
	}
	if code := app.Run([]string{"ops", "rotate", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex rotate failed: code=%d stderr=%s stdout=%s", code, errOut.String(), out.String())
	}
	if !strings.Contains(out.String(), "Rotated Codex to Nov30Low") {
		t.Fatalf("expected Nov30Low (soonest-expiring reset, closest to 0%%) to be chosen, got: %q", out.String())
	}
}

func TestCodexRotateRedeemsBankedResetBeforeUsingBackupBalance(t *testing.T) {
	t.Run("refreshed", func(t *testing.T) { testCodexBackupReset(t, false) })
	t.Run("pending quota update", func(t *testing.T) { testCodexBackupReset(t, true) })
}

func testCodexBackupReset(t *testing.T, stale bool) {
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
	for _, ws := range []string{"empty", "backup"} {
		_, _, err := store.UpsertTokens(codex.TokenData{
			IDToken: makeCodexIDToken(t, ws+"@example.com", ws, ws, "team"), AccessToken: "access-" + ws, RefreshToken: "refresh-" + ws, AccountID: &ws,
		}, ws, ws == "empty", testNow)
		if err != nil {
			t.Fatal(err)
		}
	}
	redeemed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backup := r.Header.Get("ChatGPT-Account-Id") == "backup"
		switch r.URL.Path {
		case "/usage":
			used, balance := 100, 0
			if backup {
				used, balance = 99, 12
				if redeemed && !stale {
					used = 0
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"credits":    map[string]any{"has_credits": balance > 0, "balance": balance},
				"rate_limit": map[string]any{"secondary_window": map[string]any{"used_percent": used, "limit_window_seconds": 604800}},
			})
		case "/resets":
			if backup && !redeemed {
				_, _ = io.WriteString(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
			} else {
				_, _ = io.WriteString(w, `{"available_count":0}`)
			}
		case "/resets/consume":
			if !backup {
				t.Error("consumed a reset on the empty seat")
			}
			redeemed = true
			_, _ = io.WriteString(w, `{"code":"reset","windows_reset":2}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	app, out, stderr := env.app("")
	app.CodexStore = store
	app.CodexUsage = codex.NewUsageClient()
	app.CodexUsage.UsageURL = server.URL + "/usage"
	app.CodexUsage.ResetCreditsURL = server.URL + "/resets"
	app.CodexUsage.Now = func() time.Time { return testNow }
	app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
	code := app.Run([]string{"ops", "rotate", "--provider", "codex", "--no-auto-continue"})
	if stale {
		if code == 0 || !redeemed || !strings.Contains(stderr.String(), "no other Codex account") {
			t.Fatalf("pending backup reset: exit=%d redeemed=%v stderr=%s stdout=%s", code, redeemed, stderr, out)
		}
	} else if code != 0 || !redeemed || !strings.Contains(out.String(), "rotated Codex to backup") {
		t.Fatalf("backup reset: exit=%d redeemed=%v stderr=%s stdout=%s", code, redeemed, stderr, out)
	}
}

func TestCodexResetCommandDryRunAndRedeem(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
	ws := "ws-manual-reset"
	if _, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "manual@example.com", "sub-m", ws, "team"),
		AccessToken:  "tok-manual",
		RefreshToken: "ref-manual",
		AccountID:    &ws,
	}, "ManualSeat", true, testNow); err != nil {
		t.Fatal(err)
	}

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{"used_percent": 100.0, "limit_window_seconds": 18000, "reset_at": testNow.Add(time.Hour).Unix()},
			},
		})
	}))
	defer whamSrv.Close()

	consumed := false
	resetMux := http.NewServeMux()
	resetMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/consume" {
			consumed = true
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "credit": map[string]any{"id": "credit-1"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available_count": 1,
			"credits":         []map[string]any{{"id": "credit-1", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(2 * 24 * time.Hour).UTC().Format(time.RFC3339)}},
		})
	})
	resetSrv := httptest.NewServer(resetMux)
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	appDry, dryOut, dryErr := env.app("")
	appDry.CodexStore = codexStore
	appDry.CodexUsage = codexUsage
	appDry.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
	if code := appDry.Run([]string{"codex", "reset", "--dry-run"}); code != 0 {
		t.Fatalf("dry-run failed: code=%d stderr=%s", code, dryErr.String())
	}
	if consumed || !strings.Contains(dryOut.String(), "Would redeem reset credit credit-1") {
		t.Fatalf("unexpected dry-run result: consumed=%v out=%q", consumed, dryOut.String())
	}

	appRun, runOut, runErr := env.app("")
	appRun.CodexStore = codexStore
	appRun.CodexUsage = codexUsage
	appRun.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
	if code := appRun.Run([]string{"codex", "reset"}); code != 0 {
		t.Fatalf("codex reset failed: code=%d stderr=%s", code, runErr.String())
	}
	if !consumed || !strings.Contains(runOut.String(), "Redeemed reset credit credit-1") {
		t.Fatalf("unexpected reset result: consumed=%v out=%q", consumed, runOut.String())
	}
}

func TestCodexResetClearLockEscapeHatch(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
	ws := "ws-clear-reset"
	if _, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "clear@example.com", "sub-clr", ws, "team"),
		AccessToken:  "tok-clear",
		RefreshToken: "ref-clear",
		AccountID:    &ws,
	}, "ClearSeat", true, testNow); err != nil {
		t.Fatal(err)
	}

	var consumes int
	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"secondary_window": map[string]any{"used_percent": 99.0, "limit_window_seconds": 604800, "reset_at": testNow.Add(24 * time.Hour).Unix()},
			},
		})
	}))
	defer whamSrv.Close()

	resetMux := http.NewServeMux()
	resetMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/consume" {
			consumes++
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "credit": map[string]any{"id": "credit-1"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available_count": 2,
			"credits":         []map[string]any{{"id": "credit-1", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(2 * 24 * time.Hour).UTC().Format(time.RFC3339)}},
		})
	})
	resetSrv := httptest.NewServer(resetMux)
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	newApp := func() (*App, *bytes.Buffer, *bytes.Buffer) {
		app, out, stderr := env.app("")
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		return app, out, stderr
	}

	// First reset succeeds, leaving a redeemed lock because WHAM still reports 99%.
	app1, _, err1 := newApp()
	if code := app1.Run([]string{"codex", "reset", "ClearSeat"}); code != 0 {
		t.Fatalf("first reset failed: code=%d stderr=%s", code, err1.String())
	}
	if consumes != 1 {
		t.Fatalf("consumes = %d, want 1", consumes)
	}

	// Second reset in the same window is blocked by the local lock with --clear hint.
	app2, _, err2 := newApp()
	if code := app2.Run([]string{"codex", "reset", "ClearSeat"}); code != 1 {
		t.Fatalf("second reset code = %d, want 1", code)
	}
	if !strings.Contains(err2.String(), "codex reset --clear") || consumes != 1 {
		t.Fatalf("expected --clear hint and no second consume: consumes=%d stderr=%q", consumes, err2.String())
	}

	// Clearing the lock works offline (no CodexUsage needed) and removes the lock.
	appClear, clearOut, clearErr := env.app("")
	appClear.CodexStore = codexStore
	appClear.CodexUsage = nil
	if code := appClear.Run([]string{"codex", "reset", "--clear", "ClearSeat"}); code != 0 {
		t.Fatalf("codex reset --clear failed: code=%d stderr=%s", code, clearErr.String())
	}
	if !strings.Contains(clearOut.String(), "Cleared weekly reset lock") {
		t.Fatalf("unexpected clear output: %q", clearOut.String())
	}

	// After clearing, a fresh manual reset proceeds cleanly.
	app3, _, err3 := newApp()
	if code := app3.Run([]string{"codex", "reset", "ClearSeat"}); code != 0 {
		t.Fatalf("reset after clear failed: code=%d stderr=%s", code, err3.String())
	}
	if consumes != 2 {
		t.Fatalf("consumes after clear = %d, want 2", consumes)
	}
}

func TestCodexRotateSkipsResetWhenOnlyFiveHourExhausted(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	ws1 := "ws-5h-only"
	ws2 := "ws-healthy"
	if _, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "fivehour@example.com", "sub-1", ws1, "team"),
		AccessToken:  "tok-1",
		RefreshToken: "ref-1",
		AccountID:    &ws1,
	}, "FiveHourSeat", true, testNow); err != nil {
		t.Fatal(err)
	}
	acct2, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDToken(t, "healthy@example.com", "sub-2", ws2, "team"),
		AccessToken:  "tok-2",
		RefreshToken: "ref-2",
		AccountID:    &ws2,
	}, "HealthySeat", false, testNow)
	if err != nil {
		t.Fatal(err)
	}

	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryUsed := 10.0
		secondaryUsed := 15.0
		if r.Header.Get("ChatGPT-Account-Id") == ws1 {
			primaryUsed = 100.0
			secondaryUsed = 20.0 // 80% weekly remaining!
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plan_type": "team",
			"rate_limit": map[string]any{
				"primary_window": map[string]any{
					"used_percent":         primaryUsed,
					"limit_window_seconds": 18000,
					"reset_at":             testNow.Add(time.Hour).Unix(),
				},
				"secondary_window": map[string]any{
					"used_percent":         secondaryUsed,
					"limit_window_seconds": 604800,
					"reset_at":             testNow.Add(5 * 24 * time.Hour).Unix(),
				},
			},
		})
	}))
	defer whamSrv.Close()

	consumed := false
	resetMux := http.NewServeMux()
	resetMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/consume" {
			consumed = true
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "reset", "credit": map[string]any{"id": "credit-5h"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available_count": 2,
			"credits":         []map[string]any{{"id": "credit-5h", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(2 * 24 * time.Hour).UTC().Format(time.RFC3339)}},
		})
	})
	resetSrv := httptest.NewServer(resetMux)
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	app, out, errOut := env.app("")
	app.CodexStore = codexStore
	app.CodexUsage = codexUsage
	app.CodexOps = &codex.ProcessOps{
		Inspect:           func() codex.ProcessSummary { return codex.ProcessSummary{} },
		CaptureRecovery:   func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
		ResumeRecovery:    func(string, []codex.RecoveryTarget) []string { return nil },
		RestartAppServers: func([]int) int { return 0 },
	}
	outcome := app.rotateCodexWithOptions(false, false, true, true, true)
	if outcome.ExitCode != 0 {
		t.Fatalf("rotate failed: code=%d stderr=%s stdout=%s", outcome.ExitCode, errOut.String(), out.String())
	}
	if consumed || outcome.ResetRedeemed {
		t.Fatalf("must not redeem reset credit when only 5h window is exhausted (consumed=%v resetRedeemed=%v)", consumed, outcome.ResetRedeemed)
	}
	if !outcome.Rotated {
		t.Fatalf("expected rotation to healthy backup seat, out=%q", out.String())
	}
	loaded, err := codexStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveAccountID == nil || *loaded.ActiveAccountID != acct2.ID {
		t.Fatalf("expected active account %s, got %v", acct2.ID, loaded.ActiveAccountID)
	}
}

func TestCodexRotatePrefersFiveHourLimitedSeatsOverWeeklyOnly(t *testing.T) {
	env := newTestEnv(t, true)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))

	wsWeekly := "ws-4970df"
	wsTeamA := "ws-team-a"
	wsTeamB := "ws-team-b"
	for _, item := range []struct {
		email, alias, ws, plan string
		active                 bool
	}{
		{"weekly@example.com", "ws-4970df", wsWeekly, "self_serve", true},
		{"teama@example.com", "TeamA", wsTeamA, "team", false},
		{"teamb@example.com", "TeamB", wsTeamB, "team", false},
	} {
		ws := item.ws
		if _, _, err := codexStore.UpsertTokens(codex.TokenData{
			IDToken:      makeCodexIDToken(t, item.email, ws, ws, item.plan),
			AccessToken:  "tok-" + ws,
			RefreshToken: "ref-" + ws,
			AccountID:    &ws,
		}, item.alias, item.active, testNow); err != nil {
			t.Fatal(err)
		}
	}

	teamADepleted := false
	teamBDepleted := false
	whamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("ChatGPT-Account-Id") {
		case wsWeekly:
			// Weekly-only seat at 100% remaining (no 5H window).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "self_serve",
				"rate_limit": map[string]any{
					"primary_window": map[string]any{"used_percent": 0.0, "limit_window_seconds": 604800, "reset_at": testNow.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		case wsTeamA:
			fiveUsed := 40.0
			if teamADepleted {
				fiveUsed = 100.0
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": fiveUsed, "limit_window_seconds": 18000, "reset_at": testNow.Add(2 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 10.0, "limit_window_seconds": 604800, "reset_at": testNow.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		case wsTeamB:
			fiveUsed := 15.0
			if teamBDepleted {
				fiveUsed = 99.0 // 1% left -> below CandidateAvailable threshold
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": fiveUsed, "limit_window_seconds": 18000, "reset_at": testNow.Add(2 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 5.0, "limit_window_seconds": 604800, "reset_at": testNow.Add(5 * 24 * time.Hour).Unix()},
				},
			})
		}
	}))
	defer whamSrv.Close()

	resetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// All seats share an identical reset credit expiry day; 5H tier must still beat weekly-only.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"available_count": 1,
			"credits":         []map[string]any{{"id": "c-1", "status": "available", "is_supported_by_plan": true, "expires_at": testNow.Add(5 * 24 * time.Hour).UTC().Format(time.RFC3339)}},
		})
	}))
	defer resetSrv.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = whamSrv.URL
	codexUsage.ResetCreditsURL = resetSrv.URL
	codexUsage.Now = func() time.Time { return testNow }

	newCodexApp := func() (*App, *strings.Builder, *strings.Builder) {
		app, out, errOut := env.app("")
		app.CodexStore = codexStore
		app.CodexUsage = codexUsage
		app.CodexOps = &codex.ProcessOps{
			Inspect:           func() codex.ProcessSummary { return codex.ProcessSummary{} },
			CaptureRecovery:   func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
			ResumeRecovery:    func(string, []codex.RecoveryTarget) []string { return nil },
			RestartAppServers: func([]int) int { return 0 },
		}
		outBuf := &strings.Builder{}
		errBuf := &strings.Builder{}
		app.Out = outBuf
		app.Err = errBuf
		_ = out
		_ = errOut
		return app, outBuf, errBuf
	}

	// 1. Active is weekly-only (100% weekly); codex rotate switches off weekly-only onto a 5H-limited team seat.
	// Within the 5H tier with identical reset expiry, TeamA (90% weekly < 95% weekly) drains first.
	app1, out1, err1 := newCodexApp()
	if code := app1.Run([]string{"ops", "rotate", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex rotate from weekly-only failed: code=%d stderr=%s stdout=%s", code, err1.String(), out1.String())
	}
	if !strings.Contains(out1.String(), "Rotated Codex to TeamA") {
		t.Fatalf("expected rotation to 5H seat TeamA, got %q", out1.String())
	}

	// 2. When all 5H seats are depleted (TeamA active at 0%, TeamB at 1% reserve), cleanly fall back to weekly-only ws-4970df.
	teamADepleted = true
	teamBDepleted = true
	app2, out2, err2 := newCodexApp()
	if code := app2.Run([]string{"ops", "rotate", "--provider", "codex"}); code != 0 {
		t.Fatalf("codex rotate fallback to weekly-only failed: code=%d stderr=%s stdout=%s", code, err2.String(), out2.String())
	}
	if !strings.Contains(out2.String(), "Rotated Codex to ws-4970df") {
		t.Fatalf("expected fallback rotation to weekly-only ws-4970df, got %q", out2.String())
	}
}

func TestCodexLocalInventorySkipsProcessScan(t *testing.T) {
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "qs"), filepath.Join(env.dir, "codex"))
	ws := "ws"
	_, _, err := store.UpsertTokens(codex.TokenData{
		IDToken:     makeCodexIDToken(t, "seat@example.com", "sub", ws, "team"),
		AccessToken: "fake", RefreshToken: "fake", AccountID: &ws,
	}, "seat", true, testNow)
	if err != nil {
		t.Fatal(err)
	}
	for command, want := range map[string]string{"account list --provider codex": "account.list", "account list --provider=codex": "account.list"} {
		app, out, stderr := env.app("")
		app.CodexStore, app.CodexUsage = store, codex.NewUsageClient()
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary {
			t.Fatal("local inventory must not inspect processes")
			return codex.ProcessSummary{}
		}}
		args := append(strings.Fields(command), "--active", "--no-usage", "--json")
		if code := app.Run(args); code != 0 {
			t.Fatalf("%s exit=%d: %s", command, code, stderr)
		}
		var data struct {
			Accounts []accountRow
			Current  *accountRow
		}
		doc := decodeTestEnvelope(t, out)
		if err := json.Unmarshal(doc.Data, &data); err != nil || len(data.Accounts) != 1 || data.Current == nil || !data.Current.Active || data.Current.ID != data.Accounts[0].ID || doc.Command != want {
			t.Fatalf("%s: %s (%v)", command, doc.Data, err)
		}
	}
}

func TestCombinedReportsRejectBrokenCodexStore(t *testing.T) {
	env, store := newDashEnv(t)
	if err := os.WriteFile(store.AccountsPath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"list", "usage"} {
		app, out, _ := env.app("")
		app.CodexStore = store
		if code := app.Run([]string{"account", command, "--provider=all", "--json"}); code != 1 {
			t.Fatalf("%s exit=%d, want failure", command, code)
		}
		if doc := decodeTestEnvelope(t, out); doc.Error == nil || doc.Error.Code != "codex_store_error" {
			t.Fatalf("%s: %+v", command, doc)
		}
	}
}
