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
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func mockLaunchctlPrintDoc(label, state, program string, pid int) string {
	pidLine := ""
	if pid > 0 {
		pidLine = fmt.Sprintf("\tpid = %d\n", pid)
	}
	return fmt.Sprintf(`gui/501/%s = {
	active count = 1
	type = LaunchAgent
	state = %s
	program = %s
%s	resource coalition = {
		state = active
	}
}
`, label, state, program, pidLine)
}

func TestServiceStatusAndRestartLaunchAgents(t *testing.T) {
	env := newTestEnv(t, false)
	homeDir := filepath.Join(env.dir, "fake-home")
	launchDir := filepath.Join(homeDir, "Library", "LaunchAgents")
	if err := os.MkdirAll(launchDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{autoswitchLaunchAgentLabel, gatewayLaunchAgentLabel} {
		if err := os.WriteFile(filepath.Join(launchDir, label+".plist"), []byte("<plist/>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	binPath := filepath.Join(env.dir, "bin", "quotaswitch")
	if err := os.MkdirAll(filepath.Dir(binPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	binUpdated := time.Date(2026, 12, 14, 18, 0, 0, 0, time.Local)
	if err := os.Chtimes(binPath, binUpdated, binUpdated); err != nil {
		t.Fatal(err)
	}

	oldStart := binUpdated.Add(-2 * time.Hour)
	newStart := binUpdated.Add(1 * time.Second)
	pids := map[string]int{
		autoswitchLaunchAgentLabel: 78001,
		gatewayLaunchAgentLabel:    78002,
	}
	starts := map[int]time.Time{
		78001: oldStart,
		78002: oldStart,
		91001: newStart,
		91002: newStart,
	}
	var kickstarted []string

	makeOps := func() *serviceOps {
		return &serviceOps{
			GOOS:       "darwin",
			UID:        501,
			UIDSet:     true,
			HomeDir:    homeDir,
			BinaryPath: binPath,
			Sleep:      func(time.Duration) {},
			RunCmd: func(name string, args ...string) (string, string, int, error) {
				if name != "launchctl" {
					t.Fatalf("unexpected command %s %v", name, args)
				}
				switch args[0] {
				case "print":
					target := args[1]
					for _, label := range []string{autoswitchLaunchAgentLabel, gatewayLaunchAgentLabel} {
						if target == "gui/501/"+label {
							return mockLaunchctlPrintDoc(label, "running", binPath, pids[label]), "", 0, nil
						}
					}
					return "", "not found", 113, errors.New("exit 113")
				case "kickstart":
					target := args[len(args)-1]
					kickstarted = append(kickstarted, target)
					switch target {
					case "gui/501/" + autoswitchLaunchAgentLabel:
						pids[autoswitchLaunchAgentLabel] = 91001
						return "service spawned with pid: 91001\n", "", 0, nil
					case "gui/501/" + gatewayLaunchAgentLabel:
						pids[gatewayLaunchAgentLabel] = 91002
						return "service spawned with pid: 91002\n", "", 0, nil
					default:
						return "", "unknown target", 1, errors.New("exit 1")
					}
				default:
					t.Fatalf("unexpected launchctl subcommand %v", args)
					return "", "", 1, nil
				}
			},
			PsLstart: func(queryPIDs []int) (string, error) {
				var lines []string
				for _, pid := range queryPIDs {
					st, ok := starts[pid]
					if !ok {
						continue
					}
					lines = append(lines, fmt.Sprintf("%d %s %s daemon", pid, st.In(time.Local).Format("Mon Jan 2 15:04:05 2006"), binPath))
				}
				return strings.Join(lines, "\n"), nil
			},
		}
	}

	// 1. `service status --json` detects both loaded LaunchAgents as stale prior to restart.
	stApp, stOut, stErr := env.app("")
	stApp.ServiceOps = makeOps()
	stApp.InspectDaemons = func(string) []staleDaemonInfo { return nil }
	if code := stApp.Run([]string{"service", "status", "--json"}); code != 0 {
		t.Fatalf("service status exit=%d err=%s", code, stErr)
	}
	var stReport serviceReport
	if err := json.Unmarshal(decodeTestEnvelope(t, stOut).Data, &stReport); err != nil {
		t.Fatal(err)
	}
	if stReport.Loaded != 2 || len(stReport.Services) != 2 || !stReport.Services[0].Stale || !stReport.Services[1].Stale {
		t.Fatalf("expected 2 stale loaded services before kickstart, got %+v", stReport)
	}

	// 2. `daemon restart --dry-run` previews without calling `launchctl kickstart`.
	dryApp, dryOut, dryErr := env.app("")
	dryApp.ServiceOps = makeOps()
	if code := dryApp.Run([]string{"daemon", "restart", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("daemon restart --dry-run exit=%d err=%s", code, dryErr)
	}
	if len(kickstarted) != 0 {
		t.Fatalf("dry-run must not call launchctl kickstart, got %v", kickstarted)
	}
	var dryReport serviceReport
	if err := json.Unmarshal(decodeTestEnvelope(t, dryOut).Data, &dryReport); err != nil {
		t.Fatal(err)
	}
	if dryReport.WouldRestart != 2 || dryReport.Restarted != 0 {
		t.Fatalf("unexpected dry-run report: %+v", dryReport)
	}

	// 3. `service restart --if-loaded --binary <binPath>` kickstarts both and verifies new PIDs >= binary mtime.
	resApp, resOut, resErr := env.app("")
	resApp.ServiceOps = makeOps()
	if code := resApp.Run([]string{"service", "restart", "--if-loaded", "--binary", binPath}); code != 0 {
		t.Fatalf("service restart exit=%d err=%s out=%s", code, resErr, resOut)
	}
	wantKick := []string{
		"gui/501/" + autoswitchLaunchAgentLabel,
		"gui/501/" + gatewayLaunchAgentLabel,
	}
	if !reflect.DeepEqual(kickstarted, wantKick) {
		t.Fatalf("kickstarted = %v, want %v", kickstarted, wantKick)
	}
	for _, want := range []string{
		"Restarted autoswitch (com.lfan.quotaswitch-autoswitch): PID 78001 -> 91001",
		"Restarted gateway (com.lfan.quotaswitch-gateway): PID 78002 -> 91002",
	} {
		if !strings.Contains(resOut.String(), want) {
			t.Errorf("service restart output missing %q:\n%s", want, resOut.String())
		}
	}
}

func TestServiceRestartEdgeCasesAndGatewayRestart(t *testing.T) {
	env := newTestEnv(t, false)
	homeDir := filepath.Join(env.dir, "fake-home")
	if err := os.MkdirAll(filepath.Join(homeDir, "Library", "LaunchAgents"), 0o700); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(env.dir, "quotaswitch")
	if err := os.WriteFile(binPath, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	binUpdated := time.Date(2026, 12, 14, 18, 30, 0, 0, time.Local)
	_ = os.Chtimes(binPath, binUpdated, binUpdated)

	// 1. Non-macOS (`linux`) with `--if-loaded` exits 0; without `--if-loaded` exits 1.
	linuxApp, _, _ := env.app("")
	linuxApp.InspectDaemons = func(string) []staleDaemonInfo { return nil }
	linuxApp.ServiceOps = &serviceOps{GOOS: "linux", HomeDir: homeDir}
	if code := linuxApp.Run([]string{"service", "restart", "--if-loaded"}); code != 0 {
		t.Fatalf("expected linux --if-loaded exit 0, got %d", code)
	}
	linuxStrict, _, linuxErr := env.app("")
	linuxStrict.InspectDaemons = func(string) []staleDaemonInfo { return nil }
	linuxStrict.ServiceOps = &serviceOps{GOOS: "linux", HomeDir: homeDir}
	if code := linuxStrict.Run([]string{"service", "restart"}); code != 1 || !strings.Contains(linuxErr.String(), "only supported on macOS") {
		t.Fatalf("expected linux strict exit 1, got %d err=%s", code, linuxErr)
	}

	// 2. Unloaded LaunchAgents on macOS: `--if-loaded` exits 0; explicit `gateway restart` without `--if-loaded` exits 1.
	unloadedOps := &serviceOps{
		GOOS:       "darwin",
		UID:        501,
		UIDSet:     true,
		HomeDir:    homeDir,
		BinaryPath: binPath,
		RunCmd: func(string, ...string) (string, string, int, error) {
			return "", "not loaded", 113, errors.New("exit 113")
		},
	}
	uApp, _, _ := env.app("")
	uApp.ServiceOps = unloadedOps
	if code := uApp.Run([]string{"service", "restart", "--if-loaded"}); code != 0 {
		t.Fatalf("unloaded --if-loaded exit=%d, want 0", code)
	}
	gwApp, _, gwErr := env.app("")
	gwApp.ServiceOps = unloadedOps
	if code := gwApp.Run([]string{"gateway", "restart"}); code != 1 || !strings.Contains(gwErr.String(), "no loaded gateway LaunchAgent") {
		t.Fatalf("unloaded gateway restart exit=%d err=%s", code, gwErr)
	}
	// `gateway restart` must reject `--role`.
	badGwApp, _, _ := env.app("")
	badGwApp.ServiceOps = unloadedOps
	if code := badGwApp.Run([]string{"gateway", "restart", "--role=autoswitch"}); code != 2 {
		t.Fatalf("expected gateway restart --role=autoswitch exit 2, got %d", code)
	}

	// 3. Binary mismatch filter (`make install PREFIX=/tmp/staging`) skips host LaunchAgents untouched.
	var kickCalls int
	mismatchApp, _, _ := env.app("")
	mismatchApp.ServiceOps = &serviceOps{
		GOOS:       "darwin",
		UID:        501,
		UIDSet:     true,
		HomeDir:    homeDir,
		BinaryPath: binPath,
		RunCmd: func(_ string, args ...string) (string, string, int, error) {
			if args[0] == "print" && args[1] == "gui/501/"+autoswitchLaunchAgentLabel {
				return mockLaunchctlPrintDoc(autoswitchLaunchAgentLabel, "running", "/opt/homebrew/bin/quotaswitch", 55000), "", 0, nil
			}
			if args[0] == "kickstart" {
				kickCalls++
			}
			return "", "", 113, errors.New("exit 113")
		},
	}
	if code := mismatchApp.Run([]string{"service", "restart", "--if-loaded", "--binary", filepath.Join(env.dir, "staging", "quotaswitch")}); code != 0 {
		t.Fatalf("binary mismatch exit=%d, want 0", code)
	}
	if kickCalls != 0 {
		t.Fatalf("expected 0 kickstarts on binary mismatch, got %d", kickCalls)
	}

	// 4. Stale post-kickstart PID (predating binary mtime) fails verification with exit 1!
	staleStart := binUpdated.Add(-10 * time.Minute)
	failApp, failOut, _ := env.app("")
	failApp.ServiceOps = &serviceOps{
		GOOS:       "darwin",
		UID:        501,
		UIDSet:     true,
		HomeDir:    homeDir,
		BinaryPath: binPath,
		Sleep:      func(time.Duration) {},
		RunCmd: func(_ string, args ...string) (string, string, int, error) {
			if args[0] == "print" && args[1] == "gui/501/"+gatewayLaunchAgentLabel {
				return mockLaunchctlPrintDoc(gatewayLaunchAgentLabel, "running", binPath, 99111), "", 0, nil
			}
			if args[0] == "kickstart" {
				return "service spawned with pid: 99111\n", "", 0, nil
			}
			return "", "", 113, errors.New("exit 113")
		},
		PsLstart: func([]int) (string, error) {
			return fmt.Sprintf("99111 %s %s gateway serve", staleStart.In(time.Local).Format("Mon Jan 2 15:04:05 2006"), binPath), nil
		},
	}
	if code := failApp.Run([]string{"gateway", "restart", "--json"}); code != 1 {
		t.Fatalf("expected verify failure exit 1, got %d out=%s", code, failOut)
	}
	var failReport serviceReport
	if err := json.Unmarshal(decodeTestEnvelope(t, failOut).Data, &failReport); err != nil {
		t.Fatal(err)
	}
	if failReport.Failed != 1 || len(failReport.Services) != 1 || failReport.Services[0].Action != "verify_failed" {
		t.Fatalf("expected verify_failed report, got %+v", failReport)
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
		app.InspectDaemons = func(string) []staleDaemonInfo { return nil }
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
