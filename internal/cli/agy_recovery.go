// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/registry"
)

var orcaAgySessionHashPattern = regexp.MustCompile(`(?i)orca[/\\](?:agy-sessions|chat-scratch)[/\\]([0-9a-f]{32})(?:$|[/\\\s"'])`)

type agyRecoveryOps struct {
	SelfPID      int
	CallerEnv    []string
	CallerWD     string
	ParentPIDMap func() (map[int]int, error)
	ListAgyProcs func() ([]parsedPsEntry, error)
	TerminatePID func(pid int) error
	Sleep        func(d time.Duration)
}

func (a *App) effectiveAgyRecoveryOps() agyRecoveryOps {
	if a.AgyRecoveryOps != nil {
		ops := *a.AgyRecoveryOps
		if ops.SelfPID <= 0 {
			ops.SelfPID = os.Getpid()
		}
		if ops.ParentPIDMap == nil {
			ops.ParentPIDMap = func() (map[int]int, error) { return map[int]int{}, nil }
		}
		if ops.ListAgyProcs == nil {
			ops.ListAgyProcs = listHostAgyPsEntries
		}
		if ops.TerminatePID == nil {
			ops.TerminatePID = terminateProcessGracefully
		}
		if ops.Sleep == nil {
			ops.Sleep = func(time.Duration) {}
		}
		return ops
	}
	wd, _ := os.Getwd()
	return agyRecoveryOps{
		SelfPID:      os.Getpid(),
		CallerEnv:    os.Environ(),
		CallerWD:     wd,
		ParentPIDMap: hostParentPIDMap,
		ListAgyProcs: listHostAgyPsEntries,
		TerminatePID: terminateProcessGracefully,
		Sleep:        time.Sleep,
	}
}

func listHostAgyPsEntries() ([]parsedPsEntry, error) {
	pids, ok := exactProcessPIDs("agy")
	if !ok || len(pids) == 0 {
		return nil, nil
	}
	raw, err := runPsLstart(pids)
	if err != nil {
		return nil, err
	}
	var out []parsedPsEntry
	for _, line := range strings.Split(raw, "\n") {
		if entry, ok := parsePsLstartEntry(line, time.Local); ok {
			out = append(out, entry)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

func hostParentPIDMap() (map[int]int, error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return map[int]int{}, nil
	}
	out, err := exec.Command("ps", "-axo", "pid=,ppid=").Output()
	if err != nil {
		return nil, err
	}
	parents := make(map[int]int)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) != 2 {
			continue
		}
		pid, pErr := strconv.Atoi(fields[0])
		ppid, ppErr := strconv.Atoi(fields[1])
		if pErr == nil && ppErr == nil && pid > 0 {
			parents[pid] = ppid
		}
	}
	return parents, nil
}

type agyRecoveryEntry struct {
	PID           int       `json:"pid"`
	StartedAt     time.Time `json:"started_at"`
	SessionHash   string    `json:"session_hash,omitempty"`
	OrcaSessionID string    `json:"orca_session_id,omitempty"`
	Worktree      string    `json:"worktree,omitempty"`
	OrcaState     string    `json:"orca_state,omitempty"`
	Action        string    `json:"action"`
	Reason        string    `json:"reason"`
	Error         string    `json:"error,omitempty"`
}

type agyRecoveryReport struct {
	DryRun         bool               `json:"dry_run"`
	SwitchedAt     *time.Time         `json:"switched_at,omitempty"`
	InspectedStale int                `json:"inspected_stale"`
	Terminated     int                `json:"terminated"`
	WouldTerminate int                `json:"would_terminate"`
	Skipped        int                `json:"skipped"`
	Failed         int                `json:"failed,omitempty"`
	OrcaAvailable  bool               `json:"orca_available"`
	OrcaError      string             `json:"orca_error,omitempty"`
	Sessions       []agyRecoveryEntry `json:"sessions,omitempty"`
}

type orcaWorktreePsEnvelope struct {
	OK     bool `json:"ok"`
	Result struct {
		Worktrees []struct {
			DisplayName string              `json:"displayName"`
			Path        string              `json:"path"`
			Agents      []orcaAgentSnapshot `json:"agents"`
		} `json:"worktrees"`
	} `json:"result"`
}

type orcaAgentSnapshot struct {
	PaneKey       string `json:"paneKey"`
	OrcaSessionID string `json:"orcaSessionId"`
	Address       string `json:"address"`
	State         string `json:"state"`
	AgentType     string `json:"agentType"`
	ToolName      string `json:"toolName"`
	MainAgent     *struct {
		State string `json:"state"`
	} `json:"mainAgent"`
	Activity *struct {
		Status string `json:"status"`
	} `json:"activity"`
	Children []struct {
		ID         string `json:"id"`
		Kind       string `json:"kind"`
		State      string `json:"state"`
		Membership string `json:"membership"`
	} `json:"children"`
	WorktreeName string `json:"-"`
}

func orcaSessionHash(orcaSessionID string) string {
	s := strings.TrimSpace(orcaSessionID)
	if strings.HasPrefix(strings.ToLower(s), "orca_session_id:") {
		s = strings.TrimSpace(s[len("orca_session_id:"):])
	}
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:32]
}

func isAgyACPArgs(args string) bool {
	tokens := strings.Fields(args)
	if len(tokens) < 2 {
		return false
	}
	for _, tok := range tokens[1:] {
		if tok == "acp" {
			return true
		}
	}
	return false
}

func extractOrcaAgySessionHash(text string) (string, bool) {
	matches := orcaAgySessionHashPattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return "", false
	}
	canonical := strings.ToLower(matches[0][1])
	for _, m := range matches[1:] {
		if strings.ToLower(m[1]) != canonical {
			return "", false
		}
	}
	return canonical, true
}

func collectAncestorPIDs(selfPID int, includeHostPPID bool, parentMap map[int]int) map[int]bool {
	ancestors := make(map[int]bool)
	cur := parentMap[selfPID]
	if cur <= 0 && includeHostPPID {
		cur = os.Getppid()
	}
	for hops := 0; hops < 64 && cur > 1 && !ancestors[cur]; hops++ {
		ancestors[cur] = true
		next := parentMap[cur]
		if next <= 0 {
			break
		}
		cur = next
	}
	if includeHostPPID {
		if ppid := os.Getppid(); ppid > 1 && ppid != selfPID {
			ancestors[ppid] = true
		}
	}
	return ancestors
}

func collectCallerSessionHashes(env []string, wd string) map[string]bool {
	hashes := make(map[string]bool)
	if h, ok := extractOrcaAgySessionHash(wd); ok {
		hashes[h] = true
	}
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if h, hOK := extractOrcaAgySessionHash(val); hOK {
			hashes[h] = true
		}
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "ORCA_SESSION_ID", "ORCA_AGENT_SESSION_ID":
			if h := orcaSessionHash(val); h != "" {
				hashes[h] = true
			}
		}
	}
	return hashes
}

func (a *App) queryOrcaAgySessions() (map[string][]orcaAgentSnapshot, error) {
	stdout, stderr, code, err := a.runOrcaCLI([]string{"worktree", "ps", "--environment", "local", "--json"})
	if (err != nil || code != 0) && strings.Contains(strings.ToLower(stderr), "environment") {
		stdout, stderr, code, err = a.runOrcaCLI([]string{"worktree", "ps", "--json"})
	}
	if err != nil || code != 0 {
		msg := strings.TrimSpace(stderr)
		if msg == "" && err != nil {
			msg = err.Error()
		}
		if msg == "" {
			msg = fmt.Sprintf("orca worktree ps exited with code %d", code)
		}
		return nil, fmt.Errorf("%s", msg)
	}

	var env orcaWorktreePsEnvelope
	if uErr := json.Unmarshal([]byte(stdout), &env); uErr != nil {
		return nil, fmt.Errorf("invalid orca worktree ps JSON: %w", uErr)
	}
	if !env.OK {
		return nil, fmt.Errorf("orca worktree ps returned ok=false")
	}

	byHash := make(map[string][]orcaAgentSnapshot)
	for _, wt := range env.Result.Worktrees {
		wtName := strings.TrimSpace(wt.DisplayName)
		if wtName == "" && wt.Path != "" {
			wtName = filepath.Base(wt.Path)
		}
		for _, ag := range wt.Agents {
			sid := strings.TrimSpace(ag.OrcaSessionID)
			if sid == "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(ag.Address)), "orca_session_id:") {
				sid = strings.TrimSpace(ag.Address[len("orca_session_id:"):])
			}
			h := orcaSessionHash(sid)
			if h == "" {
				continue
			}
			ag.OrcaSessionID = sid
			ag.WorktreeName = wtName
			byHash[h] = append(byHash[h], ag)
		}
	}
	return byHash, nil
}

func isOrcaConfirmedIdleState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "idle":
		return true
	default:
		return false
	}
}

func isOrcaBusyState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "working", "running", "starting", "thinking", "streaming", "executing", "in_progress", "in-progress", "busy", "stopping", "cancelling":
		return true
	default:
		return false
	}
}

func isOrcaChildFinishedState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "done", "idle", "completed", "exited", "stopped", "failed", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func evaluateOrcaSessionIdle(matches []orcaAgentSnapshot) (idle bool, reason, state, sessionID, worktree string) {
	if len(matches) == 0 {
		return false, "unknown_session", "", "", ""
	}
	sessionID = matches[0].OrcaSessionID
	worktree = matches[0].WorktreeName
	state = strings.TrimSpace(matches[0].State)

	for _, m := range matches {
		if worktree == "" && m.WorktreeName != "" {
			worktree = m.WorktreeName
		}
		if sessionID == "" && m.OrcaSessionID != "" {
			sessionID = m.OrcaSessionID
		}
		mState := strings.TrimSpace(m.State)
		if mState != "" {
			state = mState
		}
		if !strings.EqualFold(strings.TrimSpace(m.AgentType), "antigravity") {
			return false, "unknown_state", state, sessionID, worktree
		}
		if isOrcaBusyState(m.State) ||
			(m.MainAgent != nil && isOrcaBusyState(m.MainAgent.State)) ||
			(m.Activity != nil && isOrcaBusyState(m.Activity.Status)) ||
			strings.TrimSpace(m.ToolName) != "" {
			busyState := mState
			if busyState == "" && m.MainAgent != nil {
				busyState = strings.TrimSpace(m.MainAgent.State)
			}
			if busyState == "" {
				busyState = "working"
			}
			return false, "working", busyState, sessionID, worktree
		}
		for _, ch := range m.Children {
			if strings.EqualFold(strings.TrimSpace(ch.Membership), "live") || !isOrcaChildFinishedState(ch.State) {
				return false, "active_children", valueOr(mState, "working"), sessionID, worktree
			}
		}
		if !isOrcaConfirmedIdleState(m.State) {
			return false, "unknown_state", mState, sessionID, worktree
		}
		if m.MainAgent != nil && strings.TrimSpace(m.MainAgent.State) != "" && !isOrcaConfirmedIdleState(m.MainAgent.State) {
			return false, "unknown_state", strings.TrimSpace(m.MainAgent.State), sessionID, worktree
		}
		if m.Activity != nil && strings.TrimSpace(m.Activity.Status) != "" && !isOrcaConfirmedIdleState(m.Activity.Status) {
			return false, "unknown_state", strings.TrimSpace(m.Activity.Status), sessionID, worktree
		}
	}
	return true, "confirmed_idle", state, sessionID, worktree
}

func (a *App) recoverIdleAgySessions(reg *registry.Registry, dryRun bool) agyRecoveryReport {
	report := agyRecoveryReport{
		DryRun: dryRun,
	}
	switchedAt := registrySwitchTimestamp(reg)
	if switchedAt.IsZero() {
		report.OrcaAvailable = true
		return report
	}
	swCopy := switchedAt
	report.SwitchedAt = &swCopy

	ops := a.effectiveAgyRecoveryOps()
	entries, err := ops.ListAgyProcs()
	if err != nil || len(entries) == 0 {
		report.OrcaAvailable = true
		return report
	}

	var staleEntries []parsedPsEntry
	for _, entry := range entries {
		if !entry.StartedAt.IsZero() && entry.StartedAt.Add(2*time.Second).Before(switchedAt) {
			staleEntries = append(staleEntries, entry)
		}
	}
	sort.Slice(staleEntries, func(i, j int) bool { return staleEntries[i].PID < staleEntries[j].PID })
	report.InspectedStale = len(staleEntries)
	if len(staleEntries) == 0 {
		report.OrcaAvailable = true
		return report
	}

	parentMap, parentErr := ops.ParentPIDMap()
	includeHostPPID := a.AgyRecoveryOps == nil
	ancestorPIDs := collectAncestorPIDs(ops.SelfPID, includeHostPPID, parentMap)
	callerHashes := collectCallerSessionHashes(ops.CallerEnv, ops.CallerWD)

	orcaByHash, orcaErr := a.queryOrcaAgySessions()
	if orcaErr != nil {
		report.OrcaAvailable = false
		report.OrcaError = orcaErr.Error()
	} else {
		report.OrcaAvailable = true
	}

	for _, entry := range staleEntries {
		rec := agyRecoveryEntry{
			PID:       entry.PID,
			StartedAt: entry.StartedAt,
		}
		hash, hasHash := extractOrcaAgySessionHash(entry.Args)
		if hasHash {
			rec.SessionHash = hash
		}

		// 1. Self & ancestor PID protection (never kill caller or caller's ancestors).
		if entry.PID == ops.SelfPID {
			rec.Action = "skipped"
			rec.Reason = "self_pid"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		if ancestorPIDs[entry.PID] {
			rec.Action = "skipped"
			rec.Reason = "ancestor_pid"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		if parentErr != nil && includeHostPPID {
			rec.Action = "skipped"
			rec.Reason = "ancestor_unverified"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		if hasHash && callerHashes[hash] {
			rec.Action = "skipped"
			rec.Reason = "ancestor_pid"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		// 2. Must be an Orca-managed `agy acp` process with a deterministic 32-hex session hash.
		if !isAgyACPArgs(entry.Args) {
			rec.Action = "skipped"
			rec.Reason = "not_orca_acp"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		if !hasHash {
			rec.Action = "skipped"
			rec.Reason = "unknown_session"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		// 3. Require live Orca session state confirmation (`orca worktree ps --json`).
		if !report.OrcaAvailable {
			rec.Action = "skipped"
			rec.Reason = "orca_unavailable"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		idle, reason, state, sid, wt := evaluateOrcaSessionIdle(orcaByHash[hash])
		rec.OrcaSessionID = sid
		rec.Worktree = wt
		rec.OrcaState = state
		if !idle {
			rec.Action = "skipped"
			rec.Reason = reason
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		// 4. Confirmed-idle pre-switch Orca `agy acp` process.
		if dryRun {
			rec.Action = "would_terminate"
			rec.Reason = "confirmed_idle"
			report.WouldTerminate++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		// 5. Re-verify PID identity and Orca idle state right before SIGTERM to guard against TOCTOU races.
		freshProcs, fErr := ops.ListAgyProcs()
		if fErr != nil {
			rec.Action = "skipped"
			rec.Reason = "pid_recheck_failed"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		stillMatches := false
		pidFound := false
		for _, cur := range freshProcs {
			if cur.PID != entry.PID {
				continue
			}
			pidFound = true
			curHash, curOK := extractOrcaAgySessionHash(cur.Args)
			if curOK && curHash == hash && isAgyACPArgs(cur.Args) && cur.StartedAt.Equal(entry.StartedAt) {
				stillMatches = true
			}
			break
		}
		if !pidFound {
			rec.Action = "skipped"
			rec.Reason = "already_exited"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		if !stillMatches {
			rec.Action = "skipped"
			rec.Reason = "pid_changed"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		if freshOrca, reErr := a.queryOrcaAgySessions(); reErr != nil {
			rec.Action = "skipped"
			rec.Reason = "orca_unavailable"
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		} else if stillIdle, reReason, reState, _, _ := evaluateOrcaSessionIdle(freshOrca[hash]); !stillIdle {
			rec.OrcaState = reState
			rec.Action = "skipped"
			rec.Reason = reReason
			report.Skipped++
			report.Sessions = append(report.Sessions, rec)
			continue
		}

		if kErr := ops.TerminatePID(entry.PID); kErr != nil {
			rec.Action = "failed"
			rec.Reason = "kill_error"
			rec.Error = kErr.Error()
			report.Failed++
			report.Sessions = append(report.Sessions, rec)
			continue
		}
		rec.Action = "terminated"
		rec.Reason = "confirmed_idle"
		report.Terminated++
		report.Sessions = append(report.Sessions, rec)
	}

	if !dryRun && report.Terminated > 0 {
		ops.Sleep(150 * time.Millisecond)
	}
	return report
}

func (a *App) printAgyRecoveryReport(report agyRecoveryReport) {
	if report.InspectedStale == 0 {
		if report.DryRun {
			fmt.Fprintln(a.Out, "Recovery:   dry-run: no pre-switch agy sessions to inspect")
		} else {
			fmt.Fprintln(a.Out, "Recovery:   no pre-switch agy sessions to recover")
		}
		return
	}
	if report.DryRun {
		fmt.Fprintf(
			a.Out,
			"Recovery:   dry-run: would terminate %d confirmed-idle pre-switch `agy acp` session(s); skipped %d\n",
			report.WouldTerminate,
			report.Skipped,
		)
	} else {
		fmt.Fprintf(
			a.Out,
			"Recovery:   terminated %d confirmed-idle pre-switch `agy acp` session(s) (Orca respawns on next message); skipped %d\n",
			report.Terminated,
			report.Skipped,
		)
	}
	if !report.OrcaAvailable && report.OrcaError != "" {
		fmt.Fprintf(a.Out, "            orca check unavailable (%s); skipped all sessions safely\n", report.OrcaError)
	}
	for _, s := range report.Sessions {
		label := fmt.Sprintf("PID %d", s.PID)
		if s.Worktree != "" {
			label += fmt.Sprintf(" (%s", s.Worktree)
			if s.OrcaState != "" {
				label += ", " + s.OrcaState
			}
			label += ")"
		} else if s.OrcaState != "" {
			label += fmt.Sprintf(" (%s)", s.OrcaState)
		}
		switch s.Action {
		case "would_terminate":
			fmt.Fprintf(a.Out, "            %s -> %s\n", label, a.green("would terminate (confirmed idle)"))
		case "terminated":
			fmt.Fprintf(a.Out, "            %s -> %s\n", label, a.green("terminated (confirmed idle)"))
		case "failed":
			fmt.Fprintf(a.Out, "            %s -> %s (%s)\n", label, a.red("failed"), valueOr(s.Error, s.Reason))
		default:
			fmt.Fprintf(a.Out, "            %s -> %s\n", label, a.yellow("skipped: "+s.Reason))
		}
	}
}
