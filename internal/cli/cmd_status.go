// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
)

func (a *App) cmdStatus(args []string) int {
	fs := a.newFlagSet("status")
	fix := fs.Bool("fix", false, "self-heal keyring, file mirror, and unified-session slot drift")
	recoverIdleAgy := fs.Bool("recover-idle-agy", false, "gracefully terminate confirmed-idle pre-switch Orca agy acp sessions")
	dryRun := fs.Bool("dry-run", false, "preview --recover-idle-agy without terminating any process")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("status", "status takes no arguments")
	}
	if *dryRun && !*recoverIdleAgy {
		return a.usageFor("status", "--dry-run requires --recover-idle-agy")
	}
	if *dryRun && *fix {
		return a.usageFor("status", "--dry-run cannot be combined with --fix")
	}

	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch status` or `quotaswitch path` to check storage.", "could not read the account registry")
	}

	mirrorHealed := false
	mirrorHealFrom := ""
	if *fix {
		healed, before, healErr := a.healStorageMirror(reg)
		if healErr != nil {
			a.warn("could not heal credential mirror: %v", healErr)
		} else if healed {
			mirrorHealed = true
			mirrorHealFrom = before
			if reloaded, lErr := a.Store.Load(); lErr == nil {
				reg = reloaded
			}
		}
	}

	var currentRaw []byte
	var current *agy.TokenFile
	var currentSource agy.Source
	var currentUnified bool
	read, readErr := a.Storage.Read()
	if readErr == nil {
		currentRaw = read.Raw
		currentSource = read.Source
		currentUnified = read.Unified
		current, _ = agy.ParseTokenFile(currentRaw)
	} else if !errors.Is(readErr, agy.ErrNoCredentials) {
		a.warn("%v", readErr)
	}

	var matched = (*accountView)(nil)
	if current != nil {
		if account, err := reg.Match(currentRaw); err != nil {
			a.warn("could not match the live account: %v", err)
		} else if account != nil {
			matched = &accountView{ID: account.ID, Name: account.DisplayName()}
		}
	}

	mirrorInfo := a.Storage.InspectMirror()
	mirror := mirrorInfo.State
	var recoveryReport *agyRecoveryReport
	if *recoverIdleAgy {
		rep := a.recoverIdleAgySessions(reg, *dryRun)
		recoveryReport = &rep
	}
	procSummary, hasDetailedProcs := a.inspectAgyProcesses(reg)
	running := procSummary.Running
	if !hasDetailedProcs {
		running = runningAgyCount()
		procSummary.Running = running
	}
	staleDaemons := a.inspectStaleDaemons()

	var desktopRunning bool
	var desktopPid int
	if a.Desktop != nil {
		desktopRunning, desktopPid, _ = a.Desktop.IsRunning()
	}

	now := a.now()
	var expiryAt time.Time
	var hasExpiry bool
	var expiryText string
	if current != nil {
		if expiry, ok := current.ExpiryTime(); ok {
			expiryAt = expiry
			hasExpiry = true
			expiryText = fmt.Sprintf("%s (%s)", expiry.Format("2006-01-02 15:04 MST"), humanUntil(expiry, now))
		}
	}

	if a.JSON {
		payload := map[string]any{
			"registry":           a.Store.Dir,
			"registry_file":      a.Store.Registry,
			"accounts_dir":       a.Store.AccountsDir,
			"token_file":         a.Storage.FilePath,
			"keyring_service":    a.Storage.Service,
			"keyring_user":       a.Storage.User,
			"keyring_available":  a.Storage.KeyringAvailable(),
			"active_slot":        mirrorInfo.ActiveSlot,
			"unified_session":    mirrorInfo.UnifiedActive,
			"mirror":             mirror,
			"mirror_in_sync":     mirrorInfo.InSync,
			"mirror_needs_heal":  mirrorInfo.NeedsHeal,
			"mirror_split_brain": mirrorInfo.SplitBrain,
			"mirror_healed":      mirrorHealed,
			"running_agy":        running,
			"running_agy_acp":    procSummary.RunningACP,
			"stale_agy":          procSummary.Stale,
			"stored_accounts":    len(reg.Accounts),
		}
		if len(procSummary.StalePIDs) > 0 {
			payload["stale_agy_pids"] = procSummary.StalePIDs
		}
		if recoveryReport != nil {
			payload["agy_recovery"] = recoveryReport
		}
		if len(staleDaemons) > 0 {
			payload["stale_daemons"] = staleDaemons
		}
		if a.Desktop != nil {
			payload["desktop_config"] = a.Desktop.ConfigDir
			payload["desktop_running"] = desktopRunning
			if desktopRunning {
				payload["desktop_pid"] = desktopPid
			}
		}
		if current != nil {
			row := map[string]any{
				"email":       current.Email(),
				"source":      string(currentSource),
				"slot":        mirrorInfo.ActiveSlot,
				"unified":     currentUnified || current.Unified,
				"auth_method": current.AuthMethod,
				"has_refresh": current.HasRefreshToken(),
				"stored":      matched != nil,
			}
			if hasExpiry {
				row["expires_at"] = expiryAt.Format(time.RFC3339Nano)
				row["expires_in"] = humanUntil(expiryAt, now)
				row["expired"] = !expiryAt.After(now)
			} else {
				row["expires_at"] = nil
			}
			if matched != nil {
				row["account_id"] = matched.ID
			}
			payload["current"] = row
		} else {
			payload["current"] = nil
		}
		return a.okJSON(payload)
	}

	if mirrorHealed {
		fmt.Fprintf(a.Out, "Healed credential mirror (was: %s).\n\n", mirrorHealFrom)
	}
	fmt.Fprintf(a.Out, "Registry:   %s\n", a.Store.Dir)
	fmt.Fprintf(a.Out, "Token file: %s\n", a.Storage.FilePath)
	keyringState := a.green("available")
	if !a.Storage.KeyringAvailable() {
		keyringState = a.yellow("unavailable")
	}
	keyringUserLabel := a.Storage.User
	if mirrorInfo.UnifiedActive && a.Storage.UnifiedUser != "" {
		keyringUserLabel = a.Storage.UnifiedUser + " (unified slot)"
	}
	fmt.Fprintf(a.Out, "Keyring:    %s / %s (%s)\n", a.Storage.Service, keyringUserLabel, keyringState)
	fmt.Fprintln(a.Out)

	if current == nil {
		fmt.Fprintf(a.Out, "Current:    %s\n", a.yellow("not signed in"))
	} else {
		name := current.Email()
		if name == "" {
			name = "(unknown account)"
		}
		sourceDesc := string(currentSource)
		if currentUnified {
			sourceDesc += ", unified slot"
		}
		fmt.Fprintf(a.Out, "Current:    %s (%s)\n", name, sourceDesc)
		fmt.Fprintf(a.Out, "Method:     %s\n", valueOr(current.AuthMethod, "-"))
		if expiryText != "" {
			fmt.Fprintf(a.Out, "Expires:    %s\n", expiryText)
		}
		fmt.Fprintf(a.Out, "Refresh:    %s\n", yesNo(current.HasRefreshToken()))
		if matched != nil {
			fmt.Fprintf(a.Out, "Stored as:  %s\n", matched.Name)
		} else {
			fmt.Fprintf(a.Out, "Stored as:  %s\n", a.yellow("not stored (run \"quotaswitch add\")"))
		}
	}

	mirrorText := mirror
	if mirrorInfo.SplitBrain {
		mirrorText = a.red(mirror) + " — run `quotaswitch status --fix`"
	} else if mirrorInfo.NeedsHeal {
		mirrorText = a.yellow(mirror) + " — run `quotaswitch status --fix`"
	}
	fmt.Fprintf(a.Out, "Mirror:     %s\n", mirrorText)

	switch {
	case running > 0:
		if procSummary.Stale > 0 {
			fmt.Fprintf(a.Out, "agy:        %d process(es) running (%d `agy acp`); %s\n",
				running, procSummary.RunningACP, a.yellow(fmt.Sprintf("%d predate last account switch", procSummary.Stale)))
			fmt.Fprintf(a.Out, "            %s\n", staleAgyWarningText(procSummary))
		} else if procSummary.RunningACP > 0 {
			fmt.Fprintf(a.Out, "agy:        %d process(es) running (%d `agy acp`, all launched after last switch)\n", running, procSummary.RunningACP)
		} else {
			fmt.Fprintf(a.Out, "agy:        %d process(es) running; restart after switching\n", running)
		}
	case running == 0:
		fmt.Fprintln(a.Out, "agy:        not running")
	default:
		fmt.Fprintln(a.Out, "agy:        running state unknown on this platform")
	}
	if recoveryReport != nil {
		a.printAgyRecoveryReport(*recoveryReport)
	}
	if a.Desktop != nil {
		switch {
		case desktopRunning:
			fmt.Fprintf(a.Out, "Desktop:    running (PID %d); restart with --relaunch on switch\n", desktopPid)
		default:
			fmt.Fprintln(a.Out, "Desktop:    not running")
		}
	}
	for _, d := range staleDaemons {
		fmt.Fprintf(a.Out, "Daemon:     %s\n", a.yellow(staleDaemonWarningText(d)))
	}
	fmt.Fprintf(a.Out, "Accounts:   %d stored\n", len(reg.Accounts))
	return 0
}

type accountView struct {
	ID   string
	Name string
}

func mirrorState(keyringRaw, fileRaw []byte, keyringErr, fileErr error) string {
	keyringToken, keyringOK := parseStoredToken(keyringRaw, keyringErr)
	fileToken, fileOK := parseStoredToken(fileRaw, fileErr)
	switch {
	case keyringOK && fileOK:
		if keyringToken.Fingerprint() == fileToken.Fingerprint() {
			return "in sync"
		}
		return "keyring and file contain different credentials (run switch again)"
	case keyringOK:
		return "keyring only (file mirror missing)"
	case fileOK:
		return "file only (keyring unavailable or empty)"
	default:
		return "no credentials"
	}
}

func parseStoredToken(raw []byte, err error) (*agy.TokenFile, bool) {
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	token, parseErr := agy.ParseTokenFile(raw)
	if parseErr != nil {
		return nil, false
	}
	return token, true
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
