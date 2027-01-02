// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func (a *App) cmdCodexDiagnose(args []string) int {
	fs := a.newFlagSet("codex")
	probe := fs.Bool("probe", false, "check one OAuth account without refreshing")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 1 || (*probe && fs.NArg() != 1) {
		return a.usageFor("codex", "diagnose accepts one optional query, required with --probe")
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts")
	}
	accounts := data.Accounts
	if fs.NArg() == 1 {
		acct, err := codex.Resolve(data, fs.Arg(0))
		if err != nil {
			return a.failCode("codex_account_error", "", "%v", err)
		}
		if acct.AuthMode != codex.AuthModeChatGPT {
			return a.usageFor("codex", "diagnose requires a Codex OAuth account")
		}
		accounts = []codex.StoredAccount{*acct}
	}
	var events map[string]codex.AuthEvent
	if !*probe {
		events, err = store.LatestAuthEvents()
		if err != nil {
			return a.failCode("codex_store_error", "", "could not read Codex auth events")
		}
	}
	type row struct {
		codex.AuthEvent
		Diagnosis string `json:"diagnosis"`
	}
	rows := make([]row, 0, len(accounts))
	for _, acct := range accounts {
		if acct.AuthMode != codex.AuthModeChatGPT {
			continue
		}
		event := acct.LastObservation(events)
		if *probe {
			ctx, cancel := context.WithTimeout(context.Background(), codexUsageTimeout)
			event, err = a.CodexUsage.ProbeAuth(ctx, store, acct)
			cancel()
			if err != nil {
				return a.failCode("codex_probe_failed", "", "Codex probe failed: %v", err)
			}
		}
		rows = append(rows, row{event, event.Diagnosis()})
	}
	if login, ok := events[""]; ok && fs.NArg() == 0 {
		rows = append(rows, row{login, login.Diagnosis()})
	}
	if a.JSON {
		return a.okJSON(map[string]any{"observations": rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(a.Out, "No Codex OAuth accounts or sign-in errors.")
	}
	for _, r := range rows {
		fmt.Fprintf(a.Out, "account_id=%s %s source=%s http_status=%d request_id=%s error_code=%s", r.AccountID, r.Diagnosis, r.Source, r.Status, r.RequestID, r.Code)
		if r.BodyRequestID != "" {
			fmt.Fprintf(a.Out, " body_request_id=%s", r.BodyRequestID)
		}
		if !r.At.IsZero() {
			fmt.Fprintf(a.Out, " at=%s", r.At.Format(time.RFC3339))
		}
		fmt.Fprintln(a.Out)
	}
	return 0
}
