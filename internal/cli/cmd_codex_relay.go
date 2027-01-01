// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func (a *App) cmdCodexAddRelay(args []string) int {
	fs := a.newFlagSet("codex")
	aliasFlag := fs.String("alias", "", "alias for the relay account")
	baseURLFlag := fs.String("base-url", "", "relay base URL (e.g. https://api.binzzz.xyz/v1)")
	apiKeyStdin := fs.Bool("api-key-stdin", false, "read relay API key from stdin")
	apiKeyEnv := fs.String("api-key-env", "", "read relay API key from the named environment variable")
	apiKeyDirect := fs.String("api-key", "", "relay API key (prefer --api-key-stdin or --api-key-env)")
	wireAPIFlag := fs.String("wire-api", codex.WireAPIResponses, "relay wire API: responses (default) or chat_completions")
	grantStr := fs.String("grant", "", "optional prepaid credit grant in USD")
	usedStr := fs.String("used", "", "optional used USD baseline")
	remStr := fs.String("remaining", "", "optional remaining USD balance")
	floorStr := fs.String("floor", "", "optional stop floor in USD (default $0.00 for relays)")
	expiresStr := fs.String("expires", "", "optional credit expiry date (YYYY-MM-DD or RFC3339)")
	var headerFlags stringSliceFlag
	var modelFlags stringSliceFlag
	fs.Var(&headerFlags, "header", "extra HTTP header in 'Name: Value' format (repeatable)")
	fs.Var(&modelFlags, "models", "comma-separated model allowlist (repeatable)")

	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}

	alias := strings.TrimSpace(*aliasFlag)
	if fs.NArg() > 1 {
		return a.usageFor("codex", "codex add-relay accepts at most one positional <alias>")
	}
	if fs.NArg() == 1 {
		if alias != "" {
			return a.usageFor("codex", "specify relay alias either positionally or via --alias, not both")
		}
		alias = strings.TrimSpace(fs.Arg(0))
	}
	if alias == "" {
		return a.usageFor("codex", "codex add-relay requires <alias> and --base-url")
	}

	keySources := 0
	if *apiKeyStdin {
		keySources++
	}
	if strings.TrimSpace(*apiKeyEnv) != "" {
		keySources++
	}
	if *apiKeyDirect != "" {
		keySources++
	}
	if keySources > 1 {
		return a.failCode("invalid_argument", "", "specify at most one of --api-key-stdin, --api-key-env, or --api-key")
	}

	var apiKeyPtr *string
	switch {
	case *apiKeyStdin:
		if a.In == nil {
			return a.failCode("invalid_argument", "", "stdin is unavailable for --api-key-stdin")
		}
		rawKey, rErr := io.ReadAll(io.LimitReader(a.In, 16*1024))
		if rErr != nil {
			return a.failCode("input_error", "", "could not read relay API key from stdin: %v", rErr)
		}
		k := strings.TrimSpace(string(rawKey))
		if k == "" {
			return a.failCode("invalid_argument", "", "empty relay API key read from stdin")
		}
		apiKeyPtr = &k
	case strings.TrimSpace(*apiKeyEnv) != "":
		envName := strings.TrimSpace(*apiKeyEnv)
		k := strings.TrimSpace(os.Getenv(envName))
		if k == "" {
			return a.failCode("invalid_argument", "", "environment variable %s is empty or unset", envName)
		}
		apiKeyPtr = &k
	case *apiKeyDirect != "":
		k := strings.TrimSpace(*apiKeyDirect)
		if k == "" {
			return a.failCode("invalid_argument", "", "relay API key must not be empty")
		}
		apiKeyPtr = &k
	}

	var headers map[string]string
	if len(headerFlags) > 0 {
		headers = make(map[string]string, len(headerFlags))
		for _, h := range headerFlags {
			name, val, err := codex.ParseRelayHeaderFlag(h)
			if err != nil {
				return a.failCode("invalid_argument", "", "%v", err)
			}
			headers[name] = val
		}
	}

	var models []string
	if len(modelFlags) > 0 {
		parsedModels, err := codex.NormalizeRelayModels(modelFlags)
		if err != nil {
			return a.failCode("invalid_argument", "", "%v", err)
		}
		models = parsedModels
	}

	var expiresAt *time.Time
	if strings.TrimSpace(*expiresStr) != "" {
		t, err := parseExpiryFlag(*expiresStr)
		if err != nil {
			return a.failCode("invalid_argument", "", "invalid --expires value %q (expected YYYY-MM-DD or RFC3339): %v", *expiresStr, err)
		}
		expiresAt = &t
	}

	var cal codex.CreditCalibration
	hasCal := false
	if strings.TrimSpace(*grantStr) != "" {
		v, err := parseUSDFlag(*grantStr)
		if err != nil || v < 0 {
			return a.failCode("invalid_argument", "", "invalid --grant value %q", *grantStr)
		}
		cal.GrantUSD = &v
		hasCal = true
	}
	if strings.TrimSpace(*usedStr) != "" {
		v, err := parseUSDFlag(*usedStr)
		if err != nil || v < 0 {
			return a.failCode("invalid_argument", "", "invalid --used value %q", *usedStr)
		}
		cal.UsedUSD = &v
		cal.ResetMetered = true
		hasCal = true
	}
	if strings.TrimSpace(*remStr) != "" {
		v, err := parseUSDFlag(*remStr)
		if err != nil || v < 0 {
			return a.failCode("invalid_argument", "", "invalid --remaining value %q", *remStr)
		}
		cal.RemainingUSD = &v
		cal.ResetMetered = true
		hasCal = true
	}
	if strings.TrimSpace(*floorStr) != "" {
		v, err := parseUSDFlag(*floorStr)
		if err != nil || v < 0 {
			return a.failCode("invalid_argument", "", "invalid --floor value %q (expected non-negative USD)", *floorStr)
		}
		cal.SafetyFloorUSD = &v
		hasCal = true
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	now := a.now()
	acct, added, err := store.UpsertRelay(codex.RelayConfig{
		Alias:        alias,
		BaseURL:      *baseURLFlag,
		APIKey:       apiKeyPtr,
		ExtraHeaders: headers,
		WireAPI:      *wireAPIFlag,
		Models:       models,
		ExpiresAt:    expiresAt,
	}, now)
	if err != nil {
		secret := ""
		if apiKeyPtr != nil {
			secret = *apiKeyPtr
		}
		return a.failCode("codex_relay_error", "", "%s", codex.RedactSecret(err.Error(), secret))
	}

	var entry codex.CreditEntry
	if hasCal {
		entry, err = store.CalibrateCredit(*acct, cal, now)
		if err != nil {
			return a.failCode("codex_credits_error", "", "could not calibrate relay credits: %v", err)
		}
	} else if ledger, lErr := store.LoadCreditLedger(); lErr == nil {
		entry, _ = ledger.Lookup(*acct)
	}

	floor := entry.EffectiveSafetyFloorUSD(*acct)
	rem := entry.RemainingUSD(now, acct.SubscriptionExpiresAt)
	usable := entry.UsableUSDForAccount(*acct, now)
	if a.JSON {
		payload := map[string]any{
			"provider":         "codex",
			"added":            added,
			"id":               acct.ID,
			"alias":            acct.Name,
			"base_url":         acct.RelayBaseURL(),
			"wire_api":         acct.RelayWireAPI(),
			"models":           acct.AuthData.Models,
			"extra_headers":    acct.ExtraHeaderNames(),
			"has_api_key":      acct.AuthData.Key != nil && strings.TrimSpace(*acct.AuthData.Key) != "",
			"grant_usd":        entry.GrantUSD,
			"remaining_usd":    rem,
			"usable_usd":       usable,
			"safety_floor_usd": floor,
		}
		if acct.SubscriptionExpiresAt != nil {
			payload["expires_at"] = acct.SubscriptionExpiresAt.UTC().Format(time.RFC3339)
		}
		return a.okJSON(payload)
	}

	verb := "Updated"
	if added {
		verb = "Added"
	}
	extra := fmt.Sprintf("wire_api=%s, floor=$%.2f", acct.RelayWireAPI(), floor)
	if entry.GrantUSD > 0 {
		extra += fmt.Sprintf(", grant=$%.2f, usable=$%.2f", entry.GrantUSD, usable)
	}
	if len(acct.AuthData.Models) > 0 {
		extra += fmt.Sprintf(", models=%s", strings.Join(acct.AuthData.Models, ","))
	}
	if names := acct.ExtraHeaderNames(); len(names) > 0 {
		extra += fmt.Sprintf(", headers=%s", strings.Join(names, ","))
	}
	fmt.Fprintf(a.Out, "%s Codex relay %s (%s; %s).\n", verb, acct.Name, acct.RelayBaseURL(), extra)
	return 0
}

func (a *App) cmdCodexRelayTest(args []string) int {
	fs := a.newFlagSet("codex")
	modelFlag := fs.String("model", "", "model to probe on /responses (defaults to first allowed model or gpt-5.4)")
	timeoutFlag := fs.Duration("timeout", 20*time.Second, "HTTP probe timeout")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return a.usageFor("codex", "codex relay-test requires a relay <alias>")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	target, err := codex.Resolve(data, fs.Arg(0))
	if err != nil {
		return a.failCode("account_not_found", "Run `quotaswitch account list --provider codex` or `quotaswitch codex credits` to view relays.", "%v", err)
	}
	if !target.IsRelay() {
		return a.failCode("invalid_account_mode", "Register a relay with `quotaswitch codex add-relay <alias> --base-url <url> --api-key-stdin`.", "account %s is not a configured relay", target.DisplayName())
	}

	timeout := *timeoutFlag
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var client *http.Client
	if a.CodexUsage != nil && a.CodexUsage.HTTPClient != nil {
		client = a.CodexUsage.HTTPClient
	} else {
		client = &http.Client{Timeout: timeout}
	}

	res, err := codex.TestRelay(ctx, client, *target, *modelFlag)
	if err != nil {
		secret := ""
		if target.AuthData.Key != nil {
			secret = *target.AuthData.Key
		}
		return a.failCode("relay_test_error", "", "%s", codex.RedactSecret(err.Error(), secret))
	}

	exitCode := 0
	if !res.OK {
		exitCode = 1
	}
	if a.JSON {
		return a.emitJSONExit(exitCode, res)
	}

	fmt.Fprintf(a.Out, "Relay %s (%s)\n", res.Alias, res.BaseURL)
	printProbe := func(method, path string, p codex.RelayProbeStep, detail string) {
		statusLabel := a.green("OK")
		if !p.OK {
			statusLabel = a.red("FAIL")
		}
		httpStr := "-"
		if p.StatusCode > 0 {
			httpStr = "HTTP " + strconv.Itoa(p.StatusCode)
		}
		line := fmt.Sprintf("  %-4s %-10s %s  %-8s  %dms", method, path, statusLabel, httpStr, p.LatencyMS)
		if detail != "" {
			line += "  (" + detail + ")"
		}
		if p.Error != "" {
			line += "  " + p.Error
		}
		fmt.Fprintln(a.Out, line)
	}
	modelsDetail := ""
	if res.ModelsProbe.OK {
		modelsDetail = fmt.Sprintf("%d models", res.ModelsProbe.ModelCount)
	}
	printProbe("GET", "/models", res.ModelsProbe, modelsDetail)
	printProbe("POST", "/responses", res.ResponsesProbe, "model="+res.Model)
	return exitCode
}
