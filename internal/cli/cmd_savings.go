// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"

	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func (a *App) cmdSavings(args []string) int {
	fs := a.newFlagSet("ops savings")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("ops savings", "savings takes no positional arguments")
	}
	s, err := gateway.LoadSavings(a.Store.Dir, a.CodexStore, a.now())
	if err != nil {
		return a.failCode("savings_failed", "", "could not read gateway telemetry: %v", err)
	}
	if a.JSON {
		return a.okJSON(s)
	}
	percent := func(cached, total int64) float64 {
		if total == 0 {
			return 0
		}
		return 100 * float64(cached) / float64(total)
	}
	fmt.Fprintf(a.Out, "This week: %d rate-limit walls avoided · %.1f%% cache hit · ~$%.2f API list-price saved\n", s.Avoided, percent(s.Cached, s.Input), s.SubscriptionUSD+s.CacheDiscountUSD)
	fmt.Fprintf(a.Out, "Since %s · %d/%d input tokens cached · %d output tokens\n", s.WeekStart, s.Cached, s.Input, s.Output)
	fmt.Fprintf(a.Out, "Estimated · $%.2f Codex subscription usage at API prices + $%.2f API cache discounts\n", s.SubscriptionUSD, s.CacheDiscountUSD)
	fmt.Fprintf(a.Out, "Gateway totals · %d requests · %d final 429s\n", s.Requests, s.RateLimited)
	fmt.Fprintf(a.Out, "Credit ledger · $%.2f metered · %.1f%% cache hit (%d/%d input tokens)\n", s.MeteredUSD, percent(s.LedgerCached, s.LedgerInput), s.LedgerCached, s.LedgerInput)
	return 0
}
