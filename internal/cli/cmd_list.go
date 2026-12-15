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
	fs := a.newFlagSet("list")
	provider := fs.String("provider", "agy", "provider to list: agy, codex, devin, or all")
	activeOnly := fs.Bool("active", false, "only show the active account")
	noSync := fs.Bool("no-sync", false, "do not refresh the stored snapshot of the live account")
	noUsage := fs.Bool("no-usage", false, "do not look up plan and quota")
	live := fs.Bool("live", false, "interactive live view")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("list", "list takes no arguments")
	}
	prov := strings.ToLower(strings.TrimSpace(*provider))
	switch prov {
	case "agy":
	case "codex":
		if *live {
			return a.usageFor("list", "list --live is currently supported for --provider=agy")
		}
		var fwd []string
		if *activeOnly {
			fwd = append(fwd, "--active")
		}
		if *noSync {
			fwd = append(fwd, "--no-sync")
		}
		if *noUsage {
			fwd = append(fwd, "--no-usage")
		}
		return a.cmdCodexList(fwd)
	case "devin":
		if *live {
			return a.usageFor("list", "list --live is currently supported for --provider=agy")
		}
		st := a.fetchDevinStatus(!*noUsage)
		if a.JSON {
			return a.okJSON(map[string]any{
				"provider": "devin",
				"devin":    st,
			})
		}
		a.renderDevinUsageText(st)
		return 0
	case "all":
		if *live {
			return a.usageFor("list", "list --live is currently supported for --provider=agy")
		}
		return a.cmdListAllProviders(*activeOnly, *noSync, *noUsage)
	default:
		return a.usageFor("list", "provider must be 'agy', 'codex', 'devin', or 'all'")
	}
	if *live {
		if *activeOnly {
			return a.usageFor("list", "list --live cannot be combined with --active")
		}
		return a.runLive(liveModeList, &liveState{})
	}

	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch status` or `quotaswitch path` to check storage.", "could not read the account registry")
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
		if matched != nil && !*noSync {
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

	if !*noUsage {
		failures := map[string]int{}
		for code, count := range a.enrichUsage(storedRows) {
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
				for code, count := range a.enrichUsage(single) {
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
	if *activeOnly {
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
		if *activeOnly && len(reg.Accounts) > 0 {
			fmt.Fprintln(a.Out, "No active account. Run \"quotaswitch switch\" to choose one.")
			return 0
		}
		fmt.Fprintln(a.Out, "No accounts yet.")
		fmt.Fprintln(a.Out, "Sign in with agy and run \"quotaswitch add\", or run \"quotaswitch login\".")
		return 0
	}

	if a.JSON {
		if *activeOnly {
			storedRows = filterActiveRows(storedRows, matched)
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
		fmt.Fprintln(a.Out, a.yellow("The live agy account is not in the registry. Run \"quotaswitch add\" to store it."))
		fmt.Fprintln(a.Out)
	}
	if a.Storage != nil {
		if mirror := a.Storage.InspectMirror(); mirror.SplitBrain {
			fmt.Fprintln(a.Out, a.yellow("WARNING: "+mirror.State+" (run \"quotaswitch status --fix\")."))
			fmt.Fprintln(a.Out)
		}
	}
	if proc, ok := a.inspectAgyProcesses(reg); ok && proc.Stale > 0 {
		fmt.Fprintln(a.Out, a.yellow("WARNING: "+staleAgyWarningText(proc)))
		fmt.Fprintln(a.Out)
	}
	a.renderAccountRows(displayRows, now)
	return 0
}

func filterActiveRows(rows []accountRow, matched *registry.Account) []accountRow {
	if matched == nil {
		return []accountRow{}
	}
	for _, row := range rows {
		if row.ID == matched.ID {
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
	fs := a.newFlagSet("add")
	alias := fs.String("alias", "", "short name used by switch/remove queries")
	target := fs.String("target", "all", "capture target: all, cli, or desktop")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("add", "add takes no positional arguments")
	}
	if *alias != "" {
		if err := registry.ValidateAlias(*alias); err != nil {
			return a.usageFor("add", "%s", err)
		}
	}

	read, err := a.Storage.Read()
	if errors.Is(err, agy.ErrNoCredentials) {
		return a.failCode("credential_not_found", "Sign in with `agy` first, or use `quotaswitch login`.", "no agy credentials found")
	}
	if err != nil {
		return a.failCode("credential_error", "Run `quotaswitch status` to check keyring and file-mirror access.", "could not read the agy credential")
	}
	if _, err := agy.ParseTokenFile(read.Raw); err != nil {
		return a.failCode("credential_error", "Sign in with agy again, or use `quotaswitch login`.", "the live agy credential is invalid")
	}
	result, err := a.Store.Upsert(read.Raw, *alias, true)
	if err != nil {
		return a.registryFailure(err, "could not save the live agy credential")
	}

	desktopCaptured := false
	if a.Desktop != nil && (*target == "all" || *target == "desktop") {
		if desktop.HasProfile(a.Desktop.ConfigDir) {
			deskDest := a.Store.DesktopProfilePath(result.Account.ID)
			if err := a.Desktop.Snapshot(deskDest); err == nil {
				desktopCaptured = true
				result.Account.HasDesktop = true
				if reg, err := a.Store.Load(); err == nil {
					for i := range reg.Accounts {
						if reg.Accounts[i].ID == result.Account.ID {
							reg.Accounts[i].HasDesktop = true
							break
						}
					}
					_ = a.Store.Save(reg)
				}
			}
		} else if *target == "desktop" {
			return a.failCode("desktop_profile_not_found", "Log in to Antigravity Desktop first.", "no active Antigravity Desktop profile found")
		}
	}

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

func (a *App) cmdCurrent(args []string) int {
	fs := a.newFlagSet("current")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("current", "current takes no arguments")
	}

	read, err := a.Storage.Read()
	if errors.Is(err, agy.ErrNoCredentials) {
		return a.failCode("credential_not_found", "Sign in with `agy`, or use `quotaswitch login`.", "no agy credentials found")
	}
	if err != nil {
		return a.failCode("credential_error", "Run `quotaswitch status` to check keyring and file-mirror access.", "could not read the agy credential")
	}
	tf, err := agy.ParseTokenFile(read.Raw)
	if err != nil {
		return a.failCode("credential_error", "Sign in again with `agy` or `quotaswitch login`.", "the live agy credential is invalid")
	}
	now := a.now()
	row := accountRow{
		Active:     true,
		Stored:     true,
		Email:      tf.Email(),
		AuthMethod: tf.AuthMethod,
		Source:     string(read.Source),
	}
	if expiry, ok := tf.ExpiryTime(); ok {
		value := expiry
		row.ExpiresAt = &value
		row.Expired = !expiry.After(now)
	}
	if a.JSON {
		return a.okJSON(row)
	}
	name := row.Email
	if name == "" {
		name = "(unknown account)"
	}
	fmt.Fprintf(a.Out, "%s\n", name)
	fmt.Fprintf(a.Out, "  source: %s\n", read.Source)
	if row.ExpiresAt != nil {
		fmt.Fprintf(a.Out, "  token:  %s\n", humanUntil(*row.ExpiresAt, now))
	}
	fmt.Fprintf(a.Out, "  method: %s\n", valueOr(row.AuthMethod, "-"))
	return 0
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
