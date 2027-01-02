// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func (a *App) cmdRotate(args []string) int {
	fs := a.newFlagSet("ops rotate")
	provider := fs.String("provider", "agy", "provider to rotate: agy, codex, or all")
	target := fs.String("target", "all", "switch target: all, cli, or desktop")
	group := fs.String("group", "auto", "Antigravity quota group to monitor: auto, gemini, 3p, or any")
	relaunch := fs.Bool("relaunch", false, "relaunch desktop app after switching")
	noRelaunch := fs.Bool("no-relaunch", false, "do not restart Antigravity desktop language_server after switching")
	noAutoContinue := fs.Bool("no-auto-continue", false, "do not auto-continue quota-stopped conversations after relaunching Desktop")
	closeDesktop := fs.Bool("close-desktop", false, "gracefully close desktop app before switching")
	force := fs.Bool("force", false, "rotate even if the active account is not exhausted")
	watch := fs.Bool("watch", false, "continuously monitor quota and auto-rotate when the active model group or priority quota is exhausted")
	interval := fs.Duration("interval", 60*time.Second, "poll interval when --watch is enabled")
	noIgnite := fs.Bool("no-ignite", false, "disable automatic ignition of untouched 100% rolling quota windows during --watch")
	igniteInterval := fs.Duration("ignite-interval", defaultIgniteInterval, "how often --watch checks all pools for untouched 100% windows to ignite")
	recoverIdleAgy := fs.Bool("recover-idle-agy", false, "gracefully terminate confirmed-idle pre-switch Orca agy acp sessions")
	dryRun := fs.Bool("dry-run", false, "preview --recover-idle-agy without rotating or terminating any process")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("ops rotate", "rotate does not accept arguments")
	}
	if *dryRun && !*recoverIdleAgy {
		return a.usageFor("ops rotate", "--dry-run requires --recover-idle-agy")
	}
	if *dryRun && *watch {
		return a.usageFor("ops rotate", "--dry-run cannot be combined with --watch")
	}

	prov := strings.ToLower(strings.TrimSpace(*provider))
	switch prov {
	case "agy", "codex", "all":
	default:
		return a.usageFor("ops rotate", "provider must be 'agy', 'codex', or 'all'")
	}

	tgt := strings.ToLower(strings.TrimSpace(*target))
	switch tgt {
	case "all", "cli", "desktop":
	default:
		return a.usageFor("ops rotate", "target must be 'all', 'cli', or 'desktop'")
	}

	grp, grpOK := normalizeRotateGroup(*group)
	if !grpOK {
		return a.usageFor("ops rotate", "group must be 'auto', 'gemini', '3p', or 'any'")
	}

	if *dryRun {
		reg, err := a.Store.Load()
		if err != nil {
			return a.failCode("registry_error", "Run `quotaswitch account status` to check storage.", "could not read the account registry")
		}
		rep := a.recoverIdleAgySessions(reg, true)
		if a.JSON {
			return a.okJSON(map[string]any{
				"rotated":      false,
				"dry_run":      true,
				"agy_recovery": rep,
			})
		}
		a.printAgyRecoveryReport(rep)
		return 0
	}

	runCycle := func() int {
		switch prov {
		case "codex":
			return a.rotateCodexOnce(*relaunch, *closeDesktop, *force, *noAutoContinue)
		case "all":
			agyCode := a.rotateOnceWithGroupAndRecovery(tgt, grp, *relaunch, *noRelaunch, *closeDesktop, *force, *noAutoContinue, *recoverIdleAgy)
			codexCode := 0
			if a.CodexStore != nil && a.CodexStore.Exists() {
				codexCode = a.rotateCodexOnce(*relaunch, *closeDesktop, *force, *noAutoContinue)
			}
			if agyCode != 0 {
				return agyCode
			}
			return codexCode
		default:
			return a.rotateOnceWithGroupAndRecovery(tgt, grp, *relaunch, *noRelaunch, *closeDesktop, *force, *noAutoContinue, *recoverIdleAgy)
		}
	}

	if !*watch {
		return runCycle()
	}
	return a.watchRotation(prov, *interval, *igniteInterval, *noIgnite, runCycle)
}

func (a *App) watchRotation(prov string, interval, igniteInterval time.Duration, noIgnite bool, runCycle func() int) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if (prov == "codex" || prov == "all") && (a.CodexStore == nil || !a.CodexStore.OAuthGateDisabled(a.now())) {
		a.ensureWatchAutoRelogin(ctx)
	}
	title := "quotaswitch"
	message := "One or more providers have no account with available quota. Sign in or wait for a reset."
	var lastIgnite time.Time
	started := a.now().UTC()
	var cycles uint64
	igniteInterval = max(igniteInterval, 10*time.Second)
	return a.runWatchLoop(ctx, interval, title, message, func() int {
		if prov != "codex" {
			a.ensureGatewayWatchHealthy()
		}
		code := runCycle()
		if !noIgnite && ctx.Err() == nil {
			now := a.now()
			if lastIgnite.IsZero() || now.Sub(lastIgnite) >= igniteInterval {
				lastIgnite = now
				a.runWatchIgnite(prov)
			}
		}
		cycles++
		raw, err := json.Marshal(map[string]any{"started": started, "cycles": cycles, "quota": usage.RefreshSnapshot()})
		if err == nil {
			err = backup.WriteFileAtomic(filepath.Join(a.Store.Dir, "watch_metrics.json"), raw, 0600)
		}
		if err != nil {
			a.warn("could not save watcher metrics: %v", err)
		}
		return code
	})
}

func gatewayWatchListenAddr(rawURL string) (baseURL, listen string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return "", "", false
	}
	if u.Path != "" && u.Path != "/" {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return "", "", false
	}
	return u.Scheme + "://" + u.Host, u.Host, true
}

// ensureGatewayWatchHealthy keeps the shared gateway alive while autoswitch is
// running. launchd reports a job as loaded even when its listener has died, so
// probe the actual health endpoint on every cycle and recover the LaunchAgent.
func (a *App) ensureGatewayWatchHealthy() {
	if runtime.GOOS != "darwin" {
		return
	}
	cfg, err := gateway.LoadAntigravitySettings(a.gatewaySettingsPath(""))
	if err != nil || cfg.Gateway == nil || !cfg.Gateway.Enabled {
		return
	}
	baseURL, listen, ok := gatewayWatchListenAddr(cfg.Gateway.URL)
	if !ok {
		return
	}
	if nativeCodexGatewayReady(baseURL, 0) {
		return
	}
	domain := launchctlDomain()
	target := domain + "/" + gatewayLaunchAgentLabel
	if out, printErr := exec.Command("launchctl", "print", target).Output(); printErr == nil {
		info := parseLaunchctlPrint(string(out))
		if _, _, _, restartErr := restartLaunchAgent(domain, gatewayLaunchAgentLabel, info); restartErr != nil {
			a.warn("gateway health recovery failed: %v", restartErr)
		}
		if nativeCodexGatewayReady(baseURL, 5*time.Second) {
			return
		}
	}
	apiKey := cfg.Gateway.APIKey
	if apiKey == "" {
		apiKey = gateway.DefaultAPIKey
	}
	if !a.ensureGatewayLaunchAgent(listen, apiKey) {
		a.warn("gateway health probe failed and LaunchAgent recovery failed")
	}
}

func (a *App) runWatchLoop(ctx context.Context, interval time.Duration, title, message string, step func() int) int {
	if ctx == nil {
		ctx = context.Background()
	}
	poll := interval
	if poll < 10*time.Second {
		poll = 10 * time.Second
	}
	if cache, ok := a.Usage.(*usage.Cache); ok {
		cache.SetTTL(poll / 2)
	}
	if cache, ok := a.UsageFull.(*usage.FullCache); ok {
		cache.SetTTL(poll / 2)
	}
	a.rotateServiceLogs("autoswitch")
	a.Out = &timestampWriter{w: a.Out, now: a.now}
	a.Err = &timestampWriter{w: a.Err, now: a.now}
	lastCode := 0
	for {
		if ctx.Err() != nil {
			return 0
		}
		code := step()
		if code != 0 && lastCode == 0 {
			notifyDesktop(title, message)
		}
		lastCode = code
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0
		case <-timer.C:
		}
	}
}

// timestampWriter prefixes each output line with a local timestamp so the
// background watch log shows when each check and rotation happened.
type timestampWriter struct {
	w       io.Writer
	now     func() time.Time
	midLine bool
}

func (t *timestampWriter) Write(p []byte) (int, error) {
	var buf bytes.Buffer
	for _, b := range p {
		if !t.midLine {
			buf.WriteString(t.now().Format("2006-01-02 15:04:05 "))
			t.midLine = true
		}
		buf.WriteByte(b)
		if b == '\n' {
			t.midLine = false
		}
	}
	if _, err := t.w.Write(buf.Bytes()); err != nil {
		return 0, err
	}
	return len(p), nil
}

func notifyDesktop(title, message string) {
	if runtime.GOOS != "darwin" {
		return
	}
	script := fmt.Sprintf("display notification %q with title %q", message, title)
	_ = exec.Command("/usr/bin/osascript", "-e", script).Run()
}

// gatewayManagesAntigravity is checked each cycle so enabling or disabling the
// gateway takes effect without restarting a running watcher.
func (a *App) gatewayManagesAntigravity() bool {
	if a.GatewaySettingsPath == "" {
		return false
	}
	cfg, err := gateway.LoadAntigravitySettings(a.GatewaySettingsPath)
	return err == nil && cfg.Gateway != nil && cfg.Gateway.Enabled && strings.TrimSpace(cfg.Gateway.URL) != ""
}

func normalizeRotateGroup(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto", true
	case "gemini":
		return "gemini", true
	case "3p", "claude":
		return "3p", true
	case "any":
		return "any", true
	default:
		return "", false
	}
}

func (a *App) rotateOnceWithGroupAndRecovery(tgt, groupPolicy string, relaunch, noRelaunch, closeDesktop, force, noAutoContinue, recoverIdleAgy bool) int {
	storeDir := ""
	if a.Store != nil {
		storeDir = a.Store.Dir
	}
	deskDir := ""
	if a.Desktop != nil {
		deskDir = a.Desktop.ConfigDir
	}
	autoFallback := isGatewayAutoFallback(storeDir)
	gatewayManaged := a.gatewayManagesAntigravity()
	if gatewayManaged && !autoFallback && !force {
		if a.JSON {
			return a.okJSON(map[string]any{"rotated": false, "reason": "gateway_managed"})
		}
		fmt.Fprintln(a.Out, "Antigravity gateway manages account failover; preserving the selected model and Desktop session.")
		return 0
	}
	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "Run `quotaswitch account status` to check storage.", "could not read the account registry")
	}
	if len(reg.Accounts) == 0 {
		return a.failCode("account_not_found", "Run `quotaswitch account add` or `quotaswitch login agy` first.", "no stored accounts")
	}

	if tgt != "desktop" {
		if _, _, err := a.Storage.HealMirror(); err != nil {
			a.warn("could not heal credential mirror: %v", err)
		}
	}

	var currentRaw []byte
	var current *agy.TokenFile
	read, readErr := a.Storage.Read()
	if readErr == nil {
		currentRaw = read.Raw
		current, _ = agy.ParseTokenFile(currentRaw)
	} else if !errors.Is(readErr, agy.ErrNoCredentials) {
		a.warn("%v", readErr)
	}

	var matched *registry.Account
	if current != nil {
		matched, _ = reg.Match(currentRaw)
		// If the user manually signed into a new account in Antigravity Desktop/CLI
		// that is not yet in registry.json, auto-ingest it so rotate monitors the
		// actual live account instead of overwriting it with an old registry account.
		if matched == nil && a.UsageGroups != nil && current.Email() != "" {
			if upRes, upErr := a.Store.Upsert(currentRaw, "", true); upErr == nil {
				if reloaded, loadErr := a.Store.Load(); loadErr == nil {
					reg = reloaded
					matched = reg.FindByID(upRes.Account.ID)
				}
			}
		}
	}

	activeID := reg.Active
	if matched != nil {
		activeID = matched.ID
	}

	numbers := accountNumbers(reg)
	rows := a.pickerRows(reg.Accounts, activeID, numbers)
	if !a.JSON && a.OutTTY {
		fmt.Fprintln(a.Out, "Checking quota across accounts...")
	}

	activeIdx := -1
	var activeRow *accountRow
	var activeAccount *registry.Account
	for i := range rows {
		if rows[i].ID == activeID {
			activeIdx = i
			activeRow = &rows[i]
			break
		}
	}
	if activeID != "" {
		activeAccount = reg.FindByID(activeID)
	}

	var model string
	switch groupPolicy {
	case "gemini":
		model = usage.DefaultModel
	case "3p":
		model = "3p"
	}

	// Fast path: when not forced, check only the active account first. On healthy
	// polls (>95% of watch cycles), this avoids querying all other stored accounts.
	if !force && activeIdx >= 0 && rows[activeIdx].ID != "" {
		a.enrichUsageFull(rows[activeIdx:activeIdx+1], model)
	} else {
		a.enrichUsageFull(rows, model)
	}

	var sample *usage.Sample
	if activeRow != nil && activeRow.UsageError == "" {
		if activeRow.groups != nil {
			sample = activeRow.groups.Sample
		} else if activeRow.Usage != nil {
			sample = activeRow.Usage.Sample
		}
	}
	if sample != nil && !a.JSON {
		// The watcher prints fresh readings each cycle, but announces a
		// continuing condition only once per account and pool.
		key := activeID + "/" + sample.ExpectedGroup + "/" + strings.Join(sample.Warnings, ",")
		if key == a.lastQuotaWarning {
			current := *sample
			current.Warnings = nil
			sample = &current
		}
		a.lastQuotaWarning = key
	}
	if !force && sample != nil && !sample.Complete() {
		if a.JSON {
			return a.okJSON(map[string]any{"rotated": false, "reason": "snapshot_unknown", "account": activeAccount, "sample": sample})
		}
		renderSample(a.Out, "", sample)
		fmt.Fprintln(a.Out, "Waiting for both quota windows before rotating.")
		return 0
	}

	activeGroup := a.effectiveRotateGroup(groupPolicy, tgt, reg, deskDir)
	geminiGroupDrained := !force && activeGroup == "gemini" && activeRow != nil && activeRow.ID != "" && quotaDataFresh(activeRow) && !quotaExhausted(activeRow) && activeModelGroupExhausted(activeRow, "gemini")
	thirdPartyGroupDrained := !force && activeGroup == "3p" && activeRow != nil && activeRow.ID != "" && quotaDataFresh(activeRow) && !quotaExhausted(activeRow) && activeModelGroupExhausted(activeRow, "3p")

	if !force && activeRow != nil && activeRow.ID != "" && quotaDataFresh(activeRow) && !quotaExhausted(activeRow) && !geminiGroupDrained && !thirdPartyGroupDrained {
		if gatewayManaged && autoFallback {
			if err := gateway.DisableAntigravitySettings(a.gatewaySettingsPath("")); err != nil {
				return a.failCode("gateway_settings_failed", "", "could not disable gateway fallback settings: %v", err)
			}
			setGatewayAutoFallback(storeDir, false)
			gatewayManaged = false
			var resumed []string
			var relaunched bool
			if tgt != "cli" {
				targetModel := targetModelForAccountRowWithCurrent(activeRow, storeDir, deskDir, a.AntigravityDataDir)
				resumed, relaunched = a.restartAntigravityLanguageServer(noRelaunch, noAutoContinue, targetModel)
			}
			if a.JSON {
				return a.okJSON(map[string]any{
					"rotated":            true,
					"reason":             "google_quota_restored",
					"account":            activeAccount,
					"desktop_relaunched": relaunched,
					"auto_continued":     resumed,
				})
			}
			fmt.Fprintf(a.Out, "Google account %s quota restored; disabled GPT fallback and returned to native Google Account sign-in.\n", activeRow.displayName())
			return 0
		}
		if matched != nil && reg.Active != matched.ID {
			reg.Active = matched.ID
			if err := a.Store.Save(reg); err != nil {
				a.warn("could not save active account in registry: %v", err)
			}
		}
		var switchedModel string
		var autoContinued []string
		if tgt != "cli" {
			switchedModel, autoContinued = reconcileActiveAccountModelAndContinue(storeDir, deskDir, a.AntigravityDataDir, activeRow, a.now(), noAutoContinue)
		}
		var recoveryReport *agyRecoveryReport
		if recoverIdleAgy && tgt != "desktop" {
			rep := a.recoverIdleAgySessions(reg, false)
			recoveryReport = &rep
		}
		claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(activeRow)
		if a.JSON {
			payload := map[string]any{
				"rotated": false,
				"reason":  "active_healthy",
				"account": activeAccount,
			}
			if sample != nil {
				payload["sample"] = sample
			}
			if hasClaude {
				payload["claude_remaining_percent"] = claudePct
			}
			if hasArgon {
				payload["argon_remaining_percent"] = argonPct
			}
			if switchedModel != "" {
				payload["model_switched"] = switchedModel
			}
			if len(autoContinued) > 0 {
				payload["auto_continued"] = autoContinued
			}
			if recoveryReport != nil {
				payload["agy_recovery"] = recoveryReport
			}
			return a.okJSON(payload)
		}
		if switchedModel != "" {
			fmt.Fprintf(a.Out, "Switched model to %s on %s.\n", switchedModel, activeRow.displayName())
		}
		if len(autoContinued) > 0 {
			fmt.Fprintf(a.Out, "Auto-continued %d stopped conversation(s).\n", len(autoContinued))
		}
		rem := quotaRemaining(activeRow)
		if sample != nil {
			renderSample(a.Out, "", sample)
		} else if hasClaude || hasArgon {
			fmt.Fprintf(a.Out, "Active account %s is healthy (Claude: %d%%, Gemini 4 Argon: %d%%, %d%% quota remaining). No rotation needed. Use --force to switch anyway.\n", activeRow.displayName(), claudePct, argonPct, rem)
		} else {
			fmt.Fprintf(a.Out, "Active account %s is healthy (%d%% quota remaining). No rotation needed. Use --force to switch anyway.\n", activeRow.displayName(), rem)
		}
		if recoveryReport != nil && recoveryReport.InspectedStale > 0 {
			a.printAgyRecoveryReport(*recoveryReport)
		}
		return 0
	}

	activeUnactivated := !force && activeRow != nil && activeRow.ID != "" && activeRow.UsageError == "forbidden"
	if !force && activeRow != nil && activeRow.ID != "" && isTransientUsageError(activeRow.UsageError) {
		if a.JSON {
			return a.okJSON(map[string]any{
				"rotated":     false,
				"reason":      "usage_check_transient_error",
				"usage_error": activeRow.UsageError,
				"account":     activeAccount,
			})
		}
		fmt.Fprintf(a.Out, "Active account %s quota check failed transiently (%s). No rotation needed. Use --force to switch anyway.\n", activeRow.displayName(), activeRow.UsageError)
		return 0
	}

	// Active account is exhausted, unactivated, or has a hard credential failure; enrich candidate accounts now.
	if !force && activeIdx >= 0 && rows[activeIdx].ID != "" && len(rows) > 1 {
		other := make([]accountRow, 0, len(rows)-1)
		otherIdx := make([]int, 0, len(rows)-1)
		for i := range rows {
			if i == activeIdx {
				continue
			}
			other = append(other, rows[i])
			otherIdx = append(otherIdx, i)
		}
		a.enrichUsageFull(other, model)
		for j, i := range otherIdx {
			rows[i] = other[j]
		}
	}

	// Only switch into activated accounts with confirmed quota (>= 2%).
	// Unactivated accounts (403 VALIDATION_REQUIRED / forbidden) are rejected by
	// Antigravity's language_server at startup until one-time phone QR onboarding
	// completes, so rotate (including --force) must never switch into them.
	candidateRow := selectRotateCandidateForGroup(rows, activeID, activeGroup)
	if geminiGroupDrained {
		hasGeminiCandidate := false
		if candidateRow != nil {
			_, _, cArgon, cHasA := priorityGroupQuotas(candidateRow)
			hasGeminiCandidate = cHasA && cArgon >= minCandidateQuotaPercent
		}
		if !hasGeminiCandidate {
			if groupPolicy == "gemini" || tgt == "cli" {
				candidateRow = nil
			} else {
				claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(activeRow)
				target := preferredClaudeModelSpec(storeDir, deskDir)
				_, resumed, _ := switchModelAndContinueInCurrentHub(deskDir, a.AntigravityDataDir, target, a.now(), noAutoContinue)
				if a.JSON {
					payload := map[string]any{
						"rotated":        false,
						"reason":         "active_healthy",
						"account":        activeAccount,
						"model_switched": target.DisplayName(),
					}
					if hasClaude {
						payload["claude_remaining_percent"] = claudePct
					}
					if hasArgon {
						payload["argon_remaining_percent"] = argonPct
					}
					if len(resumed) > 0 {
						payload["auto_continued"] = resumed
					}
					return a.okJSON(payload)
				}
				fmt.Fprintf(a.Out, "Switched model to %s on %s.\n", target.DisplayName(), activeRow.displayName())
				if len(resumed) > 0 {
					fmt.Fprintf(a.Out, "Auto-continued %d stopped conversation(s).\n", len(resumed))
				}
				fmt.Fprintf(a.Out, "Active account %s is healthy (Claude: %d%%, Gemini 4 Argon: %d%%, %d%% quota remaining). No rotation needed. Use --force to switch anyway.\n", activeRow.displayName(), claudePct, argonPct, quotaRemaining(activeRow))
				return 0
			}
		}
	}
	if thirdPartyGroupDrained && candidateRow != nil {
		cClaude, cHasC, _, _ := priorityGroupQuotas(candidateRow)
		if !cHasC || cClaude < minCandidateQuotaPercent {
			candidateRow = nil
		}
	}
	if candidateRow == nil && activeUnactivated {
		if a.JSON {
			return a.okJSON(map[string]any{
				"rotated": false,
				"reason":  "active_unactivated",
				"account": activeAccount,
			})
		}
		fmt.Fprintf(a.Out, "Active account %s is not activated in Antigravity and no activated account has quota. Sign in to it manually or wait for a reset.\n", activeRow.displayName())
		return 0
	}
	if candidateRow == nil {
		if gatewayManaged && autoFallback {
			if a.JSON {
				return a.okJSON(map[string]any{"rotated": false, "reason": "gpt_fallback_active"})
			}
			fmt.Fprintln(a.Out, "All Google Antigravity accounts are still exhausted; continuing on pooled Codex GPT fallback.")
			return 0
		}
		if codexAcct, codexPct, ok := a.findHealthyCodexAccount(); ok {
			defaultModel, resumed, relaunched, fbErr := a.activateGatewayFallback(noRelaunch, noAutoContinue)
			if fbErr == nil {
				if a.JSON {
					return a.okJSON(map[string]any{
						"rotated":            true,
						"reason":             "all_google_accounts_exhausted_gpt_fallback",
						"codex_account":      codexAcct,
						"codex_remaining":    codexPct,
						"default_model":      defaultModel,
						"desktop_relaunched": relaunched,
						"auto_continued":     resumed,
					})
				}
				fmt.Fprintf(a.Out, "All Google Antigravity accounts are exhausted; enabled Codex GPT fallback (%s, %d%% remaining, model %s).\n", codexAcct, codexPct, defaultModel)
				if len(resumed) > 0 {
					fmt.Fprintf(a.Out, "Auto-continued %d stopped conversation(s).\n", len(resumed))
				}
				return 0
			}
		}
		msg := "no activated accounts have remaining quota"
		if resetAcct, resetAt := earliestPriorityReset(rows); !resetAt.IsZero() {
			msg = fmt.Sprintf("no activated accounts have remaining quota (earliest reset: %s at %s)", resetAcct, resetAt.Local().Format("2006-01-02 15:04"))
		}
		return a.failCode("no_candidate_available", "Wait for quota to reset, or run `quotaswitch account usage --all` to inspect all accounts.", "%s", msg)
	}

	if gatewayManaged && autoFallback {
		if err := gateway.DisableAntigravitySettings(a.gatewaySettingsPath("")); err != nil {
			a.warn("could not disable gateway fallback settings: %v", err)
		} else {
			setGatewayAutoFallback(storeDir, false)
			gatewayManaged = false
		}
	}

	candidateAccount := reg.FindByID(candidateRow.ID)
	if candidateAccount == nil {
		return a.failCode("account_not_found", "Run `quotaswitch account list` to check stored accounts.", "candidate account %s not found in registry", candidateRow.ID)
	}

	var targetModel hubModelSpec
	if !gatewayManaged && tgt != "cli" {
		targetModel = targetModelForAccountRowWithCurrent(candidateRow, storeDir, deskDir, a.AntigravityDataDir)
	}

	res, code := a.switchAccount(reg, candidateAccount, switchOptions{
		Target:         tgt,
		Relaunch:       relaunch,
		NoRelaunch:     noRelaunch,
		NoAutoContinue: noAutoContinue,
		CloseDesktop:   closeDesktop,
		TargetModel:    targetModel,
		RefreshedToken: candidateRow.token,
	})
	if code != 0 {
		return code
	}

	reason := "active account exhausted"
	if force {
		reason = "forced"
	} else if geminiGroupDrained {
		reason = "active Gemini 4 quota exhausted"
	} else if thirdPartyGroupDrained {
		reason = "active Claude/GPT quota exhausted"
	} else if activeRow == nil || activeRow.ID == "" {
		reason = "no active account"
	} else if activeUnactivated {
		reason = "active account not activated"
	} else if activeRow.UsageError != "" {
		reason = "active account error: " + activeRow.UsageError
	}

	var recoveryReport *agyRecoveryReport
	if recoverIdleAgy && res.CLISwitched {
		rep := a.recoverIdleAgySessions(reg, false)
		recoveryReport = &rep
	}

	if a.JSON {
		for _, warning := range res.Warnings {
			a.warn("%s", warning)
		}
		outMap := map[string]any{
			"rotated":            true,
			"forced":             force,
			"reason":             reason,
			"account":            res.Account,
			"target":             res.Target,
			"cli_switched":       res.CLISwitched,
			"desktop_switched":   res.DesktopSwitched,
			"desktop_relaunched": res.DesktopRelaunched,
		}
		if activeAccount != nil {
			outMap["previous_account"] = activeAccount
		}
		if res.CLISwitched {
			outMap["written"] = res.Report.Written
		}
		if res.ModelSwitched != "" {
			outMap["model_switched"] = res.ModelSwitched
		}
		if len(res.AutoContinued) > 0 {
			outMap["auto_continued"] = res.AutoContinued
		}
		if recoveryReport != nil {
			outMap["agy_recovery"] = recoveryReport
		}
		return a.okJSON(outMap)
	}

	fmt.Fprintf(a.Out, "Rotated to %s (%s).\n", res.Account.DisplayName(), reason)
	if res.CLISwitched {
		fmt.Fprintf(a.Out, "Wrote %s.\n", strings.Join(res.Written, " and "))
	}
	if res.DesktopSwitched {
		fmt.Fprintln(a.Out, "Restored Antigravity Desktop profile.")
	}
	if res.DesktopRelaunched {
		fmt.Fprintln(a.Out, "Relaunched Antigravity Desktop.")
	}
	if res.ModelSwitched != "" {
		fmt.Fprintf(a.Out, "Selected model %s.\n", res.ModelSwitched)
	}
	if len(res.AutoContinued) > 0 {
		fmt.Fprintf(a.Out, "Auto-continued %d stopped conversation(s).\n", len(res.AutoContinued))
	}
	for _, warning := range res.Warnings {
		fmt.Fprintf(a.Err, "warning: %s\n", warning)
	}
	if recoveryReport != nil {
		a.printAgyRecoveryReport(*recoveryReport)
	} else if res.CLISwitched {
		fmt.Fprintln(a.Out, "Restart agy for the new account to take effect (running sessions keep the old credential).")
	}
	return 0
}

func isTransientUsageError(code string) bool {
	switch code {
	case "timeout", "network", "unavailable", "invalid_response", "http_429", "http_500", "http_502", "http_503", "http_504":
		return true
	default:
		return false
	}
}

func (a *App) effectiveRotateGroup(groupPolicy, tgt string, reg *registry.Registry, deskDir string) string {
	switch groupPolicy {
	case "gemini":
		return "gemini"
	case "3p":
		return "3p"
	case "any":
		return ""
	}
	var activeGroup string
	if tgt != "cli" {
		_, activeGroup = detectActiveModelSpecAndGroup(deskDir, a.AntigravityDataDir)
	}
	desktopRunning := false
	if a.Desktop != nil && tgt != "cli" {
		desktopRunning, _, _ = a.Desktop.IsRunning()
	}
	if !desktopRunning {
		if proc, ok := a.inspectAgyProcesses(reg); ok && proc.RunningACP > 0 && (activeGroup == "" || activeGroup == "argon") {
			return "gemini"
		}
	}
	return activeGroup
}

func activeModelGroupExhausted(row *accountRow, activeGroup string) bool {
	if quotaExhausted(row) {
		return true
	}
	switch activeGroup {
	case "gemini":
		_, _, argonPct, hasArgon := priorityGroupQuotas(row)
		return hasArgon && argonPct <= 0
	case "3p":
		claudePct, hasClaude, _, _ := priorityGroupQuotas(row)
		return !hasClaude || claudePct <= 0
	default:
		return false
	}
}

func selectRotateCandidate(rows []accountRow, activeID string) *accountRow {
	return selectRotateCandidateForGroup(rows, activeID, "")
}

func selectRotateCandidateForGroup(rows []accountRow, activeID, preferGroup string) *accountRow {
	var best *accountRow
	var bestReset time.Time
	for i := range rows {
		row := &rows[i]
		if row.ID == "" || row.ID == activeID || !quotaAvailable(row) {
			continue
		}
		reset := quotaNextReset(row)
		if best == nil {
			best = row
			bestReset = reset
			continue
		}
		rClaude, rHasC, rArgon, rHasA := priorityGroupQuotas(row)
		bClaude, bHasC, bArgon, bHasA := priorityGroupQuotas(best)
		if (rHasC || rHasA) && (bHasC || bHasA) {
			if preferGroup == "gemini" {
				rArgonOK := rHasA && rArgon >= minCandidateQuotaPercent
				bArgonOK := bHasA && bArgon >= minCandidateQuotaPercent
				if rArgonOK != bArgonOK {
					if rArgonOK {
						best = row
						bestReset = reset
					}
					continue
				}
				if rArgonOK && rArgon != bArgon {
					if rArgon > bArgon {
						best = row
						bestReset = reset
					}
					continue
				}
			}
			rClaudeOK := rHasC && rClaude >= minCandidateQuotaPercent
			bClaudeOK := bHasC && bClaude >= minCandidateQuotaPercent
			if rClaudeOK != bClaudeOK {
				if rClaudeOK {
					best = row
					bestReset = reset
				}
				continue
			}
			if rClaudeOK && rClaude != bClaude {
				if rClaude > bClaude {
					best = row
					bestReset = reset
				}
				continue
			}
			if rArgon != bArgon {
				if rArgon > bArgon {
					best = row
					bestReset = reset
				}
				continue
			}
		}
		if !reset.IsZero() && (bestReset.IsZero() || reset.Before(bestReset)) {
			best = row
			bestReset = reset
			continue
		}
		if (reset.IsZero() && bestReset.IsZero()) || (!reset.IsZero() && reset.Equal(bestReset)) {
			if quotaRemaining(row) > quotaRemaining(best) {
				best = row
				bestReset = reset
			}
		}
	}
	return best
}

func quotaRemaining(row *accountRow) int {
	if row == nil {
		return 0
	}
	if claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(row); hasClaude || hasArgon {
		if hasClaude && claudePct > 0 {
			return claudePct
		}
		if hasArgon && argonPct > 0 {
			return argonPct
		}
		return 0
	}
	if groupDataUsable(row) {
		min := 100
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				if bucket.RemainingPercent < min {
					min = bucket.RemainingPercent
				}
			}
		}
		return min
	}
	if row.Usage != nil && !row.Usage.Stale {
		if row.Usage.FiveHour != nil {
			return row.Usage.FiveHour.RemainingPercent
		}
		if row.Usage.Weekly != nil {
			return row.Usage.Weekly.RemainingPercent
		}
	}
	return 0
}

func earliestPriorityReset(rows []accountRow) (string, time.Time) {
	var bestName string
	var bestTime time.Time
	for i := range rows {
		row := &rows[i]
		if row.UsageError != "" || !groupDataUsable(row) {
			continue
		}
		for _, group := range row.groups.Groups {
			if shouldIgnoreClaudeQuota(row) && isClaudeGroup(group) {
				continue
			}
			if !isClaudeGroup(group) && !isArgonGroup(group) && !isGeminiModelsGroup(group) {
				continue
			}
			var unblock time.Time
			for _, bucket := range group.Buckets {
				if bucket.RemainingPercent >= minCandidateQuotaPercent {
					continue
				}
				if reset, ok := bucket.ResetAt(); ok {
					if unblock.IsZero() || reset.After(unblock) {
						unblock = reset
					}
				}
			}
			if !unblock.IsZero() && (bestTime.IsZero() || unblock.Before(bestTime)) {
				bestTime = unblock
				bestName = row.displayName()
			}
		}
	}
	return bestName, bestTime
}

const minCandidateQuotaPercent = 2

func groupDataUsable(row *accountRow) bool {
	if row == nil || row.groups == nil || row.groups.Stale {
		return false
	}
	for _, group := range row.groups.Groups {
		if len(group.Buckets) > 0 {
			return true
		}
	}
	return false
}

func quotaDataFresh(row *accountRow) bool {
	if row == nil || row.UsageError != "" {
		return false
	}
	if row.Usage != nil && row.Usage.Stale {
		return false
	}
	return groupDataUsable(row) ||
		(row.Usage != nil && (row.Usage.FiveHour != nil || row.Usage.Weekly != nil))
}

func groupMinRemaining(g usage.Group) (int, bool) {
	if len(g.Buckets) == 0 {
		return 0, false
	}
	min := 100
	for _, b := range g.Buckets {
		if b.RemainingPercent < min {
			min = b.RemainingPercent
		}
	}
	return min, true
}

func isClaudeGroup(g usage.Group) bool {
	if strings.Contains(strings.ToLower(g.Name), "claude") {
		return true
	}
	for _, b := range g.Buckets {
		if strings.HasPrefix(strings.ToLower(b.ID), "3p-") {
			return true
		}
	}
	return false
}

func isArgonGroup(g usage.Group) bool {
	if strings.Contains(strings.ToLower(g.Name), "argon") {
		return true
	}
	for _, b := range g.Buckets {
		if strings.Contains(strings.ToLower(b.ID), "argon") {
			return true
		}
	}
	return false
}

func isGeminiModelsGroup(g usage.Group) bool {
	if g.ModelGroup != "" {
		return g.ModelGroup == "gemini-4"
	}
	name := strings.ToLower(strings.TrimSpace(g.Name))
	return name == "gemini models" || (strings.Contains(name, "gemini") && !strings.Contains(name, "argon"))
}

func shouldIgnoreClaudeQuota(row *accountRow) bool {
	if row == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(row.Plan), "Free")
}

// priorityGroupQuotas returns the effective remaining percent of the two quota
// groups that drive rotation: Claude Family and Gemini 4 Argon.
func priorityGroupQuotas(row *accountRow) (claudePct int, hasClaude bool, argonPct int, hasArgon bool) {
	if !groupDataUsable(row) {
		return 0, false, 0, false
	}
	ignoreClaude := shouldIgnoreClaudeQuota(row)
	var geminiPct int
	var hasGemini bool
	for _, g := range row.groups.Groups {
		if isClaudeGroup(g) {
			if !ignoreClaude {
				if rem, ok := groupMinRemaining(g); ok && (!hasClaude || rem < claudePct) {
					claudePct, hasClaude = rem, true
				}
			}
		} else if isArgonGroup(g) {
			if rem, ok := groupMinRemaining(g); ok && (!hasArgon || rem < argonPct) {
				argonPct, hasArgon = rem, true
			}
		} else if isGeminiModelsGroup(g) {
			if rem, ok := groupMinRemaining(g); ok && (!hasGemini || rem < geminiPct) {
				geminiPct, hasGemini = rem, true
			}
		}
	}
	if !hasArgon && hasGemini {
		argonPct, hasArgon = geminiPct, true
	}
	return claudePct, hasClaude, argonPct, hasArgon
}

func quotaExhausted(row *accountRow) bool {
	if row == nil {
		return false
	}
	if claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(row); hasClaude || hasArgon {
		return !(hasClaude && claudePct > 0) && !(hasArgon && argonPct > 0)
	}
	if groupDataUsable(row) {
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				if bucket.RemainingPercent <= 0 {
					return true
				}
			}
		}
		return false
	}
	if row.Usage != nil && !row.Usage.Stale {
		if row.Usage.FiveHour != nil && row.Usage.FiveHour.RemainingPercent <= 0 {
			return true
		}
		if row.Usage.Weekly != nil && row.Usage.Weekly.RemainingPercent <= 0 {
			return true
		}
	}
	return false
}

func quotaAvailable(row *accountRow) bool {
	if row == nil || row.UsageError != "" {
		return false
	}
	if row.groups != nil {
		if row.groups.Stale || (row.groups.Sample != nil && !row.groups.Sample.Complete()) {
			return false
		}
	} else if row.Usage != nil && row.Usage.Sample != nil && !row.Usage.Sample.Complete() {
		return false
	}
	if row.Usage != nil && row.Usage.Stale {
		return false
	}
	if claudePct, hasClaude, argonPct, hasArgon := priorityGroupQuotas(row); hasClaude || hasArgon {
		return (hasClaude && claudePct >= minCandidateQuotaPercent) || (hasArgon && argonPct >= minCandidateQuotaPercent)
	}
	if groupDataUsable(row) {
		hasData := false
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				hasData = true
				if bucket.RemainingPercent < minCandidateQuotaPercent {
					return false
				}
			}
		}
		return hasData
	}
	hasData := false
	if row.Usage != nil && !row.Usage.Stale {
		hasData = true
		if row.Usage.FiveHour != nil && row.Usage.FiveHour.RemainingPercent < minCandidateQuotaPercent {
			return false
		}
		if row.Usage.Weekly != nil && row.Usage.Weekly.RemainingPercent < minCandidateQuotaPercent {
			return false
		}
	}
	return hasData
}

func quotaNextReset(row *accountRow) time.Time {
	if row == nil {
		return time.Time{}
	}
	var next time.Time
	if groupDataUsable(row) {
		for _, group := range row.groups.Groups {
			for _, bucket := range group.Buckets {
				reset, ok := bucket.ResetAt()
				if !ok {
					continue
				}
				if next.IsZero() || reset.Before(next) {
					next = reset
				}
			}
		}
		if !next.IsZero() {
			return next
		}
	}
	if row.Usage != nil && !row.Usage.Stale {
		for _, window := range []*usage.Window{row.Usage.FiveHour, row.Usage.Weekly} {
			if window == nil || window.ResetsAt == nil {
				continue
			}
			if next.IsZero() || window.ResetsAt.Before(next) {
				next = *window.ResetsAt
			}
		}
	}
	return next
}
