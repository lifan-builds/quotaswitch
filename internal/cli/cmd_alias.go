// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"errors"
	"fmt"

	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func (a *App) cmdAlias(args []string) int {
	if len(args) == 0 {
		return a.usageFor("account alias", "alias requires set or clear")
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		return a.printCommandHelp("account alias")
	}
	fs := a.newFlagSet("account alias")
	if ok, code := a.parseFlags(fs, args[1:]); !ok {
		return code
	}
	switch args[0] {
	case "set":
		if fs.NArg() != 2 {
			return a.usageFor("account alias", "alias set requires a selector and alias")
		}
	case "clear":
		if fs.NArg() != 1 {
			return a.usageFor("account alias", "alias clear requires a selector")
		}
	default:
		return a.usageFor("account alias", "unknown alias command %q; use set or clear", args[0])
	}
	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch account status` or `quotaswitch account path` to check storage.", "could not read the account registry")
	}
	account, code := a.resolveOne(reg, fs.Arg(0), "Select an account", false)
	if code != 0 {
		return code
	}
	previous := account.Alias
	display := account.DisplayName()
	if args[0] == "clear" {
		if err := reg.ClearAlias(account.ID); err != nil {
			return a.failCode("registry_error", "Run `quotaswitch account status` to check storage health.", "could not clear the alias")
		}
	} else if err := reg.SetAlias(account.ID, fs.Arg(1)); err != nil {
		return a.usageFor("account alias", "%s", err)
	}
	if err := a.Store.Save(reg); err != nil {
		return a.registryFailure(err, "could not save the account registry")
	}
	updated := reg.FindByID(account.ID)
	if a.JSON {
		return a.okJSON(updated)
	}
	switch {
	case updated.Alias == "" && previous == "":
		fmt.Fprintf(a.Out, "%s has no alias.\n", display)
	case updated.Alias == "":
		fmt.Fprintf(a.Out, "Cleared alias %q for %s.\n", previous, display)
	case previous == "":
		fmt.Fprintf(a.Out, "Set alias %q for %s.\n", updated.Alias, display)
	case previous == updated.Alias:
		fmt.Fprintf(a.Out, "Alias for %s is already %q.\n", updated.DisplayName(), updated.Alias)
	default:
		fmt.Fprintf(a.Out, "Updated alias for %s from %q to %q.\n", display, previous, updated.Alias)
	}
	return 0
}

func (a *App) resolveFailureWithNumbers(query string, matches []registry.Account, numbers map[string]int) int {
	if len(matches) == 0 {
		return a.failCode("account_not_found", "Run `quotaswitch account list` to see stored accounts.", "no account matches %q", query)
	}
	candidates := make([]Candidate, 0, len(matches))
	for _, account := range matches {
		candidate := Candidate{
			ID:    account.ID,
			Email: account.Email,
			Alias: account.Alias,
		}
		if numbers != nil {
			candidate.Number = numbers[account.ID]
		}
		candidates = append(candidates, candidate)
	}
	return a.errorDoc(1, ErrorDoc{
		Code:       "ambiguous_query",
		Message:    fmt.Sprintf("query %q matches multiple accounts: %s", query, selectionSummary(matches)),
		Hint:       "Use a row number, exact email, alias, or account ID prefix.",
		Candidates: candidates,
	})
}

func (a *App) resolveOne(reg *registry.Registry, query, title string, withUsage bool) (*registry.Account, int) {
	matches := reg.Resolve(query)
	switch len(matches) {
	case 0:
		return nil, a.resolveFailureWithNumbers(query, matches, accountNumbers(reg))
	case 1:
		return &matches[0], 0
	default:
		if a.TTY && !a.JSON {
			selected, err := a.chooseAccount(matches, reg.Active, title, accountNumbers(reg), withUsage)
			if errors.Is(err, errCancelled) {
				fmt.Fprintln(a.Err, "cancelled")
				return nil, 1
			}
			if err != nil {
				return nil, a.failCode("selection_failed", "Run `quotaswitch account list` and pass a query instead.", "could not select an account")
			}
			return selected, 0
		}
		return nil, a.resolveFailureWithNumbers(query, matches, accountNumbers(reg))
	}
}
