// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/devin"
)

const devinFetchTimeout = 20 * time.Second

func (a *App) cmdDevin(args []string) int {
	if len(args) == 0 {
		return a.printCommandHelp("devin")
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		return a.printCommandHelp("devin")
	case "status":
		a.Command = "devin.status"
		return a.cmdDevinStatus(rest)
	case "usage":
		a.Command = "devin.usage"
		return a.cmdDevinUsage(rest)
	case "model":
		a.Command = "devin.model"
		return a.cmdDevinModel(rest)
	default:
		return a.usageFor("devin", "unknown devin subcommand %q (expected status, usage, or model)", sub)
	}
}

func (a *App) fetchDevinStatus(includeUsage bool) devin.Status {
	if a.Devin == nil {
		return devin.Status{
			Provider:   "devin",
			State:      devin.StateMissing,
			UsageError: "cli_missing",
			UpdatedAt:  a.now().UTC(),
		}
	}
	if cache, ok := a.Devin.(*devin.Cache); ok {
		cache.SetNow(a.now)
	}
	ctx, cancel := context.WithTimeout(context.Background(), devinFetchTimeout)
	defer cancel()
	st := a.Devin.FetchStatus(ctx, includeUsage)
	if st.Provider == "" {
		st.Provider = "devin"
	}
	if includeUsage && (st.State == devin.StateUsable || st.State == devin.StateExhausted) {
		st = st.WithFreshness(a.now().UTC(), devin.MaxSessionAge)
	}
	if st.Model == "" {
		if cfgModel, err := devin.ReadConfiguredModel(a.devinConfigPath()); err == nil && cfgModel != "" {
			st.Model = cfgModel
		}
	}
	return st
}

func (a *App) devinConfigPath() string {
	if strings.TrimSpace(a.DevinConfigPath) != "" {
		return a.DevinConfigPath
	}
	return devin.DefaultConfigPath()
}

type devinModelDoc struct {
	Model   string `json:"model,omitempty"`
	Default bool   `json:"default,omitempty"`
	Changed bool   `json:"changed,omitempty"`
}

func (a *App) cmdDevinModel(args []string) int {
	fs := a.newFlagSet("devin")
	clearFlag := fs.Bool("clear", false, "clear the configured Devin default model")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if *clearFlag && fs.NArg() > 0 {
		return a.usageFor("devin", "devin model --clear takes no model argument")
	}
	if fs.NArg() > 1 {
		return a.usageFor("devin", "devin model accepts at most one model UID or alias")
	}
	cfgPath := a.devinConfigPath()
	if *clearFlag {
		upd, err := devin.SetConfiguredModel(cfgPath, "")
		if err != nil {
			return a.failCode("devin_config_error", "Check ~/.config/devin/config.json permissions and JSON syntax.", "could not clear Devin model: %v", err)
		}
		doc := devinModelDoc{Default: true, Changed: upd.Changed}
		if a.JSON {
			return a.okJSON(doc)
		}
		fmt.Fprintln(a.Out, "Devin model: default (cleared)")
		return 0
	}
	if fs.NArg() == 1 {
		normalized, err := devin.NormalizeModel(fs.Arg(0))
		if err != nil || normalized == "" {
			return a.usageFor("devin", "invalid Devin model %q: %v", fs.Arg(0), err)
		}
		upd, err := devin.SetConfiguredModel(cfgPath, normalized)
		if err != nil {
			return a.failCode("devin_config_error", "Check ~/.config/devin/config.json permissions and JSON syntax.", "could not update Devin model: %v", err)
		}
		doc := devinModelDoc{Model: upd.Current, Changed: upd.Changed}
		if a.JSON {
			return a.okJSON(doc)
		}
		fmt.Fprintf(a.Out, "Devin model: %s\n", upd.Current)
		return 0
	}
	current, err := devin.ReadConfiguredModel(cfgPath)
	if err != nil {
		return a.failCode("devin_config_error", "Check ~/.config/devin/config.json permissions and JSON syntax.", "could not read Devin model: %v", err)
	}
	doc := devinModelDoc{Model: current, Default: current == ""}
	if a.JSON {
		return a.okJSON(doc)
	}
	if current == "" {
		fmt.Fprintln(a.Out, "Devin model: default (unset)")
	} else {
		fmt.Fprintf(a.Out, "Devin model: %s\n", current)
	}
	return 0
}

func (a *App) cmdDevinStatus(args []string) int {
	fs := a.newFlagSet("devin")
	noUsage := fs.Bool("no-usage", false, "skip live subscription quota lookup")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("devin", "devin status takes no arguments")
	}
	st := a.fetchDevinStatus(!*noUsage)
	if a.JSON {
		return a.okJSON(st)
	}
	a.renderDevinStatusText(st, !*noUsage)
	return 0
}

func (a *App) cmdDevinUsage(args []string) int {
	fs := a.newFlagSet("devin")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("devin", "devin usage takes no arguments")
	}
	st := a.fetchDevinStatus(true)
	if a.JSON {
		return a.okJSON(st)
	}
	a.renderDevinUsageText(st)
	return 0
}

func (a *App) renderDevinStatusText(st devin.Status, withUsage bool) {
	now := a.now()
	fmt.Fprintf(a.Out, "Devin CLI:     %s\n", map[bool]string{true: "installed", false: "missing"}[st.Installed])
	fmt.Fprintf(a.Out, "Authenticated: %s\n", map[bool]string{true: "yes", false: "no"}[st.Authenticated])
	fmt.Fprintf(a.Out, "Account:       %s\n", devinAccountLabel(st))
	fmt.Fprintf(a.Out, "Plan:          %s\n", devinPlanLabel(st))
	if st.Model != "" {
		fmt.Fprintf(a.Out, "Model:         %s\n", st.Model)
	}
	fmt.Fprintf(a.Out, "State:         %s\n", a.devinStateCell(st))
	if withUsage {
		if st.RemainingPercent != nil {
			fmt.Fprintf(a.Out, "Remaining:     %s\n", a.quotaPercent(*st.RemainingPercent, st.Stale))
		}
		if rst := a.devinResetText(st, now); rst != "-" {
			fmt.Fprintf(a.Out, "Reset:         %s\n", rst)
		}
	}
	if st.UsageError != "" && st.State != devin.StateUsable {
		fmt.Fprintf(a.Out, "Note:          %s\n", st.UsageError)
	}
}

func (a *App) renderDevinUsageText(st devin.Status) {
	now := a.now()
	switch st.State {
	case devin.StateMissing:
		fmt.Fprintln(a.Out, "Devin CLI is not installed.")
		return
	case devin.StateLoggedOut:
		fmt.Fprintln(a.Out, "Devin CLI is not logged in. Run `devin auth login`.")
		return
	}
	a.renderDevinTable(a.Out, a.tableWidth(), st, now)
}

func devinAccountLabel(st devin.Status) string {
	switch {
	case st.Account != "" && st.Email != "" && !strings.EqualFold(st.Account, st.Email):
		return st.Account + " (" + st.Email + ")"
	case st.Account != "":
		return st.Account
	case st.Email != "":
		return st.Email
	default:
		return "-"
	}
}

func devinPlanLabel(st devin.Status) string {
	if st.Plan != "" {
		return st.Plan
	}
	if st.Tier != "" {
		return st.Tier
	}
	return "-"
}

func (a *App) devinStateCell(st devin.Status) string {
	switch st.State {
	case devin.StateUsable:
		return a.green(st.State)
	case devin.StateExhausted, devin.StateLoggedOut:
		return a.red(st.State)
	case devin.StateStale, devin.StateUnavailable:
		return a.yellow(st.State)
	default:
		return a.dim(valueOr(st.State, devin.StateMissing))
	}
}

func (a *App) devinResetText(st devin.Status, now time.Time) string {
	if st.ResetsAt != nil {
		return humanUntil(*st.ResetsAt, now)
	}
	if st.ResetIn != "" {
		return "in " + st.ResetIn
	}
	if st.UsageError != "" && st.State != devin.StateUsable {
		return a.red(st.UsageError)
	}
	return "-"
}

func (a *App) renderDevinTable(w io.Writer, width int, st devin.Status, now time.Time) {
	columns := []tableColumn{
		{Header: "#", Min: 2, Max: 2, Right: true, Required: true},
		{Header: "", Min: 1, Max: 1, Required: true},
		{Header: "ACCOUNT", Min: 12, Max: 44, Required: true, Flex: true},
		{Header: "PLAN", Min: 4, Max: 12, Priority: 3},
		{Header: "STATE", Min: 6, Max: 11, Priority: 1, Required: true},
		{Header: "DAILY", Min: 5, Max: 5, Right: true, Priority: 2},
		{Header: "WEEKLY", Min: 6, Max: 6, Right: true, Required: true},
		{Header: "RESET", Min: 5, Max: 24, Priority: 0},
	}
	marker := " "
	if st.Authenticated {
		marker = a.green("*")
	}
	daily := "-"
	if st.Daily != nil {
		daily = a.quotaPercent(st.Daily.RemainingPercent, st.Stale)
	}
	weekly := "-"
	if st.Weekly != nil {
		weekly = a.quotaPercent(st.Weekly.RemainingPercent, st.Stale)
	}
	rows := []tableRow{{
		Cells: []string{
			"01",
			marker,
			devinAccountLabel(st),
			devinPlanLabel(st),
			a.devinStateCell(st),
			daily,
			weekly,
			a.devinResetText(st, now),
		},
	}}
	a.renderTable(w, width, columns, rows, "\n")
}

func (a *App) dashDevinSummary(st devin.Status, now time.Time) string {
	plan := devinPlanLabel(st)
	switch st.State {
	case devin.StateMissing:
		return "CLI not installed"
	case devin.StateLoggedOut:
		return "installed · logged out"
	case devin.StateUnavailable:
		reason := valueOr(st.UsageError, "unavailable")
		if plan != "-" {
			return fmt.Sprintf("%s · quota unavailable (%s)", plan, reason)
		}
		return fmt.Sprintf("quota unavailable (%s)", reason)
	case devin.StateStale:
		detail := "stale quota"
		if st.RemainingPercent != nil {
			detail = fmt.Sprintf("stale (%d%%*)", *st.RemainingPercent)
		}
		if plan != "-" {
			return fmt.Sprintf("%s · %s", plan, detail)
		}
		return detail
	case devin.StateExhausted:
		parts := []string{}
		if plan != "-" {
			parts = append(parts, plan)
		}
		parts = append(parts, "exhausted (0% remaining)", "overage blocked")
		if st.ResetsAt != nil {
			parts = append(parts, "next reset "+humanUntil(*st.ResetsAt, now))
		} else if st.ResetIn != "" {
			parts = append(parts, "next reset in "+st.ResetIn)
		}
		return strings.Join(parts, " · ")
	case devin.StateUsable:
		parts := []string{}
		if plan != "-" {
			parts = append(parts, plan)
		}
		if st.RemainingPercent != nil {
			parts = append(parts, fmt.Sprintf("%d%% remaining", *st.RemainingPercent))
		}
		if st.ResetsAt != nil {
			parts = append(parts, "next reset "+humanUntil(*st.ResetsAt, now))
		} else if st.ResetIn != "" {
			parts = append(parts, "next reset in "+st.ResetIn)
		}
		return strings.Join(parts, " · ")
	default:
		return st.State
	}
}
