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
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func TestCodexGateCLIAndZeroPollingWhenDisabled(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 19, 30, 0, 0, time.FixedZone("PST", -8*3600))
	cooldownEnd := time.Date(2026, 12, 31, 19, 0, 0, 0, time.FixedZone("PST", -8*3600))

	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	ws := "ws-cli-gate"
	activeID := "seat-1"
	acct := codex.StoredAccount{
		ID:       activeID,
		Name:     "seat-1",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-1", RefreshToken: "ref-1", AccountID: &ws},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}

	var openAICalls atomic.Int32
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAICalls.Add(1)
		http.Error(w, "must not poll OpenAI while Codex OAuth pool disabled", http.StatusTeapot)
	}))
	defer mockOpenAI.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = mockOpenAI.URL + "/wham/usage"
	codexUsage.ResetCreditsURL = mockOpenAI.URL + "/wham/credits"
	codexUsage.OAuth.Issuer = mockOpenAI.URL

	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := &App{
			Store:      registry.NewStore(filepath.Join(dir, "agy")),
			CodexStore: store,
			CodexUsage: codexUsage,
			Out:        &out,
			Err:        &errOut,
			Now:        func() time.Time { return now },
		}
		code := app.Run(args)
		return code, out.String(), errOut.String()
	}

	// Disable via CLI until 2026-12-31T19:00:00-08:00.
	code, out, errOut := runCLI("--json", "codex", "gate", "disable", "--until", cooldownEnd.Format(time.RFC3339), "--reason", "Item 633 P0", "--item", "633")
	if code != 0 {
		t.Fatalf("gate disable failed (%d): %s %s", code, out, errOut)
	}
	var env struct {
		Command string `json:"command"`
		Data    struct {
			EffectiveStatus string `json:"effective_status"`
			Disabled        bool   `json:"disabled"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Command != "codex.gate.disable" || env.Data.EffectiveStatus != "disabled" || !env.Data.Disabled {
		t.Fatalf("unexpected disable output: %s", out)
	}

	// Verify list, summary, rotate, and ignite make ZERO OpenAI calls while disabled.
	for _, cmd := range [][]string{
		{"--json", "account", "list", "--provider", "codex"},
		{"--json", "codex", "summary"},
		{"--json", "ops", "rotate", "--provider", "codex"},
		{"--json", "ops", "ignite", "--provider=codex"},
	} {
		code, out, errOut = runCLI(cmd...)
		if code != 0 {
			t.Fatalf("cmd %v failed (%d): out=%s err=%s", cmd, code, out, errOut)
		}
	}
	// Remote OAuth commands (warmup, reset) must also fail closed with ZERO OpenAI calls.
	for _, cmd := range [][]string{
		{"--json", "ops", "ignite", "--provider=codex", "--force"},
		{"--json", "codex", "reset"},
	} {
		code, _, _ = runCLI(cmd...)
		if code == 0 {
			t.Fatalf("cmd %v succeeded while Codex OAuth pool disabled, want non-zero", cmd)
		}
	}
	if openAICalls.Load() != 0 {
		t.Fatalf("OpenAI calls while disabled = %d, want 0", openAICalls.Load())
	}

	// Canary blocked before T+72h cooldown ends.
	if code, _, _ := runCLI("codex", "gate", "canary", "seat-1"); code == 0 {
		t.Fatal("canary succeeded before cooldown ended")
	}

	// Advance to T+72h -> enable 1 canary seat with 20m confirm window.
	now = cooldownEnd
	if code, out, errOut := runCLI("--json", "codex", "gate", "canary", "seat-1", "--confirm-delay", "20m"); code != 0 {
		t.Fatalf("gate canary failed (%d): %s %s", code, out, errOut)
	}

	// Confirm blocked at T+72h+10m (before 20m delay).
	now = cooldownEnd.Add(10 * time.Minute)
	if code, _, _ := runCLI("codex", "gate", "confirm", "--healthy"); code == 0 {
		t.Fatal("gate confirm succeeded before 20m confirmation window")
	}

	// Confirm blocked at T+72h+20m if --healthy is passed without recorded canary telemetry.
	now = cooldownEnd.Add(20 * time.Minute)
	if code, _, _ := runCLI("codex", "gate", "confirm", "--healthy"); code == 0 {
		t.Fatal("gate confirm succeeded on bare --healthy flag without recorded canary telemetry")
	}

	// Record verified healthy canary telemetry and confirm succeeds at T+72h+20m.
	if err := store.RecordCanarySuccess(cooldownEnd.Add(18*time.Minute), "seat-1"); err != nil {
		t.Fatalf("RecordCanarySuccess failed: %v", err)
	}
	code, out, errOut = runCLI("--json", "codex", "gate", "confirm", "--healthy")
	if code != 0 {
		t.Fatalf("gate confirm failed (%d): %s %s", code, out, errOut)
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || env.Data.EffectiveStatus != "full" || env.Data.Disabled {
		t.Fatalf("expected full status after confirm, got: %s", out)
	}
}

func TestCodexGateCLIFailsClosedOnCorruptedGateFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)

	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	ws := "ws-corrupt"
	activeID := "seat-1"
	acct := codex.StoredAccount{
		ID:       activeID,
		Name:     "seat-1",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-1", RefreshToken: "ref-1", AccountID: &ws},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveOAuthPoolGate(&codex.OAuthPoolGate{Version: 1, Status: codex.OAuthPoolStatusFull}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.OAuthGatePath(), []byte("{corrupted-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var openAICalls atomic.Int32
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAICalls.Add(1)
		http.Error(w, "must not call OpenAI when gate file is corrupted", http.StatusTeapot)
	}))
	defer mockOpenAI.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = mockOpenAI.URL + "/wham/usage"
	codexUsage.ResetCreditsURL = mockOpenAI.URL + "/wham/credits"
	codexUsage.OAuth.Issuer = mockOpenAI.URL

	runCLI := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := &App{
			Store:      registry.NewStore(filepath.Join(dir, "agy")),
			CodexStore: store,
			CodexUsage: codexUsage,
			Out:        &out,
			Err:        &errOut,
			Now:        func() time.Time { return now },
		}
		code := app.Run(args)
		return code, out.String(), errOut.String()
	}

	if code, _, _ := runCLI("--json", "codex", "gate", "status"); code == 0 {
		t.Fatal("gate status succeeded on corrupted gate file, want non-zero")
	}
	for _, cmd := range [][]string{
		{"--json", "account", "list", "--provider", "codex"},
		{"--json", "codex", "summary"},
		{"--json", "ops", "rotate", "--provider", "codex"},
	} {
		if code, out, errOut := runCLI(cmd...); code != 0 {
			t.Fatalf("cmd %v failed (%d): out=%s err=%s", cmd, code, out, errOut)
		}
	}
	for _, cmd := range [][]string{
		{"--json", "ops", "ignite", "--provider=codex", "--force"},
		{"--json", "codex", "reset"},
	} {
		if code, _, _ := runCLI(cmd...); code == 0 {
			t.Fatalf("cmd %v succeeded on corrupted gate file, want fail-closed non-zero", cmd)
		}
	}
	if openAICalls.Load() != 0 {
		t.Fatalf("OpenAI calls on corrupted gate file = %d, want 0", openAICalls.Load())
	}
}

func TestCodexRotateCanaryModeSkipsNonCanarySeats(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 31, 19, 30, 0, 0, time.UTC)

	store := codex.NewStore(filepath.Join(dir, "switcher"), filepath.Join(dir, "codex"))
	ws1, ws2 := "ws-1", "ws-2"
	activeID := "seat-1"
	seat1 := codex.StoredAccount{
		ID:       "seat-1",
		Name:     "seat-1",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-non-canary", RefreshToken: "ref-1", AccountID: &ws1},
	}
	seat2 := codex.StoredAccount{
		ID:       "seat-2",
		Name:     "seat-2",
		AuthMode: codex.AuthModeChatGPT,
		AuthData: codex.AuthData{AccessToken: "tok-canary", RefreshToken: "ref-2", AccountID: &ws2},
	}
	if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{seat1, seat2}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(seat1, now); err != nil {
		t.Fatal(err)
	}

	gate := &codex.OAuthPoolGate{}
	if err := gate.StartCanary(now, seat2.ID, seat2.Name, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		t.Fatal(err)
	}

	var nonCanaryCalls, canaryCalls atomic.Int32
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer tok-canary":
			canaryCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"plan_type":"team","rate_limit":{"allowed":true,"primary_window":{"used_percent":10,"limit_window_seconds":18000}}}`))
		default:
			nonCanaryCalls.Add(1)
			http.Error(w, "non-canary seat must never be polled", http.StatusTeapot)
		}
	}))
	defer mockOpenAI.Close()

	codexUsage := codex.NewUsageClient()
	codexUsage.UsageURL = mockOpenAI.URL + "/wham/usage"
	codexUsage.OAuth.Issuer = mockOpenAI.URL
	codexUsage.Now = func() time.Time { return now }

	var out, errOut bytes.Buffer
	app := &App{
		Store:      registry.NewStore(filepath.Join(dir, "agy")),
		CodexStore: store,
		CodexUsage: codexUsage,
		CodexOps: &codex.ProcessOps{
			Inspect:           func() codex.ProcessSummary { return codex.ProcessSummary{} },
			RestartAppServers: func([]int) int { return 0 },
			CaptureRecovery:   func(string, []int, time.Time) []codex.RecoveryTarget { return nil },
			ResumeRecovery:    func(string, []codex.RecoveryTarget) []string { return nil },
		},
		Out: &out,
		Err: &errOut,
		Now: func() time.Time { return now },
	}
	code := app.Run([]string{"--json", "ops", "rotate", "--provider", "codex"})
	if code != 0 {
		t.Fatalf("canary codex rotate failed (%d): out=%s err=%s", code, out.String(), errOut.String())
	}
	if nonCanaryCalls.Load() != 0 {
		t.Fatalf("non-canary seat-1 was polled %d times in canary mode, want 0", nonCanaryCalls.Load())
	}
	if canaryCalls.Load() == 0 {
		t.Fatal("canary seat-2 was not polled during canary rotate")
	}
}

func TestGateHelpWithoutStore(t *testing.T) {
	for _, flag := range []string{"-h", "--help"} {
		var out, stderr bytes.Buffer
		a := &App{Out: &out, Err: &stderr}
		if a.Run([]string{"codex", "gate", flag}) != 0 || !bytes.Contains(out.Bytes(), []byte("quotaswitch codex gate <status|disable|canary|confirm>")) || stderr.Len() != 0 {
			t.Fatalf("%s: %s", flag, stderr.String())
		}
	}
}
