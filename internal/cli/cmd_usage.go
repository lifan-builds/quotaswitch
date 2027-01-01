// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const usageGroupTimeout = 60 * time.Second
const usageGroupWorkers = 8

func (a *App) cmdUsage(args []string, codexOnly bool) int {
	name, provider := "usage", "agy"
	if codexOnly {
		name, provider = "codex", "codex"
	}
	fs := a.newFlagSet(name)
	var model string
	if !codexOnly {
		fs.StringVar(&provider, "provider", provider, "provider to inspect: agy, codex, or all")
		fs.StringVar(&model, "model", "", "Antigravity model to sample")
	}
	all := fs.Bool("all", false, "show every stored account")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 1 {
		return a.usageFor(name, "usage accepts at most one query")
	}
	if *all && fs.NArg() > 0 {
		return a.usageFor(name, "usage --all does not take a query")
	}
	prov := strings.ToLower(strings.TrimSpace(provider))
	if model != "" && prov != "agy" {
		return a.usageFor(name, "--model requires the agy provider")
	}
	switch prov {
	case "agy":
	case "codex":
		return a.usageCodex(*all, fs.Args())
	case "all":
		if fs.NArg() > 0 {
			return a.usageFor(name, "usage --provider=all takes no account query")
		}
		return a.cmdUsageAllProviders()
	default:
		return a.usageFor(name, "provider must be 'agy', 'codex', or 'all'")
	}
	if *all {
		return a.cmdUsageAll(model)
	}

	reg, err := a.Store.Load()
	if err != nil {
		return a.registryFailure(err, "could not read the account registry")
	}
	account, tokenFile, code := a.usageTarget(reg, fs.Arg(0))
	if code != 0 {
		return code
	}
	if a.UsageGroups == nil {
		return a.failCode("quota_error", "Try again later.", "quota group provider is unavailable")
	}
	ctx, cancel := context.WithTimeout(a.quotaContext(context.Background(), model), usageGroupTimeout)
	defer cancel()
	groups, err := a.UsageGroups.FetchGroups(ctx, tokenFile)
	if err != nil {
		return a.quotaFailure(err, usageLabel(account, tokenFile))
	}

	if a.JSON {
		payload := map[string]any{
			"account":     account,
			"email":       tokenFile.Email(),
			"plan":        groups.Plan,
			"sample":      groups.Sample,
			"description": groups.Description,
			"updated_at":  groups.UpdatedAt,
			"groups":      groups.Groups,
		}
		if groups.Stale {
			payload["stale"] = true
		}
		return a.okJSON(payload)
	}

	fmt.Fprintf(a.Out, "Account: %s\n", usageLabel(account, tokenFile))
	samplePrefix := ""
	if groups.Stale {
		samplePrefix = "stale "
	}
	renderSample(a.Out, samplePrefix, groups.Sample)
	if len(groups.Groups) == 0 {
		fmt.Fprintln(a.Out, "No quota groups returned.")
		return 0
	}
	fmt.Fprintln(a.Out)
	a.renderUsageGroupTable(groups)
	return 0
}

func renderSample(out io.Writer, prefix string, s *usage.Sample) {
	if s == nil {
		return
	}
	show := func(w usage.SampleWindow) string {
		if w.RemainingPercent == nil {
			return "missing"
		}
		return fmt.Sprintf("%d%%", *w.RemainingPercent)
	}
	source := s.Source
	if s.Fallback {
		source += " (fallback)"
	}
	fmt.Fprintf(out, "%s%s (%s) · group %s · 5h %s · weekly %s\n",
		prefix, s.Model, s.ModelSource, s.SampledGroup, show(s.FiveHour), show(s.Weekly))
	fmt.Fprintf(out, "%s%s · %s\n", prefix, source, s.SampledAt.Format(time.RFC3339))
	for _, code := range s.Warnings {
		switch code {
		case usage.LowWeekly:
			fmt.Fprintf(out, "%sWARNING %s: %s weekly %s is below %d%%. Route new work to another pool.\n", prefix, code, s.ExpectedGroup, show(s.Weekly), usage.LowHeadroomPercent)
		case usage.GroupMismatch:
			fmt.Fprintf(out, "%sWARNING %s: expected %s, sampled %s. Check the model before routing.\n", prefix, code, s.ExpectedGroup, s.SampledGroup)
		}
	}
}

type usageAccount struct {
	row    accountRow
	token  *agy.TokenFile
	groups usage.Groups
	err    error
}

func (a *App) cmdUsageAll(model string) int {
	if a.UsageGroups == nil {
		return a.failCode("quota_error", "Try again later.", "quota group provider is unavailable")
	}
	reg, err := a.Store.Load()
	if err != nil {
		return a.registryFailure(err, "could not read the account registry")
	}
	if len(reg.Accounts) == 0 {
		return a.failCode("account_not_found", "Run `quotaswitch add` or `quotaswitch login` first.", "no stored accounts")
	}
	activeID := reg.Active
	if read, err := a.Storage.Read(); err == nil {
		if matched, _ := reg.Match(read.Raw); matched != nil {
			activeID = matched.ID
		}
	}
	rows := a.pickerRows(reg.Accounts, activeID, accountNumbers(reg))
	accounts := make([]usageAccount, len(rows))
	for i := range rows {
		accounts[i].row = rows[i]
		if rows[i].token == nil {
			accounts[i].err = usage.ErrMissingAuth
			continue
		}
		accounts[i].token = rows[i].token
	}

	ctx, cancel := context.WithTimeout(a.quotaContext(context.Background(), model), usageGroupTimeout)
	defer cancel()
	jobs := make(chan int)
	workers := usageGroupWorkers
	if len(accounts) < workers {
		workers = len(accounts)
	}
	var wait sync.WaitGroup
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range jobs {
				if accounts[index].token == nil {
					continue
				}
				groups, err := a.UsageGroups.FetchGroups(ctx, accounts[index].token)
				accounts[index].groups = groups
				accounts[index].err = err
			}
		}()
	}
	for i := range accounts {
		if accounts[i].token != nil {
			jobs <- i
		}
	}
	close(jobs)
	wait.Wait()

	if !a.JSON {
		failures := map[string]int{}
		for i := range accounts {
			if accounts[i].err != nil {
				failures[usage.ShortError(accounts[i].err)]++
			}
		}
		a.warnUsageFailures(failures)
	}

	if a.JSON {
		payload := make([]map[string]any, 0, len(accounts))
		for i := range accounts {
			item := map[string]any{
				"number": accounts[i].row.Number,
				"id":     accounts[i].row.ID,
				"email":  accounts[i].row.Email,
				"alias":  accounts[i].row.Alias,
				"active": accounts[i].row.Active,
			}
			if accounts[i].err == nil {
				item["plan"] = accounts[i].groups.Plan
				item["sample"] = accounts[i].groups.Sample
				item["description"] = accounts[i].groups.Description
				item["updated_at"] = accounts[i].groups.UpdatedAt
				item["groups"] = accounts[i].groups.Groups
				if accounts[i].groups.Stale {
					item["stale"] = true
				}
			} else {
				item["usage_error"] = usage.ShortError(accounts[i].err)
			}
			payload = append(payload, item)
		}
		return a.okJSON(map[string]any{"accounts": payload})
	}

	a.renderUsageAllTable(accounts)
	return 0
}

func (a *App) renderUsageAllTable(accounts []usageAccount) {
	columns := []tableColumn{
		{Header: "#", Min: 2, Max: 2, Priority: 0, Right: true, Required: true},
		{Header: "ACCOUNT", Min: 14, Max: 36, Priority: 1, Required: true, Flex: true},
		{Header: "GROUP", Min: 20, Max: 30, Priority: 2, Required: true},
		{Header: "5H", Min: 5, Max: 5, Priority: 3, Right: true, Required: true},
		{Header: "5H RESET", Min: 16, Max: 16, Priority: 5},
		{Header: "WEEKLY", Min: 6, Max: 6, Priority: 4, Right: true, Required: true},
		{Header: "WEEKLY RESET", Min: 16, Max: 16, Priority: 6},
	}
	rows := make([]tableRow, 0, len(accounts)*3)
	for accountIndex, account := range accounts {
		if accountIndex > 0 {
			rows = append(rows, tableRow{Spacer: true})
		}
		label := account.row.displayName()
		if account.row.Active {
			label = "* " + label
		}
		number := fmt.Sprintf("%02d", account.row.Number)
		if account.err != nil {
			rows = append(rows, tableRow{Cells: []string{
				number, label, "(usage unavailable: " + usage.ShortError(account.err) + ")", "-", "-", "-", "-",
			}})
			continue
		}
		if account.groups.Sample != nil {
			var info strings.Builder
			prefix := number + "  "
			if account.groups.Stale {
				prefix += "stale "
			}
			renderSample(&info, prefix, account.groups.Sample)
			rows = append(rows, tableRow{Group: strings.TrimSuffix(info.String(), "\n")})
		}
		if len(account.groups.Groups) == 0 {
			rows = append(rows, tableRow{Cells: []string{number, label, "(no quota groups returned)", "-", "-", "-", "-"}})
			continue
		}
		for i, group := range account.groups.Groups {
			rowNumber := ""
			rowLabel := ""
			if i == 0 {
				rowNumber = number
				rowLabel = label
			}
			five := group.Bucket("5h")
			weekly := group.Bucket("weekly")
			rows = append(rows, tableRow{Cells: []string{
				rowNumber,
				rowLabel,
				quotaGroupLabel(group.Name, group.ModelGroup),
				a.groupPercent(five, account.groups.Stale),
				formatGroupReset(five),
				a.groupPercent(weekly, account.groups.Stale),
				formatGroupReset(weekly),
			}})
		}
	}
	a.renderTable(a.Out, a.tableWidth(), columns, rows, "\n")
}

func (a *App) renderUsageGroupTable(groups usage.Groups) {
	columns := []tableColumn{
		{Header: "GROUP", Min: 20, Max: 32, Priority: 0, Required: true, Flex: true},
		{Header: "5H", Min: 5, Max: 5, Priority: 1, Right: true},
		{Header: "5H RESET", Min: 16, Max: 16, Priority: 2},
		{Header: "WEEKLY", Min: 8, Max: 8, Priority: 3, Right: true},
		{Header: "WEEKLY RESET", Min: 16, Max: 16, Priority: 4},
	}
	rows := make([]tableRow, 0, len(groups.Groups))
	for _, group := range groups.Groups {
		five := group.Bucket("5h")
		weekly := group.Bucket("weekly")
		rows = append(rows, tableRow{Cells: []string{
			quotaGroupLabel(group.Name, group.ModelGroup),
			a.groupPercent(five, groups.Stale),
			formatGroupReset(five),
			a.groupPercent(weekly, groups.Stale),
			formatGroupReset(weekly),
		}})
	}
	a.renderTable(a.Out, a.tableWidth(), columns, rows, "\n")
}

func (a *App) groupPercent(bucket *usage.GroupBucket, stale bool) string {
	if bucket == nil {
		return "-"
	}
	return a.quotaPercent(bucket.RemainingPercent, stale)
}

func formatGroupReset(bucket *usage.GroupBucket) string {
	if bucket == nil || strings.TrimSpace(bucket.ResetTime) == "" {
		return "-"
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, bucket.ResetTime); err == nil {
			return parsed.Local().Format("2006-01-02 15:04")
		}
	}
	return bucket.ResetTime
}

func (a *App) usageTarget(reg *registry.Registry, query string) (*registry.Account, *agy.TokenFile, int) {
	if query != "" {
		selected, code := a.resolveOne(reg, query, "Select an account for usage", false)
		if code != 0 {
			return nil, nil, code
		}
		raw, err := a.Store.LoadToken(selected.ID)
		if err != nil {
			return nil, nil, a.failCode("registry_error", "Run `quotaswitch status` to check storage health.", "could not read the stored credential for %s", selected.DisplayName())
		}
		tokenFile, err := agy.ParseTokenFile(raw)
		if err != nil {
			return nil, nil, a.failCode("credential_error", "Remove and re-add the account, or sign in again with `quotaswitch login`.", "stored credential for %s is unusable", selected.DisplayName())
		}
		return selected, tokenFile, 0
	}

	read, err := a.Storage.Read()
	if err == nil {
		tokenFile, parseErr := agy.ParseTokenFile(read.Raw)
		if parseErr != nil {
			return nil, nil, a.failCode("credential_error", "Sign in with agy again, or use `quotaswitch login`.", "the live agy credential is invalid")
		}
		matched, _ := reg.Match(read.Raw)
		return matched, tokenFile, 0
	}
	if !errors.Is(err, agy.ErrNoCredentials) {
		return nil, nil, a.failCode("credential_error", "Run `quotaswitch status` to check keyring and file-mirror access.", "could not read the live agy credential")
	}
	if reg.Active == "" {
		return nil, nil, a.failCode("credential_not_found", "Sign in with `agy` first, or use `quotaswitch login`.", "no live or active agy credential")
	}
	selected := reg.FindByID(reg.Active)
	if selected == nil {
		return nil, nil, a.failCode("credential_not_found", "Run `quotaswitch list` to check the active account.", "the active account is no longer stored")
	}
	raw, err := a.Store.LoadToken(selected.ID)
	if err != nil {
		return nil, nil, a.failCode("registry_error", "Run `quotaswitch status` to check storage health.", "could not read the stored credential for %s", selected.DisplayName())
	}
	tokenFile, err := agy.ParseTokenFile(raw)
	if err != nil {
		return nil, nil, a.failCode("credential_error", "Remove and re-add the account, or sign in again with `quotaswitch login`.", "stored credential for %s is unusable", selected.DisplayName())
	}
	return selected, tokenFile, 0
}

func (a *App) quotaFailure(err error, label string) int {
	code := "quota_error"
	hint := "Try again later; `quotaswitch list` still shows the shared quota summary."
	switch {
	case errors.Is(err, usage.ErrMissingAuth), errors.Is(err, usage.ErrRefresh), errors.Is(err, usage.ErrAuth):
		code = "credential_error"
		hint = "Sign in again with `quotaswitch login`."
	case errors.Is(err, usage.ErrForbidden), errors.Is(err, usage.ErrUnsupported):
		hint = "This account may not expose quota data."
	}
	return a.failCode(code, hint, "could not fetch quota details for %s (%s)", label, usage.ShortError(err))
}

func usageLabel(account *registry.Account, tokenFile *agy.TokenFile) string {
	if account != nil {
		return account.DisplayName()
	}
	if tokenFile != nil {
		if email := tokenFile.Email(); email != "" {
			return email + " (live)"
		}
	}
	return "the live account"
}

func (a *App) cmdUsageAllProviders() int {
	if a.JSON {
		return a.cmdListAllProviders(false, false, false)
	}
	now := a.now()
	agyRows, err := a.agyAccountRows(true)
	if err != nil {
		return a.registryFailure(err, "could not read the account registry")
	}
	var codexRows []accountRow
	if a.CodexStore != nil && a.CodexStore.Exists() {
		codexRows, err = a.codexListRows(a.CodexStore, now, false, false)
		if err != nil {
			return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
		}
	}
	fmt.Fprintln(a.Out, "=== Antigravity (agy) ===")
	if len(agyRows) == 0 {
		fmt.Fprintln(a.Out, "No Antigravity accounts stored.")
	} else {
		a.renderAccountRows(agyRows, now)
	}
	fmt.Fprintln(a.Out, "\n=== OpenAI Codex (codex) ===")
	if len(codexRows) == 0 {
		fmt.Fprintln(a.Out, "No Codex accounts stored.")
	} else {
		a.renderAccountRows(codexRows, now)
	}
	return 0
}
