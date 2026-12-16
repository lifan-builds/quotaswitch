// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

const autoswitchLaunchAgentLabel = "com.lfan.quotaswitch-autoswitch"

type serviceEntryReport struct {
	Role   string `json:"role"`
	Label  string `json:"label"`
	Loaded bool   `json:"loaded"`
	Action string `json:"action,omitempty"`
	Error  string `json:"error,omitempty"`
}

type serviceReport struct {
	Platform     string               `json:"platform"`
	Supported    bool                 `json:"supported"`
	DryRun       bool                 `json:"dry_run,omitempty"`
	RoleFilter   string               `json:"role"`
	Loaded       int                  `json:"loaded"`
	Restarted    int                  `json:"restarted"`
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
		target := launchctlDomain() + "/" + svc.Label
		out, err := exec.Command("launchctl", "print", target).Output()
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok && e.ExitCode() == 113 {
				continue
			}
			return a.failCode("service_status_failed", "", "launchctl print %s: %v", target, err)
		}
		if binary != "" {
			_, program, _ := strings.Cut(string(out), "program = ")
			path, _, _ := strings.Cut(program, "\n")
			if strings.TrimSpace(path) != binary {
				continue
			}
		}
		report.Loaded++
		svc.Loaded = true
		switch {
		case action == "status":
			svc.Action = "loaded"
		case dryRun:
			svc.Action = "would_restart"
			report.WouldRestart++
		default:
			cmd := exec.Command("launchctl", "kickstart", "-k", target)
			if err := cmd.Run(); err != nil {
				svc.Action, svc.Error = "failed", err.Error()
				report.Failed++
				exit = 1
				if e, ok := err.(*exec.ExitError); ok {
					exit = e.ExitCode()
				}
			} else {
				svc.Action = "restarted"
				report.Restarted++
			}
		}
		report.Services = append(report.Services, svc)
		if !a.JSON {
			if svc.Error != "" {
				fmt.Fprintf(a.Err, "launchctl kickstart -k %s: %s\n", target, svc.Error)
			} else {
				fmt.Fprintf(a.Out, "%s %s\n", strings.ReplaceAll(svc.Action, "_", " "), svc.Label)
			}
		}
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
