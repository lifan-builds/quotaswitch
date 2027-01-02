// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func (a *App) cmdCodexCredits(args []string) int {
	fs := a.newFlagSet("codex")
	syncNow := fs.Bool("sync", false, "sync server-side spend via GET /v1/organization/costs for accounts with an admin key")
	setQuery := fs.String("set", "", "calibrate credit grant/balance for the matching API-key account")
	grantStr := fs.String("grant", "", "total promotional credit grant in USD (e.g. 120)")
	usedStr := fs.String("used", "", "current used USD baseline (e.g. 0.07)")
	remStr := fs.String("remaining", "", "current remaining USD balance (e.g. 119.93)")
	floorStr := fs.String("floor", "", "custom stop floor in USD (default $3.00 for official OpenAI API, $0.00 for relays; set 0 for zero-spill grants)")
	baseURLStr := fs.String("base-url", "", "custom relay base URL (relays only)")
	wireAPIStr := fs.String("wire-api", "", "relay wire API: responses or chat_completions (relays only)")
	expiresStr := fs.String("expires", "", "promotional credit expiry date (YYYY-MM-DD or RFC3339)")
	aliasStr := fs.String("alias", "", "rename the API-key account alias")
	resetMetered := fs.Bool("reset-metered", true, "reset incremental gateway metered_usd when calibrating --used/--remaining")
	exhaustedStr := fs.String("exhausted", "", "explicitly mark account exhausted (true or false)")
	noCardVerifiedStr := fs.String("no-card-verified", "", "explicitly record verified no-payment-method status for official OpenAI API accounts (true or false)")
	cardOnFileStr := fs.String("card-on-file", "", "mark whether an official OpenAI API org has a payment card on file (true or false)")
	adminKeyStdin := fs.Bool("admin-key-stdin", false, "read an optional sk-admin-... key from stdin (or empty stdin to clear)")
	var headerFlags stringSliceFlag
	var modelFlags stringSliceFlag
	fs.Var(&headerFlags, "header", "extra HTTP header in 'Name: Value' format (relays only, repeatable)")
	fs.Var(&modelFlags, "models", "comma-separated model allowlist (relays only, repeatable)")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	resetMeteredExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "reset-metered" {
			resetMeteredExplicit = true
		}
	})
	if fs.NArg() > 0 {
		return a.usageFor("codex", "codex credits takes flags only (use --set <query> to calibrate)")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	now := a.now()

	if strings.TrimSpace(*setQuery) != "" {
		return a.applyCodexCreditCalibration(
			store,
			data,
			strings.TrimSpace(*setQuery),
			*grantStr,
			*usedStr,
			*remStr,
			*floorStr,
			*baseURLStr,
			*wireAPIStr,
			*expiresStr,
			*aliasStr,
			*exhaustedStr,
			*noCardVerifiedStr,
			*cardOnFileStr,
			headerFlags,
			modelFlags,
			*resetMetered,
			resetMeteredExplicit,
			*adminKeyStdin,
			*syncNow,
			now,
		)
	}

	if *syncNow {
		if exitCode := a.syncCodexAdminCredits(store, data, now); exitCode != 0 {
			return exitCode
		}
	}

	pool := gateway.NewPool(store, a.Store, a.Storage, nil)
	pool.Now = a.now
	report, err := pool.CreditsSummary()
	if err != nil {
		return a.failCode("codex_credits_error", "", "could not load Codex credit ledger: %v", err)
	}

	if a.JSON {
		return a.okJSON(report)
	}

	if len(report.Accounts) == 0 {
		fmt.Fprintln(a.Out, "No OpenAI API-key accounts stored in Codex pool.")
		return 0
	}

	columns := []tableColumn{
		{Header: "ACCOUNT", Min: 16, Max: 36, Priority: 0, Required: true, Flex: true},
		{Header: "GRANT", Min: 7, Max: 10, Priority: 1, Right: true, Required: true},
		{Header: "USED", Min: 7, Max: 10, Priority: 2, Right: true, Required: true},
		{Header: "REMAINING", Min: 9, Max: 12, Priority: 3, Right: true, Required: true},
		{Header: "USABLE", Min: 7, Max: 10, Priority: 4, Right: true},
		{Header: "LEFT%", Min: 5, Max: 6, Priority: 5, Right: true},
		{Header: "CALLS", Min: 5, Max: 9, Priority: 6, Right: true},
		{Header: "EXPIRES", Min: 10, Max: 16, Priority: 7},
		{Header: "SOURCE", Min: 7, Max: 14, Priority: 8},
	}

	tableRows := make([]tableRow, 0, len(report.Accounts))
	for _, st := range report.Accounts {
		label := st.Alias
		if label == "" {
			label = st.Email
		} else if st.Email != "" && !strings.EqualFold(label, st.Email) {
			label = fmt.Sprintf("%s (%s)", label, st.Email)
		}
		expStr := "-"
		if st.ExpiresAt != nil {
			expStr = st.ExpiresAt.UTC().Format("2006-01-02")
		}
		src := "unseeded"
		switch {
		case st.Expired:
			src = "expired"
		case st.Exhausted:
			src = a.red("exhausted")
		case !st.IsRelay && st.CardOnFile:
			src = a.red("card-on-file")
		case !st.IsRelay && !st.FreeCreditAllowed:
			src = a.yellow("unverified")
		case st.AtSafetyFloor:
			src = a.yellow("safety-floor")
		case st.IsRelay:
			src = "relay"
		case st.LastSyncedAt != nil:
			src = a.green("admin-api")
		case st.GrantUSD > 0:
			src = "metered"
		}
		usableStr := fmt.Sprintf("$%.2f", st.UsableUSD)
		if st.AtSafetyFloor {
			usableStr = a.yellow(usableStr)
		}
		pctStr := "-"
		if st.GrantUSD > 0 {
			pctStr = fmt.Sprintf("%d%%", st.RemainingPercent)
			if st.RemainingPercent <= 10 {
				pctStr = a.red(pctStr)
			} else if st.RemainingPercent <= 25 {
				pctStr = a.yellow(pctStr)
			} else {
				pctStr = a.green(pctStr)
			}
		}
		tableRows = append(tableRows, tableRow{
			Cells: []string{
				label,
				fmt.Sprintf("$%.2f", st.GrantUSD),
				fmt.Sprintf("$%.2f", st.UsedUSD),
				fmt.Sprintf("$%.2f", st.RemainingUSD),
				usableStr,
				pctStr,
				strconv.FormatInt(st.Requests, 10),
				expStr,
				src,
			},
		})
	}

	a.renderTable(a.Out, a.tableWidth(), columns, tableRows, "\n")
	fmt.Fprintf(
		a.Out,
		"\nPool Total: $%.2f / $%.2f remaining (%d%%, $%.2f used, $%.2f usable above $%.2f/org safety floor) across %d active API-key org(s).\n",
		report.TotalRemainingUSD,
		report.TotalGrantUSD,
		report.RemainingPercent,
		report.TotalUsedUSD,
		report.TotalUsableUSD,
		report.SafetyFloorUSD,
		report.ActivePoolAccounts,
	)
	return 0
}

func (a *App) applyCodexCreditCalibration(
	store *codex.Store,
	data *codex.AccountsStore,
	query, grantStr, usedStr, remStr, floorStr, baseURLStr, wireAPIStr, expiresStr, aliasStr, exhaustedStr, noCardVerifiedStr, cardOnFileStr string,
	headerFlags, modelFlags []string,
	resetMetered, resetMeteredExplicit, adminKeyStdin, syncNow bool,
	now time.Time,
) int {
	target, err := codex.Resolve(data, query)
	if err != nil {
		return a.failCode("account_not_found", "Run `quotaswitch account list --provider codex` to view stored accounts.", "%v", err)
	}
	if target.AuthMode != codex.AuthModeAPIKey {
		return a.failCode("invalid_account_mode", "", "account %s uses %s (credits calibration applies to api_key accounts)", target.DisplayName(), target.AuthMode)
	}

	var cal codex.CreditCalibration

	if strings.TrimSpace(grantStr) != "" {
		v, pErr := parseUSDFlag(grantStr)
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --grant value %q: %v", grantStr, pErr)
		}
		cal.GrantUSD = &v
	}
	if strings.TrimSpace(usedStr) != "" {
		v, pErr := parseUSDFlag(usedStr)
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --used value %q: %v", usedStr, pErr)
		}
		cal.UsedUSD = &v
	}
	if strings.TrimSpace(remStr) != "" {
		v, pErr := parseUSDFlag(remStr)
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --remaining value %q: %v", remStr, pErr)
		}
		cal.RemainingUSD = &v
	}
	cal.ResetMetered = resetMetered && (cal.UsedUSD != nil || cal.RemainingUSD != nil || resetMeteredExplicit)
	if strings.TrimSpace(floorStr) != "" {
		v, pErr := parseUSDFlag(floorStr)
		if pErr != nil || v < 0 {
			return a.failCode("invalid_argument", "", "invalid --floor value %q (expected non-negative USD)", floorStr)
		}
		cal.SafetyFloorUSD = &v
	}
	if strings.TrimSpace(exhaustedStr) != "" {
		b, pErr := strconv.ParseBool(strings.TrimSpace(exhaustedStr))
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --exhausted value %q (expected true or false)", exhaustedStr)
		}
		cal.Exhausted = &b
	}
	if strings.TrimSpace(cardOnFileStr) != "" {
		if target.IsRelay() {
			return a.failCode("invalid_argument", "", "--card-on-file applies only to official OpenAI API accounts")
		}
		b, pErr := strconv.ParseBool(strings.TrimSpace(cardOnFileStr))
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --card-on-file value %q (expected true or false)", cardOnFileStr)
		}
		cal.CardOnFile = &b
	}
	if strings.TrimSpace(noCardVerifiedStr) != "" {
		if target.IsRelay() {
			return a.failCode("invalid_argument", "", "--no-card-verified applies only to official OpenAI API accounts")
		}
		b, pErr := strconv.ParseBool(strings.TrimSpace(noCardVerifiedStr))
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --no-card-verified value %q (expected true or false)", noCardVerifiedStr)
		}
		cal.NoCardVerified = &b
	}

	var newBaseURL, newWireAPI string
	var newHeaders map[string]string
	var newModels []string
	hasRelayUpdate := false
	if strings.TrimSpace(baseURLStr) != "" {
		if !target.IsRelay() {
			return a.failCode("invalid_argument", "Use `quotaswitch codex add-relay <alias> --base-url <url> --api-key-stdin` to register a relay.", "cannot set --base-url on official OpenAI API account %s", target.DisplayName())
		}
		u, uErr := codex.NormalizeRelayBaseURL(baseURLStr)
		if uErr != nil {
			return a.failCode("invalid_argument", "", "%v", uErr)
		}
		newBaseURL = u
		hasRelayUpdate = true
	}
	if strings.TrimSpace(wireAPIStr) != "" {
		if !target.IsRelay() {
			return a.failCode("invalid_argument", "", "--wire-api only applies to relay accounts")
		}
		w, wErr := codex.NormalizeRelayWireAPI(wireAPIStr)
		if wErr != nil {
			return a.failCode("invalid_argument", "", "%v", wErr)
		}
		newWireAPI = w
		hasRelayUpdate = true
	}
	if len(headerFlags) > 0 {
		if !target.IsRelay() {
			return a.failCode("invalid_argument", "", "--header only applies to relay accounts")
		}
		newHeaders = make(map[string]string, len(headerFlags))
		for _, h := range headerFlags {
			name, val, hErr := codex.ParseRelayHeaderFlag(h)
			if hErr != nil {
				return a.failCode("invalid_argument", "", "%v", hErr)
			}
			newHeaders[name] = val
		}
		hasRelayUpdate = true
	}
	if len(modelFlags) > 0 {
		if !target.IsRelay() {
			return a.failCode("invalid_argument", "", "--models only applies to relay accounts")
		}
		m, mErr := codex.NormalizeRelayModels(modelFlags)
		if mErr != nil {
			return a.failCode("invalid_argument", "", "%v", mErr)
		}
		newModels = m
		hasRelayUpdate = true
	}

	var newExpiresAt *time.Time
	if strings.TrimSpace(expiresStr) != "" {
		t, pErr := parseExpiryFlag(expiresStr)
		if pErr != nil {
			return a.failCode("invalid_argument", "", "invalid --expires value %q (expected YYYY-MM-DD or RFC3339): %v", expiresStr, pErr)
		}
		newExpiresAt = &t
	}
	newAlias := strings.TrimSpace(aliasStr)
	if newAlias != "" {
		for _, acct := range data.Accounts {
			if acct.ID != target.ID && strings.EqualFold(strings.TrimSpace(acct.Name), newAlias) {
				return a.failCode("invalid_argument", "", "alias %q is already in use by another Codex account", newAlias)
			}
		}
	}

	var adminKeyVal *string
	if adminKeyStdin {
		if a.In == nil {
			return a.failCode("invalid_argument", "", "stdin is unavailable for --admin-key-stdin")
		}
		rawKey, rErr := io.ReadAll(io.LimitReader(a.In, 16*1024))
		if rErr != nil {
			return a.failCode("input_error", "", "could not read admin key from stdin: %v", rErr)
		}
		trimmed := strings.TrimSpace(string(rawKey))
		adminKeyVal = &trimmed
	}

	if newExpiresAt != nil || newAlias != "" || adminKeyVal != nil || hasRelayUpdate {
		for i := range data.Accounts {
			if data.Accounts[i].ID == target.ID {
				if newExpiresAt != nil {
					exp := *newExpiresAt
					data.Accounts[i].SubscriptionExpiresAt = &exp
				}
				if newAlias != "" {
					data.Accounts[i].Name = newAlias
				}
				if adminKeyVal != nil {
					if *adminKeyVal == "" {
						data.Accounts[i].AuthData.AdminKey = nil
					} else {
						v := *adminKeyVal
						data.Accounts[i].AuthData.AdminKey = &v
					}
				}
				if newBaseURL != "" {
					data.Accounts[i].AuthData.BaseURL = newBaseURL
				}
				if newWireAPI != "" {
					data.Accounts[i].AuthData.WireAPI = newWireAPI
				}
				if len(headerFlags) > 0 {
					data.Accounts[i].AuthData.ExtraHeaders = newHeaders
				}
				if len(modelFlags) > 0 {
					data.Accounts[i].AuthData.Models = newModels
				}
				target = &data.Accounts[i]
				break
			}
		}
		if err := store.Save(data); err != nil {
			return a.failCode("codex_store_error", "", "could not save Codex accounts: %v", err)
		}
	}

	entry, err := store.CalibrateCredit(*target, cal, now)
	if err != nil {
		return a.failCode("codex_credits_error", "", "could not update credit ledger: %v", err)
	}

	if syncNow && !target.IsRelay() && target.AuthData.AdminKey != nil && strings.TrimSpace(*target.AuthData.AdminKey) != "" {
		synced, exitCode := a.syncSingleAdminCredit(store, *target, now)
		if exitCode != 0 {
			return exitCode
		}
		entry = synced
	}

	rem := entry.RemainingUSD(now, target.SubscriptionExpiresAt)
	freeAllowed := entry.OfficialFreeCreditAllowed(*target, now)
	proofMatches := entry.NoCardVerified && entry.NoCardProofMatches(*target)
	usable := entry.UsableUSDForAccount(*target, now)
	if !target.IsRelay() && !freeAllowed {
		usable = 0
	}
	floor := entry.EffectiveSafetyFloorUSD(*target)
	if a.JSON {
		payload := map[string]any{
			"account":             target.DisplayName(),
			"id":                  target.ID,
			"is_relay":            target.IsRelay(),
			"grant_usd":           entry.GrantUSD,
			"used_usd":            entry.UsedUSD(),
			"remaining_usd":       rem,
			"usable_usd":          usable,
			"safety_floor_usd":    floor,
			"remaining_percent":   entry.RemainingPercent(now, target.SubscriptionExpiresAt),
			"exhausted":           entry.Exhausted,
			"card_on_file":        entry.CardOnFile,
			"no_card_verified":    proofMatches,
			"free_credit_allowed": freeAllowed,
			"has_admin_key":       target.AuthData.AdminKey != nil && strings.TrimSpace(*target.AuthData.AdminKey) != "",
		}
		if proofMatches && entry.NoCardVerifiedAt != nil {
			payload["no_card_verified_at"] = entry.NoCardVerifiedAt.UTC().Format(time.RFC3339)
		}
		if target.IsRelay() {
			payload["base_url"] = target.RelayBaseURL()
			payload["wire_api"] = target.RelayWireAPI()
			payload["models"] = target.AuthData.Models
			payload["extra_headers"] = target.ExtraHeaderNames()
		}
		if target.SubscriptionExpiresAt != nil {
			payload["expires_at"] = target.SubscriptionExpiresAt.UTC().Format(time.RFC3339)
		}
		return a.okJSON(payload)
	}

	fmt.Fprintf(
		a.Out,
		"Updated credits for %s: $%.2f / $%.2f remaining (%d%%, $%.2f used, $%.2f usable above $%.2f floor).\n",
		target.DisplayName(),
		rem,
		entry.GrantUSD,
		entry.RemainingPercent(now, target.SubscriptionExpiresAt),
		entry.UsedUSD(),
		usable,
		floor,
	)
	return 0
}

func (a *App) syncCodexAdminCredits(store *codex.Store, data *codex.AccountsStore, now time.Time) int {
	for _, acct := range data.Accounts {
		if acct.AuthMode != codex.AuthModeAPIKey || acct.AuthData.AdminKey == nil || strings.TrimSpace(*acct.AuthData.AdminKey) == "" {
			continue
		}
		if _, code := a.syncSingleAdminCredit(store, acct, now); code != 0 {
			return code
		}
	}
	return 0
}

func (a *App) syncSingleAdminCredit(store *codex.Store, acct codex.StoredAccount, now time.Time) (codex.CreditEntry, int) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	entry, err := a.CodexUsage.SyncOrgCosts(ctx, store, acct, now)
	if err != nil {
		return codex.CreditEntry{}, a.failCode("codex_credits_sync_failed", "Verify the sk-admin-... key has api.usage.read permission.", "could not sync org costs for %s: %v", acct.DisplayName(), err)
	}
	return entry, 0
}

func parseUSDFlag(raw string) (float64, error) {
	cleaned := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "$"))
	return strconv.ParseFloat(cleaned, 64)
}

func parseExpiryFlag(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if d, err := time.Parse("2006-01-02", s); err == nil {
		return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 0, time.UTC), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized date %q", raw)
}
