// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const autoswitchLaunchAgentLabel = "com.lfan.quotaswitch-autoswitch"
const altAutoswitchLaunchAgentLabel = "com.quotaswitch.autoswitch"
const altGatewayLaunchAgentLabel = "com.quotaswitch.gateway"

type serviceOps struct {
	GOOS       string
	UID        int
	UIDSet     bool
	HomeDir    string
	BinaryPath string
	RunCmd     func(name string, args ...string) (stdout, stderr string, exitCode int, err error)
	Stat       func(path string) (os.FileInfo, error)
	PsLstart   func(pids []int) (string, error)
	Sleep      func(d time.Duration)
}

func (a *App) effectiveServiceOps() serviceOps {
	var ops serviceOps
	if a.ServiceOps != nil {
		ops = *a.ServiceOps
	}
	if ops.GOOS == "" {
		ops.GOOS = runtime.GOOS
	}
	if !ops.UIDSet && ops.UID == 0 {
		ops.UID = os.Getuid()
	}
	if ops.HomeDir == "" {
		ops.HomeDir, _ = os.UserHomeDir()
	}
	if ops.BinaryPath == "" {
		ops.BinaryPath, _ = a.executablePath()
	}
	if ops.RunCmd == nil {
		ops.RunCmd = runHostCommand
	}
	if ops.Stat == nil {
		ops.Stat = os.Stat
	}
	if ops.PsLstart == nil {
		ops.PsLstart = runPsLstart
	}
	if ops.Sleep == nil {
		ops.Sleep = time.Sleep
	}
	return ops
}

func runHostCommand(name string, args ...string) (string, string, int, error) {
	cmd := exec.Command(name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			code = 1
		}
	}
	return outBuf.String(), errBuf.String(), code, err
}

type serviceEntryReport struct {
	Role            string     `json:"role"`
	Label           string     `json:"label"`
	PlistPath       string     `json:"plist_path,omitempty"`
	PlistExists     bool       `json:"plist_exists"`
	Loaded          bool       `json:"loaded"`
	State           string     `json:"state,omitempty"`
	Binary          string     `json:"binary,omitempty"`
	BinaryUpdatedAt *time.Time `json:"binary_updated_at,omitempty"`
	OldPID          int        `json:"old_pid,omitempty"`
	PID             int        `json:"pid,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	Stale           bool       `json:"stale"`
	Action          string     `json:"action,omitempty"`
	Verified        bool       `json:"verified"`
	Error           string     `json:"error,omitempty"`
}

type serviceReport struct {
	Platform     string               `json:"platform"`
	Supported    bool                 `json:"supported"`
	DryRun       bool                 `json:"dry_run,omitempty"`
	RoleFilter   string               `json:"role"`
	BinaryFilter string               `json:"binary_filter,omitempty"`
	Loaded       int                  `json:"loaded"`
	Restarted    int                  `json:"restarted"`
	WouldRestart int                  `json:"would_restart,omitempty"`
	Verified     int                  `json:"verified"`
	Failed       int                  `json:"failed,omitempty"`
	Services     []serviceEntryReport `json:"services"`
	StaleDaemons []staleDaemonInfo    `json:"stale_daemons,omitempty"`
}

func (a *App) cmdService(args []string) int {
	if len(args) == 0 {
		if a.JSON {
			return a.usageFor("service", "expected status or restart")
		}
		return a.printCommandHelp("service")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		if len(rest) > 0 {
			return a.usageFor("service", "help takes no extra arguments")
		}
		return a.printCommandHelp("service")
	case "status":
		a.Command = "service.status"
		return a.cmdServiceStatus(rest)
	case "restart":
		a.Command = "service.restart"
		return a.cmdServiceRestart(rest)
	default:
		return a.usageFor("service", "unknown service subcommand %q (expected status or restart)", sub)
	}
}

func normalizeServiceRole(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "all":
		return "all", true
	case "autoswitch", "rotate":
		return "autoswitch", true
	case "gateway":
		return "gateway", true
	default:
		return "", false
	}
}

func (a *App) cmdServiceStatus(args []string) int {
	fs := a.newFlagSet("service")
	roleFlag := fs.String("role", "all", "service role: all, autoswitch, or gateway")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("service", "service status takes no positional arguments")
	}
	role, ok := normalizeServiceRole(*roleFlag)
	if !ok {
		return a.usageFor("service", "role must be 'all', 'autoswitch', or 'gateway'")
	}

	ops := a.effectiveServiceOps()
	report := a.inspectServices(ops, role)
	if a.JSON {
		return a.okJSON(report)
	}

	if !report.Supported {
		fmt.Fprintf(a.Out, "Platform %s does not use macOS LaunchAgents.\n", report.Platform)
		for _, d := range report.StaleDaemons {
			fmt.Fprintf(a.Out, "Daemon: %s\n", a.yellow(staleDaemonWarningText(d)))
		}
		return 0
	}
	if len(report.Services) == 0 {
		fmt.Fprintln(a.Out, "No QuotaSwitch LaunchAgents installed or loaded.")
		return 0
	}
	for _, svc := range report.Services {
		stateText := "not loaded"
		if svc.Loaded {
			stateText = valueOr(svc.State, "loaded")
			if svc.PID > 0 {
				stateText = fmt.Sprintf("%s (PID %d)", stateText, svc.PID)
			}
			if svc.Stale {
				stateText += " " + a.yellow("[stale: predates binary update]")
			} else if svc.Verified {
				stateText += " " + a.green("[up to date]")
			}
		}
		fmt.Fprintf(a.Out, "%-11s %-36s %s\n", svc.Role+":", svc.Label, stateText)
	}
	return 0
}

func (a *App) cmdServiceRestart(args []string) int {
	return a.runServiceRestartWithCommand("service", args)
}

func (a *App) runServiceRestartWithCommand(cmdName string, args []string) int {
	fs := a.newFlagSet(cmdName)
	roleFlag := fs.String("role", "all", "service role: all, autoswitch, or gateway")
	ifLoaded := fs.Bool("if-loaded", false, "exit 0 when LaunchAgents are not loaded or on non-macOS hosts")
	binaryFilter := fs.String("binary", "", "only restart LaunchAgents whose program matches this binary path")
	dryRun := fs.Bool("dry-run", false, "preview loaded LaunchAgents that would be kickstarted without restarting them")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor(cmdName, "%s restart takes no positional arguments", cmdName)
	}
	role, ok := normalizeServiceRole(*roleFlag)
	if !ok {
		return a.usageFor(cmdName, "role must be 'all', 'autoswitch', or 'gateway'")
	}

	ops := a.effectiveServiceOps()
	if ops.GOOS != "darwin" {
		report := serviceReport{
			Platform:     ops.GOOS,
			Supported:    false,
			DryRun:       *dryRun,
			RoleFilter:   role,
			BinaryFilter: strings.TrimSpace(*binaryFilter),
			Services:     []serviceEntryReport{},
			StaleDaemons: a.inspectStaleDaemons(),
		}
		if *ifLoaded || *dryRun {
			if a.JSON {
				return a.okJSON(report)
			}
			return 0
		}
		return a.failCode(
			"unsupported_platform",
			"Pass --if-loaded in cross-platform scripts, or restart your system service manager directly.",
			"LaunchAgent restart is only supported on macOS (current platform: %s)",
			ops.GOOS,
		)
	}

	report := a.restartLaunchAgents(ops, role, strings.TrimSpace(*binaryFilter), *dryRun)
	if report.Failed > 0 {
		if a.JSON {
			_ = a.emitJSONExit(1, report)
			return 1
		}
		for _, svc := range report.Services {
			a.printServiceRestartLine(svc, *dryRun)
		}
		return a.failCode(
			"service_restart_failed",
			"Check `launchctl print gui/$(id -u)/<label>` and ~/Library/Application Support/quotaswitch/*.err.log.",
			"%d LaunchAgent(s) failed to restart or failed binary mtime verification",
			report.Failed,
		)
	}

	if report.Loaded == 0 && !*ifLoaded && !*dryRun && role != "all" {
		return a.failCode(
			"service_not_loaded",
			"Enable the service first (e.g. `quotaswitch gateway enable` or `./scripts/install-autoswitch-service.sh`) or pass --if-loaded.",
			"no loaded %s LaunchAgent found",
			role,
		)
	}

	if a.JSON {
		return a.okJSON(report)
	}
	if *dryRun {
		if report.WouldRestart == 0 {
			fmt.Fprintln(a.Out, "Dry-run: no loaded QuotaSwitch LaunchAgents matched.")
			return 0
		}
		for _, svc := range report.Services {
			a.printServiceRestartLine(svc, true)
		}
		return 0
	}
	if report.Restarted == 0 {
		if !*ifLoaded {
			fmt.Fprintln(a.Out, "No loaded QuotaSwitch LaunchAgents found.")
		}
		return 0
	}
	for _, svc := range report.Services {
		a.printServiceRestartLine(svc, false)
	}
	return 0
}

func (a *App) printServiceRestartLine(svc serviceEntryReport, dryRun bool) {
	switch svc.Action {
	case "would_restart":
		pidDesc := "not running"
		if svc.OldPID > 0 {
			pidDesc = fmt.Sprintf("PID %d", svc.OldPID)
		}
		fmt.Fprintf(a.Out, "Dry-run: would kickstart %s (%s, %s)\n", svc.Role, svc.Label, pidDesc)
	case "restarted":
		if svc.OldPID > 0 {
			fmt.Fprintf(a.Out, "Restarted %s (%s): PID %d -> %d (verified binary mtime)\n", svc.Role, svc.Label, svc.OldPID, svc.PID)
		} else {
			fmt.Fprintf(a.Out, "Restarted %s (%s): PID %d (verified binary mtime)\n", svc.Role, svc.Label, svc.PID)
		}
	case "failed", "verify_failed":
		fmt.Fprintf(a.Err, "warning: %s (%s): %s\n", svc.Role, svc.Label, valueOr(svc.Error, svc.Action))
	}
}

type launchAgentCandidate struct {
	Role      string
	Label     string
	PlistPath string
}

func discoverServiceCandidates(homeDir, roleFilter string, statFn func(string) (os.FileInfo, error)) []launchAgentCandidate {
	if statFn == nil {
		statFn = os.Stat
	}
	launchDir := ""
	if homeDir != "" {
		launchDir = filepath.Join(homeDir, "Library", "LaunchAgents")
	}

	byRole := map[string][]string{
		"autoswitch": {autoswitchLaunchAgentLabel, altAutoswitchLaunchAgentLabel},
		"gateway":    {gatewayLaunchAgentLabel, altGatewayLaunchAgentLabel},
	}
	seen := map[string]bool{
		autoswitchLaunchAgentLabel:    true,
		altAutoswitchLaunchAgentLabel: true,
		gatewayLaunchAgentLabel:       true,
		altGatewayLaunchAgentLabel:    true,
	}

	if launchDir != "" {
		if entries, err := os.ReadDir(launchDir); err == nil {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			for _, name := range names {
				if !strings.HasSuffix(name, ".plist") {
					continue
				}
				lower := strings.ToLower(name)
				if !strings.Contains(lower, "quotaswitch") && !strings.Contains(lower, "agy-auth") {
					continue
				}
				label := strings.TrimSuffix(name, ".plist")
				if seen[label] {
					continue
				}
				switch {
				case strings.Contains(lower, "autoswitch") || strings.Contains(lower, "rotate"):
					seen[label] = true
					byRole["autoswitch"] = append(byRole["autoswitch"], label)
				case strings.Contains(lower, "gateway"):
					seen[label] = true
					byRole["gateway"] = append(byRole["gateway"], label)
				}
			}
		}
	}

	var roles []string
	switch roleFilter {
	case "autoswitch":
		roles = []string{"autoswitch"}
	case "gateway":
		roles = []string{"gateway"}
	default:
		roles = []string{"autoswitch", "gateway"}
	}

	var out []launchAgentCandidate
	for _, r := range roles {
		for _, label := range byRole[r] {
			plist := ""
			if launchDir != "" {
				plist = filepath.Join(launchDir, label+".plist")
			}
			out = append(out, launchAgentCandidate{
				Role:      r,
				Label:     label,
				PlistPath: plist,
			})
		}
	}
	return out
}

type parsedLaunchctlPrint struct {
	State   string
	Program string
	PID     int
}

func parseLaunchctlPrintOutput(raw string) parsedLaunchctlPrint {
	var res parsedLaunchctlPrint
	inSubBlock := 0
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Track nested `{ ... }` blocks inside `gui/<uid>/<label> = { ... }` so we
		// read top-level `state = running` and `pid = <N>` rather than coalition state.
		if strings.HasSuffix(trimmed, "{") {
			inSubBlock++
			continue
		}
		if trimmed == "}" {
			if inSubBlock > 0 {
				inSubBlock--
			}
			continue
		}
		if inSubBlock != 1 {
			continue
		}
		key, val, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "state":
			res.State = val
		case "program":
			res.Program = val
		case "pid":
			if pid, err := strconv.Atoi(val); err == nil && pid > 0 {
				res.PID = pid
			}
		}
	}
	return res
}

func parseKickstartPID(raw string) int {
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		for i := len(fields) - 1; i >= 0; i-- {
			tok := strings.Trim(fields[i], ".,;:()")
			if pid, err := strconv.Atoi(tok); err == nil && pid > 0 {
				return pid
			}
		}
	}
	return 0
}

func (a *App) inspectServices(ops serviceOps, roleFilter string) serviceReport {
	report := serviceReport{
		Platform:     ops.GOOS,
		Supported:    ops.GOOS == "darwin",
		RoleFilter:   roleFilter,
		Services:     []serviceEntryReport{},
		StaleDaemons: a.inspectStaleDaemons(),
	}
	if ops.GOOS != "darwin" {
		return report
	}
	domain := fmt.Sprintf("gui/%d", ops.UID)
	candidates := discoverServiceCandidates(ops.HomeDir, roleFilter, ops.Stat)
	for _, c := range candidates {
		plistExists := false
		if c.PlistPath != "" {
			if info, err := ops.Stat(c.PlistPath); err == nil && !info.IsDir() {
				plistExists = true
			}
		}
		stdout, _, code, err := ops.RunCmd("launchctl", "print", domain+"/"+c.Label)
		loaded := err == nil && code == 0
		if !loaded && !plistExists {
			continue
		}
		entry := serviceEntryReport{
			Role:        c.Role,
			Label:       c.Label,
			PlistPath:   c.PlistPath,
			PlistExists: plistExists,
			Loaded:      loaded,
		}
		if loaded {
			report.Loaded++
			parsed := parseLaunchctlPrintOutput(stdout)
			entry.State = parsed.State
			entry.PID = parsed.PID
			entry.Binary = valueOr(parsed.Program, ops.BinaryPath)
			if entry.Binary != "" {
				if info, sErr := ops.Stat(entry.Binary); sErr == nil && info != nil {
					mt := info.ModTime()
					entry.BinaryUpdatedAt = &mt
				}
			}
			if entry.PID > 0 {
				if psRaw, pErr := ops.PsLstart([]int{entry.PID}); pErr == nil {
					if psEntry, ok := parseFirstPsEntry(psRaw, time.Local); ok {
						st := psEntry.StartedAt
						entry.StartedAt = &st
						if entry.BinaryUpdatedAt != nil {
							if st.Add(2 * time.Second).Before(*entry.BinaryUpdatedAt) {
								entry.Stale = true
							} else {
								entry.Verified = true
								report.Verified++
							}
						}
					}
				}
			}
		}
		report.Services = append(report.Services, entry)
	}
	return report
}

func (a *App) restartLaunchAgents(ops serviceOps, roleFilter, binaryFilter string, dryRun bool) serviceReport {
	report := serviceReport{
		Platform:     ops.GOOS,
		Supported:    true,
		DryRun:       dryRun,
		RoleFilter:   roleFilter,
		BinaryFilter: binaryFilter,
		Services:     []serviceEntryReport{},
	}
	domain := fmt.Sprintf("gui/%d", ops.UID)
	candidates := discoverServiceCandidates(ops.HomeDir, roleFilter, ops.Stat)

	for _, c := range candidates {
		plistExists := false
		if c.PlistPath != "" {
			if info, err := ops.Stat(c.PlistPath); err == nil && !info.IsDir() {
				plistExists = true
			}
		}
		target := domain + "/" + c.Label
		stdout, _, code, err := ops.RunCmd("launchctl", "print", target)
		loaded := err == nil && code == 0
		if !loaded {
			if plistExists {
				report.Services = append(report.Services, serviceEntryReport{
					Role:        c.Role,
					Label:       c.Label,
					PlistPath:   c.PlistPath,
					PlistExists: true,
					Loaded:      false,
					Action:      "not_loaded",
				})
			}
			continue
		}

		parsed := parseLaunchctlPrintOutput(stdout)
		verifyBin := parsed.Program
		if binaryFilter != "" && verifyBin != "" && !sameExecutablePath(verifyBin, binaryFilter) {
			report.Services = append(report.Services, serviceEntryReport{
				Role:        c.Role,
				Label:       c.Label,
				PlistPath:   c.PlistPath,
				PlistExists: plistExists,
				Loaded:      true,
				State:       parsed.State,
				Binary:      verifyBin,
				OldPID:      parsed.PID,
				PID:         parsed.PID,
				Action:      "skipped_binary_mismatch",
			})
			continue
		}

		report.Loaded++
		if verifyBin == "" {
			if binaryFilter != "" {
				verifyBin = binaryFilter
			} else {
				verifyBin = ops.BinaryPath
			}
		}
		entry := serviceEntryReport{
			Role:        c.Role,
			Label:       c.Label,
			PlistPath:   c.PlistPath,
			PlistExists: plistExists,
			Loaded:      true,
			State:       parsed.State,
			Binary:      verifyBin,
			OldPID:      parsed.PID,
		}

		var binModTime time.Time
		if verifyBin != "" {
			if info, sErr := ops.Stat(verifyBin); sErr == nil && info != nil {
				binModTime = info.ModTime()
				mt := binModTime
				entry.BinaryUpdatedAt = &mt
			}
		}

		if dryRun {
			entry.PID = parsed.PID
			entry.Action = "would_restart"
			report.WouldRestart++
			report.Services = append(report.Services, entry)
			continue
		}

		kOut, kErr, kCode, runErr := ops.RunCmd("launchctl", "kickstart", "-k", "-p", target)
		if runErr != nil || kCode != 0 {
			msg := strings.TrimSpace(kErr)
			if msg == "" {
				msg = strings.TrimSpace(kOut)
			}
			if msg == "" && runErr != nil {
				msg = runErr.Error()
			}
			entry.Action = "failed"
			entry.Error = fmt.Sprintf("launchctl kickstart failed (exit %d): %s", kCode, msg)
			report.Failed++
			report.Services = append(report.Services, entry)
			continue
		}

		kickPID := parseKickstartPID(kOut)
		verified, newPID, startedAt, verifyErr := verifyKickstartedService(ops, target, verifyBin, entry.OldPID, kickPID, binModTime)
		entry.PID = newPID
		if !startedAt.IsZero() {
			st := startedAt
			entry.StartedAt = &st
		}
		if !verified {
			entry.Action = "verify_failed"
			entry.Verified = false
			entry.Stale = true
			entry.Error = verifyErr
			report.Failed++
			report.Services = append(report.Services, entry)
			continue
		}

		entry.State = "running"
		entry.Action = "restarted"
		entry.Verified = true
		report.Restarted++
		report.Verified++
		report.Services = append(report.Services, entry)
	}
	return report
}

func verifyKickstartedService(
	ops serviceOps,
	target string,
	verifyBin string,
	oldPID int,
	kickPID int,
	binModTime time.Time,
) (bool, int, time.Time, string) {
	if binModTime.IsZero() {
		return false, 0, time.Time{}, fmt.Sprintf("could not stat binary %q to verify mtime", verifyBin)
	}
	const maxAttempts = 15
	var lastPID int
	var lastStarted time.Time
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			ops.Sleep(200 * time.Millisecond)
		}
		candidatePID := 0
		pOut, _, pCode, pErr := ops.RunCmd("launchctl", "print", target)
		if pErr == nil && pCode == 0 {
			parsed := parseLaunchctlPrintOutput(pOut)
			candidatePID = parsed.PID
		}
		if candidatePID <= 0 && kickPID > 0 {
			candidatePID = kickPID
		}
		if candidatePID <= 0 {
			continue
		}
		lastPID = candidatePID
		if oldPID > 0 && candidatePID == oldPID && attempt+1 < maxAttempts {
			continue
		}
		psRaw, psErr := ops.PsLstart([]int{candidatePID})
		if psErr != nil {
			continue
		}
		psEntry, ok := parseFirstPsEntry(psRaw, time.Local)
		if !ok {
			continue
		}
		lastStarted = psEntry.StartedAt
		if !binModTime.IsZero() && psEntry.StartedAt.Add(2*time.Second).Before(binModTime) {
			if attempt+1 < maxAttempts {
				continue
			}
			return false, candidatePID, psEntry.StartedAt, fmt.Sprintf(
				"running PID %d started at %s, predating binary mtime %s",
				candidatePID,
				psEntry.StartedAt.Local().Format(time.RFC3339),
				binModTime.Local().Format(time.RFC3339),
			)
		}
		if oldPID > 0 && candidatePID == oldPID {
			return false, candidatePID, psEntry.StartedAt, fmt.Sprintf("PID %d did not change after kickstart", candidatePID)
		}
		return true, candidatePID, psEntry.StartedAt, ""
	}
	if lastPID <= 0 {
		return false, 0, time.Time{}, "service did not report a running PID after kickstart"
	}
	return false, lastPID, lastStarted, fmt.Sprintf("could not verify start time for PID %d after kickstart", lastPID)
}

func parseFirstPsEntry(raw string, loc *time.Location) (parsedPsEntry, bool) {
	for _, line := range strings.Split(raw, "\n") {
		if entry, ok := parsePsLstartEntry(line, loc); ok {
			return entry, true
		}
	}
	return parsedPsEntry{}, false
}

func sameExecutablePath(aPath, bPath string) bool {
	cleanA := filepath.Clean(aPath)
	cleanB := filepath.Clean(bPath)
	if cleanA == cleanB {
		return true
	}
	if resA, err := filepath.EvalSymlinks(cleanA); err == nil {
		cleanA = resA
	}
	if resB, err := filepath.EvalSymlinks(cleanB); err == nil {
		cleanB = resB
	}
	return cleanA == cleanB
}
