// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestServiceLaunchAgents(t *testing.T) {
	env := newTestEnv(t, false)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", log)
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(`#!/bin/sh
case "$1" in
  print)
    if [ "$UNLOADED" = yes ]; then exit 113; fi
    case "$2" in
      */com.lfan.quotaswitch-*) echo 'program = /bin/quotaswitch' ;;
      *) exit 113 ;;
    esac ;;
  kickstart)
    echo "$*" >> "$CALLS"
    exit "${KICK_EXIT:-0}" ;;
  *) exit 2 ;;
esac
`), 0755); err != nil {
		t.Fatal(err)
	}
	run := func(want int, args ...string) string {
		t.Helper()
		app, out, stderr := env.app("")
		if code := app.Run(args); code != want {
			t.Fatalf("%v: exit %d want %d, %s %s", args, code, want, out, stderr)
		}
		return out.String()
	}
	run(2, "gateway", "restart", "--role=autoswitch")
	if runtime.GOOS != "darwin" {
		run(0, "service", "restart", "--if-loaded")
		run(1, "service", "restart")
		return
	}
	t.Setenv("UNLOADED", "yes")
	run(0, "service", "restart", "--if-loaded")
	run(1, "gateway", "restart")
	t.Setenv("UNLOADED", "no")
	var status struct{ Data serviceReport }
	if err := json.Unmarshal([]byte(run(0, "service", "status", "--json")), &status); err != nil || status.Data.Loaded != 2 {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	run(0, "daemon", "restart", "--dry-run")
	run(0, "service", "restart", "--if-loaded", "--binary", "/tmp/staging")
	run(0, "service", "restart", "--if-loaded", "--binary", "/bin/quotaswitch")
	t.Setenv("KICK_EXIT", "7")
	run(7, "gateway", "restart")
	got, err := os.ReadFile(log)
	prefix := "kickstart -k " + launchctlDomain() + "/"
	want := prefix + autoswitchLaunchAgentLabel + "\n" + strings.Repeat(prefix+gatewayLaunchAgentLabel+"\n", 2)
	if err != nil || string(got) != want {
		t.Fatalf("launchctl calls %q, %v, want %q", got, err, want)
	}
}

func makeAgyACPArgsForSession(sessionID string) string {
	h := orcaSessionHash(sessionID)
	return fmt.Sprintf("/opt/homebrew/bin/agy acp --dangerously-skip-permissions --add-dir /Users/test/Library/Application Support/orca/chat-scratch/%s --gemini-dir /Users/test/.gemini --app-data-dir ../Library/Application Support/orca/agy-sessions/%s", h, h)
}

func TestRecoverIdleAgySessionsSafetyInvariants(t *testing.T) {
	env := newTestEnv(t, true)
	seedApp, _, _ := env.app("")
	if code := seedApp.Run([]string{"add", "--alias", "acct1"}); code != 0 {
		t.Fatal("add acct1 failed")
	}
	addSecondAccount(t, env, "acct2@example.com", "sub-2", "ref-2", "acct2")
	swApp, _, _ := env.app("")
	if code := swApp.Run([]string{"switch", "acct2"}); code != 0 {
		t.Fatal("switch acct2 failed")
	}

	reg, err := seedApp.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	switchedAt := reg.SwitchedAt
	if switchedAt.IsZero() {
		t.Fatal("expected non-zero SwitchedAt after switch")
	}
	preSwitch := switchedAt.Add(-20 * time.Minute)
	postSwitch := switchedAt.Add(5 * time.Minute)

	const (
		sidIdle1        = "11111111-1111-4111-8111-111111111111"
		sidIdle2        = "22222222-2222-4222-8222-222222222222"
		sidWorking      = "33333333-3333-4333-8333-333333333333"
		sidChildBusy    = "44444444-4444-4444-8444-444444444444"
		sidUnknownState = "55555555-5555-4555-8555-555555555555"
		sidUnlisted     = "66666666-6666-4666-8666-666666666666"
		sidSelf         = "77777777-7777-4777-8777-777777777777"
		sidAncestor     = "88888888-8888-4888-8888-888888888888"
		sidFreshIdle    = "99999999-9999-4999-8999-999999999999"
	)

	procs := []parsedPsEntry{
		{PID: 1001, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidIdle1)},
		{PID: 1002, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidIdle2)},
		{PID: 2001, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidWorking)},
		{PID: 2002, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidChildBusy)},
		{PID: 2003, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidUnknownState)},
		{PID: 2004, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidUnlisted)},
		{PID: 2005, StartedAt: preSwitch, Args: "/opt/homebrew/bin/agy chat --interactive"},
		{PID: 3001, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidSelf)},
		{PID: 3002, StartedAt: preSwitch, Args: makeAgyACPArgsForSession(sidAncestor)},
		{PID: 4001, StartedAt: postSwitch, Args: makeAgyACPArgsForSession(sidFreshIdle)},
	}

	orcaDoc := map[string]any{
		"ok": true,
		"result": map[string]any{
			"worktrees": []map[string]any{
				{
					"displayName": "bot-home",
					"agents": []map[string]any{
						{"orcaSessionId": sidIdle1, "agentType": "antigravity", "state": "done", "mainAgent": map[string]any{"state": "done"}, "children": []any{}},
						{"orcaSessionId": sidIdle2, "agentType": "antigravity", "state": "idle", "mainAgent": map[string]any{"state": "idle"}, "children": []any{}},
						{"orcaSessionId": sidWorking, "agentType": "antigravity", "state": "working", "toolName": "execute", "mainAgent": map[string]any{"state": "working"}},
						{"orcaSessionId": sidChildBusy, "agentType": "antigravity", "state": "done", "mainAgent": map[string]any{"state": "done"}, "children": []map[string]any{{"id": "c1", "state": "working", "membership": "live"}}},
						{"orcaSessionId": sidUnknownState, "agentType": "antigravity", "state": "approval"},
						// Notice sidSelf and sidAncestor even report "done" in Orca to prove PID/ancestor guards block them independently!
						{"orcaSessionId": sidSelf, "agentType": "antigravity", "state": "done", "mainAgent": map[string]any{"state": "done"}},
						{"orcaSessionId": sidAncestor, "agentType": "antigravity", "state": "done", "mainAgent": map[string]any{"state": "done"}},
						{"orcaSessionId": sidFreshIdle, "agentType": "antigravity", "state": "done", "mainAgent": map[string]any{"state": "done"}},
					},
				},
			},
		},
	}
	orcaJSONBytes, err := json.Marshal(orcaDoc)
	if err != nil {
		t.Fatal(err)
	}
	orcaJSON := string(orcaJSONBytes)

	var killed []int
	attachMocks := func(app *App) {
		app.InspectAgyProcesses = func(time.Time) agyProcessSummary {
			return agyProcessSummary{Running: len(procs), RunningACP: len(procs) - 1, Stale: 9, StaleACP: 8}
		}
		app.OrcaExec = func(args []string) (string, string, int, error) {
			return orcaJSON, "", 0, nil
		}
		app.AgyRecoveryOps = &agyRecoveryOps{
			SelfPID: 3001,
			// 3001 (self) -> 3999 (shell) -> 3002 (ancestor agy acp) -> 1
			ParentPIDMap: func() (map[int]int, error) {
				return map[int]int{3001: 3999, 3999: 3002, 3002: 1}, nil
			},
			ListAgyProcs: func() ([]parsedPsEntry, error) {
				out := make([]parsedPsEntry, len(procs))
				copy(out, procs)
				return out, nil
			},
			TerminatePID: func(pid int) error {
				killed = append(killed, pid)
				return nil
			},
		}
	}

	// 1. Default `status` is strictly read-only (recovery OFF by default).
	defApp, _, _ := env.app("")
	attachMocks(defApp)
	if code := defApp.Run([]string{"status"}); code != 0 {
		t.Fatalf("default status exit=%d", code)
	}
	if len(killed) != 0 {
		t.Fatalf("default status must never terminate any process, killed=%v", killed)
	}

	// 2. Flag validation guards (`--dry-run` without `--recover-idle-agy`, `--fix --dry-run`, `rotate --dry-run`).
	for _, badArgs := range [][]string{
		{"status", "--dry-run"},
		{"status", "--fix", "--recover-idle-agy", "--dry-run"},
		{"rotate", "--dry-run"},
		{"rotate", "--watch", "--recover-idle-agy", "--dry-run"},
	} {
		valApp, _, _ := env.app("")
		attachMocks(valApp)
		if code := valApp.Run(badArgs); code != 2 {
			t.Fatalf("expected usage error (2) for %v, got %d", badArgs, code)
		}
	}

	// 3. `--recover-idle-agy --dry-run` classifies all 9 stale sessions accurately and kills ZERO processes.
	dryApp, dryOut, dryErr := env.app("")
	attachMocks(dryApp)
	if code := dryApp.Run([]string{"status", "--recover-idle-agy", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("status --recover-idle-agy --dry-run exit=%d err=%s", code, dryErr)
	}
	if len(killed) != 0 {
		t.Fatalf("--dry-run must never terminate any process, killed=%v", killed)
	}
	var dryStatus struct {
		AgyRecovery agyRecoveryReport `json:"agy_recovery"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, dryOut).Data, &dryStatus); err != nil {
		t.Fatal(err)
	}
	rep := dryStatus.AgyRecovery
	if !rep.DryRun || rep.InspectedStale != 9 || rep.WouldTerminate != 2 || rep.Terminated != 0 || rep.Skipped != 7 {
		t.Fatalf("unexpected dry-run recovery summary: %+v", rep)
	}
	wantByPID := map[int]struct{ action, reason string }{
		1001: {"would_terminate", "confirmed_idle"},
		1002: {"would_terminate", "confirmed_idle"},
		2001: {"skipped", "working"},
		2002: {"skipped", "active_children"},
		2003: {"skipped", "unknown_state"},
		2004: {"skipped", "unknown_session"},
		2005: {"skipped", "not_orca_acp"},
		3001: {"skipped", "self_pid"},
		3002: {"skipped", "ancestor_pid"},
	}
	if len(rep.Sessions) != len(wantByPID) {
		t.Fatalf("sessions len = %d, want %d: %+v", len(rep.Sessions), len(wantByPID), rep.Sessions)
	}
	for _, s := range rep.Sessions {
		want, ok := wantByPID[s.PID]
		if !ok {
			t.Fatalf("unexpected PID %d in recovery sessions (post-switch PID 4001 must not appear)", s.PID)
		}
		if s.Action != want.action || s.Reason != want.reason {
			t.Errorf("PID %d got (%s, %s), want (%s, %s)", s.PID, s.Action, s.Reason, want.action, want.reason)
		}
	}

	// 4. Live `status --recover-idle-agy` terminates ONLY confirmed-idle pre-switch PIDs [1001, 1002]!
	liveApp, liveOut, liveErr := env.app("")
	attachMocks(liveApp)
	if code := liveApp.Run([]string{"status", "--recover-idle-agy"}); code != 0 {
		t.Fatalf("status --recover-idle-agy exit=%d err=%s", code, liveErr)
	}
	if !reflect.DeepEqual(killed, []int{1001, 1002}) {
		t.Fatalf("terminated PIDs = %v, want [1001 1002]", killed)
	}
	if !strings.Contains(liveOut.String(), "terminated 2 confirmed-idle pre-switch `agy acp` session(s)") {
		t.Fatalf("missing recovery summary in status text:\n%s", liveOut.String())
	}

	// 5. Orca CLI unavailable -> fails closed (kills NOTHING).
	killed = nil
	unavailApp, unavailOut, _ := env.app("")
	attachMocks(unavailApp)
	unavailApp.OrcaExec = func([]string) (string, string, int, error) {
		return "", "runtime_unavailable", 1, errors.New("exit 1")
	}
	if code := unavailApp.Run([]string{"status", "--recover-idle-agy", "--json"}); code != 0 {
		t.Fatalf("status with orca unavailable exit=%d", code)
	}
	if len(killed) != 0 {
		t.Fatalf("orca unavailable must fail closed without killing any PID, killed=%v", killed)
	}
	var unavailData struct {
		AgyRecovery agyRecoveryReport `json:"agy_recovery"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, unavailOut).Data, &unavailData); err != nil {
		t.Fatal(err)
	}
	if unavailData.AgyRecovery.OrcaAvailable || unavailData.AgyRecovery.Terminated != 0 {
		t.Fatalf("expected orca_available=false and terminated=0, got %+v", unavailData.AgyRecovery)
	}

	// 6. TOCTOU race protection: if a session transitions from `done` to `working` on the pre-SIGTERM recheck, skip safely!
	killed = nil
	orcaCalls := 0
	raceApp, _, _ := env.app("")
	attachMocks(raceApp)
	raceApp.OrcaExec = func([]string) (string, string, int, error) {
		orcaCalls++
		if orcaCalls == 1 {
			return orcaJSON, "", 0, nil
		}
		// Second call (pre-SIGTERM recheck for PID 1001): sidIdle1 just started working, sidIdle2 remains idle!
		busyDoc := strings.Replace(orcaJSON, `"orcaSessionId":"`+sidIdle1+`","state":"done"`, `"orcaSessionId":"`+sidIdle1+`","state":"working"`, 1)
		// Also handle map key order by unmarshaling cleanly.
		var parsed map[string]any
		_ = json.Unmarshal([]byte(orcaJSON), &parsed)
		wts := parsed["result"].(map[string]any)["worktrees"].([]any)
		ags := wts[0].(map[string]any)["agents"].([]any)
		ags[0].(map[string]any)["state"] = "working"
		b, _ := json.Marshal(parsed)
		_ = busyDoc
		return string(b), "", 0, nil
	}
	if code := raceApp.Run([]string{"status", "--recover-idle-agy"}); code != 0 {
		t.Fatalf("race status exit=%d", code)
	}
	if !reflect.DeepEqual(killed, []int{1002}) {
		t.Fatalf("expected TOCTOU-busy PID 1001 skipped and only PID 1002 killed, got %v", killed)
	}

	// 7. `rotate --force --recover-idle-agy` switches account and immediately recovers confirmed-idle sessions.
	killed = nil
	rotApp, rotOut, rotErr := env.app("")
	attachMocks(rotApp)
	rotApp.UsageFull = &mapFullUsageProvider{
		byID: map[string]usage.Full{
			reg.Accounts[0].ID: {
				Snapshot: usage.Snapshot{Plan: "Ultra"},
				Groups: usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{
					{Name: "Gemini Models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 85}, {Window: "weekly", RemainingPercent: 85}}},
				}},
			},
			reg.Accounts[1].ID: {
				Snapshot: usage.Snapshot{Plan: "Ultra"},
				Groups: usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{
					{Name: "Gemini Models", Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 80}, {Window: "weekly", RemainingPercent: 80}}},
				}},
			},
		},
	}
	if code := rotApp.Run([]string{"rotate", "--target=cli", "--force", "--recover-idle-agy"}); code != 0 {
		t.Fatalf("rotate --recover-idle-agy exit=%d err=%s", code, rotErr)
	}
	if !reflect.DeepEqual(killed, []int{1001, 1002}) {
		t.Fatalf("rotate --recover-idle-agy killed = %v, want [1001 1002]", killed)
	}
	if !strings.Contains(rotOut.String(), "terminated 2 confirmed-idle pre-switch `agy acp` session(s)") {
		t.Fatalf("rotate output missing recovery summary:\n%s", rotOut.String())
	}

	// 8. `rotate --force --recover-idle-agy --dry-run` is strictly read-only (does NOT switch accounts or kill PIDs).
	killed = nil
	regBeforeDry, err := seedApp.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rotDryApp, rotDryOut, rotDryErr := env.app("")
	attachMocks(rotDryApp)
	if code := rotDryApp.Run([]string{"rotate", "--force", "--recover-idle-agy", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("rotate --recover-idle-agy --dry-run exit=%d err=%s", code, rotDryErr)
	}
	if len(killed) != 0 {
		t.Fatalf("rotate --dry-run must not terminate any PID, got %v", killed)
	}
	regAfterDry, err := seedApp.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if regAfterDry.Active != regBeforeDry.Active || !regAfterDry.SwitchedAt.Equal(regBeforeDry.SwitchedAt) {
		t.Fatalf("rotate --dry-run mutated registry: before=%+v after=%+v", regBeforeDry, regAfterDry)
	}
	var rotDryPayload struct {
		Rotated     bool              `json:"rotated"`
		DryRun      bool              `json:"dry_run"`
		AgyRecovery agyRecoveryReport `json:"agy_recovery"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, rotDryOut).Data, &rotDryPayload); err != nil {
		t.Fatal(err)
	}
	if rotDryPayload.Rotated || !rotDryPayload.DryRun || rotDryPayload.AgyRecovery.WouldTerminate != 2 {
		t.Fatalf("unexpected rotate --dry-run payload: %+v", rotDryPayload)
	}

	// 9. PID-reuse (`pid_changed`) and caller environment session-hash protection.
	killed = nil
	listCalls := 0
	pidReuseApp, pidReuseOut, _ := env.app("")
	attachMocks(pidReuseApp)
	pidReuseApp.AgyRecoveryOps.CallerEnv = []string{"ORCA_SESSION_ID=" + sidIdle2}
	pidReuseApp.AgyRecoveryOps.ListAgyProcs = func() ([]parsedPsEntry, error) {
		listCalls++
		out := make([]parsedPsEntry, len(procs))
		copy(out, procs)
		if listCalls >= 2 {
			// Simulate PID 1001 being recycled into a newer process before SIGTERM.
			out[0].StartedAt = postSwitch
		}
		return out, nil
	}
	if code := pidReuseApp.Run([]string{"status", "--recover-idle-agy", "--json"}); code != 0 {
		t.Fatalf("pidReuseApp exit=%d", code)
	}
	if len(killed) != 0 {
		t.Fatalf("expected 0 kills when PID 1001 recycled and PID 1002 matches ORCA_SESSION_ID, got %v", killed)
	}
	var pidReusePayload struct {
		AgyRecovery agyRecoveryReport `json:"agy_recovery"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, pidReuseOut).Data, &pidReusePayload); err != nil {
		t.Fatal(err)
	}
	reasons := map[int]string{}
	for _, s := range pidReusePayload.AgyRecovery.Sessions {
		reasons[s.PID] = s.Reason
	}
	if reasons[1001] != "pid_changed" || reasons[1002] != "ancestor_pid" {
		t.Fatalf("expected PID 1001=pid_changed and PID 1002=ancestor_pid, got %+v", reasons)
	}

	// 10. `switch <acct> --recover-idle-agy` switches account and recovers confirmed-idle sessions.
	killed = nil
	swRecApp, _, swRecErr := env.app("")
	attachMocks(swRecApp)
	if code := swRecApp.Run([]string{"switch", "acct2", "--target=cli", "--recover-idle-agy"}); code != 0 {
		t.Fatalf("switch --recover-idle-agy exit=%d err=%s", code, swRecErr)
	}
	if !reflect.DeepEqual(killed, []int{1001, 1002}) {
		t.Fatalf("switch --recover-idle-agy killed = %v, want [1001 1002]", killed)
	}
}
