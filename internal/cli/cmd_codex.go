// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const codexUsageTimeout = 45 * time.Second
const codexUsageWorkers = 6

func (a *App) codexOps() *codex.ProcessOps {
	if a.CodexOps != nil {
		return a.CodexOps
	}
	return codex.DefaultProcessOps()
}

func (a *App) cmdCodex(args []string) int {
	if len(args) == 0 {
		a.printCommandHelp("codex")
		return 0
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		a.printCommandHelp("codex")
		return 0
	case "list", "ls":
		a.Command = "codex.list"
		return a.cmdCodexList(rest)
	case "usage":
		a.Command = "codex.usage"
		return a.cmdCodexUsage(rest)
	case "switch", "use":
		a.Command = "codex.switch"
		return a.cmdCodexSwitch(rest)
	case "rotate":
		a.Command = "codex.rotate"
		return a.cmdCodexRotate(rest)
	case "reset":
		a.Command = "codex.reset"
		return a.cmdCodexReset(rest)
	case "reset-pending":
		a.Command = "codex.reset-pending"
		return a.cmdCodexPendingReset(rest)
	case "add":
		a.Command = "codex.add"
		return a.cmdCodexAdd(rest)
	case "login":
		a.Command = "codex.login"
		return a.cmdCodexLogin(rest)
	case "warmup":
		a.Command = "codex.warmup"
		return a.cmdCodexWarmup(rest)
	case "credits", "credit":
		a.Command = "codex.credits"
		return a.cmdCodexCredits(rest)
	case "billing":
		a.Command = "codex.billing"
		return a.cmdCodexBilling(rest)
	case "exec":
		a.Command = "codex.exec"
		return a.cmdCodexExec(rest)
	case "summary":
		a.Command = "codex.summary"
		return a.cmdCodexSummary(rest)
	case "status":
		a.Command = "codex.status"
		return a.cmdCodexStatus(rest)
	default:
		return a.usageFor("codex", "unknown codex subcommand %q (expected list, usage, credits, billing, summary, exec, switch, rotate, reset, reset-pending, add, login, warmup, or status)", sub)
	}
}

func (a *App) requireCodexStore() (*codex.Store, int) {
	if a.CodexStore == nil {
		return nil, a.failCode("codex_unavailable", "Set CODEX_SWITCHER_HOME or check HOME directory.", "Codex account store is not configured")
	}
	return a.CodexStore, 0
}

func (a *App) buildCodexAccountRows(store *codex.Store, data *codex.AccountsStore, now time.Time, fetchUsage bool) []accountRow {
	activeID := ""
	if data.ActiveAccountID != nil {
		activeID = *data.ActiveAccountID
	}
	proc := a.codexOps().Inspect()
	codexRunning := proc.Running()

	emailCounts := make(map[string]int, len(data.Accounts))
	for _, acct := range data.Accounts {
		if e := strings.ToLower(acct.EmailString()); e != "" {
			emailCounts[e]++
		}
	}

	rows := make([]accountRow, len(data.Accounts))
	for i, acct := range data.Accounts {
		alias := ""
		email := acct.EmailString()
		if acct.Name != "" && !strings.EqualFold(acct.Name, email) {
			alias = acct.Name
		} else if email == "" {
			alias = acct.Name
		} else if emailCounts[strings.ToLower(email)] > 1 {
			alias = acct.WorkspaceLabel()
		}
		claims := codex.ParseIDTokenClaims(acct.AuthData.IDToken)
		var expiresAt *time.Time
		expired := false
		if claims.ExpiresAt != nil {
			t := *claims.ExpiresAt
			expiresAt = &t
			expired = !t.After(now)
		} else if acct.AuthMode == codex.AuthModeAPIKey && acct.SubscriptionExpiresAt != nil {
			t := *acct.SubscriptionExpiresAt
			expiresAt = &t
			expired = !t.After(now)
		}
		created := acct.CreatedAt
		rows[i] = accountRow{
			Number:     i + 1,
			ID:         acct.ID,
			Active:     acct.ID == activeID,
			Stored:     true,
			Email:      email,
			Alias:      alias,
			AuthMethod: acct.AuthMode,
			ExpiresAt:  expiresAt,
			Expired:    expired,
			AddedAt:    &created,
			LastUsedAt: acct.LastUsedAt,
			Plan:       acct.PlanString(),
		}
		if rows[i].Active {
			rows[i].Source = "auth.json"
		}
	}

	if fetchUsage && a.CodexUsage != nil && len(data.Accounts) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), codexUsageTimeout)
		defer cancel()
		jobs := make(chan int, len(data.Accounts))
		workers := codexUsageWorkers
		if len(data.Accounts) < workers {
			workers = len(data.Accounts)
		}
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					acct := data.Accounts[idx]
					snap, err := a.CodexUsage.FetchUsageWithResets(ctx, store, acct, rows[idx].Active && codexRunning)
					if err != nil {
						rows[idx].UsageError = usage.ShortError(err)
						continue
					}
					if snap.Plan != "" {
						rows[idx].Plan = snap.Plan
					}
					uSnap := snap.ToUsageSnapshot()
					rows[idx].Usage = &uSnap
					rows[idx].ResetCredits = snap.ResetCredits
				}
			}()
		}
		for i := range data.Accounts {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
	}

	return rows
}

func (a *App) cmdCodexList(args []string) int {
	fs := a.newFlagSet("codex")
	activeOnly := fs.Bool("active", false, "only show the active Codex account")
	noSync := fs.Bool("no-sync", false, "do not reconcile live ~/.codex/auth.json tokens")
	noUsage := fs.Bool("no-usage", false, "do not fetch ChatGPT/Codex 5-hour and weekly quota")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("codex", "codex list takes no arguments")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "Check "+store.AccountsPath()+".", "could not load Codex accounts: %v", err)
	}
	now := a.now()
	if !*noSync {
		_, _ = store.SyncActiveFromLiveAuth(data, now)
	}

	rows := a.buildCodexAccountRows(store, data, now, !*noUsage)
	if *activeOnly {
		filtered := make([]accountRow, 0, 1)
		for _, r := range rows {
			if r.Active {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	}

	if a.JSON {
		var current *accountRow
		for i := range rows {
			if rows[i].Active {
				cp := rows[i]
				current = &cp
				break
			}
		}
		return a.okJSON(map[string]any{
			"provider": "codex",
			"accounts": rows,
			"current":  current,
		})
	}

	if len(rows) == 0 {
		fmt.Fprintln(a.Out, "No Codex accounts stored.")
		fmt.Fprintln(a.Out, "Sign in with `codex` and run `quotaswitch codex add`, or run `quotaswitch codex login`.")
		return 0
	}
	a.renderAccountRows(rows, now)
	return 0
}

func (a *App) cmdCodexUsage(args []string) int {
	fs := a.newFlagSet("codex")
	all := fs.Bool("all", false, "show every stored Codex account")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 1 {
		return a.usageFor("codex", "codex usage accepts at most one query")
	}
	if *all && fs.NArg() > 0 {
		return a.usageFor("codex", "codex usage --all does not take a query")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	if a.CodexUsage == nil {
		return a.failCode("quota_error", "", "Codex quota client is unavailable")
	}
	now := a.now()
	data, err := store.LoadSynced(now)
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	if len(data.Accounts) == 0 {
		return a.failCode("account_not_found", "Run `quotaswitch codex add` or `quotaswitch codex login` first.", "no stored Codex accounts")
	}

	targets := data.Accounts
	if !*all {
		var target *codex.StoredAccount
		if fs.NArg() == 1 {
			resolved, rErr := codex.Resolve(data, fs.Arg(0))
			if rErr != nil {
				return a.failCode("account_not_found", "Run `quotaswitch codex list` to view accounts.", "%v", rErr)
			}
			target = resolved
		} else if data.ActiveAccountID != nil {
			resolved, rErr := codex.Resolve(data, *data.ActiveAccountID)
			if rErr == nil {
				target = resolved
			}
		}
		if target == nil {
			target = &data.Accounts[0]
		}
		targets = []codex.StoredAccount{*target}
	}

	subStore := &codex.AccountsStore{
		Version:         data.Version,
		Accounts:        targets,
		ActiveAccountID: data.ActiveAccountID,
	}
	rows := a.buildCodexAccountRows(store, subStore, now, true)
	if a.JSON {
		return a.okJSON(map[string]any{
			"provider": "codex",
			"accounts": rows,
		})
	}
	a.renderAccountRows(rows, now)
	return 0
}

func (a *App) cmdCodexAdd(args []string) int {
	fs := a.newFlagSet("codex")
	alias := fs.String("alias", "", "display name for the saved Codex account")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("codex", "codex add takes no positional arguments")
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	acct, added, err := store.AddFromLiveAuth(*alias, a.now())
	if err != nil {
		return a.failCode("codex_add_failed", "Sign in with `codex login` or use `quotaswitch codex login`.", "%v", err)
	}
	if a.JSON {
		return a.okJSON(map[string]any{
			"provider": "codex",
			"added":    added,
			"account":  acct,
		})
	}
	verb := "Updated"
	if added {
		verb = "Added"
	}
	fmt.Fprintf(a.Out, "%s Codex account %s.\n", verb, acct.DisplayName())
	return 0
}

func (a *App) cmdCodexLogin(args []string) int {
	fs := a.newFlagSet("codex")
	alias := fs.String("alias", "", "display name for the Codex account")
	noBrowser := fs.Bool("no-browser", false, "print the OpenAI authorization URL without opening a browser")
	noActivate := fs.Bool("no-activate", false, "save the signed-in account without changing the live Codex session")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("codex", "codex login takes no positional arguments")
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	cfg := codex.DefaultOAuthConfig()
	if a.CodexUsage != nil && a.CodexUsage.OAuth.Issuer != "" {
		cfg = a.CodexUsage.OAuth
	}
	session, err := codex.StartPKCELogin(cfg)
	if err != nil {
		return a.failCode("oauth_error", "", "could not start Codex OAuth callback server: %v", err)
	}
	defer func() { _ = session.Close() }()

	if !a.JSON {
		fmt.Fprintf(a.Out, "Open this URL to sign in to Codex:\n  %s\n\nWaiting for callback on %s...\n", session.AuthorizeURL, session.RedirectURI)
	}
	if !*noBrowser {
		_ = openBrowser(session.AuthorizeURL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tokens, err := session.Wait(ctx)
	if err != nil {
		return a.failCode("oauth_error", "", "Codex OAuth sign-in failed: %v", err)
	}
	acct, added, err := store.UpsertTokens(tokens, *alias, !*noActivate, a.now())
	if err != nil {
		return a.failCode("codex_store_error", "", "could not save Codex account: %v", err)
	}
	if a.JSON {
		return a.okJSON(map[string]any{
			"provider":  "codex",
			"added":     added,
			"activated": !*noActivate,
			"account":   acct,
		})
	}
	if *noActivate {
		fmt.Fprintf(a.Out, "Signed in and saved Codex account %s without activating it.\n", acct.DisplayName())
	} else {
		fmt.Fprintf(a.Out, "Signed in and activated Codex account %s.\n", acct.DisplayName())
	}
	return 0
}

type codexSwitchResult struct {
	Account           codex.StoredAccount
	DesktopRelaunched bool
	AppServersReload  int
	AutoContinued     []string
}

func (a *App) performCodexSwitch(store *codex.Store, sample codex.StoredAccount, relaunch, closeDesktop, noAutoContinue bool) (*codexSwitchResult, *ErrorDoc) {
	now := a.now()
	ops := a.codexOps()
	proc := ops.Inspect()

	if proc.Running() && !relaunch && !closeDesktop {
		return nil, &ErrorDoc{
			Code:    "codex_running",
			Hint:    "Pass `--relaunch` or `--close-desktop` to gracefully close Codex before switching.",
			Message: fmt.Sprintf("Codex is currently running (Desktop PIDs: %v, CLI PIDs: %v)", proc.DesktopPIDs, proc.CLIPIDs),
		}
	}

	// Keep ranking tied to the sampled ID even when usage checks changed the roster.
	data, err := store.LoadSynced(now)
	if err != nil {
		return nil, &ErrorDoc{Code: "codex_store_error", Message: fmt.Sprintf("could not load Codex accounts: %v", err)}
	}
	if err := store.CheckSelection(data, sample); err != nil {
		if errors.Is(err, codex.ErrNotFound) {
			return nil, &ErrorDoc{Code: "account_not_found", Hint: "Run `quotaswitch codex list` to view stored accounts.", Message: codex.ErrNotFound.Error()}
		}
		return nil, &ErrorDoc{Code: "codex_store_error", Message: err.Error()}
	}
	target := data.ByID(sample.ID)

	// Validate/refresh target account tokens BEFORE closing running Codex processes
	// so a rejected refresh token never strands an active Desktop/CLI session.
	if target.AuthMode == codex.AuthModeChatGPT && codex.NeedsRefresh(target.AuthData.IDToken, target.AuthData.AccessToken, now) && strings.TrimSpace(target.AuthData.RefreshToken) != "" {
		cfg := codex.DefaultOAuthConfig()
		if a.CodexUsage != nil && a.CodexUsage.OAuth.Issuer != "" {
			cfg = a.CodexUsage.OAuth
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		refreshed, rErr := store.RefreshAccount(ctx, codex.RefreshAccountOptions{
			AccountID:        target.ID,
			ExpectedSeat:     &sample,
			ActiveCodexInUse: proc.Running,
			OAuth:            cfg,
			Now:              now,
			PreviousAccess:   target.AuthData.AccessToken,
			PreviousRefresh:  target.AuthData.RefreshToken,
		})
		cancel()
		if rErr != nil {
			return nil, &ErrorDoc{Code: "token_refresh_failed", Hint: "Run `quotaswitch codex login` to re-authenticate this account.", Message: fmt.Sprintf("could not refresh Codex token for %s: %v", target.DisplayName(), rErr)}
		}
		target = &refreshed
	}
	if target.AuthMode == codex.AuthModeChatGPT && codex.TokenExpiresWithin(target.AuthData.AccessToken, a.now(), 0) {
		return nil, &ErrorDoc{Code: "token_refresh_failed", Message: "Codex access token is expired", Hint: "Sign in again before switching."}
	}

	var recoveryTargets []codex.RecoveryTarget
	if !noAutoContinue {
		recoveryTargets = ops.CaptureRecovery(store.CodexHome, proc.SessionPIDs(), now)
	}

	// Capture and client shutdown can both let another process change the
	// selected account. Recheck before each disruptive operation.
	recheck := func() error {
		current := new(codex.AccountsStore)
		if _, err := store.SyncActiveFromLiveAuth(current, a.now()); err != nil {
			return err
		}
		if err := store.CheckSelection(current, sample); err != nil {
			return err
		}
		if codex.TokenExpiresWithin(current.ByID(sample.ID).AuthData.AccessToken, a.now(), 0) {
			return errors.New("Codex access token expired before shutdown")
		}
		return nil
	}
	desktopClosed := false
	abort := func(err error) (*codexSwitchResult, *ErrorDoc) {
		if desktopClosed && relaunch && len(proc.DesktopBundles) > 0 {
			err = errors.Join(err, ops.ReopenDesktop(proc.DesktopBundles))
		}
		return nil, &ErrorDoc{Code: "codex_store_error", Message: err.Error()}
	}
	if proc.Running() {
		if len(proc.DesktopPIDs) > 0 {
			if err := recheck(); err != nil {
				return abort(err)
			}
			if err := ops.QuitDesktop(proc.DesktopBundles, proc.DesktopQuitPIDs()); err != nil {
				return abort(err)
			}
			desktopClosed = true
		}
		if len(proc.CLIPIDs) > 0 {
			if err := recheck(); err != nil {
				return abort(err)
			}
			if err := ops.StopCLI(proc.CLIPIDs); err != nil {
				return abort(err)
			}
		}
	}

	activated, err := store.ActivateAccount(sample, a.now())
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && pathErr.Path == store.LiveAuthPath() {
			_, failure := abort(err)
			failure.Code = "codex_write_error"
			return nil, failure
		}
		return abort(fmt.Errorf("could not save %s: %w", store.AccountsPath(), err))
	}

	reloaded := 0
	if len(proc.AppServerPIDs) > 0 {
		reloaded = ops.RestartAppServers(proc.AppServerPIDs)
	}

	relaunched := false
	if relaunch && len(proc.DesktopBundles) > 0 {
		if ops.ReopenDesktop(proc.DesktopBundles) == nil {
			relaunched = true
		}
	}

	return &codexSwitchResult{
		Account:           activated,
		DesktopRelaunched: relaunched,
		AppServersReload:  reloaded,
		AutoContinued:     a.resumeCodexSessions(store, activated, recoveryTargets),
	}, nil
}

// Never replay an interrupted task into a newer sign-in.
func (a *App) resumeCodexSessions(store *codex.Store, seat codex.StoredAccount, targets []codex.RecoveryTarget) []string {
	if len(targets) == 0 {
		return nil
	}
	var current codex.AccountsStore
	if _, err := store.SyncActiveFromLiveAuth(&current, a.now()); err != nil ||
		current.ActiveAccountID == nil || *current.ActiveAccountID != seat.ID || current.MatchSeat(seat) == nil {
		return nil
	}
	return a.codexOps().ResumeRecovery(store.CodexHome, targets)
}

func (a *App) cmdCodexSwitch(args []string) int {
	fs := a.newFlagSet("codex")
	relaunch := fs.Bool("relaunch", false, "gracefully close and reopen Codex Desktop when switching")
	closeDesktop := fs.Bool("close-desktop", false, "gracefully close running Codex processes before switching")
	noAutoContinue := fs.Bool("no-auto-continue", false, "do not auto-continue interrupted Codex sessions")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return a.usageFor("codex", "codex switch requires an account query (or `-` for previous)")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.LoadSynced(a.now())
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}

	target, err := codex.Resolve(data, fs.Arg(0))
	if err != nil {
		return a.failCode("account_not_found", "Run `quotaswitch codex list` to view stored accounts.", "%v", err)
	}

	switchStore := *store
	switchStore.RotationSource = data
	res, failure := a.performCodexSwitch(&switchStore, *target, *relaunch, *closeDesktop, *noAutoContinue)
	if failure != nil {
		return a.errorDoc(1, *failure)
	}

	if a.JSON {
		payload := map[string]any{
			"provider":           "codex",
			"account":            res.Account,
			"written":            store.LiveAuthPath(),
			"desktop_relaunched": res.DesktopRelaunched,
			"app_servers_reload": res.AppServersReload,
		}
		if len(res.AutoContinued) > 0 {
			payload["auto_continued"] = res.AutoContinued
		}
		return a.okJSON(payload)
	}

	fmt.Fprintf(a.Out, "Switched Codex to %s.\n", res.Account.DisplayName())
	fmt.Fprintf(a.Out, "Wrote %s.\n", store.LiveAuthPath())
	if res.DesktopRelaunched {
		fmt.Fprintln(a.Out, "Relaunched Codex Desktop.")
	}
	if len(res.AutoContinued) > 0 {
		fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(res.AutoContinued))
	}
	return 0
}

func (a *App) cmdCodexRotate(args []string) int {
	fs := a.newFlagSet("codex")
	relaunch := fs.Bool("relaunch", false, "gracefully close and reopen Codex Desktop when rotating")
	closeDesktop := fs.Bool("close-desktop", false, "gracefully close running Codex processes before rotating")
	noAutoContinue := fs.Bool("no-auto-continue", false, "do not auto-continue interrupted Codex sessions")
	force := fs.Bool("force", false, "rotate even if the active Codex account still has remaining quota")
	watch := fs.Bool("watch", false, "continuously monitor Codex quota and auto-rotate")
	interval := fs.Duration("interval", 60*time.Second, "poll interval when --watch is enabled")
	noIgnite := fs.Bool("no-ignite", false, "disable automatic ignition of untouched 100% rolling quota windows during --watch")
	igniteInterval := fs.Duration("ignite-interval", defaultIgniteInterval, "how often --watch checks Codex seats for untouched 100% windows to ignite")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("codex", "codex rotate takes no arguments")
	}

	step := func() int {
		return a.rotateCodexOnce(*relaunch, *closeDesktop, *force, *noAutoContinue)
	}
	if *watch {
		var lastIgnite time.Time
		ignEvery := *igniteInterval
		if ignEvery < time.Minute {
			ignEvery = time.Minute
		}
		watchStep := func() int {
			code := step()
			if !*noIgnite {
				now := a.now()
				if lastIgnite.IsZero() || now.Sub(lastIgnite) >= ignEvery {
					lastIgnite = now
					a.runWatchIgnite("codex")
				}
			}
			return code
		}
		return a.runWatchLoop(
			*interval,
			"quotaswitch (Codex)",
			"No Codex account has available quota. Re-login or wait for a window reset.",
			watchStep,
		)
	}

	return step()
}

type codexRotateOutcome struct {
	ExitCode      int
	ResetRedeemed bool
	Rotated       bool
}

func codexResetQuotaAvailable(snap codex.QuotaSnapshot) bool {
	return snap.Weekly != nil && !snap.IncludedLimitReached && snap.MinRemainingPercent() >= 2
}

func codexSigninQuotaLow(snap codex.QuotaSnapshot) bool {
	if snap.Exhausted() {
		return true
	}
	return (snap.FiveHour != nil && snap.FiveHour.RemainingPercent <= 1) ||
		(snap.Weekly != nil && snap.Weekly.RemainingPercent <= 1)
}

func codexResetExpiryDay(rc *codex.ResetCredits, now time.Time) (time.Time, bool) {
	if rc == nil || !rc.HasAvailable(now) {
		return time.Time{}, false
	}
	if next := rc.NextExpiringCredit(now); next != nil && next.ExpiresAt != nil {
		return next.ExpiresAt.UTC().Truncate(24 * time.Hour), true
	}
	if rc.NextExpiresAt != nil && rc.NextExpiresAt.After(now) {
		return rc.NextExpiresAt.UTC().Truncate(24 * time.Hour), true
	}
	return time.Time{}, false
}

func codexOAuthCandidateBetter(a, b codex.QuotaSnapshot, now time.Time) bool {
	aHas5h := a.HasFiveHourWindow()
	bHas5h := b.HasFiveHourWindow()
	if aHas5h != bHas5h {
		return aHas5h
	}
	aHas := a.ResetCredits.HasAvailable(now)
	bHas := b.ResetCredits.HasAvailable(now)
	if aHas != bHas {
		return aHas
	}
	if aHas && bHas {
		aDay, aHasExp := codexResetExpiryDay(a.ResetCredits, now)
		bDay, bHasExp := codexResetExpiryDay(b.ResetCredits, now)
		if aHasExp != bHasExp {
			return aHasExp
		}
		if aHasExp && !aDay.Equal(bDay) {
			return aDay.Before(bDay)
		}
		aRem := a.MinRemainingPercent()
		if a.Weekly != nil {
			aRem = a.Weekly.RemainingPercent
		}
		bRem := b.MinRemainingPercent()
		if b.Weekly != nil {
			bRem = b.Weekly.RemainingPercent
		}
		if aRem != bRem {
			return aRem < bRem
		}
		return a.ResetCredits.AvailableCount > b.ResetCredits.AvailableCount
	}
	return a.MinRemainingPercent() > b.MinRemainingPercent()
}

func codexResettableCandidateBetter(a, b codex.QuotaSnapshot, now time.Time) bool {
	aDay, aHasExp := codexResetExpiryDay(a.ResetCredits, now)
	bDay, bHasExp := codexResetExpiryDay(b.ResetCredits, now)
	if aHasExp != bHasExp {
		return aHasExp
	}
	if aHasExp && !aDay.Equal(bDay) {
		return aDay.Before(bDay)
	}
	aCnt, bCnt := 0, 0
	if a.ResetCredits != nil {
		aCnt = a.ResetCredits.AvailableCount
	}
	if b.ResetCredits != nil {
		bCnt = b.ResetCredits.AvailableCount
	}
	return aCnt > bCnt
}

func (a *App) rotateCodexOnce(relaunch, closeDesktop, force, noAutoContinue bool) int {
	return a.rotateCodexWithOptions(relaunch, closeDesktop, force, noAutoContinue, false).ExitCode
}

func (a *App) maintainPooledCodex(store *codex.Store, data *codex.AccountsStore, relaunch, closeDesktop, noAutoContinue bool) codexRotateOutcome {
	live, err := store.ReadLiveAuth()
	if err != nil && !errors.Is(err, codex.ErrNoLiveAuth) {
		return codexRotateOutcome{ExitCode: a.failCode("codex_store_error", "", "could not read the signed-in Codex account: %v", err)}
	}
	running := a.codexOps().Inspect().Running()
	var liveRefresh string
	if live != nil && live.Tokens != nil {
		liveRefresh = live.Tokens.RefreshToken
	}
	type check struct {
		snap  codex.QuotaSnapshot
		reset *codex.ConsumeResetResult
		err   error
	}
	results := make([]check, len(data.Accounts))
	workers := make(chan struct{}, codexUsageWorkers)
	var wg sync.WaitGroup
	checked := 0
	for i, acct := range data.Accounts {
		if acct.AuthMode != codex.AuthModeChatGPT {
			continue
		}
		checked++
		active := data.ActiveAccountID != nil && acct.ID == *data.ActiveAccountID
		sharesLiveToken := liveRefresh != "" && acct.AuthData.RefreshToken == liveRefresh
		workers <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), codexUsageTimeout)
			defer cancel()
			results[i].snap, results[i].reset, results[i].err = a.CodexUsage.FetchUsageWithAutoReset(ctx, store, acct, running && (active || sharesLiveToken))
			<-workers
		}()
	}
	wg.Wait()

	redemptions := make([]map[string]string, 0)
	failures := make([]map[string]string, 0)
	for i, result := range results {
		acct := data.Accounts[i]
		if result.snap.ResetHistoryError != nil {
			a.warn("could not update local reset history for %s", acct.DisplayName())
		}
		if result.reset.Redeemed() {
			redemptions = append(redemptions, map[string]string{"account_id": acct.ID, "credit_id": result.reset.CreditID})
			if !a.JSON {
				fmt.Fprintf(a.Out, "Redeemed a banked weekly reset on Codex workspace %s.\n", acct.DisplayName())
			}
		}
		if result.err != nil {
			status := usage.ShortError(result.err)
			failures = append(failures, map[string]string{"account_id": acct.ID, "error": status})
			if !a.JSON {
				a.warn("weekly reset check for %s: %s", acct.DisplayName(), status)
			}
		}
	}
	outcome := codexRotateOutcome{ResetRedeemed: len(redemptions) > 0}
	if checked > 0 && len(failures) == checked {
		outcome.ExitCode = 1
	}

	activeIdx := -1
	if data.ActiveAccountID != nil && (relaunch || closeDesktop) {
		for i := range data.Accounts {
			if data.Accounts[i].ID == *data.ActiveAccountID {
				activeIdx = i
				break
			}
		}
	}
	if activeIdx >= 0 && (results[activeIdx].err == nil || errors.Is(results[activeIdx].err, codex.ErrResetUnbound) || errors.Is(results[activeIdx].err, codex.ErrResetHeld)) && codexSigninQuotaLow(results[activeIdx].snap) {
		bestIdx := -1
		for i, acct := range data.Accounts {
			if i == activeIdx || acct.AuthMode != codex.AuthModeChatGPT || results[i].err != nil || !results[i].snap.CandidateAvailable() {
				continue
			}
			if bestIdx < 0 || codexOAuthCandidateBetter(results[i].snap, results[bestIdx].snap, a.now()) {
				bestIdx = i
			}
		}
		if bestIdx >= 0 {
			res, failure := a.performCodexSwitch(store, data.Accounts[bestIdx], relaunch, closeDesktop || relaunch, noAutoContinue)
			if failure != nil {
				outcome.ExitCode = a.errorDoc(1, *failure)
				return outcome
			}
			outcome.Rotated = true
			if a.JSON {
				outcome.ExitCode = a.emitJSONExit(outcome.ExitCode, map[string]any{
					"provider": "codex", "rotated": true, "reason": "active_signin_exhausted", "checked": checked,
					"account": res.Account, "remaining_percent": results[bestIdx].snap.MinRemainingPercent(), "usage": results[bestIdx].snap,
					"desktop_relaunched": res.DesktopRelaunched, "reset_redeemed": outcome.ResetRedeemed,
					"redemptions": redemptions, "errors": failures,
				})
			} else {
				fmt.Fprintf(a.Out, "Active Codex sign-in is exhausted; rotated login to %s (%d%% min remaining) while keeping the account pool enabled.\n", res.Account.DisplayName(), results[bestIdx].snap.MinRemainingPercent())
				if res.DesktopRelaunched {
					fmt.Fprintln(a.Out, "Relaunched Codex Desktop.")
				}
				if len(res.AutoContinued) > 0 {
					fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(res.AutoContinued))
				}
			}
			return outcome
		}
	}

	if a.JSON {
		outcome.ExitCode = a.emitJSONExit(outcome.ExitCode, map[string]any{
			"provider": "codex", "rotated": false, "reason": "gateway_managed", "checked": checked,
			"reset_redeemed": outcome.ResetRedeemed, "redemptions": redemptions, "errors": failures,
		})
	} else {
		fmt.Fprintf(a.Out, "Codex is using the QuotaSwitch account pool. Checked %d subscriptions, redeemed %d weekly resets, %d checks failed.\n", checked, len(redemptions), len(failures))
	}
	return outcome
}

func (a *App) rotateCodexWithOptions(relaunch, closeDesktop, force, noAutoContinue, preferResetActive bool) codexRotateOutcome {
	store, code := a.requireCodexStore()
	if code != 0 {
		return codexRotateOutcome{ExitCode: code}
	}
	if a.CodexUsage == nil {
		return codexRotateOutcome{ExitCode: a.failCode("quota_error", "", "Codex quota client is unavailable")}
	}
	// The active seat can change between polling and an OAuth retry.
	rotationStore := *store
	rotationStore.ActiveCodexInUse = func() bool { return a.codexOps().Inspect().Running() }
	store = &rotationStore
	data, err := store.Load()
	if err != nil {
		return codexRotateOutcome{ExitCode: a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)}
	}
	now := a.now()
	_, syncErr := store.SyncActiveFromLiveAuth(data, now)
	if !force && codex.CodexPoolEnabled(store.CodexHome) {
		if syncErr != nil {
			return codexRotateOutcome{ExitCode: a.failCode("codex_store_error", "", "could not reconcile the signed-in Codex account: %v", syncErr)}
		}
		store.RotationSource = data
		return a.maintainPooledCodex(store, data, relaunch, closeDesktop, noAutoContinue)
	}
	if len(data.Accounts) == 0 {
		if _, _, addErr := store.AddFromLiveAuth("", now); addErr == nil {
			data, _ = store.Load()
		}
	}
	if len(data.Accounts) == 0 {
		return codexRotateOutcome{ExitCode: a.failCode("account_not_found", "Run `quotaswitch codex add` or `quotaswitch codex login` first.", "no stored Codex accounts")}
	}

	store.RotationSource = data
	proc := a.codexOps().Inspect()
	codexRunning := proc.Running()

	activeIdx := -1
	if data.ActiveAccountID != nil {
		for i := range data.Accounts {
			if data.Accounts[i].ID == *data.ActiveAccountID {
				activeIdx = i
				break
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), codexUsageTimeout)
	defer cancel()

	var unresolved error
	if activeIdx >= 0 && (!force || preferResetActive) {
		activeAcct := data.Accounts[activeIdx]
		snap, resetRes, uErr := a.CodexUsage.FetchUsageWithAutoReset(ctx, store, activeAcct, codexRunning)
		if snap.ResetHistoryError != nil {
			a.warn("could not update local reset history for the active Codex account")
		}
		if errors.Is(uErr, codex.ErrResetUnbound) || errors.Is(uErr, codex.ErrResetHeld) {
			// Allow a usable alternative, without spending on a second seat.
			unresolved = uErr
		} else if errors.Is(uErr, codex.ErrResetPending) || errors.Is(uErr, codex.ErrActiveChanged) || errors.Is(uErr, codex.ErrNotFound) {
			return codexRotateOutcome{ExitCode: a.failCode("quota_error", "", "%v", uErr), ResetRedeemed: resetRes.Redeemed()}
		}
		activeHealthy := false
		if !force {
			if activeAcct.AuthMode == codex.AuthModeAPIKey {
				notExpired := activeAcct.SubscriptionExpiresAt == nil || activeAcct.SubscriptionExpiresAt.After(now)
				if uErr == nil && notExpired && snap.HasCredits && snap.CandidateAvailable() {
					oauthReady := false
					for i, cand := range data.Accounts {
						if i == activeIdx || cand.AuthMode == codex.AuthModeAPIKey {
							continue
						}
						if oSnap, oErr := a.CodexUsage.FetchUsageWithResets(ctx, store, cand, false); oErr == nil && (oSnap.CandidateAvailable() || (oSnap.WeeklyResetDue() && oSnap.ResetCredits.HasAvailable(now))) {
							oauthReady = true
							break
						}
					}
					activeHealthy = !oauthReady
				}
			} else if uErr == nil && !snap.Exhausted() {
				activeHealthy = true
				if !snap.HasFiveHourWindow() {
					for i, cand := range data.Accounts {
						if i == activeIdx || cand.AuthMode == codex.AuthModeAPIKey {
							continue
						}
						if oSnap, oErr := a.CodexUsage.FetchUsageWithResets(ctx, store, cand, false); oErr == nil && oSnap.HasFiveHourWindow() && oSnap.CandidateAvailable() {
							activeHealthy = false
							break
						}
					}
				}
			}
		}
		quotaStopped := func() []codex.RecoveryTarget {
			var pending []codex.RecoveryTarget
			targets := a.codexOps().CaptureRecovery(store.CodexHome, proc.SessionPIDs(), now)
			for _, t := range codex.FilterUnrecoveredTargets(store.CodexHome, targets) {
				if t.QuotaStopped {
					pending = append(pending, t)
				}
			}
			return pending
		}
		if activeHealthy && !resetRes.Redeemed() {
			var pending []codex.RecoveryTarget
			if !noAutoContinue && !snap.WeeklyResetDue() {
				pending = quotaStopped()
			}
			hasQuotaStopped := len(pending) > 0
			// Heal split-brain when auth.json already points to a healthy account
			// while a running Desktop/CLI session is stuck in memory on an older
			// exhausted account and hits usage_limit_exceeded.
			if hasQuotaStopped && (relaunch || closeDesktop) && proc.Running() && snap.MinRemainingPercent() >= 2 {
				res, failure := a.performCodexSwitch(store, activeAcct, relaunch, closeDesktop || relaunch, noAutoContinue)
				if failure != nil {
					return codexRotateOutcome{ExitCode: a.errorDoc(1, *failure)}
				}
				if a.JSON {
					payload := map[string]any{
						"provider":           "codex",
						"rotated":            true,
						"reason":             "split_brain_synced",
						"account":            res.Account,
						"remaining_percent":  snap.MinRemainingPercent(),
						"usage":              snap,
						"desktop_relaunched": res.DesktopRelaunched,
					}
					if len(res.AutoContinued) > 0 {
						payload["auto_continued"] = res.AutoContinued
					}
					return codexRotateOutcome{ExitCode: a.okJSON(payload), Rotated: true}
				}
				fmt.Fprintf(a.Out, "Synced running Codex session to active account %s (%d%% min remaining).\n", res.Account.DisplayName(), snap.MinRemainingPercent())
				if res.DesktopRelaunched {
					fmt.Fprintln(a.Out, "Relaunched Codex Desktop.")
				}
				if len(res.AutoContinued) > 0 {
					fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(res.AutoContinued))
				}
				return codexRotateOutcome{ExitCode: 0, Rotated: true}
			}

			autoContinued := a.resumeCodexSessions(store, activeAcct, pending)
			if a.JSON {
				payload := map[string]any{
					"provider":          "codex",
					"rotated":           false,
					"reason":            "active_healthy",
					"account":           activeAcct,
					"remaining_percent": snap.MinRemainingPercent(),
					"usage":             snap,
				}
				if len(autoContinued) > 0 {
					payload["auto_continued"] = autoContinued
				}
				return codexRotateOutcome{ExitCode: a.okJSON(payload)}
			}
			if activeAcct.AuthMode == codex.AuthModeAPIKey && strings.TrimSpace(snap.CreditBalance) != "" {
				fmt.Fprintf(a.Out, "Active Codex API-key account %s still has credits (%s, %d%% remaining); no switch needed.\n", activeAcct.DisplayName(), strings.TrimSpace(snap.CreditBalance), snap.MinRemainingPercent())
			} else {
				fiveH := 100
				if snap.FiveHour != nil {
					fiveH = snap.FiveHour.RemainingPercent
				}
				weekly := 100
				if snap.Weekly != nil {
					weekly = snap.Weekly.RemainingPercent
				}
				fmt.Fprintf(a.Out, "Active Codex account %s still has quota (5h=%d%%, weekly=%d%%); no switch needed.\n", activeAcct.DisplayName(), fiveH, weekly)
			}
			if len(autoContinued) > 0 {
				fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(autoContinued))
			}
			return codexRotateOutcome{ExitCode: 0}
		}

		if resetRes.Redeemed() {
			if uErr != nil {
				return codexRotateOutcome{ExitCode: a.failCode("quota_error", "", "redeemed a banked Codex reset but could not verify the updated quota: %v", uErr), ResetRedeemed: true}
			}
			var autoContinued []string
			if !noAutoContinue && proc.Running() && codexResetQuotaAvailable(snap) {
				autoContinued = a.resumeCodexSessions(store, activeAcct, quotaStopped())
			}
			if a.JSON {
				payload := map[string]any{
					"provider":          "codex",
					"rotated":           false,
					"reset_redeemed":    true,
					"reason":            "reset_credit_redeemed",
					"outcome":           resetRes.Outcome,
					"credit_id":         resetRes.CreditID,
					"account":           activeAcct,
					"remaining_percent": snap.MinRemainingPercent(),
					"usage":             snap,
				}
				if resetRes.WindowsReset > 0 {
					payload["windows_reset"] = resetRes.WindowsReset
				}
				if len(autoContinued) > 0 {
					payload["auto_continued"] = autoContinued
				}
				return codexRotateOutcome{ExitCode: a.okJSON(payload), ResetRedeemed: true}
			}
			fmt.Fprintf(a.Out, "Redeemed reset credit on active Codex account %s (%s; %d%% min remaining).\n", activeAcct.DisplayName(), resetRes.Outcome, snap.MinRemainingPercent())
			if len(autoContinued) > 0 {
				fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(autoContinued))
			}
			return codexRotateOutcome{ExitCode: 0, ResetRedeemed: true}
		}
	}

	// Preserve the sampled ring, including tie order, across subsequent store reloads.
	order := make([]*codex.StoredAccount, 0, len(data.Accounts))
	for offset := 1; offset <= len(data.Accounts); offset++ {
		idx := (activeIdx + offset) % len(data.Accounts)
		if idx != activeIdx {
			order = append(order, &data.Accounts[idx])
		}
	}

	type scoredCandidate struct {
		seat *codex.StoredAccount
		snap codex.QuotaSnapshot
	}
	var ranked []scoredCandidate
	var resettable []scoredCandidate
	for _, cand := range order {
		if cand.AuthMode == codex.AuthModeAPIKey {
			continue
		}
		snap, uErr := a.CodexUsage.FetchUsageWithResets(ctx, store, *cand, false)
		if uErr != nil {
			continue
		}
		if snap.WeeklyResetDue() && snap.ResetCredits.HasAvailable(now) {
			resettable = append(resettable, scoredCandidate{seat: cand, snap: snap})
		} else if snap.CandidateAvailable() {
			ranked = append(ranked, scoredCandidate{seat: cand, snap: snap})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return codexOAuthCandidateBetter(ranked[i].snap, ranked[j].snap, now)
	})

	// If all other OAuth seats are currently exhausted, redeem the soonest-expiring
	// reset credit on another OAuth seat and switch to it before falling back to API keys.
	// Retirement pauses only its own seat. An unresolved operation still
	// blocks a second spend during this rotation.
	if !errors.Is(unresolved, codex.ErrResetUnbound) && len(ranked) == 0 && len(resettable) > 0 {
		sort.SliceStable(resettable, func(i, j int) bool {
			return codexResettableCandidateBetter(resettable[i].snap, resettable[j].snap, now)
		})
		for _, item := range resettable {
			current, err := store.Load()
			if err != nil {
				continue
			}
			cand := current.MatchSeat(*item.seat)
			if cand == nil {
				continue
			}
			postSnap, resetRes, rErr := a.CodexUsage.FetchUsageWithAutoReset(ctx, store, *cand, false)
			if !resetRes.Redeemed() {
				if errors.Is(rErr, codex.ErrResetHeld) {
					unresolved = rErr
					continue
				}
				if errors.Is(rErr, codex.ErrResetUnbound) {
					unresolved = rErr
					break
				}
				if errors.Is(rErr, codex.ErrResetPending) || errors.Is(rErr, codex.ErrActiveChanged) {
					return codexRotateOutcome{ExitCode: a.failCode("quota_error", "", "%v", rErr)}
				}
				if rErr != nil || !codexResetQuotaAvailable(postSnap) {
					continue
				}
				ranked = append(ranked, scoredCandidate{seat: item.seat, snap: postSnap})
				break
			}
			// A confirmed spend ends this rotation even if the subsequent
			// quota check or switch fails. Never spend another seat's reset.
			var res *codexSwitchResult
			var failure *ErrorDoc
			switch {
			case rErr != nil:
				failure = &ErrorDoc{Code: "quota_error", Message: fmt.Sprintf("could not verify the updated quota: %v", rErr)}
			case !codexResetQuotaAvailable(postSnap):
				failure = &ErrorDoc{Code: "quota_exhausted", Message: "no other Codex account has verified quota yet after the reset", Hint: "Run `quotaswitch codex usage --all` to inspect reset times."}
			default:
				res, failure = a.performCodexSwitch(store, *item.seat, relaunch, closeDesktop || relaunch, noAutoContinue)
			}
			if failure != nil {
				if a.JSON {
					code := a.emitJSONExit(1, map[string]any{
						"provider": "codex", "rotated": false, "reset_redeemed": true,
						"account": map[string]string{"id": cand.ID, "name": cand.Name}, "outcome": resetRes.Outcome, "credit_id": resetRes.CreditID,
						"reason": failure.Code, "errors": []ErrorDoc{*failure},
					})
					return codexRotateOutcome{ExitCode: code, ResetRedeemed: true}
				}
				fmt.Fprintf(a.Out, "Redeemed a reset credit on Codex account %s.\n", cand.DisplayName())
				return codexRotateOutcome{ExitCode: a.errorDoc(1, *failure), ResetRedeemed: true}
			}
			if a.JSON {
				payload := map[string]any{
					"provider":           "codex",
					"rotated":            true,
					"reset_redeemed":     true,
					"outcome":            resetRes.Outcome,
					"credit_id":          resetRes.CreditID,
					"account":            res.Account,
					"remaining_percent":  postSnap.MinRemainingPercent(),
					"usage":              postSnap,
					"desktop_relaunched": res.DesktopRelaunched,
				}
				if len(res.AutoContinued) > 0 {
					payload["auto_continued"] = res.AutoContinued
				}
				return codexRotateOutcome{ExitCode: a.okJSON(payload), ResetRedeemed: true, Rotated: true}
			}
			fmt.Fprintf(a.Out, "Redeemed reset credit and rotated Codex to %s (%d%% min remaining).\n", res.Account.DisplayName(), postSnap.MinRemainingPercent())
			if res.DesktopRelaunched {
				fmt.Fprintln(a.Out, "Relaunched Codex Desktop.")
			}
			if len(res.AutoContinued) > 0 {
				fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(res.AutoContinued))
			}
			return codexRotateOutcome{ExitCode: 0, ResetRedeemed: true, Rotated: true}
		}
	}

	// Fall back to API-key credit accounts (earliest expiry first) only when all OAuth seats are exhausted.
	if len(ranked) == 0 {
		for _, cand := range order {
			if cand.AuthMode != codex.AuthModeAPIKey {
				continue
			}
			if cand.AuthData.Key == nil || strings.TrimSpace(*cand.AuthData.Key) == "" {
				continue
			}
			if cand.SubscriptionExpiresAt != nil && !cand.SubscriptionExpiresAt.After(now) {
				continue
			}
			snap, uErr := a.CodexUsage.FetchUsage(ctx, store, *cand, false)
			if uErr != nil || !snap.HasCredits || !snap.CandidateAvailable() {
				continue
			}
			ranked = append(ranked, scoredCandidate{seat: cand, snap: snap})
		}
		sort.SliceStable(ranked, func(i, j int) bool {
			ei, ej := ranked[i].seat.SubscriptionExpiresAt, ranked[j].seat.SubscriptionExpiresAt
			if ei == nil || ej == nil {
				if ei != ej {
					return ei != nil
				}
			} else if !ei.Equal(*ej) {
				return ei.Before(*ej)
			}
			return ranked[i].snap.MinRemainingPercent() > ranked[j].snap.MinRemainingPercent()
		})
	}

	if len(ranked) == 0 {
		if unresolved != nil {
			return codexRotateOutcome{ExitCode: a.failCode("quota_error", "Inspect the affected seat with `quotaswitch codex reset-pending <seat>`.", "%v", unresolved)}
		}
		return codexRotateOutcome{ExitCode: a.failCode("quota_exhausted", "Run `quotaswitch codex usage --all` to inspect reset times.", "no other Codex account currently has available quota")}
	}

	var (
		res      *codexSwitchResult
		bestSnap codex.QuotaSnapshot
		failure  *ErrorDoc
	)
	for _, item := range ranked {
		res, failure = a.performCodexSwitch(store, *item.seat, relaunch, closeDesktop || relaunch, noAutoContinue)
		if failure == nil {
			bestSnap = item.snap
			break
		}
		// Only preflight failures can safely try another ranked seat.
		if failure.Code != "account_not_found" && failure.Code != "token_refresh_failed" {
			break
		}
	}
	if failure != nil {
		return codexRotateOutcome{ExitCode: a.errorDoc(1, *failure)}
	}

	if a.JSON {
		payload := map[string]any{
			"provider":           "codex",
			"rotated":            true,
			"account":            res.Account,
			"remaining_percent":  bestSnap.MinRemainingPercent(),
			"usage":              bestSnap,
			"desktop_relaunched": res.DesktopRelaunched,
		}
		if len(res.AutoContinued) > 0 {
			payload["auto_continued"] = res.AutoContinued
		}
		return codexRotateOutcome{ExitCode: a.okJSON(payload), Rotated: true}
	}

	if res.Account.AuthMode == codex.AuthModeAPIKey && strings.TrimSpace(bestSnap.CreditBalance) != "" {
		fmt.Fprintf(a.Out, "Rotated Codex to %s (API credits %s, %d%% remaining).\n", res.Account.DisplayName(), strings.TrimSpace(bestSnap.CreditBalance), bestSnap.MinRemainingPercent())
	} else {
		fmt.Fprintf(a.Out, "Rotated Codex to %s (%d%% min remaining).\n", res.Account.DisplayName(), bestSnap.MinRemainingPercent())
	}
	if res.DesktopRelaunched {
		fmt.Fprintln(a.Out, "Relaunched Codex Desktop.")
	}
	if len(res.AutoContinued) > 0 {
		fmt.Fprintf(a.Out, "Auto-continued %d interrupted Codex session(s).\n", len(res.AutoContinued))
	}
	return codexRotateOutcome{ExitCode: 0, Rotated: true}
}

func (a *App) cmdCodexPendingReset(args []string) int {
	fs := a.newFlagSet("codex")
	retire := fs.String("retire", "", "confirm retirement of an unresolved legacy request")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 || (fs.NFlag() > 0 && *retire == "") {
		return a.usageFor("codex", "reset-pending requires one seat and a confirmation when using --retire")
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "", "%v", err)
	}
	target, err := codex.Resolve(data, fs.Arg(0))
	if err != nil {
		return a.failCode("account_not_found", "", "%v", err)
	}
	if target.AuthMode != codex.AuthModeChatGPT {
		return a.failCode("unsupported_account", "", "Only Codex subscriptions have weekly resets.")
	}
	result, err := store.PendingReset(*target, *retire, a.now)
	if err != nil {
		return a.failCode("reset_pending_error", "", "%v", err)
	}
	if a.JSON {
		return a.okJSON(result)
	}
	if result.WorkspaceUnknown {
		fmt.Fprintln(a.Out, "This slot's reset record does not identify the original workspace.")
	}
	switch result.State {
	case "confirmed_undated":
		fmt.Fprintf(a.Out, "This slot has a confirmed reset with no recorded deadline. Repeat with --retire %s to start a seven-day pause on manual and automatic resets without spending a credit. If confirmed now it ends at %s.\n", result.Confirmation, result.ProposedUntil.Format(time.RFC3339Nano))
	case "unbound":
		fmt.Fprintf(a.Out, "The previous reset outcome is unknown. Retirement sends no request and pauses manual and automatic resets for this seat for at least seven days, until approximately %s if confirmed now.\n", result.ProposedUntil.Format(time.RFC3339Nano))
		fmt.Fprintf(a.Out, "To retire only this request, repeat the command with --retire %s\n", result.Confirmation)
	case "retired":
		fmt.Fprintf(a.Out, "The previous reset outcome remains %s. Manual and automatic resets for this seat are paused until %s.\n", result.Outcome, result.HoldUntil.Format(time.RFC3339Nano))
	case "hold_elapsed":
		fmt.Fprintf(a.Out, "The reset hold for %s ended at %s. The previous outcome remains %s.\n", result.Account, result.HoldUntil.Format(time.RFC3339Nano), result.Outcome)
	case "retry_pending":
		fmt.Fprintf(a.Out, "Reset outcome for %s is unknown. To retry only the original request, run quotaswitch codex reset <seat> --retry %s. ", result.Account, result.Confirmation)
		if result.CreditSelection == "provider" {
			fmt.Fprintln(a.Out, "The request named no credit. If it first succeeds on retry, the provider chooses which credit to spend.")
		} else {
			fmt.Fprintln(a.Out, "This can spend the original credit if the first request did not succeed.")
		}
	case "workspace_changed":
		fmt.Fprintf(a.Out, "Reset outcome for %s is unknown. The original workspace is required for retry.\n", result.Account)
	case "redeemed":
		if result.PeriodElapsed && result.PeriodUnknown {
			fmt.Fprintf(a.Out, "The protective interval ended at %s. The reset was confirmed, but its limit is unknown. Fresh usage is required.\n", result.HoldUntil.Format(time.RFC3339Nano))
		} else if result.PeriodElapsed {
			fmt.Fprintf(a.Out, "The confirmed reset period ended at %s. Fresh usage and an available credit are required for another reset.\n", result.HoldUntil.Format(time.RFC3339Nano))
		} else if result.PeriodUnknown {
			fmt.Fprintf(a.Out, "The reset was confirmed. Its limit is unknown. Until fresh usage identifies the limit, the protective deadline is %s.\n", result.HoldUntil.Format(time.RFC3339Nano))
		} else {
			fmt.Fprintf(a.Out, "The reset was confirmed. If usage has not recovered, check again after %s.\n", result.HoldUntil.Format(time.RFC3339Nano))
		}
	default:
		fmt.Fprintf(a.Out, "No pending reset for %s.\n", result.Account)
	}
	return 0
}

func (a *App) cmdCodexReset(args []string) int {
	fs := a.newFlagSet("codex")
	var retry string
	fs.Func("retry", "retry only the original pending request", func(value string) error {
		retry = strings.TrimSpace(value)
		if retry == "" {
			return errors.New("a confirmation from reset-pending is required")
		}
		return nil
	})
	creditFlag := fs.String("credit", "", "specific reset credit ID to redeem (default: soonest-expiring available credit)")
	dryRun := fs.Bool("dry-run", false, "show which reset credit would be redeemed without consuming it")
	noSync := fs.Bool("no-sync", false, "do not reconcile live ~/.codex/auth.json tokens")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if retry != "" && (fs.NArg() != 1 || *creditFlag != "" || *dryRun) {
		return a.usageFor("codex", "--retry requires a seat and cannot be combined with --credit or --dry-run")
	}
	if fs.NArg() > 1 {
		return a.usageFor("codex", "codex reset accepts at most one account query")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	if a.CodexUsage == nil {
		return a.failCode("quota_error", "", "Codex quota client is unavailable")
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	now := a.now()
	if !*noSync {
		_, _ = store.SyncActiveFromLiveAuth(data, now)
	}
	if len(data.Accounts) == 0 {
		return a.failCode("account_not_found", "Run `quotaswitch codex add` or `quotaswitch codex login` first.", "no stored Codex accounts")
	}

	var target *codex.StoredAccount
	if fs.NArg() == 1 {
		resolved, rErr := codex.Resolve(data, fs.Arg(0))
		if rErr != nil {
			return a.failCode("account_not_found", "Run `quotaswitch codex list` to view accounts.", "%v", rErr)
		}
		target = resolved
	} else if data.ActiveAccountID != nil {
		if resolved, rErr := codex.Resolve(data, *data.ActiveAccountID); rErr == nil {
			target = resolved
		}
	}
	if target == nil {
		target = &data.Accounts[0]
	}
	if target.AuthMode == codex.AuthModeAPIKey {
		return a.failCode("unsupported_account", "Select a ChatGPT OAuth account from `quotaswitch codex list`.", "%s is an API-key account and has no rate-limit reset credits", target.DisplayName())
	}

	activeRunning := data.ActiveAccountID != nil && *data.ActiveAccountID == target.ID && a.codexOps().Inspect().Running()
	ctx, cancel := context.WithTimeout(context.Background(), codexUsageTimeout)
	defer cancel()

	plan, uErr := a.CodexUsage.PrepareManualReset(ctx, store, *target, strings.TrimSpace(*creditFlag), retry, activeRunning)
	if uErr != nil {
		return a.failCode("quota_error", "", "could not fetch reset credits for %s: %v", target.DisplayName(), uErr)
	}
	snap, creditID, chosen := plan.Quota, plan.CreditID, plan.Credit
	if retry == "" && creditID == "" && !snap.ResetCredits.HasAvailable(now) {
		return a.failCode("no_reset_credits", "Run `quotaswitch codex list` to inspect accounts with available reset credits.", "%s has no available rate-limit reset credits", target.DisplayName())
	}

	if *dryRun {
		if a.JSON {
			payload := map[string]any{
				"provider":  "codex",
				"dry_run":   true,
				"account":   target,
				"credit":    chosen,
				"credit_id": creditID,
				"usage":     snap,
			}
			return a.okJSON(payload)
		}
		if chosen != nil && chosen.ExpiresAt != nil {
			fmt.Fprintf(a.Out, "Would redeem reset credit %s (expires %s) on %s.\n", creditID, chosen.ExpiresAt.Local().Format("2006-01-02 15:04"), target.DisplayName())
		} else {
			fmt.Fprintf(a.Out, "Would redeem next available reset credit on %s.\n", target.DisplayName())
		}
		return 0
	}

	postSnap, res, err := a.CodexUsage.ConsumeResetCredit(ctx, store, *target, plan, activeRunning)
	if err != nil && !res.Redeemed() {
		if errors.Is(err, codex.ErrResetPending) || errors.Is(err, codex.ErrResetHeld) || errors.Is(err, codex.ErrResetMismatch) {
			return a.failCode("reset_failed", "Inspect this seat with `quotaswitch codex reset-pending <seat>`.", "%v", err)
		}
		return a.failCode("reset_failed", "", "could not redeem reset credit on %s: %v", target.DisplayName(), err)
	}
	exitCode := 0
	if !res.Redeemed() || err != nil {
		exitCode = 1
	}
	if a.JSON {
		payload := map[string]any{
			"provider":      "codex",
			"redeemed":      res.Redeemed(),
			"outcome":       res.Outcome,
			"credit_id":     res.CreditID,
			"windows_reset": res.WindowsReset,
			"account":       target,
			"usage":         postSnap,
		}
		if retry != "" || res.CreditSelection == "provider" {
			payload["credit_selection"] = res.CreditSelection
		}
		if retry != "" && postSnap.UpdatedAt.IsZero() {
			payload["usage"] = nil
		}
		if res.UsageError != nil {
			payload["usage_error"] = res.UsageError.Error()
		}
		if err != nil {
			payload["errors"] = []ErrorDoc{{Code: "reset_state_error", Message: err.Error(), Hint: "Inspect this seat with `quotaswitch codex reset-pending <seat>` before retrying."}}
		}
		return a.emitJSONExit(exitCode, payload)
	}
	if res.Redeemed() {
		remaining := "usage unavailable"
		if postSnap.Weekly != nil || postSnap.FiveHour != nil {
			remaining = fmt.Sprintf("%d%% min remaining", postSnap.MinRemainingPercent())
		} else if res.UsageError != nil {
			remaining += " (" + res.UsageError.Error() + ")"
		}
		if res.CreditSelection == "provider" {
			fmt.Fprintf(a.Out, "Reset confirmed on %s (%s; %s). The request named no credit.\n", target.DisplayName(), res.Outcome, remaining)
		} else {
			fmt.Fprintf(a.Out, "Redeemed reset credit %s on %s (%s; %s).\n", res.CreditID, target.DisplayName(), res.Outcome, remaining)
		}
		if err != nil {
			return a.failCode("reset_state_error", "Inspect this seat with `quotaswitch codex reset-pending <seat>` before retrying.", "could not save the reset state: %v", err)
		}
		return 0
	}
	fmt.Fprintf(a.Err, "Reset credit not redeemed on %s: %s.\n", target.DisplayName(), res.Outcome)
	return 1
}

func (a *App) cmdCodexWarmup(args []string) int {
	fs := a.newFlagSet("codex")
	all := fs.Bool("all", false, "warm up every stored Codex account")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 1 {
		return a.usageFor("codex", "codex warmup accepts at most one query")
	}
	if *all && fs.NArg() > 0 {
		return a.usageFor("codex", "codex warmup --all does not take a query")
	}

	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	if a.CodexUsage == nil {
		return a.failCode("quota_error", "", "Codex quota client is unavailable")
	}
	data, err := store.LoadSynced(a.now())
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	if len(data.Accounts) == 0 {
		return a.failCode("account_not_found", "", "no stored Codex accounts")
	}

	var targets []codex.StoredAccount
	if *all {
		targets = data.Accounts
	} else if fs.NArg() == 1 {
		resolved, rErr := codex.Resolve(data, fs.Arg(0))
		if rErr != nil {
			return a.failCode("account_not_found", "", "%v", rErr)
		}
		targets = []codex.StoredAccount{*resolved}
	} else if data.ActiveAccountID != nil {
		resolved, rErr := codex.Resolve(data, *data.ActiveAccountID)
		if rErr == nil {
			targets = []codex.StoredAccount{*resolved}
		}
	}
	if len(targets) == 0 {
		targets = []codex.StoredAccount{data.Accounts[0]}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	activeID := ""
	if data.ActiveAccountID != nil {
		activeID = *data.ActiveAccountID
	}
	codexRunning := a.codexOps().Inspect().Running()

	var warmed []string
	var errs []string
	for _, t := range targets {
		if wErr := a.CodexUsage.WarmupAccount(ctx, store, t, t.ID == activeID && codexRunning); wErr != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", t.DisplayName(), wErr))
		} else {
			warmed = append(warmed, t.DisplayName())
		}
	}

	exit := 0
	if len(warmed) == 0 && len(errs) > 0 {
		exit = 1
	}
	if a.JSON {
		return a.emitJSONExit(exit, map[string]any{
			"provider": "codex",
			"warmed":   warmed,
			"errors":   errs,
		})
	}
	for _, name := range warmed {
		fmt.Fprintf(a.Out, "Warmed up Codex account %s.\n", name)
	}
	for _, e := range errs {
		fmt.Fprintf(a.Err, "warning: %s\n", e)
	}
	return exit
}

func (a *App) cmdCodexStatus(args []string) int {
	fs := a.newFlagSet("codex")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("codex", "codex status takes no arguments")
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.LoadSynced(a.now())
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	proc := a.codexOps().Inspect()

	activeName := "(none)"
	if data.ActiveAccountID != nil {
		if resolved, rErr := codex.Resolve(data, *data.ActiveAccountID); rErr == nil {
			activeName = resolved.DisplayName()
		}
	}

	if a.JSON {
		return a.okJSON(map[string]any{
			"provider":      "codex",
			"accounts_path": store.AccountsPath(),
			"live_auth":     store.LiveAuthPath(),
			"account_count": len(data.Accounts),
			"active":        activeName,
			"processes":     proc,
		})
	}

	fmt.Fprintf(a.Out, "Codex accounts store: %s (%d accounts)\n", store.AccountsPath(), len(data.Accounts))
	fmt.Fprintf(a.Out, "Live Codex auth:      %s\n", store.LiveAuthPath())
	fmt.Fprintf(a.Out, "Active Codex account: %s\n", activeName)
	fmt.Fprintf(a.Out, "Running processes:    Desktop=%d CLI=%d AppServer=%d\n", len(proc.DesktopPIDs), len(proc.CLIPIDs), len(proc.AppServerPIDs))
	return 0
}

func (a *App) cmdListAllProviders(activeOnly, noSync, noUsage bool) int {
	if a.JSON {
		var codexRows []accountRow
		if a.CodexStore != nil && a.CodexStore.Exists() {
			if data, err := a.CodexStore.Load(); err == nil {
				if !noSync {
					_, _ = a.CodexStore.SyncActiveFromLiveAuth(data, a.now())
				}
				codexRows = a.buildCodexAccountRows(a.CodexStore, data, a.now(), !noUsage)
				if activeOnly {
					filtered := make([]accountRow, 0, 1)
					for _, r := range codexRows {
						if r.Active {
							filtered = append(filtered, r)
						}
					}
					codexRows = filtered
				}
			}
		}
		agyRows, err := a.agyAccountRows(!noUsage)
		if err == nil {
			if activeOnly {
				filtered := make([]accountRow, 0, 1)
				for _, r := range agyRows {
					if r.Active {
						filtered = append(filtered, r)
					}
				}
				agyRows = filtered
			}
		}
		payload := map[string]any{
			"agy":   agyRows,
			"codex": codexRows,
		}
		if a.Devin != nil {
			payload["devin"] = a.fetchDevinStatus(!noUsage)
		}
		return a.okJSON(payload)
	}

	fmt.Fprintln(a.Out, "=== Antigravity (agy) ===")
	var agyArgs []string
	if activeOnly {
		agyArgs = append(agyArgs, "--active")
	}
	if noSync {
		agyArgs = append(agyArgs, "--no-sync")
	}
	if noUsage {
		agyArgs = append(agyArgs, "--no-usage")
	}
	_ = a.cmdList(append([]string{"--provider=agy"}, agyArgs...))

	fmt.Fprintln(a.Out, "\n=== OpenAI Codex (codex) ===")
	code := 0
	if a.CodexStore == nil || !a.CodexStore.Exists() {
		fmt.Fprintln(a.Out, "No Codex accounts stored.")
	} else {
		code = a.cmdCodexList(agyArgs)
	}
	if a.Devin != nil {
		fmt.Fprintln(a.Out, "\n=== Devin (devin) ===")
		st := a.fetchDevinStatus(!noUsage)
		if noUsage {
			a.renderDevinStatusText(st, false)
		} else {
			a.renderDevinUsageText(st)
		}
	}
	return code
}

func (a *App) agyAccountRows(fetchUsage bool) ([]accountRow, error) {
	reg, err := a.Store.Load()
	if err != nil {
		return nil, err
	}
	activeID := reg.Active
	if read, rErr := a.Storage.Read(); rErr == nil {
		if matched, _ := reg.Match(read.Raw); matched != nil {
			activeID = matched.ID
		}
	}
	rows := a.pickerRows(reg.Accounts, activeID, accountNumbers(reg))
	if fetchUsage {
		a.enrichUsage(rows, "")
	}
	return rows, nil
}
