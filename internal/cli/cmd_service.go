// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const autoswitchLaunchAgentLabel = "com.lfan.quotaswitch-autoswitch"

var (
	serviceVerifySettle    = 200 * time.Millisecond
	serviceVerifyInterval  = 100 * time.Millisecond
	serviceVerifyTimeout   = 2 * time.Second
	serviceBootoutInterval = 50 * time.Millisecond
	serviceBootoutTimeout  = 1 * time.Second
)

type launchdServiceInfo struct {
	Path         string
	Program      string
	State        string
	PID          int
	LastExitCode *int
	LastExitText string
}

func (i launchdServiceInfo) Running() bool {
	return strings.EqualFold(strings.TrimSpace(i.State), "running") && i.PID > 0
}

func (i launchdServiceInfo) IsEXConfig() bool {
	return (i.LastExitCode != nil && *i.LastExitCode == 78) ||
		strings.Contains(strings.ToUpper(i.LastExitText), "EX_CONFIG")
}

func (i launchdServiceInfo) Crashed() bool {
	return !i.Running() && (i.IsEXConfig() || (i.LastExitCode != nil && *i.LastExitCode != 0))
}

// parseLaunchctlPrint extracts top-level service attributes from `launchctl print`,
// ignoring nested blocks such as `resource coalition` / `jetsam coalition` that
// also contain `state = active`.
func parseLaunchctlPrint(out string) launchdServiceInfo {
	var info launchdServiceInfo
	lines := strings.Split(out, "\n")
	topDepth := 0
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if strings.HasSuffix(trimmed, "{") {
			topDepth = 1
		}
		break
	}

	depth := 0
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "}") {
			depth -= strings.Count(trimmed, "}")
			depth += strings.Count(trimmed, "{")
			if depth < 0 {
				depth = 0
			}
			continue
		}
		if depth == topDepth && !strings.HasSuffix(trimmed, "{") {
			if key, val, ok := strings.Cut(trimmed, " = "); ok {
				key = strings.TrimSpace(key)
				val = strings.TrimSpace(val)
				switch key {
				case "path":
					info.Path = val
				case "program":
					info.Program = val
				case "state":
					info.State = val
				case "pid":
					if pid, err := strconv.Atoi(val); err == nil && pid > 0 {
						info.PID = pid
					}
				case "last exit code":
					info.LastExitText = val
					if code, ok := parseLaunchdExitCode(val); ok {
						info.LastExitCode = &code
					}
				}
			}
		}
		depth += strings.Count(trimmed, "{") - strings.Count(trimmed, "}")
		if depth < 0 {
			depth = 0
		}
	}
	return info
}

func parseLaunchdExitCode(val string) (int, bool) {
	val = strings.TrimSpace(val)
	if val == "" || strings.HasPrefix(val, "(") {
		return 0, false
	}
	numStr := val
	if idx := strings.IndexAny(val, ": \t"); idx >= 0 {
		numStr = val[:idx]
	}
	code, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil {
		return 0, false
	}
	return code, true
}

func describeUnhealthyService(info launchdServiceInfo) string {
	state := strings.TrimSpace(info.State)
	if state == "" {
		state = "unknown"
	}
	parts := []string{"state=" + state}
	if exitText := strings.TrimSpace(info.LastExitText); exitText != "" {
		parts = append(parts, "last exit code="+exitText)
	}
	return strings.Join(parts, ", ")
}

func resolveLaunchAgentPlist(info launchdServiceInfo, label string) string {
	if p := strings.TrimSpace(info.Path); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func exitCodeOf(err error, fallback int) int {
	if e, ok := err.(*exec.ExitError); ok && e.ExitCode() != 0 {
		return e.ExitCode()
	}
	return fallback
}

func formatCmdErr(desc string, err error, out []byte) error {
	msg := strings.TrimSpace(string(out))
	if msg != "" {
		return fmt.Errorf("%s: %v (%s)", desc, err, msg)
	}
	return fmt.Errorf("%s: %v", desc, err)
}

// launchd can briefly retain a job after bootout and reject the next
// bootstrap with status 5. Wait for the old label to disappear, then retry.
func bootstrapLaunchAgent(domain, label, plistPath string) error {
	target := domain + "/" + label
	out, err := exec.Command("launchctl", "bootstrap", domain, plistPath).CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.ToLower(string(out))
	if exitCodeOf(err, 1) != 5 && !strings.Contains(msg, "already bootstrapped") && !strings.Contains(msg, "service already loaded") {
		return formatCmdErr("launchctl bootstrap "+domain+" "+plistPath, err, out)
	}
	_ = exec.Command("launchctl", "bootout", target).Run()
	waitForServiceUnloaded(target)
	retryOut, retryErr := exec.Command("launchctl", "bootstrap", domain, plistPath).CombinedOutput()
	if retryErr != nil {
		return formatCmdErr("launchctl bootstrap "+domain+" "+plistPath, retryErr, retryOut)
	}
	return nil
}

func waitForServiceRunning(target string) (launchdServiceInfo, bool, error) {
	if serviceVerifySettle > 0 {
		time.Sleep(serviceVerifySettle)
	}
	deadline := time.Now().Add(serviceVerifyTimeout)
	var lastInfo launchdServiceInfo
	var lastErr error
	for {
		out, err := exec.Command("launchctl", "print", target).Output()
		if err == nil {
			info := parseLaunchctlPrint(string(out))
			lastInfo = info
			lastErr = nil
			if info.Running() {
				return info, true, nil
			}
			if info.IsEXConfig() {
				return info, false, nil
			}
		} else {
			lastErr = err
		}
		if !time.Now().Before(deadline) {
			return lastInfo, false, lastErr
		}
		if serviceVerifyInterval > 0 {
			time.Sleep(serviceVerifyInterval)
		}
	}
}

func waitForServiceUnloaded(target string) {
	deadline := time.Now().Add(serviceBootoutTimeout)
	for {
		if err := exec.Command("launchctl", "print", target).Run(); err != nil {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		if serviceBootoutInterval > 0 {
			time.Sleep(serviceBootoutInterval)
		}
	}
}

func restartLaunchAgent(domain, label string, beforeInfo launchdServiceInfo) (launchdServiceInfo, bool, int, error) {
	target := domain + "/" + label
	kickOut, kickErr := exec.Command("launchctl", "kickstart", "-k", target).CombinedOutput()
	var postInfo launchdServiceInfo
	if kickErr == nil {
		var running bool
		postInfo, running, _ = waitForServiceRunning(target)
		if running {
			return postInfo, false, 0, nil
		}
	}

	plistPath := resolveLaunchAgentPlist(beforeInfo, label)
	if plistPath == "" || !fileExists(plistPath) {
		if kickErr != nil {
			return postInfo, false, exitCodeOf(kickErr, 1), formatCmdErr("launchctl kickstart -k "+target, kickErr, kickOut)
		}
		return postInfo, false, 1, fmt.Errorf("service did not reach running after kickstart (%s); plist unavailable for bootout+bootstrap", describeUnhealthyService(postInfo))
	}

	_ = exec.Command("launchctl", "bootout", target).Run()
	waitForServiceUnloaded(target)
	if bootErr := bootstrapLaunchAgent(domain, label, plistPath); bootErr != nil {
		return postInfo, false, exitCodeOf(bootErr, 1), bootErr
	}
	postInfo, running, printErr := waitForServiceRunning(target)
	if !running {
		if printErr != nil && postInfo.State == "" {
			return postInfo, false, 1, fmt.Errorf("service did not reach running after bootout+bootstrap: %v", printErr)
		}
		return postInfo, false, 1, fmt.Errorf("service did not reach running after bootout+bootstrap (%s)", describeUnhealthyService(postInfo))
	}
	return postInfo, true, 0, nil
}

type serviceEntryReport struct {
	Role         string `json:"role"`
	Label        string `json:"label"`
	Loaded       bool   `json:"loaded"`
	Running      bool   `json:"running"`
	State        string `json:"state,omitempty"`
	PID          int    `json:"pid,omitempty"`
	LastExitCode *int   `json:"last_exit_code,omitempty"`
	LastExitText string `json:"last_exit_text,omitempty"`
	Recovered    bool   `json:"recovered,omitempty"`
	Action       string `json:"action,omitempty"`
	Error        string `json:"error,omitempty"`
}

func (s *serviceEntryReport) applyInfo(info launchdServiceInfo) {
	s.Running = info.Running()
	s.State = info.State
	s.PID = info.PID
	s.LastExitCode = info.LastExitCode
	s.LastExitText = info.LastExitText
}

type serviceReport struct {
	Platform     string               `json:"platform"`
	Supported    bool                 `json:"supported"`
	DryRun       bool                 `json:"dry_run,omitempty"`
	RoleFilter   string               `json:"role"`
	Loaded       int                  `json:"loaded"`
	Running      int                  `json:"running"`
	Unhealthy    int                  `json:"unhealthy,omitempty"`
	Restarted    int                  `json:"restarted"`
	Recovered    int                  `json:"recovered,omitempty"`
	WouldRestart int                  `json:"would_restart,omitempty"`
	Failed       int                  `json:"failed,omitempty"`
	Services     []serviceEntryReport `json:"services"`
}

func (a *App) cmdService(args []string) int {
	if len(args) == 0 {
		if a.JSON {
			return a.usageFor("service", "expected status or restart")
		}
		return a.printCommandHelp("service")
	}
	switch args[0] {
	case "help", "-h", "--help":
		return a.printCommandHelp("service")
	case "status", "restart":
		a.Command = "service." + args[0]
		return a.runService("service", args[0], args[1:])
	default:
		return a.usageFor("service", "expected status or restart")
	}
}

func (a *App) runService(command, action string, args []string) int {
	fs := a.newFlagSet(command)
	role := "gateway"
	if command == "service" {
		fs.StringVar(&role, "role", "all", "service role: all, autoswitch, or gateway")
	}
	var ifLoaded, dryRun bool
	var binary string
	if action == "restart" {
		fs.BoolVar(&ifLoaded, "if-loaded", false, "skip unloaded services")
		fs.BoolVar(&dryRun, "dry-run", false, "preview restarts")
		fs.StringVar(&binary, "binary", "", "only restart services running this binary")
	}
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 0 {
		return a.usageFor(command, "%s takes no positional arguments", action)
	}
	switch role {
	case "rotate":
		role = "autoswitch"
	case "gateway", "autoswitch", "all":
	default:
		return a.usageFor(command, "role must be 'all', 'autoswitch', or 'gateway'")
	}
	report := serviceReport{Platform: runtime.GOOS, Supported: runtime.GOOS == "darwin", RoleFilter: role, DryRun: dryRun, Services: []serviceEntryReport{}}
	if !report.Supported {
		if action == "restart" && !ifLoaded && !dryRun {
			return a.failCode("unsupported_platform", "", "LaunchAgent restart is only supported on macOS")
		}
		if a.JSON {
			return a.okJSON(report)
		}
		if action == "status" {
			fmt.Fprintf(a.Out, "Platform %s does not use macOS LaunchAgents.\n", runtime.GOOS)
		}
		return 0
	}

	domain := launchctlDomain()
	exit := 0
	for _, svc := range []serviceEntryReport{
		{Role: "autoswitch", Label: autoswitchLaunchAgentLabel},
		{Role: "autoswitch", Label: "com.quotaswitch.autoswitch"},
		{Role: "gateway", Label: gatewayLaunchAgentLabel},
		{Role: "gateway", Label: "com.quotaswitch.gateway"},
	} {
		if role != "all" && svc.Role != role {
			continue
		}
		target := domain + "/" + svc.Label
		out, err := exec.Command("launchctl", "print", target).Output()
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 113 {
				continue
			}
			return a.failCode("service_status_failed", "", "launchctl print %s: %v", target, err)
		}
		info := parseLaunchctlPrint(string(out))
		if binary != "" && info.Program != binary {
			continue
		}
		report.Loaded++
		svc.Loaded = true
		svc.applyInfo(info)

		switch {
		case action == "status":
			if info.Running() {
				svc.Action = "running"
				report.Running++
				if !a.JSON {
					fmt.Fprintf(a.Out, "%s: running (pid %d)\n", svc.Label, svc.PID)
				}
			} else {
				report.Unhealthy++
				exit = 1
				detail := describeUnhealthyService(info)
				svc.Error = detail
				labelStatus := "not running"
				switch {
				case info.IsEXConfig():
					svc.Action = "ex_config"
					labelStatus = "EX_CONFIG"
				case info.Crashed():
					svc.Action = "crashed"
					labelStatus = "crashed"
				default:
					svc.Action = "not_running"
				}
				if !a.JSON {
					fmt.Fprintf(a.Out, "%s: %s (%s)\n", svc.Label, labelStatus, detail)
				}
			}
		case dryRun:
			svc.Action = "would_restart"
			report.WouldRestart++
			if !a.JSON {
				fmt.Fprintf(a.Out, "would restart %s\n", svc.Label)
			}
		default:
			postInfo, recovered, code, rErr := restartLaunchAgent(domain, svc.Label, info)
			if postInfo.State != "" || postInfo.PID > 0 || postInfo.LastExitText != "" {
				svc.applyInfo(postInfo)
			}
			if rErr != nil {
				svc.Action = "failed"
				svc.Error = rErr.Error()
				report.Failed++
				report.Unhealthy++
				exit = code
				if !a.JSON {
					fmt.Fprintf(a.Err, "failed %s: %s\n", svc.Label, svc.Error)
				}
			} else {
				svc.Recovered = recovered
				report.Restarted++
				report.Running++
				if recovered {
					svc.Action = "recovered"
					report.Recovered++
					if !a.JSON {
						fmt.Fprintf(a.Out, "restarted %s (pid %d, recovered via bootout+bootstrap)\n", svc.Label, svc.PID)
					}
				} else {
					svc.Action = "restarted"
					if !a.JSON {
						fmt.Fprintf(a.Out, "restarted %s (pid %d)\n", svc.Label, svc.PID)
					}
				}
			}
		}
		report.Services = append(report.Services, svc)
	}
	if report.Loaded == 0 && !ifLoaded {
		if action == "restart" && !dryRun && role != "all" {
			return a.failCode("service_not_loaded", "", "no loaded %s LaunchAgent found", role)
		}
		if !a.JSON {
			fmt.Fprintln(a.Out, "No loaded QuotaSwitch LaunchAgents found.")
		}
	}
	if a.JSON {
		return a.emitJSONExit(exit, report)
	}
	return exit
}
