// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/desktop"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func (a *App) cmdList(args []string) int {
	const name = "account list"
	fs := a.newFlagSet(name)
	provider := fs.String("provider", "agy", "agy, codex, or all")
	live := fs.Bool("live", false, "interactive live view")
	activeOnly := fs.Bool("active", false, "only show the active account")
	noSync := fs.Bool("no-sync", false, "do not refresh the stored snapshot of the live account")
	noUsage := fs.Bool("no-usage", false, "do not look up plan and quota")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor(name, "list takes no arguments")
	}
	prov := strings.ToLower(strings.TrimSpace(*provider))
	if *live && prov != "agy" {
		return a.usageFor("account list", "list --live is currently supported for --provider=agy")
	}
	switch prov {
	case "agy":
	case "codex":
		return a.listCodex(*activeOnly, *noSync, *noUsage)
	case "all":
		return a.cmdListAllProviders(*activeOnly, *noSync, *noUsage)
	default:
		return a.usageFor("account list", "provider must be 'agy', 'codex', or 'all'")
	}
	if *live {
		if *activeOnly {
			return a.usageFor("account list", "list --live cannot be combined with --active")
		}
		return a.runLive(liveModeList, &liveState{})
	}

	return a.listAgy(*activeOnly, *noSync, *noUsage)
}

func (a *App) listAgy(activeOnly, noSync, noUsage bool) int {
	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch account status` or `quotaswitch account path` to check storage.", "could not read the account registry")
	}

	var currentRaw []byte
	var currentSource agy.Source
	var current *agy.TokenFile
	read, readErr := a.Storage.Read()
	if readErr == nil {
		currentRaw = read.Raw
		currentSource = read.Source
		current, _ = agy.ParseTokenFile(currentRaw)
	} else if !errors.Is(readErr, agy.ErrNoCredentials) {
		a.warn("%v", readErr)
	}

	var matched *registry.Account
	if current != nil {
		matched, _ = reg.Match(currentRaw)
		if matched != nil && !noSync {
			if matched.Fingerprint != current.Fingerprint() || (current.Email() != "" && matched.Email != current.Email()) {
				if _, err := a.Store.Upsert(currentRaw, "", false); err != nil {
					a.warn("could not refresh the stored snapshot of the live account: %v", err)
				} else if reloaded, err := a.Store.Load(); err != nil {
					a.warn("could not reload registry: %v", err)
				} else {
					reg = reloaded
					matched, _ = reg.Match(currentRaw)
				}
			}
		}
	}

	now := a.now()
	activeID := ""
	if matched != nil {
		activeID = matched.ID
	}
	storedRows := a.pickerRows(reg.Accounts, activeID, nil)
	for i := range storedRows {
		if storedRows[i].Active {
			storedRows[i].Source = string(currentSource)
		}
	}

	var currentRow *accountRow
	if current != nil {
		if matched != nil {
			for i := range storedRows {
				if storedRows[i].ID == matched.ID {
					copied := storedRows[i]
					if copied.Email == "" {
						copied.Email = current.Email()
					}
					if copied.AuthMethod == "" {
						copied.AuthMethod = current.AuthMethod
					}
					currentRow = &copied
					break
				}
			}
		} else {
			row := accountRow{
				Active:     true,
				Stored:     false,
				Email:      current.Email(),
				AuthMethod: current.AuthMethod,
				Source:     string(currentSource),
				token:      current,
			}
			if expiry, ok := current.ExpiryTime(); ok {
				value := expiry
				row.ExpiresAt = &value
				row.Expired = !expiry.After(now)
			}
			currentRow = &row
		}
	}

	if !noUsage {
		failures := map[string]int{}
		for code, count := range a.enrichUsage(storedRows, "") {
			failures[code] += count
		}
		if currentRow != nil {
			enriched := false
			for i := range storedRows {
				if storedRows[i].ID == currentRow.ID {
					*currentRow = storedRows[i]
					enriched = true
					break
				}
			}
			if !enriched {
				single := []accountRow{*currentRow}
				for code, count := range a.enrichUsage(single, "") {
					failures[code] += count
				}
				*currentRow = single[0]
			}
		}
		if !a.JSON {
			a.warnUsageFailures(failures)
		}
	}

	displayRows := storedRows
	if matched == nil && currentRow != nil {
		displayRows = append([]accountRow{*currentRow}, storedRows...)
	}
	if activeOnly {
		if currentRow != nil {
			displayRows = []accountRow{*currentRow}
		} else {
			displayRows = nil
		}
	}

	if len(displayRows) == 0 {
		if a.JSON {
			return a.okJSON(map[string]any{"accounts": []accountRow{}, "current": nil})
		}
		if activeOnly && len(reg.Accounts) > 0 {
			fmt.Fprintln(a.Out, "No active account. Run \"quotaswitch switch agy\" to choose one.")
			return 0
		}
		fmt.Fprintln(a.Out, "No accounts yet.")
		fmt.Fprintln(a.Out, "Sign in with agy and run \"quotaswitch account add\", or run \"quotaswitch login agy\".")
		return 0
	}

	if a.JSON {
		if activeOnly {
			storedRows = activeRows(storedRows)
		}
		payload := map[string]any{"accounts": storedRows}
		if currentRow != nil {
			payload["current"] = currentRow
		} else {
			payload["current"] = nil
		}
		return a.okJSON(payload)
	}

	if currentRow != nil && !currentRow.Stored {
		fmt.Fprintln(a.Out, a.yellow("The live agy account is not in the registry. Run \"quotaswitch account add\" to store it."))
		fmt.Fprintln(a.Out)
	}
	if proc, ok := a.inspectAgyProcesses(reg); ok && proc.Stale > 0 {
		fmt.Fprintln(a.Out, a.yellow("WARNING: "+staleAgyWarningText(proc)))
		fmt.Fprintln(a.Out)
	}
	a.renderAccountRows(displayRows, now)
	return 0
}

func activeRows(rows []accountRow) []accountRow {
	for _, row := range rows {
		if row.Active {
			return []accountRow{row}
		}
	}
	return []accountRow{}
}

func timePtr(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	return &value
}

func (a *App) cmdAdd(args []string) int {
	fs := a.newFlagSet("account add")
	provider := fs.String("provider", "agy", "agy or codex")
	alias := fs.String("alias", "", "short name used by switch/remove queries")
	target := fs.String("target", "", "capture target: all, cli, or desktop")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("account add", "add takes no positional arguments")
	}
	switch *provider {
	case "agy":
	case "codex":
		if *target != "" {
			return a.usageFor("account add", "--target requires the agy provider")
		}
		return a.addCodex(*alias)
	default:
		return a.usageFor("account add", "provider must be 'agy' or 'codex'")
	}
	switch *target {
	case "":
		*target = "all"
	case "all", "cli", "desktop":
	default:
		return a.usageFor("account add", "target must be 'all', 'cli', or 'desktop'")
	}
	if *alias != "" {
		if err := registry.ValidateAlias(*alias); err != nil {
			return a.usageFor("account add", "%s", err)
		}
	}

	read, err := a.Storage.Read()
	if errors.Is(err, agy.ErrNoCredentials) {
		return a.failCode("credential_not_found", "Sign in with `agy` first, or use `quotaswitch login agy`.", "no agy credentials found")
	}
	if err != nil {
		return a.failCode("credential_error", "Run `quotaswitch account status` to check keyring and file-mirror access.", "could not read the agy credential")
	}
	if _, err := agy.ParseTokenFile(read.Raw); err != nil {
		return a.failCode("credential_error", "Sign in with agy again, or use `quotaswitch login agy`.", "the live agy credential is invalid")
	}
	var capture func(string, func() error) error
	if *target == "desktop" || *target == "all" {
		if a.Desktop != nil && desktop.HasProfile(a.Desktop.ConfigDir) {
			capture = a.Desktop.Capture
		} else if *target == "desktop" {
			return a.failCode("desktop_profile_not_found", "Log in to Antigravity Desktop first.", "no active Antigravity Desktop profile found")
		}
	}
	result, err := a.Store.SaveAccount(read.Raw, *alias, registry.SaveOptions{Activate: true, CaptureDesktop: capture})
	if err != nil {
		if errors.Is(err, registry.ErrDesktopSnapshot) && !errors.Is(err, registry.ErrBackup) {
			return a.failCode("desktop_snapshot_failed", "Check desktop profile permissions or use --target=cli.", "could not save the desktop profile")
		}
		return a.registryFailure(err, "could not save the live agy credential")
	}
	desktopCaptured := capture != nil

	if a.JSON {
		return a.okJSON(map[string]any{
			"created":          result.Created,
			"account":          result.Account,
			"source":           read.Source,
			"desktop_captured": desktopCaptured,
		})
	}
	verb := "Updated"
	if result.Created {
		verb = "Added"
	}
	fmt.Fprintf(a.Out, "%s account %s [%s].\n", verb, result.Account.DisplayName(), result.Account.ID)
	if desktopCaptured {
		fmt.Fprintln(a.Out, "Captured Antigravity Desktop profile.")
	}
	return 0
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
