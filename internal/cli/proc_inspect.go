// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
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

	"github.com/lifan-builds/quotaswitch/internal/registry"
)

type agyProcessSummary struct {
	Running     int   `json:"running"`
	RunningACP  int   `json:"running_acp"`
	RunningOrca int   `json:"running_orca"`
	Stale       int   `json:"stale"`
	StaleACP    int   `json:"stale_acp"`
	StalePIDs   []int `json:"stale_pids,omitempty"`
}

type staleDaemonInfo struct {
	PID       int       `json:"pid"`
	Role      string    `json:"role"`
	Binary    string    `json:"binary,omitempty"`
	StartedAt time.Time `json:"started_at"`
	BinaryAt  time.Time `json:"binary_updated_at"`
	Restart   string    `json:"restart_hint,omitempty"`
}

func registrySwitchTimestamp(reg *registry.Registry) time.Time {
	if reg == nil {
		return time.Time{}
	}
	if !reg.SwitchedAt.IsZero() {
		return reg.SwitchedAt
	}
	if reg.Active != "" && reg.Previous != "" {
		if acct := reg.FindByID(reg.Active); acct != nil && !acct.LastUsedAt.IsZero() {
			return acct.LastUsedAt
		}
	}
	return time.Time{}
}

func (a *App) inspectAgyProcesses(reg *registry.Registry) (agyProcessSummary, bool) {
	if a.InspectAgyProcesses == nil {
		return agyProcessSummary{}, false
	}
	return a.InspectAgyProcesses(registrySwitchTimestamp(reg)), true
}

func (a *App) inspectStaleDaemons() []staleDaemonInfo {
	if a.InspectDaemons == nil {
		return nil
	}
	exe, _ := a.executablePath()
	return a.InspectDaemons(exe)
}

func staleAgyWarningText(proc agyProcessSummary) string {
	if proc.Stale <= 0 {
		return ""
	}
	if proc.StaleACP > 0 {
		return fmt.Sprintf("%d running agy session(s) (%d `agy acp`) predate the last account switch and keep the old account in memory; reload idle Orca sessions or start a new chat after active turns finish", proc.Stale, proc.StaleACP)
	}
	return fmt.Sprintf("%d running agy process(es) predate the last account switch and keep the old account in memory; restart idle agy sessions", proc.Stale)
}

func staleDaemonWarningText(d staleDaemonInfo) string {
	msg := fmt.Sprintf("%s daemon (PID %d, started %s) predates binary update (%s)",
		d.Role,
		d.PID,
		d.StartedAt.Local().Format("2006-01-02 15:04"),
		d.BinaryAt.Local().Format("2006-01-02 15:04"),
	)
	if d.Restart != "" {
		msg += "; restart with `" + d.Restart + "`"
	}
	return msg
}

func inspectHostAgyProcesses(switchedAt time.Time) agyProcessSummary {
	pids, ok := exactProcessPIDs("agy")
	if !ok {
		return agyProcessSummary{Running: -1}
	}
	if len(pids) == 0 {
		return agyProcessSummary{Running: 0}
	}
	raw, err := runPsLstart(pids)
	if err != nil {
		return agyProcessSummary{Running: len(pids)}
	}
	return parseAgyPsOutput(raw, switchedAt, time.Local)
}

func inspectHostDaemons(fallbackExe string) []staleDaemonInfo {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return nil
	}
	var pids []int
	seen := map[int]bool{os.Getpid(): true}
	for _, name := range []string{"quotaswitch", "agy-auth"} {
		found, ok := exactProcessPIDs(name)
		if !ok {
			continue
		}
		for _, pid := range found {
			if !seen[pid] {
				seen[pid] = true
				pids = append(pids, pid)
			}
		}
	}
	if len(pids) == 0 {
		return nil
	}
	raw, err := runPsLstart(pids)
	if err != nil {
		return nil
	}
	return parseDaemonPsOutput(raw, fallbackExe, time.Local, os.Stat, discoverLaunchAgentLabels())
}

func exactProcessPIDs(commName string) ([]int, bool) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("pgrep", "-x", commName).Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 1 {
				return nil, true
			}
			return nil, false
		}
		var pids []int
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(line)); pErr == nil && pid > 0 {
				pids = append(pids, pid)
			}
		}
		sort.Ints(pids)
		return pids, true
	case "linux":
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return nil, false
		}
		var pids []int
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			pid, pErr := strconv.Atoi(entry.Name())
			if pErr != nil || pid <= 0 {
				continue
			}
			comm, rErr := os.ReadFile(filepath.Join("/proc", entry.Name(), "comm"))
			if rErr != nil {
				continue
			}
			if strings.TrimSpace(string(comm)) == commName {
				pids = append(pids, pid)
			}
		}
		sort.Ints(pids)
		return pids, true
	default:
		return nil, false
	}
}

func runPsLstart(pids []int) (string, error) {
	if len(pids) == 0 {
		return "", nil
	}
	parts := make([]string, len(pids))
	for i, pid := range pids {
		parts[i] = strconv.Itoa(pid)
	}
	cmd := exec.Command("ps", "-ww", "-p", strings.Join(parts, ","), "-o", "pid=,lstart=,args=")
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "LC_ALL=") || strings.HasPrefix(entry, "LC_TIME=") {
			continue
		}
		env = append(env, entry)
	}
	cmd.Env = append(env, "LC_ALL=C")
	out, err := cmd.Output()
	return string(out), err
}

type parsedPsEntry struct {
	PID       int
	StartedAt time.Time
	Args      string
}

func parsePsLstartEntry(line string, loc *time.Location) (parsedPsEntry, bool) {
	if loc == nil {
		loc = time.Local
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return parsedPsEntry{}, false
	}
	// Format: "<pid> <Www> <Mmm> <dd> <HH:MM:SS> <YYYY> <args...>"
	fields := strings.Fields(trimmed)
	if len(fields) < 7 {
		return parsedPsEntry{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return parsedPsEntry{}, false
	}
	lstartStr := strings.Join(fields[1:6], " ")
	startedAt, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", lstartStr, loc)
	if err != nil {
		return parsedPsEntry{}, false
	}
	// Reconstruct args preserving exact argument text after the 6th token (YYYY).
	rest := trimmed
	for i := 0; i < 6; i++ {
		rest = strings.TrimLeft(rest, " \t")
		idx := strings.IndexAny(rest, " \t")
		if idx < 0 {
			return parsedPsEntry{}, false
		}
		rest = rest[idx:]
	}
	args := strings.TrimSpace(rest)
	return parsedPsEntry{PID: pid, StartedAt: startedAt, Args: args}, true
}

func parseAgyPsOutput(raw string, switchedAt time.Time, loc *time.Location) agyProcessSummary {
	var summary agyProcessSummary
	for _, line := range strings.Split(raw, "\n") {
		entry, ok := parsePsLstartEntry(line, loc)
		if !ok {
			continue
		}
		summary.Running++
		tokens := strings.Fields(entry.Args)
		isACP := false
		for _, tok := range tokens[1:] {
			if tok == "acp" {
				isACP = true
				break
			}
		}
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
	sort.Ints(summary.StalePIDs)
	return summary
}

func parseDaemonPsOutput(
	raw, fallbackExe string,
	loc *time.Location,
	statFn func(string) (os.FileInfo, error),
	launchLabels map[string]string,
) []staleDaemonInfo {
	if statFn == nil {
		statFn = os.Stat
	}
	var out []staleDaemonInfo
	for _, line := range strings.Split(raw, "\n") {
		entry, ok := parsePsLstartEntry(line, loc)
		if !ok {
			continue
		}
		tokens := strings.Fields(entry.Args)
		if len(tokens) < 2 {
			continue
		}
		role := classifyQuotaSwitchDaemonArgs(tokens[1:])
		if role == "" {
			continue
		}
		binPath := tokens[0]
		var binInfo os.FileInfo
		var err error
		if filepath.IsAbs(binPath) {
			binInfo, err = statFn(binPath)
		}
		if (err != nil || binInfo == nil) && fallbackExe != "" {
			binPath = fallbackExe
			binInfo, err = statFn(binPath)
		}
		if err != nil || binInfo == nil {
			continue
		}
		if entry.StartedAt.Add(2 * time.Second).Before(binInfo.ModTime()) {
			hint := daemonRestartHint(role, launchLabels)
			out = append(out, staleDaemonInfo{
				PID:       entry.PID,
				Role:      role,
				Binary:    binPath,
				StartedAt: entry.StartedAt,
				BinaryAt:  binInfo.ModTime(),
				Restart:   hint,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}

func classifyQuotaSwitchDaemonArgs(args []string) string {
	hasRotate, hasWatch, hasGateway, hasServe := false, false, false, false
	for _, arg := range args {
		switch {
		case arg == "rotate":
			hasRotate = true
		case arg == "--watch" || strings.HasPrefix(arg, "--watch="):
			hasWatch = true
		case arg == "gateway":
			hasGateway = true
		case arg == "serve":
			hasServe = true
		}
	}
	switch {
	case hasRotate && hasWatch:
		return "autoswitch"
	case hasGateway && hasServe:
		return "gateway"
	default:
		return ""
	}
}

func discoverLaunchAgentLabels() map[string]string {
	labels := map[string]string{}
	if runtime.GOOS != "darwin" {
		return labels
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return labels
	}
	entries, err := os.ReadDir(filepath.Join(home, "Library", "LaunchAgents"))
	if err != nil {
		return labels
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".plist") {
			continue
		}
		lower := strings.ToLower(name)
		if !strings.Contains(lower, "quotaswitch") && !strings.Contains(lower, "agy-auth") {
			continue
		}
		label := strings.TrimSuffix(name, ".plist")
		switch {
		case strings.Contains(lower, "autoswitch") || strings.Contains(lower, "rotate"):
			labels["autoswitch"] = label
		case strings.Contains(lower, "gateway"):
			labels["gateway"] = label
		}
	}
	return labels
}

func daemonRestartHint(role string, launchLabels map[string]string) string {
	if runtime.GOOS == "darwin" {
		if label := launchLabels[role]; label != "" {
			return fmt.Sprintf("launchctl kickstart -k gui/%d/%s", os.Getuid(), label)
		}
	}
	switch role {
	case "gateway":
		return "quotaswitch gateway restart"
	case "autoswitch":
		return "restart your quotaswitch rotate --watch service"
	default:
		return ""
	}
}

// healStorageMirror synchronizes keyring, file mirror, and agy 1.5.30+'s
// unified vs legacy credential slots when drift or split-brain is detected.
func (a *App) healStorageMirror(reg *registry.Registry) (bool, string, error) {
	if a.Storage == nil {
		return false, "", nil
	}
	mirror := a.Storage.InspectMirror()
	if !mirror.NeedsHeal {
		return false, "", nil
	}

	var targetRaw []byte
	var switchedAccount *registry.Account

	if mirror.SplitBrain {
		switch {
		case mirror.UnifiedActive && len(mirror.UnifiedRaw) == 0 && len(mirror.LegacyRaw) == 0:
			if a.Storage.UnifiedFlagPath != "" {
				if err := os.Remove(a.Storage.UnifiedFlagPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return false, "", err
				}
			}
			return true, mirror.State, nil
		case mirror.UnifiedActive && len(mirror.UnifiedRaw) == 0 && len(mirror.LegacyRaw) > 0:
			targetRaw = mirror.LegacyRaw
		default:
			var uAcct, lAcct *registry.Account
			if reg != nil {
				if len(mirror.UnifiedRaw) > 0 {
					uAcct, _ = reg.Match(mirror.UnifiedRaw)
				}
				if len(mirror.LegacyRaw) > 0 {
					lAcct, _ = reg.Match(mirror.LegacyRaw)
				}
			}
			if reg != nil && lAcct != nil && reg.Active == lAcct.ID {
				activeAcct := reg.FindByID(reg.Active)
				switchRef := registrySwitchTimestamp(reg)
				if switchRef.IsZero() && activeAcct != nil {
					switchRef = activeAcct.LastUsedAt
				}
				flagAt := a.Storage.UnifiedFlagModTime()
				if flagAt.IsZero() || (!switchRef.IsZero() && !flagAt.After(switchRef)) {
					if a.Store != nil {
						if storedRaw, err := a.Store.LoadToken(lAcct.ID); err == nil && len(storedRaw) > 0 {
							targetRaw = storedRaw
						}
					}
					if len(targetRaw) == 0 {
						targetRaw = mirror.LegacyRaw
					}
					switchedAccount = lAcct
				} else {
					targetRaw = mirror.UnifiedRaw
				}
			} else if reg != nil && uAcct != nil && reg.Active == uAcct.ID {
				targetRaw = mirror.UnifiedRaw
			} else if len(mirror.UnifiedRaw) > 0 {
				targetRaw = mirror.UnifiedRaw
			} else {
				targetRaw = mirror.LegacyRaw
			}
		}
	} else {
		read, err := a.Storage.Read()
		if err == nil && len(read.Raw) > 0 {
			targetRaw = read.Raw
		} else if len(mirror.UnifiedRaw) > 0 {
			targetRaw = mirror.UnifiedRaw
		} else if len(mirror.LegacyRaw) > 0 {
			targetRaw = mirror.LegacyRaw
		} else if err != nil {
			return false, "", err
		}
	}

	if len(targetRaw) == 0 {
		return false, "", nil
	}
	report := a.Storage.Write(targetRaw)
	if !report.OK() {
		return false, "", report.Error()
	}
	if switchedAccount != nil && reg != nil && a.Store != nil {
		now := a.now().UTC()
		reg.Active = switchedAccount.ID
		reg.SwitchedAt = now
		for i := range reg.Accounts {
			if reg.Accounts[i].ID == switchedAccount.ID {
				reg.Accounts[i].LastUsedAt = now
			}
		}
		_ = a.Store.Save(reg)
	}
	return true, mirror.State, nil
}
