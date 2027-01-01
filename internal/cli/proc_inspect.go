// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/registry"
)

type parsedPsEntry struct {
	PID       int
	StartedAt time.Time
	Args      string
}

type agyProcessSummary struct {
	Running     int   `json:"running"`
	RunningACP  int   `json:"running_acp"`
	RunningOrca int   `json:"running_orca"`
	Stale       int   `json:"stale"`
	StaleACP    int   `json:"stale_acp"`
	StalePIDs   []int `json:"stale_pids,omitempty"`
}

func (a *App) inspectAgyProcesses(reg *registry.Registry) (agyProcessSummary, bool) {
	if a.InspectAgyProcesses == nil {
		return agyProcessSummary{}, false
	}
	return a.InspectAgyProcesses(reg.SwitchedAt), true
}

func staleAgyWarningText(proc agyProcessSummary) string {
	if proc.Stale <= 0 {
		return ""
	}
	if proc.StaleACP > 0 {
		return fmt.Sprintf("%d running agy session(s) (%d `agy acp`) predate the last account switch and keep the old account in memory; reload idle Orca sessions (or run `quotaswitch account status --recover-idle-agy`) after active turns finish", proc.Stale, proc.StaleACP)
	}
	return fmt.Sprintf("%d running agy process(es) predate the last account switch and keep the old account in memory; restart idle agy sessions", proc.Stale)
}

func inspectHostAgyProcesses(switchedAt time.Time) agyProcessSummary {
	entries, err := listHostAgyPsEntries()
	if err != nil {
		return agyProcessSummary{Running: -1}
	}
	return summarizeAgyProcesses(entries, switchedAt)
}

func summarizeAgyProcesses(entries []parsedPsEntry, switchedAt time.Time) agyProcessSummary {
	var summary agyProcessSummary
	for _, entry := range entries {
		summary.Running++
		isACP := slices.Contains(strings.Fields(entry.Args), "acp")
		isOrca := strings.Contains(entry.Args, "orca/agy-sessions") || strings.Contains(entry.Args, "Orca.app")
		if isACP {
			summary.RunningACP++
		}
		if isOrca {
			summary.RunningOrca++
		}
		if !switchedAt.IsZero() && !entry.StartedAt.IsZero() && entry.StartedAt.Add(2*time.Second).Before(switchedAt) {
			summary.Stale++
			if isACP {
				summary.StaleACP++
			}
			summary.StalePIDs = append(summary.StalePIDs, entry.PID)
		}
	}
	slices.Sort(summary.StalePIDs)
	return summary
}
