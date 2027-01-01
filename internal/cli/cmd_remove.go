// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func (a *App) cmdRemove(args []string) int {
	fs := a.newFlagSet("account remove")
	all := fs.Bool("all", false, "remove every stored account")
	logout := fs.Bool("logout", false, "also delete the live agy credential when removing the active account")
	yes := fs.Bool("yes", false, "skip the confirmation prompt")
	live := fs.Bool("live", false, "interactive live view")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}

	if *live {
		if fs.NArg() > 0 || *all {
			return a.usageFor("account remove", "remove --live does not take selectors or --all")
		}
		return a.runLive(liveModeRemove, &liveState{logout: *logout})
	}
	if *all && fs.NArg() > 0 {
		return a.usageFor("account remove", "remove --all cannot be combined with a query")
	}
	if a.JSON && !*all && fs.NArg() == 0 {
		return a.usageFor("account remove", "remove --json requires one or more queries or --all")
	}
	if !*all && fs.NArg() == 0 && !a.TTY {
		return a.usageFor("account remove", "specify one or more account queries, or pass --all")
	}

	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch account status` or `quotaswitch account path` to check storage.", "could not read the account registry")
	}
	if len(reg.Accounts) == 0 {
		return a.failCode("account_not_found", "Run `quotaswitch account add` or `quotaswitch login agy` first.", "no stored accounts to remove")
	}

	var selected []registry.Account
	switch {
	case *all:
		selected = append(selected, reg.Accounts...)
	case fs.NArg() > 0:
		for _, query := range fs.Args() {
			account, code := a.resolveOne(reg, query, "Select an account to remove", false)
			if code != 0 {
				return code
			}
			selected = append(selected, *account)
		}
	default:
		fmt.Fprintln(a.Out, "Stored accounts:")
		a.renderAccountRows(a.pickerRows(reg.Accounts, reg.Active, accountNumbers(reg)), a.now())
		answer, err := a.readLine("Remove which accounts? (numbers, aliases, emails, or 'all'): ")
		if err != nil {
			return a.failCode("input_error", "Try again, or pass selectors on the command line.", "could not read the selection")
		}
		if strings.EqualFold(strings.TrimSpace(answer), "all") {
			selected = append(selected, reg.Accounts...)
		} else {
			for _, token := range strings.Split(answer, ",") {
				token = strings.TrimSpace(token)
				if token == "" {
					continue
				}
				account, code := a.resolveOne(reg, token, "Select an account to remove", false)
				if code != 0 {
					return code
				}
				selected = append(selected, *account)
			}
		}
	}

	selected = dedupeAccounts(selected)
	if len(selected) == 0 {
		if a.JSON {
			return a.failCode("account_not_found", "Pass one or more account queries or --all.", "no accounts selected")
		}
		fmt.Fprintln(a.Out, "Nothing selected.")
		return 0
	}

	if !*yes {
		if !a.TTY {
			return a.failCode("confirmation_required", "Re-run with --yes to confirm.", "refusing to remove %d account(s) without --yes", len(selected))
		}
		answer, err := a.readLine(fmt.Sprintf("Remove %d account(s)? [y/N]: ", len(selected)))
		if err != nil || !isYes(answer) {
			if a.JSON {
				return a.failCode("confirmation_declined", "Re-run with --yes to confirm.", "removal cancelled")
			}
			fmt.Fprintln(a.Out, "Cancelled.")
			return 1
		}
	}

	var matched *registry.Account
	if read, err := a.Storage.Read(); err == nil {
		matched, _ = reg.Match(read.Raw)
	} else if !errors.Is(err, agy.ErrNoCredentials) {
		a.warn("%v", err)
	}

	removeIDs := make(map[string]bool, len(selected))
	for _, account := range selected {
		removeIDs[account.ID] = true
	}
	if matched != nil && !*logout && removeIDs[matched.ID] {
		a.warn("agy is still signed in to %s; the live credential was kept (use --logout to remove it)", matched.DisplayName())
	}
	removeCurrent := *logout && matched != nil && removeIDs[matched.ID]
	if removeCurrent {
		if err := a.Storage.SnapshotCurrent(); err != nil {
			return a.failCode("backup_error", "Check the backup directory permissions.", "could not back up the current agy credential")
		}
	}

	removed, err := a.Store.RemoveAccounts(selected)
	if err != nil {
		if len(removed) != 0 {
			return a.failCode("state_uncertain", "Run `quotaswitch account clean` to remove leftover snapshots.", "registry updated but some snapshots could not be removed")
		}
		return a.registryFailure(err, "could not update the account registry")
	}

	loggedOut := false
	if removeCurrent {
		if err := a.Storage.Delete(); err != nil {
			if errors.Is(err, agy.ErrBackup) {
				a.warn("could not back up the live agy credential before logout: %v", err)
			} else {
				a.warn("could not remove the live agy credential: %v", err)
			}
		} else {
			loggedOut = true
			if !a.JSON {
				fmt.Fprintln(a.Out, "Removed the live agy credential.")
			}
		}
	}

	if a.JSON {
		return a.okJSON(map[string]any{
			"removed":    removed,
			"logged_out": loggedOut,
		})
	}
	for _, account := range removed {
		fmt.Fprintf(a.Out, "Removed %s (%s).\n", account.DisplayName(), account.ID)
	}
	return 0
}

func dedupeAccounts(accounts []registry.Account) []registry.Account {
	seen := make(map[string]bool, len(accounts))
	result := make([]registry.Account, 0, len(accounts))
	for _, account := range accounts {
		if seen[account.ID] {
			continue
		}
		seen[account.ID] = true
		result = append(result, account)
	}
	return result
}
