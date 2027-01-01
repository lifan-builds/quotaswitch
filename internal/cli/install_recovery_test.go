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

func withFastServiceTiming(t *testing.T) {
	t.Helper()
	origSettle := serviceVerifySettle
	origInterval := serviceVerifyInterval
	origTimeout := serviceVerifyTimeout
	origBootInt := serviceBootoutInterval
	origBootTimeout := serviceBootoutTimeout
	serviceVerifySettle = 0
	serviceVerifyInterval = time.Millisecond
	serviceVerifyTimeout = 5 * time.Millisecond
	serviceBootoutInterval = time.Millisecond
	serviceBootoutTimeout = 5 * time.Millisecond
	t.Cleanup(func() {
		serviceVerifySettle = origSettle
		serviceVerifyInterval = origInterval
		serviceVerifyTimeout = origTimeout
		serviceBootoutInterval = origBootInt
		serviceBootoutTimeout = origBootTimeout
	})
}

func TestParseLaunchctlPrintIgnoresNestedCoalitionState(t *testing.T) {
	exConfigSample := `gui/501/com.lfan.quotaswitch-gateway = {
	active count = 0
	path = /Users/test/Library/LaunchAgents/com.lfan.quotaswitch-gateway.plist
	type = LaunchAgent
	state = not running

	program = /opt/homebrew/bin/quotaswitch
	last exit code = 78: EX_CONFIG

	resource coalition = {
		ID = 3232
		state = active
	}
	jetsam coalition = {
		ID = 3233
		state = active
	}
}`
	info := parseLaunchctlPrint(exConfigSample)
	if info.Running() {
		t.Fatalf("expected EX_CONFIG sample not running, got %+v", info)
	}
	if !info.IsEXConfig() {
		t.Fatalf("expected IsEXConfig()=true, got %+v", info)
	}
	if info.State != "not running" || info.PID != 0 || info.LastExitCode == nil || *info.LastExitCode != 78 {
		t.Fatalf("unexpected parsed EX_CONFIG info: %+v", info)
	}
	if info.Path != "/Users/test/Library/LaunchAgents/com.lfan.quotaswitch-gateway.plist" {
		t.Fatalf("path = %q", info.Path)
	}

	runningSample := `gui/501/com.lfan.quotaswitch-gateway = {
	active count = 1
	path = /Users/test/Library/LaunchAgents/com.lfan.quotaswitch-gateway.plist
	state = running
	program = /opt/homebrew/bin/quotaswitch
	pid = 82991
	last exit code = 0
}`
	rInfo := parseLaunchctlPrint(runningSample)
	if !rInfo.Running() || rInfo.PID != 82991 || rInfo.IsEXConfig() {
		t.Fatalf("unexpected running info: %+v", rInfo)
	}
}

func TestBootstrapLaunchAgentRetriesAlreadyBootstrapped(t *testing.T) {
	env := newTestEnv(t, false)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", log)
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(`#!/bin/sh
echo "$*" >> "$CALLS"
case "$1" in
  bootstrap)
    if [ ! -f "$CALLS.ready" ]; then
      : > "$CALLS.ready"
      echo 'Service already bootstrapped' >&2
      exit 5
    fi
    exit 0 ;;
  bootout) exit 0 ;;
  print) exit 113 ;;
esac
exit 2
`), 0o700); err != nil {
		t.Fatal(err)
	}
	withFastServiceTiming(t)
	if err := bootstrapLaunchAgent("gui/501", "com.lfan.quotaswitch-gateway", filepath.Join(env.dir, "gateway.plist")); err != nil {
		t.Fatalf("bootstrap recovery failed: %v", err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); !strings.Contains(got, "bootstrap gui/501 "+filepath.Join(env.dir, "gateway.plist")) || strings.Count(got, "bootstrap gui/501") != 2 || !strings.Contains(got, "bootout gui/501/com.lfan.quotaswitch-gateway") {
		t.Fatalf("launchctl calls = %q", got)
	}
}

func TestServiceLaunchAgents(t *testing.T) {
	withFastServiceTiming(t)
	env := newTestEnv(t, false)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("CALLS", log)
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(`#!/bin/sh
case "$1" in
  print)
    if [ "$UNLOADED" = yes ]; then exit 113; fi
    case "$2" in
      */com.lfan.quotaswitch-*)
        printf 'gui/501/test = {\n\tstate = running\n\tprogram = /bin/quotaswitch\n\tpid = 4242\n\tlast exit code = 0\n}\n' ;;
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
		run(0, "ops", "service", "restart", "--if-loaded")
		run(1, "ops", "service", "restart")
		return
	}
	t.Setenv("UNLOADED", "yes")
	run(0, "ops", "service", "restart", "--if-loaded")
	run(1, "ops", "service", "restart", "--role=gateway")
	t.Setenv("UNLOADED", "no")
	var status struct{ Data serviceReport }
	if err := json.Unmarshal([]byte(run(0, "ops", "service", "status", "--json")), &status); err != nil || status.Data.Loaded != 2 || status.Data.Running != 2 || status.Data.Unhealthy != 0 {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	textStatus := run(0, "ops", "service", "status")
	if !strings.Contains(textStatus, "running (pid 4242)") {
		t.Fatalf("status text = %q, want running (pid 4242)", textStatus)
	}
	run(0, "ops", "service", "restart", "--dry-run")
	run(0, "ops", "service", "restart", "--if-loaded", "--binary", "/tmp/staging")
	run(0, "ops", "service", "restart", "--if-loaded", "--binary", "/bin/quotaswitch")
	t.Setenv("KICK_EXIT", "7")
	run(7, "ops", "service", "restart", "--role=gateway")
	got, err := os.ReadFile(log)
	prefix := "kickstart -k " + launchctlDomain() + "/"
	want := prefix + autoswitchLaunchAgentLabel + "\n" + strings.Repeat(prefix+gatewayLaunchAgentLabel+"\n", 2)
	if err != nil || string(got) != want {
		t.Fatalf("launchctl calls %q, %v, want %q", got, err, want)
	}
}

func TestServiceStatusDetectsEXConfigAndNonRunning(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS LaunchAgent test")
	}
	withFastServiceTiming(t)
	env := newTestEnv(t, false)
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(`#!/bin/sh
case "$1" in
  print)
    case "$2" in
      */com.lfan.quotaswitch-autoswitch)
        printf 'gui/501/com.lfan.quotaswitch-autoswitch = {\n\tstate = not running\n\tprogram = /opt/homebrew/bin/quotaswitch\n\tlast exit code = 78: EX_CONFIG\n\tresource coalition = {\n\t\tstate = active\n\t}\n}\n' ;;
      */com.lfan.quotaswitch-gateway)
        printf 'gui/501/com.lfan.quotaswitch-gateway = {\n\tstate = running\n\tprogram = /opt/homebrew/bin/quotaswitch\n\tpid = 9001\n\tlast exit code = 0\n}\n' ;;
      *) exit 113 ;;
    esac ;;
  *) exit 2 ;;
esac
`), 0755); err != nil {
		t.Fatal(err)
	}

	app, out, _ := env.app("")
	if code := app.Run([]string{"ops", "service", "status"}); code != 1 {
		t.Fatalf("service status exit = %d, want 1 for EX_CONFIG service; out=%s", code, out)
	}
	text := out.String()
	if !strings.Contains(text, autoswitchLaunchAgentLabel+": EX_CONFIG") {
		t.Fatalf("expected EX_CONFIG status line, got:\n%s", text)
	}
	if !strings.Contains(text, gatewayLaunchAgentLabel+": running (pid 9001)") {
		t.Fatalf("expected running (pid 9001) line, got:\n%s", text)
	}

	appJSON, outJSON, _ := env.app("")
	if code := appJSON.Run([]string{"ops", "service", "status", "--json"}); code != 1 {
		t.Fatalf("service status --json exit = %d, want 1", code)
	}
	var status struct{ Data serviceReport }
	if err := json.Unmarshal(outJSON.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Data.Loaded != 2 || status.Data.Running != 1 || status.Data.Unhealthy != 1 {
		t.Fatalf("unexpected status summary: %+v", status.Data)
	}
	if status.Data.Services[0].Action != "ex_config" || status.Data.Services[0].Running || status.Data.Services[0].LastExitCode == nil || *status.Data.Services[0].LastExitCode != 78 {
		t.Fatalf("unexpected autoswitch entry: %+v", status.Data.Services[0])
	}
	if status.Data.Services[1].Action != "running" || !status.Data.Services[1].Running || status.Data.Services[1].PID != 9001 {
		t.Fatalf("unexpected gateway entry: %+v", status.Data.Services[1])
	}
}

func TestServiceRestartRecoversEXConfigViaBootoutBootstrap(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS LaunchAgent test")
	}
	withFastServiceTiming(t)
	env := newTestEnv(t, false)
	dir := t.TempDir()
	plistDir := filepath.Join(dir, "Library", "LaunchAgents")
	if err := os.MkdirAll(plistDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gwPlist := filepath.Join(plistDir, gatewayLaunchAgentLabel+".plist")
	if err := os.WriteFile(gwPlist, []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(dir, "gw_state")
	if err := os.WriteFile(stateFile, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}
	callsLog := filepath.Join(dir, "calls")
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("STATE_FILE", stateFile)
	t.Setenv("CALLS", callsLog)
	t.Setenv("GW_PLIST", gwPlist)

	// Simulate macOS BTM/LWCR EX_CONFIG after binary replacement:
	// kickstart -k returns 0, but launchctl print reports EX_CONFIG (exit 78).
	// bootout unloads it (exit 113 on print), bootstrap re-registers from plist and reaches running (pid 7777).
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(`#!/bin/sh
IFS= read -r STATE < "$STATE_FILE"
case "$1" in
  print)
    case "$2" in
      */com.lfan.quotaswitch-gateway)
        case "$STATE" in
          initial)
            printf 'gui/501/com.lfan.quotaswitch-gateway = {\n\tpath = %s\n\tstate = running\n\tprogram = /opt/homebrew/bin/quotaswitch\n\tpid = 1111\n\tlast exit code = 0\n}\n' "$GW_PLIST" ;;
          ex_config)
            printf 'gui/501/com.lfan.quotaswitch-gateway = {\n\tpath = %s\n\tstate = spawn scheduled\n\tprogram = /opt/homebrew/bin/quotaswitch\n\tlast exit code = 78: EX_CONFIG\n}\n' "$GW_PLIST" ;;
          unloaded)
            exit 113 ;;
          recovered)
            printf 'gui/501/com.lfan.quotaswitch-gateway = {\n\tpath = %s\n\tstate = running\n\tprogram = /opt/homebrew/bin/quotaswitch\n\tpid = 7777\n\tlast exit code = 0\n}\n' "$GW_PLIST" ;;
        esac ;;
      *) exit 113 ;;
    esac ;;
  kickstart)
    echo "$*" >> "$CALLS"
    echo "ex_config" > "$STATE_FILE"
    exit 0 ;;
  bootout)
    echo "$*" >> "$CALLS"
    echo "unloaded" > "$STATE_FILE"
    exit 0 ;;
  bootstrap)
    echo "$*" >> "$CALLS"
    echo "recovered" > "$STATE_FILE"
    exit 0 ;;
  *) exit 2 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}

	app, out, errOut := env.app("")
	if code := app.Run([]string{"ops", "service", "restart", "--role=gateway", "--json"}); code != 0 {
		t.Fatalf("service restart exit=%d out=%s err=%s", code, out, errOut)
	}
	var rep struct{ Data serviceReport }
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Data.Restarted != 1 || rep.Data.Recovered != 1 || rep.Data.Running != 1 || rep.Data.Failed != 0 {
		t.Fatalf("unexpected restart report: %+v", rep.Data)
	}
	if len(rep.Data.Services) != 1 || !rep.Data.Services[0].Recovered || rep.Data.Services[0].PID != 7777 || rep.Data.Services[0].Action != "recovered" {
		t.Fatalf("unexpected service entry: %+v", rep.Data.Services)
	}
	gotCalls, err := os.ReadFile(callsLog)
	if err != nil {
		t.Fatal(err)
	}
	domain := launchctlDomain()
	target := domain + "/" + gatewayLaunchAgentLabel
	wantCalls := strings.Join([]string{
		"kickstart -k " + target,
		"bootout " + target,
		"bootstrap " + domain + " " + gwPlist,
	}, "\n") + "\n"
	if string(gotCalls) != wantCalls {
		t.Fatalf("launchctl calls:\n%s\nwant:\n%s", gotCalls, wantCalls)
	}

	// If bootout+bootstrap still leaves the service in EX_CONFIG, restart must fail non-zero.
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(`#!/bin/sh
case "$1" in
  print)
    case "$2" in
      */com.lfan.quotaswitch-gateway)
        printf 'gui/501/com.lfan.quotaswitch-gateway = {\n\tpath = %s\n\tstate = not running\n\tprogram = /opt/homebrew/bin/quotaswitch\n\tlast exit code = 78: EX_CONFIG\n}\n' "$GW_PLIST" ;;
      *) exit 113 ;;
    esac ;;
  kickstart|bootout|bootstrap) exit 0 ;;
  *) exit 2 ;;
esac
`), 0o755); err != nil {
		t.Fatal(err)
	}
	failApp, failOut, failErr := env.app("")
	if code := failApp.Run([]string{"ops", "service", "restart", "--role=gateway", "--json"}); code != 1 {
		t.Fatalf("stuck EX_CONFIG restart exit=%d, want 1; out=%s err=%s", code, failOut, failErr)
	}
	var failRep struct{ Data serviceReport }
	if err := json.Unmarshal(failOut.Bytes(), &failRep); err != nil {
		t.Fatal(err)
	}
	if failRep.Data.Failed != 1 || failRep.Data.Restarted != 0 || failRep.Data.Services[0].Action != "failed" {
		t.Fatalf("unexpected failed restart report: %+v", failRep.Data)
	}
}

func makeAgyACPArgsForSession(sessionID string) string {
	h := orcaSessionHash(sessionID)
	return fmt.Sprintf("/opt/homebrew/bin/agy acp --dangerously-skip-permissions --add-dir /Users/test/Library/Application Support/orca/chat-scratch/%s --gemini-dir /Users/test/.gemini --app-data-dir ../Library/Application Support/orca/agy-sessions/%s", h, h)
}

func TestRecoverIdleAgySessionsSafetyInvariants(t *testing.T) {
	env := newTestEnv(t, true)
	seedApp, _, _ := env.app("")
	if code := seedApp.Run([]string{"account", "add", "--alias", "acct1"}); code != 0 {
		t.Fatal("add acct1 failed")
	}
	addSecondAccount(t, env, "acct2@example.com", "sub-2", "ref-2", "acct2")
	swApp, _, _ := env.app("")
	if code := swApp.Run([]string{"switch", "agy", "acct2"}); code != 0 {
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
	if code := defApp.Run([]string{"account", "status"}); code != 0 {
		t.Fatalf("default status exit=%d", code)
	}
	if len(killed) != 0 {
		t.Fatalf("default status must never terminate any process, killed=%v", killed)
	}

	// 2. Flag validation guards (`--dry-run` without `--recover-idle-agy`, `--fix --dry-run`, `rotate --dry-run`).
	for _, badArgs := range [][]string{
		{"account", "status", "--dry-run"},
		{"account", "status", "--fix", "--recover-idle-agy", "--dry-run"},
		{"ops", "rotate", "--dry-run"},
		{"ops", "rotate", "--watch", "--recover-idle-agy", "--dry-run"},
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
	if code := dryApp.Run([]string{"account", "status", "--recover-idle-agy", "--dry-run", "--json"}); code != 0 {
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
	if code := liveApp.Run([]string{"account", "status", "--recover-idle-agy"}); code != 0 {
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
	if code := unavailApp.Run([]string{"account", "status", "--recover-idle-agy", "--json"}); code != 0 {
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

	// 6. `rotate --force --recover-idle-agy` switches account and immediately recovers confirmed-idle sessions.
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
	if code := rotApp.Run([]string{"ops", "rotate", "--target=cli", "--force", "--recover-idle-agy"}); code != 0 {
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
	if code := rotDryApp.Run([]string{"ops", "rotate", "--force", "--recover-idle-agy", "--dry-run", "--json"}); code != 0 {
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

	// 8. Caller environment session-hash protection uses a single sweep snapshot.
	killed = nil
	listCalls := 0
	orcaCalls := 0
	callerEnvApp, callerEnvOut, _ := env.app("")
	attachMocks(callerEnvApp)
	callerEnvApp.AgyRecoveryOps.CallerEnv = []string{"ORCA_SESSION_ID=" + sidIdle2}
	callerEnvApp.AgyRecoveryOps.ListAgyProcs = func() ([]parsedPsEntry, error) {
		listCalls++
		out := make([]parsedPsEntry, len(procs))
		copy(out, procs)
		return out, nil
	}
	callerEnvApp.OrcaExec = func([]string) (string, string, int, error) {
		orcaCalls++
		return orcaJSON, "", 0, nil
	}
	if code := callerEnvApp.Run([]string{"account", "status", "--recover-idle-agy", "--json"}); code != 0 {
		t.Fatalf("callerEnvApp exit=%d", code)
	}
	if !reflect.DeepEqual(killed, []int{1001}) {
		t.Fatalf("expected only PID 1001 killed while PID 1002 matches ORCA_SESSION_ID, got %v", killed)
	}
	if listCalls != 1 || orcaCalls != 1 {
		t.Fatalf("expected single sweep snapshot (listCalls=%d orcaCalls=%d)", listCalls, orcaCalls)
	}
	var callerEnvPayload struct {
		AgyRecovery agyRecoveryReport `json:"agy_recovery"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, callerEnvOut).Data, &callerEnvPayload); err != nil {
		t.Fatal(err)
	}
	reasons := map[int]string{}
	for _, s := range callerEnvPayload.AgyRecovery.Sessions {
		reasons[s.PID] = s.Reason
	}
	if reasons[1001] != "confirmed_idle" || reasons[1002] != "ancestor_pid" {
		t.Fatalf("expected PID 1001=confirmed_idle and PID 1002=ancestor_pid, got %+v", reasons)
	}

	// 10. `switch <acct> --recover-idle-agy` switches account and recovers confirmed-idle sessions.
	killed = nil
	swRecApp, _, swRecErr := env.app("")
	attachMocks(swRecApp)
	if code := swRecApp.Run([]string{"switch", "agy", "acct2", "--target=cli", "--recover-idle-agy"}); code != 0 {
		t.Fatalf("switch --recover-idle-agy exit=%d err=%s", code, swRecErr)
	}
	if !reflect.DeepEqual(killed, []int{1001, 1002}) {
		t.Fatalf("switch --recover-idle-agy killed = %v, want [1001 1002]", killed)
	}
}
