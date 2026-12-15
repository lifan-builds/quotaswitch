// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func makeCLITokenUnified(t *testing.T, email, subject, refresh string, unified bool) []byte {
	t.Helper()
	document := map[string]any{
		"token": map[string]any{
			"access_token":  "access-" + refresh,
			"token_type":    "Bearer",
			"refresh_token": refresh,
			"expiry":        testNow.Add(time.Hour).Format(time.RFC3339Nano),
		},
		"auth_method": "consumer",
		"id_token":    makeCLIIDToken(t, email, subject),
	}
	if unified {
		document["unified"] = true
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type mapSnapshotUsageProvider struct {
	byID map[string]usage.Snapshot
}

func (m *mapSnapshotUsageProvider) Fetch(_ context.Context, key string, _ *agy.TokenFile) (usage.Snapshot, error) {
	if snap, ok := m.byID[key]; ok {
		return snap, nil
	}
	return usage.Snapshot{}, usage.ErrUnavailable
}

func configureSlottedStorage(env *testEnv, app *App) (unifiedTokenPath, unifiedFlagPath string) {
	unifiedTokenPath = env.tokenPath + "-unified"
	unifiedFlagPath = filepath.Join(env.dir, "gemini", "antigravity-unified-session")
	app.Storage.UnifiedUser = "test-unified"
	app.Storage.UnifiedFilePath = unifiedTokenPath
	app.Storage.UnifiedFlagPath = unifiedFlagPath
	return unifiedTokenPath, unifiedFlagPath
}

func TestOrcaDec14SplitBrainSelfHealingInStatusRotateAndPrepareSession(t *testing.T) {
	env := newTestEnv(t, false)
	seedApp, _, _ := env.app("")
	configureSlottedStorage(env, seedApp)

	ultraLegacy := makeCLITokenUnified(t, "ultra@example.com", "sub-ultra", "ref-ultra", false)
	freeUnified := makeCLITokenUnified(t, "free@example.com", "sub-free", "ref-free-u", true)

	uRes, err := seedApp.Store.Upsert(ultraLegacy, "ultra-main", true)
	if err != nil {
		t.Fatal(err)
	}
	fRes, err := seedApp.Store.Upsert(freeUnified, "free-spare", false)
	if err != nil {
		t.Fatal(err)
	}

	// Set reg.Active = ultra-main switched at testNow, while unified slot has an older
	// flag timestamp (testNow - 1h) pointing to free-spare (exact Dec 14 split-brain!).
	seedSplitBrain := func() (string, string) {
		t.Helper()
		reg, err := seedApp.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		reg.Active = uRes.Account.ID
		reg.Previous = fRes.Account.ID
		reg.SwitchedAt = testNow
		for i := range reg.Accounts {
			if reg.Accounts[i].ID == uRes.Account.ID {
				reg.Accounts[i].LastUsedAt = testNow
			}
		}
		if err := seedApp.Store.Save(reg); err != nil {
			t.Fatal(err)
		}
		uPath := env.tokenPath + "-unified"
		flagPath := filepath.Join(env.dir, "gemini", "antigravity-unified-session")
		if err := os.MkdirAll(filepath.Dir(env.tokenPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(flagPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(env.tokenPath, ultraLegacy, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(uPath, freeUnified, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(flagPath, []byte{}, 0o600); err != nil {
			t.Fatal(err)
		}
		older := testNow.Add(-time.Hour)
		_ = os.Chtimes(flagPath, older, older)
		return uPath, flagPath
	}

	// 1. Bare `status` is strictly read-only: exposes that agy will read free@example.com
	// from the unified slot and flags mirror_split_brain=true without mutating disk.
	uPath, flagPath := seedSplitBrain()
	statusApp, statusOut, statusErr := env.app("")
	configureSlottedStorage(env, statusApp)
	if code := statusApp.Run([]string{"status", "--json"}); code != 0 {
		t.Fatalf("status exit=%d err=%s", code, statusErr)
	}
	env1 := decodeTestEnvelope(t, statusOut)
	var stData map[string]any
	if err := json.Unmarshal(env1.Data, &stData); err != nil {
		t.Fatal(err)
	}
	if stData["mirror_split_brain"] != true || stData["mirror_needs_heal"] != true || stData["mirror_healed"] != false {
		t.Fatalf("expected split-brain reported read-only, got %+v", stData)
	}
	cur, _ := stData["current"].(map[string]any)
	if cur["email"] != "free@example.com" || cur["slot"] != "unified" {
		t.Fatalf("expected status to report unified slot account free@example.com, got %+v", cur)
	}
	if _, err := os.Stat(flagPath); err != nil {
		t.Fatalf("read-only status must not delete unified flag: %v", err)
	}

	// 2. `status --fix` repairs split-brain to ultra-main and clears the stale unified slot.
	fixApp, fixOut, fixErr := env.app("")
	configureSlottedStorage(env, fixApp)
	if code := fixApp.Run([]string{"status", "--fix", "--json"}); code != 0 {
		t.Fatalf("status --fix exit=%d err=%s", code, fixErr)
	}
	env2 := decodeTestEnvelope(t, fixOut)
	var fixData map[string]any
	if err := json.Unmarshal(env2.Data, &fixData); err != nil {
		t.Fatal(err)
	}
	if fixData["mirror_healed"] != true || fixData["mirror_split_brain"] != false || fixData["mirror_in_sync"] != true {
		t.Fatalf("expected healed clean mirror, got %+v", fixData)
	}
	curFix, _ := fixData["current"].(map[string]any)
	if curFix["email"] != "ultra@example.com" {
		t.Fatalf("expected active account restored to ultra@example.com, got %+v", curFix)
	}
	if _, err := os.Stat(flagPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale unified flag removed after --fix")
	}
	if _, err := os.Stat(uPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale unified file removed after --fix")
	}

	// 3. Re-seed split-brain and verify `rotate --target=cli` automatically self-heals on healthy poll.
	_, flagPath = seedSplitBrain()
	fullProv := &mapFullUsageProvider{
		byID: map[string]usage.Full{
			uRes.Account.ID: {
				Snapshot: usage.Snapshot{Plan: "Ultra"},
				Groups: usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{
					{Name: "Gemini Models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 92}, {Window: "weekly", RemainingPercent: 92}}},
					{Name: "Claude and GPT models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 100}, {Window: "weekly", RemainingPercent: 0}}},
				}},
			},
			fRes.Account.ID: {
				Snapshot: usage.Snapshot{Plan: "Free"},
				Groups: usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{
					{Name: "Gemini Models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 0}, {Window: "weekly", RemainingPercent: 89}}},
				}},
			},
		},
	}
	rotApp, rotOut, rotErr := env.app("")
	configureSlottedStorage(env, rotApp)
	rotApp.UsageFull = fullProv
	if code := rotApp.Run([]string{"rotate", "--target=cli"}); code != 0 {
		t.Fatalf("rotate exit=%d err=%s", code, rotErr)
	}
	if !strings.Contains(rotOut.String(), "ultra-main") || !strings.Contains(rotOut.String(), "No rotation needed") {
		t.Fatalf("unexpected rotate output: %s", rotOut.String())
	}
	if _, err := os.Stat(flagPath); !os.IsNotExist(err) {
		t.Fatalf("expected rotate healthy cycle to self-heal stale unified slot")
	}

	// 4. Re-seed split-brain and verify `prepare-session` self-heals instead of failing with identity_changed.
	_, flagPath = seedSplitBrain()
	prepApp, prepOut, _ := env.app("")
	configureSlottedStorage(env, prepApp)
	prepApp.JSON = true
	prepApp.UsageFull = fullProv
	if code := prepApp.cmdPrepareSession([]string{"--model", "gemini-4-carbon", "--session", "orca-s1"}, func() int { return 0 }); code != 0 {
		t.Fatalf("prepare-session exit=%d out=%s", code, prepOut.String())
	}
	var prepEnv struct {
		Data sessionDecision `json:"data"`
	}
	if err := json.Unmarshal(prepOut.Bytes(), &prepEnv); err != nil {
		t.Fatal(err)
	}
	if prepEnv.Data.Decision != "primary" || prepEnv.Data.Alias != "ultra-main" || prepEnv.Data.Lease == "" {
		t.Fatalf("unexpected prepare-session decision after split-brain heal: %+v", prepEnv.Data)
	}
	if _, err := os.Stat(flagPath); !os.IsNotExist(err) {
		t.Fatalf("expected prepare-session to clear stale unified flag")
	}
}

func TestDashAndListRenderPerGroupAntigravityQuotasAndHeadroom(t *testing.T) {
	env := newTestEnv(t, false)
	seedApp, _, _ := env.app("")

	tok1 := makeCLIToken(t, "ultra@example.com", "sub-ultra", "ref-ultra")
	tok2 := makeCLIToken(t, "free@example.com", "sub-free", "ref-free")
	uRes, err := seedApp.Store.Upsert(tok1, "clfgame1", true)
	if err != nil {
		t.Fatal(err)
	}
	fRes, err := seedApp.Store.Upsert(tok2, "fantasy", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(env.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.tokenPath, tok1, 0o600); err != nil {
		t.Fatal(err)
	}

	fiveReset := testNow.Add(3*time.Hour + 45*time.Minute)
	weekReset := testNow.Add(4*24*time.Hour + 4*time.Hour)
	ultraSnap := usage.Snapshot{
		Plan:     "Ultra",
		FiveHour: &usage.Window{RemainingPercent: 99, ResetsAt: &fiveReset, Group: "Gemini Models"},
		Weekly:   &usage.Window{RemainingPercent: 0, ResetsAt: &weekReset, Group: "Claude and GPT models"},
		Groups: []usage.GroupSummary{
			{
				Name:     "Gemini Models",
				FiveHour: &usage.Window{RemainingPercent: 99, ResetsAt: &fiveReset, Group: "Gemini Models"},
				Weekly:   &usage.Window{RemainingPercent: 91, ResetsAt: &weekReset, Group: "Gemini Models"},
			},
			{
				Name:     "Claude and GPT models",
				FiveHour: &usage.Window{RemainingPercent: 100, ResetsAt: &fiveReset, Group: "Claude and GPT models"},
				Weekly:   &usage.Window{RemainingPercent: 0, ResetsAt: &weekReset, Group: "Claude and GPT models"},
			},
		},
		UpdatedAt: testNow,
	}
	freeSnap := usage.Snapshot{
		Plan:     "Free",
		FiveHour: &usage.Window{RemainingPercent: 60, ResetsAt: &fiveReset, Group: "Gemini Models"},
		Weekly:   &usage.Window{RemainingPercent: 89, ResetsAt: &weekReset, Group: "Gemini Models"},
		Groups: []usage.GroupSummary{
			{
				Name:     "Gemini Models",
				FiveHour: &usage.Window{RemainingPercent: 60, ResetsAt: &fiveReset, Group: "Gemini Models"},
				Weekly:   &usage.Window{RemainingPercent: 89, ResetsAt: &weekReset, Group: "Gemini Models"},
			},
			{
				Name:     "Claude and GPT models",
				FiveHour: &usage.Window{RemainingPercent: 100, Group: "Claude and GPT models"},
				Weekly:   &usage.Window{RemainingPercent: 100, Group: "Claude and GPT models"},
			},
		},
		UpdatedAt: testNow,
	}
	prov := &mapSnapshotUsageProvider{
		byID: map[string]usage.Snapshot{
			uRes.Account.ID: ultraSnap,
			fRes.Account.ID: freeSnap,
		},
	}

	// 1. Verify `dash` shows GROUP column with separate Gemini (99% / 91%) and Claude/GPT (100% / 0%) rows,
	// and keeps primary routing on clfgame1 (headroom 91%, NOT 0%!).
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
	dashApp, dashOut, dashErr := env.app("")
	dashApp.Usage = prov
	dashApp.CodexStore = codexStore
	dashApp.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	dashApp.GatewayListenAddr = closedGatewayAddr(t)
	dashApp.Width = 110
	if code := dashApp.Run([]string{"dash"}); code != 0 {
		t.Fatalf("dash exit=%d err=%s", code, dashErr)
	}
	dashText := dashOut.String()
	for _, want := range []string{"GROUP", "Gemini", "Claude/GPT", "99%", "91%", "100%", "0%", "primary -> clfgame1"} {
		if !strings.Contains(dashText, want) {
			t.Errorf("dash output missing %q:\n%s", want, dashText)
		}
	}

	// 2. Verify `list --no-sync` renders separate Gemini Models and Claude and GPT models rows without conflating 99% + 0%.
	listApp, listOut, listErr := env.app("")
	listApp.Usage = prov
	listApp.Width = 120
	if code := listApp.Run([]string{"list", "--no-sync"}); code != 0 {
		t.Fatalf("list exit=%d err=%s", code, listErr)
	}
	listText := listOut.String()
	hasGeminiLine := false
	hasClaudeLine := false
	for _, line := range strings.Split(listText, "\n") {
		if strings.Contains(line, "Gemini Models") && strings.Contains(line, "99%") && strings.Contains(line, "91%") {
			hasGeminiLine = true
		}
		if strings.Contains(line, "Claude and GPT models") && strings.Contains(line, "100%") && strings.Contains(line, "0%") {
			hasClaudeLine = true
		}
	}
	if !hasGeminiLine || !hasClaudeLine {
		t.Fatalf("expected separate per-group rows in list output (gemini=%v claude=%v):\n%s", hasGeminiLine, hasClaudeLine, listText)
	}
}

func TestStaleAgyProcessAndStaleDaemonDetection(t *testing.T) {
	loc := time.UTC
	switchedAt := time.Date(2026, 12, 14, 23, 49, 32, 0, loc)
	psRaw := strings.Join([]string{
		"88535 Mon Dec 14 23:34:16 2026 /opt/homebrew/bin/agy acp --gemini-dir /Users/test/.gemini --app-data-dir /Users/test/Library/Application Support/orca/agy-sessions/8a626740",
		"91200 Mon Dec 14 23:52:10 2026 /opt/homebrew/bin/agy acp --gemini-dir /Users/test/.gemini --app-data-dir /Users/test/Library/Application Support/orca/agy-sessions/c1094812",
		"91500 Mon Dec 14 23:55:00 2026 /opt/homebrew/bin/agy --version",
	}, "\n")
	proc := parseAgyPsOutput(psRaw, switchedAt, loc)
	if proc.Running != 3 || proc.RunningACP != 2 || proc.RunningOrca != 2 || proc.Stale != 1 || proc.StaleACP != 1 {
		t.Fatalf("unexpected parsed agy process summary: %+v", proc)
	}
	if len(proc.StalePIDs) != 1 || proc.StalePIDs[0] != 88535 {
		t.Fatalf("unexpected stale PIDs: %+v", proc.StalePIDs)
	}

	fakeBin := filepath.Join(t.TempDir(), "quotaswitch")
	if err := os.WriteFile(fakeBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	binUpdated := time.Date(2026, 12, 14, 19, 43, 0, 0, loc)
	_ = os.Chtimes(fakeBin, binUpdated, binUpdated)
	daemonPs := strings.Join([]string{
		"78488 Fri Dec 11 22:00:55 2026 " + fakeBin + " rotate --provider=all --watch --interval=30s --relaunch",
		"99001 Mon Dec 14 20:00:00 2026 " + fakeBin + " gateway serve",
	}, "\n")
	daemons := parseDaemonPsOutput(daemonPs, fakeBin, loc, os.Stat, map[string]string{"autoswitch": "com.test.quotaswitch-autoswitch"})
	if len(daemons) != 1 || daemons[0].PID != 78488 || daemons[0].Role != "autoswitch" {
		t.Fatalf("unexpected stale daemons: %+v", daemons)
	}

	// Verify `status` surfaces both warnings in text and JSON.
	env := newTestEnv(t, true)
	seedApp, _, _ := env.app("")
	if code := seedApp.Run([]string{"add", "--alias", "ultra"}); code != 0 {
		t.Fatal("add failed")
	}
	addSecondAccount(t, env, "free@example.com", "sub-2", "ref-2", "free")
	swApp, _, _ := env.app("")
	if code := swApp.Run([]string{"switch", "free"}); code != 0 {
		t.Fatal("switch failed")
	}

	stApp, stOut, stErr := env.app("")
	stApp.InspectAgyProcesses = func(sw time.Time) agyProcessSummary {
		if sw.IsZero() {
			t.Errorf("expected non-zero SwitchedAt passed to InspectAgyProcesses")
		}
		return proc
	}
	stApp.InspectDaemons = func(string) []staleDaemonInfo { return daemons }
	if code := stApp.Run([]string{"status"}); code != 0 {
		t.Fatalf("status exit=%d err=%s", code, stErr)
	}
	for _, want := range []string{"1 predate last account switch", "reload idle Orca sessions", "autoswitch daemon (PID 78488"} {
		if !strings.Contains(stOut.String(), want) {
			t.Errorf("status output missing %q:\n%s", want, stOut.String())
		}
	}
}

func TestRotateGroupFlagOrcaACPAwarenessAndNoUpdateSpam(t *testing.T) {
	env := newTestEnv(t, false)
	seedApp, _, _ := env.app("")

	tok1 := makeCLIToken(t, "a1@example.com", "sub-1", "ref-1")
	tok2 := makeCLIToken(t, "a2@example.com", "sub-2", "ref-2")
	r1, _ := seedApp.Store.Upsert(tok1, "acct1", true)
	r2, _ := seedApp.Store.Upsert(tok2, "acct2", false)
	_ = os.MkdirAll(filepath.Dir(env.tokenPath), 0o700)
	_ = os.WriteFile(env.tokenPath, tok1, 0o600)

	agyDir := filepath.Join(env.dir, "agy_state")
	_ = os.MkdirAll(agyDir, 0o700)
	// Seed Desktop state on Argon (M418); verify `--target=cli` does NOT overwrite it.
	pbPath := filepath.Join(agyDir, "antigravity_state.pbtxt")
	_ = os.WriteFile(pbPath, []byte("last_selected_agent_model: MODEL_PLACEHOLDER_M418\n"), 0o600)

	// Groups WITHOUT "Gemini 4" in Description (matching live API summaries where Description may be empty).
	prov := &mapFullUsageProvider{
		byID: map[string]usage.Full{
			r1.Account.ID: {
				Snapshot: usage.Snapshot{Plan: "Ultra"},
				Groups: usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{
					{Name: "Gemini Models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 0}, {Window: "weekly", RemainingPercent: 91}}},
					{Name: "Claude and GPT models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 100}, {Window: "weekly", RemainingPercent: 80}}},
				}},
			},
			r2.Account.ID: {
				Snapshot: usage.Snapshot{Plan: "Free"},
				Groups: usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{
					{Name: "Gemini Models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 75}, {Window: "weekly", RemainingPercent: 88}}},
				}},
			},
		},
	}

	// 1. `--group=gemini --target=cli` rotates to acct2 because Gemini 5h is 0% (even though Claude is 80%),
	// and leaves antigravity_state.pbtxt untouched!
	app1, out1, err1 := env.app("")
	app1.AntigravityDataDir = agyDir
	app1.UsageFull = prov
	if code := app1.Run([]string{"rotate", "--group=gemini", "--target=cli"}); code != 0 {
		t.Fatalf("rotate --group=gemini exit=%d err=%s", code, err1)
	}
	if !strings.Contains(out1.String(), "Rotated to acct2") {
		t.Fatalf("expected rotation to acct2 for Gemini pool, got: %s", out1.String())
	}
	pbAfter, _ := os.ReadFile(pbPath)
	if string(pbAfter) != "last_selected_agent_model: MODEL_PLACEHOLDER_M418\n" {
		t.Fatalf("--target=cli modified Desktop antigravity_state.pbtxt: %s", string(pbAfter))
	}

	// 2. Now acct2 is active (Free, no paid Claude quota); `--group=3p --target=cli` rotates back to acct1 (Claude 80%).
	app2, out2, err2 := env.app("")
	app2.AntigravityDataDir = agyDir
	app2.UsageFull = prov
	if code := app2.Run([]string{"rotate", "--group=3p", "--target=cli"}); code != 0 {
		t.Fatalf("rotate --group=3p exit=%d err=%s", code, err2)
	}
	if !strings.Contains(out2.String(), "Rotated to acct1") {
		t.Fatalf("expected rotation back to acct1 for 3P pool, got: %s", out2.String())
	}

	// 3. `--group=auto` when Desktop is NOT running and Orca `agy acp` processes ARE running:
	// even though antigravity_state.pbtxt says Argon (M418), rotates to acct2 because Gemini is 0%!
	app3, out3, err3 := env.app("")
	app3.AntigravityDataDir = agyDir
	app3.UsageFull = prov
	app3.InspectAgyProcesses = func(time.Time) agyProcessSummary {
		return agyProcessSummary{Running: 3, RunningACP: 3, RunningOrca: 3}
	}
	if code := app3.Run([]string{"rotate", "--no-relaunch"}); code != 0 {
		t.Fatalf("rotate auto with Orca agy acp exit=%d err=%s", code, err3)
	}
	if !strings.Contains(out3.String(), "Rotated to acct2") {
		t.Fatalf("expected auto rotate with running Orca agy acp to rotate when Gemini=0%%, got: %s", out3.String())
	}

	// 4. Verify `maybeNotifyUpdate()` prints at most once per version in a long-running watch loop.
	clearUpdateEnv(t)
	t.Setenv(disableAutoUpdaterEnv, "1")
	nextVer := newerTestVersion()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"` + nextVer + `"}`))
	}))
	defer srv.Close()

	var watchOut, watchErr bytes.Buffer
	watchApp, _, _ := env.app("")
	watchApp.Out = &watchOut
	watchApp.Err = &watchErr
	watchApp.UpdateURL = srv.URL
	watchApp.ExecutablePath = func() (string, error) { return "/opt/homebrew/bin/quotaswitch", nil }
	for range 5 {
		watchApp.maybeNotifyUpdate()
	}
	if got := strings.Count(watchErr.String(), "update available:"); got != 1 {
		t.Fatalf("update available count across 5 watch ticks = %d, want 1:\n%s", got, watchErr.String())
	}
}

func TestPrepareSessionArgonAndProPlanSupport(t *testing.T) {
	if got := sessionBucket("gemini-4-argon"); got != "gemini" {
		t.Fatalf("sessionBucket(gemini-4-argon) = %q, want gemini", got)
	}
	proGroups := sessionGroups(85, 40)
	freeGroups := sessionGroups(50, 100)
	rows := []accountRow{
		{ID: "p", Alias: "pro-acct", Plan: "Pro", groups: &proGroups},
		{ID: "f", Alias: "free-acct", Plan: "Free", groups: &freeGroups},
	}
	target, d := chooseSession(rows, "p", sessionBucket("gemini-4-argon"), testNow)
	if target == nil || target.ID != "p" || d.Decision != "primary" {
		t.Fatalf("expected Pro plan primary selection for gemini-4-argon, got target=%v decision=%+v", target, d)
	}
}

func TestDashAndListGroupResetsWhenGeminiHasCapacityAndClaudeEmpty(t *testing.T) {
	env := newTestEnv(t, false)
	seedApp, _, _ := env.app("")

	tok1 := makeCLIToken(t, "clfgame1@example.com", "sub-clf", "ref-clf")
	uRes, err := seedApp.Store.Upsert(tok1, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(env.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.tokenPath, tok1, 0o600); err != nil {
		t.Fatal(err)
	}

	gemFiveReset := testNow.Add(3*time.Hour + 20*time.Minute)
	gemWeekReset := testNow.Add(4*24*time.Hour + 20*time.Hour)
	claudeWeekReset := testNow.Add(27 * time.Hour) // 1d 3h

	snap := usage.Snapshot{
		Plan:     "Ultra",
		FiveHour: &usage.Window{RemainingPercent: 80, ResetsAt: &gemFiveReset, Group: "Gemini Models"},
		Weekly:   &usage.Window{RemainingPercent: 0, ResetsAt: &claudeWeekReset, Group: "Claude and GPT models"},
		Groups: []usage.GroupSummary{
			{
				Name:     "Gemini Models",
				FiveHour: &usage.Window{RemainingPercent: 80, ResetsAt: &gemFiveReset, Group: "Gemini Models"},
				Weekly:   &usage.Window{RemainingPercent: 86, ResetsAt: &gemWeekReset, Group: "Gemini Models"},
			},
			{
				Name:     "Claude and GPT models",
				FiveHour: &usage.Window{RemainingPercent: 100, Group: "Claude and GPT models"}, // no 5h reset when weekly is 0%
				Weekly:   &usage.Window{RemainingPercent: 0, ResetsAt: &claudeWeekReset, Group: "Claude and GPT models"},
			},
		},
		UpdatedAt: testNow,
	}
	prov := &mapSnapshotUsageProvider{
		byID: map[string]usage.Snapshot{uRes.Account.ID: snap},
	}

	// 1. `dash` table output shows both Gemini (80% / 86% / in 3h 20m) and Claude/GPT (100% / 0% / in 1d 3h).
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-switcher"), filepath.Join(env.dir, "codex-home"))
	dashApp, dashOut, dashErr := env.app("")
	dashApp.Usage = prov
	dashApp.CodexStore = codexStore
	dashApp.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	dashApp.GatewayListenAddr = closedGatewayAddr(t)
	dashApp.Width = 100
	if code := dashApp.Run([]string{"dash"}); code != 0 {
		t.Fatalf("dash exit=%d err=%s", code, dashErr)
	}
	var dashGemOK, dashClaudeOK bool
	for _, line := range strings.Split(dashOut.String(), "\n") {
		if strings.Contains(line, "Gemini") && strings.Contains(line, "80%") && strings.Contains(line, "86%") && strings.Contains(line, "in 3h 20m") {
			dashGemOK = true
		}
		if strings.Contains(line, "Claude/GPT") && strings.Contains(line, "100%") && strings.Contains(line, "0%") && strings.Contains(line, "in 1d 3h") {
			dashClaudeOK = true
		}
	}
	if !dashGemOK || !dashClaudeOK {
		t.Fatalf("dash missing per-group quota/reset (gemini=%v claude=%v):\n%s", dashGemOK, dashClaudeOK, dashOut.String())
	}

	// 2. `dash --json` preserves per-group remaining quota and reset timestamps.
	dashJSONApp, dashJSONOut, dashJSONErr := env.app("")
	dashJSONApp.Usage = prov
	dashJSONApp.CodexStore = codexStore
	dashJSONApp.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	dashJSONApp.GatewayListenAddr = closedGatewayAddr(t)
	if code := dashJSONApp.Run([]string{"dash", "--json"}); code != 0 {
		t.Fatalf("dash --json exit=%d err=%s", code, dashJSONErr)
	}
	var dashEnv struct {
		Data dashReport `json:"data"`
	}
	if err := json.Unmarshal(dashJSONOut.Bytes(), &dashEnv); err != nil {
		t.Fatalf("decode dash --json: %v\n%s", err, dashJSONOut.String())
	}
	if len(dashEnv.Data.Antigravity) != 1 || dashEnv.Data.Antigravity[0].Usage == nil || len(dashEnv.Data.Antigravity[0].Usage.Groups) != 2 {
		t.Fatalf("unexpected dash --json antigravity groups: %s", dashJSONOut.String())
	}
	dg := dashEnv.Data.Antigravity[0].Usage.Groups
	if dg[0].FiveHour == nil || dg[0].FiveHour.RemainingPercent != 80 || dg[0].FiveHour.ResetsAt == nil || dg[0].Weekly == nil || dg[0].Weekly.RemainingPercent != 86 || dg[0].Weekly.ResetsAt == nil {
		t.Fatalf("unexpected dash --json Gemini group: %+v", dg[0])
	}
	if dg[1].FiveHour == nil || dg[1].FiveHour.RemainingPercent != 100 || dg[1].Weekly == nil || dg[1].Weekly.RemainingPercent != 0 || dg[1].Weekly.ResetsAt == nil {
		t.Fatalf("unexpected dash --json Claude/GPT group: %+v", dg[1])
	}

	// 3. `list --no-sync` at 80 columns collapses to RESET (never showing a lone 5H RESET column with '-' for Claude/GPT).
	list80App, list80Out, list80Err := env.app("")
	list80App.Usage = prov
	list80App.Width = 80
	if code := list80App.Run([]string{"list", "--no-sync"}); code != 0 {
		t.Fatalf("list(80) exit=%d err=%s", code, list80Err)
	}
	list80Text := list80Out.String()
	if strings.Contains(list80Text, "5H RESET") {
		t.Fatalf("list(80) should collapse to RESET instead of showing lone 5H RESET:\n%s", list80Text)
	}
	var list80GemOK, list80ClaudeOK bool
	for _, line := range strings.Split(list80Text, "\n") {
		if strings.Contains(line, "Gemini Models") && strings.Contains(line, "80%") && strings.Contains(line, "86%") && strings.Contains(line, "in 3h 20m") {
			list80GemOK = true
		}
		if strings.Contains(line, "Claude and GPT models") && strings.Contains(line, "100%") && strings.Contains(line, "0%") && strings.Contains(line, "in 1d 3h") {
			list80ClaudeOK = true
		}
	}
	if !list80GemOK || !list80ClaudeOK {
		t.Fatalf("list(80) missing per-group quota/reset (gemini=%v claude=%v):\n%s", list80GemOK, list80ClaudeOK, list80Text)
	}

	// 4. `list --no-sync` at 120 columns shows BOTH 5H RESET and WEEKLY RESET with Claude/GPT weekly reset visible.
	list120App, list120Out, list120Err := env.app("")
	list120App.Usage = prov
	list120App.Width = 120
	if code := list120App.Run([]string{"list", "--no-sync"}); code != 0 {
		t.Fatalf("list(120) exit=%d err=%s", code, list120Err)
	}
	list120Text := list120Out.String()
	wantGemFive := gemFiveReset.Local().Format("2006-01-02 15:04")
	wantGemWeek := gemWeekReset.Local().Format("2006-01-02 15:04")
	wantClaudeWeek := claudeWeekReset.Local().Format("2006-01-02 15:04")
	var list120GemOK, list120ClaudeOK bool
	for _, line := range strings.Split(list120Text, "\n") {
		if strings.Contains(line, "Gemini Models") && strings.Contains(line, "80%") && strings.Contains(line, "86%") && strings.Contains(line, wantGemFive) && strings.Contains(line, wantGemWeek) {
			list120GemOK = true
		}
		if strings.Contains(line, "Claude and GPT models") && strings.Contains(line, "100%") && strings.Contains(line, "0%") && strings.Contains(line, wantClaudeWeek) {
			list120ClaudeOK = true
		}
	}
	if !strings.Contains(list120Text, "5H RESET") || !strings.Contains(list120Text, "WEEKLY RESET") || !list120GemOK || !list120ClaudeOK {
		t.Fatalf("list(120) missing both reset columns/values (gemini=%v claude=%v):\n%s", list120GemOK, list120ClaudeOK, list120Text)
	}

	// 5. `list --no-sync --json` preserves per-group remaining quota and reset timestamps.
	listJSONApp, listJSONOut, listJSONErr := env.app("")
	listJSONApp.Usage = prov
	if code := listJSONApp.Run([]string{"list", "--no-sync", "--json"}); code != 0 {
		t.Fatalf("list --json exit=%d err=%s", code, listJSONErr)
	}
	var listEnv struct {
		Data struct {
			Accounts []accountRow `json:"accounts"`
			Current  *accountRow  `json:"current"`
		} `json:"data"`
	}
	if err := json.Unmarshal(listJSONOut.Bytes(), &listEnv); err != nil {
		t.Fatalf("decode list --json: %v\n%s", err, listJSONOut.String())
	}
	if len(listEnv.Data.Accounts) != 1 || listEnv.Data.Accounts[0].Usage == nil || len(listEnv.Data.Accounts[0].Usage.Groups) != 2 {
		t.Fatalf("unexpected list --json accounts: %s", listJSONOut.String())
	}
	if listEnv.Data.Current == nil || listEnv.Data.Current.Usage == nil || len(listEnv.Data.Current.Usage.Groups) != 2 {
		t.Fatalf("unexpected list --json current: %s", listJSONOut.String())
	}
	lg := listEnv.Data.Accounts[0].Usage.Groups
	if lg[0].FiveHour.RemainingPercent != 80 || lg[0].FiveHour.ResetsAt == nil || lg[1].Weekly.RemainingPercent != 0 || lg[1].Weekly.ResetsAt == nil {
		t.Fatalf("unexpected list --json group resets: %+v", lg)
	}
}

func TestListSyncActiveUnifiedAccountPreservesPlanUsageAndSwitchedAt(t *testing.T) {
	env := newTestEnv(t, false)
	seedApp, _, _ := env.app("")
	configureSlottedStorage(env, seedApp)

	legacyTok := makeCLITokenUnified(t, "clfgame1@example.com", "sub-clf", "ref-legacy", false)
	unifiedTok := makeCLITokenUnified(t, "clfgame1@example.com", "sub-clf", "ref-unified", true)
	otherTok := makeCLITokenUnified(t, "spare@example.com", "sub-spare", "ref-spare", false)

	res1, err := seedApp.Store.Upsert(legacyTok, "", true)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := seedApp.Store.Upsert(otherTok, "spare", false)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a pre-SwitchedAt registry (SwitchedAt zero, Previous set, older LastUsedAt)
	// while live storage has the unified slot active for the same account!
	earlier := testNow.Add(-6 * time.Hour)
	reg, err := seedApp.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	reg.Active = res1.Account.ID
	reg.Previous = res2.Account.ID
	reg.SwitchedAt = time.Time{}
	for i := range reg.Accounts {
		if reg.Accounts[i].ID == res1.Account.ID {
			reg.Accounts[i].LastUsedAt = earlier
		}
	}
	if err := seedApp.Store.Save(reg); err != nil {
		t.Fatal(err)
	}

	uPath := env.tokenPath + "-unified"
	flagPath := filepath.Join(env.dir, "gemini", "antigravity-unified-session")
	if err := os.MkdirAll(filepath.Dir(env.tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(flagPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(uPath, unifiedTok, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flagPath, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}

	// Mock CCPA (rejects unified client TOS) + AICode (returns Ultra + per-group quotas).
	ccpa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			_, _ = w.Write([]byte(`{"ineligibleTiers":[{"reasonCode":"GOOGLE_TOS_NOT_SUPPORTED_BY_CLIENT"}]}`))
		case strings.HasSuffix(r.URL.Path, ":retrieveUserQuotaSummary"):
			_, _ = w.Write([]byte(`{"groups":[{"displayName":"All Models","buckets":[{"bucketId":"gemini-4-neon-high","remainingFraction":1.0}]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ccpa.Close()

	gemFiveReset := testNow.Add(3*time.Hour + 20*time.Minute).UTC().Format(time.RFC3339)
	gemWeekReset := testNow.Add(4*24*time.Hour + 20*time.Hour).UTC().Format(time.RFC3339)
	claudeWeekReset := testNow.Add(27 * time.Hour).UTC().Format(time.RFC3339)
	aicode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":fetchLicenses"):
			_, _ = w.Write([]byte(`{"licenses":[{"userTier":"g1-ultra-tier","tierDisplayName":"Google AI Ultra"}]}`))
		case strings.HasSuffix(r.URL.Path, ":fetchQuotaStatus"):
			_, _ = w.Write([]byte(`{"quotaSummary":{"groups":[` +
				`{"displayName":"Gemini Models","buckets":[` +
				`{"bucketId":"gemini-5h","refreshWindowLabel":"5h","remainingFraction":0.80,"resetTime":"` + gemFiveReset + `"},` +
				`{"bucketId":"gemini-weekly","refreshWindowLabel":"weekly","remainingFraction":0.86,"resetTime":"` + gemWeekReset + `"}` +
				`]},` +
				`{"displayName":"Claude and GPT models","buckets":[` +
				`{"bucketId":"3p-5h","refreshWindowLabel":"5h","remainingFraction":1.0,"disabled":true},` +
				`{"bucketId":"3p-weekly","refreshWindowLabel":"weekly","resetTime":"` + claudeWeekReset + `"}` +
				`]}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer aicode.Close()

	usageClient := &usage.Client{
		Endpoint:       ccpa.URL + "/v1internal",
		AICodeEndpoint: aicode.URL + "/v1alpha",
		UserAgent:      usage.DefaultUserAgent("0.5.7"),
		HTTPClient:     ccpa.Client(),
		Now:            func() time.Time { return testNow },
	}
	inspectProcs := func(switchedAt time.Time) agyProcessSummary {
		// Simulate 6 running `agy acp` sessions started 30m before testNow.
		procStart := testNow.Add(-30 * time.Minute)
		summary := agyProcessSummary{Running: 6, RunningACP: 6, RunningOrca: 6}
		if !switchedAt.IsZero() && procStart.Add(2*time.Second).Before(switchedAt) {
			summary.Stale = 6
			summary.StaleACP = 6
		}
		return summary
	}

	// Run `quotaswitch list` (default sync ENABLED) twice in a row!
	for run := 1; run <= 2; run++ {
		app, out, errOut := env.app("")
		configureSlottedStorage(env, app)
		app.Usage = usageClient
		app.InspectAgyProcesses = inspectProcs
		app.Width = 80
		if code := app.Run([]string{"list"}); code != 0 {
			t.Fatalf("run %d: list exit=%d err=%s", run, code, errOut)
		}
		text := out.String()
		if strings.Contains(text, "predate the last account switch") {
			t.Fatalf("run %d: spurious stale-process warning after list sync:\n%s", run, text)
		}
		for _, want := range []string{"Ultra", "Gemini Models", "80%", "86%", "in 3h 20m", "Claude and GPT models", "100%", "0%", "in 1d 3h"} {
			if !strings.Contains(text, want) {
				t.Errorf("run %d: list output missing %q:\n%s", run, want, text)
			}
		}

		reloaded, err := seedApp.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !reloaded.SwitchedAt.IsZero() {
			t.Fatalf("run %d: list sync falsely set SwitchedAt=%v", run, reloaded.SwitchedAt)
		}
		if got := reloaded.FindByID(res1.Account.ID).LastUsedAt; !got.Equal(earlier) {
			t.Fatalf("run %d: list sync falsely bumped LastUsedAt=%v, want %v", run, got, earlier)
		}
	}

	// Verify `status` also reports zero stale processes.
	stApp, stOut, stErr := env.app("")
	configureSlottedStorage(env, stApp)
	stApp.InspectAgyProcesses = inspectProcs
	if code := stApp.Run([]string{"status"}); code != 0 {
		t.Fatalf("status exit=%d err=%s", code, stErr)
	}
	if strings.Contains(stOut.String(), "predate") {
		t.Fatalf("spurious stale-process warning in status after list sync:\n%s", stOut.String())
	}
}
