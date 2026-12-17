// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

type OptionSpec struct {
	Flag        string
	Description string
}

type CommandSpec struct {
	Name        string
	Aliases     []string
	Group       string
	Synopsis    string
	Summary     string
	Usage       []string
	Description string
	Options     []OptionSpec
	Examples    []string
	Notes       []string
}

var commandSpecs = []CommandSpec{
	{
		Name:     "list",
		Aliases:  []string{"ls"},
		Group:    "Account management",
		Synopsis: "list, ls",
		Summary:  "List stored accounts and the live agy account",
		Usage:    []string{"quotaswitch list [--provider <agy|codex|devin|all>] [--active] [--no-sync] [--no-usage] [--live]"},
		Description: "List stored accounts. The live agy credential is marked with *.\n" +
			"The active account snapshot is refreshed automatically when agy has rotated\n" +
			"its tokens; pass --no-sync to keep this command read-only. Plan and shared\n" +
			"5-hour/weekly quota are fetched when available; --no-usage skips that lookup.\n" +
			"--live opens a refreshing interactive view.",
		Options: []OptionSpec{
			{Flag: "--provider <name>", Description: "Provider to list: agy, codex, devin, or all (default \"agy\")"},
			{Flag: "--active", Description: "Only show the active account"},
			{Flag: "--no-sync", Description: "Do not update the stored snapshot of the live account"},
			{Flag: "--no-usage", Description: "Do not fetch plan and quota data"},
			{Flag: "--live", Description: "Interactive live view"},
		},
		Examples: []string{"quotaswitch list", "quotaswitch list --active", "quotaswitch list --no-usage", "quotaswitch list --live"},
	},
	{
		Name:     "add",
		Group:    "Account management",
		Synopsis: "add",
		Summary:  "Save the account currently signed in to agy",
		Usage:    []string{"quotaswitch add [--alias <alias>] [--target <target>]"},
		Description: "Save the account currently signed in to agy and Antigravity Desktop. This does not change the active\n" +
			"account or contact Google. Use \"quotaswitch login\" to add another account.",
		Options: []OptionSpec{
			{Flag: "--alias <alias>", Description: "Short name used by switch/remove queries"},
			{Flag: "--target <target>", Description: "Capture target: all, cli, or desktop (default \"all\")"},
		},
	},
	{
		Name:     "login",
		Group:    "Account management",
		Synopsis: "login",
		Summary:  "Add an account through Google OAuth",
		Usage: []string{
			"quotaswitch login [--alias <alias>] [--auth-method <method>]",
			"               [--no-browser] [--via-agy] [--agy <path>]",
		},
		Description: "Add an account through Google OAuth. The default flow prints an authorization\n" +
			"URL, opens a browser when possible, and asks for the code shown by\n" +
			"antigravity.google/oauth-callback.",
		Options: []OptionSpec{
			{Flag: "--alias <alias>", Description: "Short name used by switch/remove queries"},
			{Flag: "--auth-method <name>", Description: "Stored auth_method value (default \"consumer\")"},
			{Flag: "--no-browser", Description: "Only print the authorization URL"},
			{Flag: "--via-agy", Description: "Run agy in an isolated login directory; import only on success"},
			{Flag: "--agy <path>", Description: "agy executable for OAuth client discovery or --via-agy (default: search PATH)"},
		},
		Examples: []string{"quotaswitch login --alias work"},
	},
	{
		Name:     "switch",
		Aliases:  []string{"use"},
		Group:    "Account management",
		Synopsis: "switch, use [query]",
		Summary:  "Switch the active agy account",
		Usage:    []string{"quotaswitch switch [<query>|-] [--live] [--target <target>] [--relaunch] [--no-relaunch] [--no-auto-continue] [--close-desktop] [--recover-idle-agy]"},
		Description: "Switch the active agy and Antigravity Desktop credentials. Without a query, an interactive picker is\n" +
			"shown. Queries accept a row number from \"quotaswitch list\", an alias, an exact\n" +
			"email, an email substring, or an account ID prefix. --live opens a refreshing\n" +
			"view and switches on Enter. When Antigravity Desktop restarts, conversations\n" +
			"stopped by quota exhaustion are automatically continued unless --no-auto-continue is passed.",
		Options: []OptionSpec{
			{Flag: "--target <target>", Description: "Switch target: all, cli, or desktop (default \"all\")"},
			{Flag: "--relaunch", Description: "Relaunch Antigravity Desktop after switching"},
			{Flag: "--no-relaunch", Description: "Do not restart Antigravity Desktop language_server after switching"},
			{Flag: "--no-auto-continue", Description: "Do not auto-continue stopped conversations after restarting Desktop"},
			{Flag: "--close-desktop", Description: "Gracefully close Antigravity Desktop before switching"},
			{Flag: "--recover-idle-agy", Description: "Opt-in: gracefully terminate confirmed-idle pre-switch Orca `agy acp` sessions"},
			{Flag: "--live", Description: "Interactive live view; select and press Enter to switch"},
		},
		Examples: []string{
			"quotaswitch switch work",
			"quotaswitch switch work --relaunch",
			"quotaswitch switch work --target=cli",
			"quotaswitch switch 2",
			"quotaswitch switch --live",
		},
		Notes: []string{
			"Restart agy after switching; an already-running agy process keeps the old",
			"credential in memory.",
		},
	},
	{
		Name:     "prepare-session",
		Group:    "Account management",
		Synopsis: "prepare-session",
		Summary:  "Select or launch a subscription-backed Antigravity, Codex, or Devin session",
		Usage: []string{
			"quotaswitch prepare-session --model <id> [--session <id>] [--readonly] [--json]",
			"quotaswitch prepare-session --agent <antigravity|codex|devin> [--model <id>] [--effort <level>] [--work <kind>] [--session <id>] [--readonly] [--json]",
			"quotaswitch prepare-session --auto [--work <coding|creative|research|coordination|hard>] [--session <id>] [--readonly] [--json]",
			"quotaswitch prepare-session launch [--auto | --agent <id> | --model <id>] [--effort <level>] [--work <kind>] [--session <id>] [--json] -- <orca command...>",
			"quotaswitch prepare-session <confirm|rollback> <lease_id> [--session <id>] [--json]",
		},
		Description: "Check fresh subscription quota before starting a new Antigravity, pooled Codex OAuth, or native Devin\n" +
			"session. Explicit --model pins stay on their exact Gemini, 3P, Codex, or Devin bucket. For --agent devin,\n" +
			"--model accepts canonical Devin UIDs and aliases (e.g. claude-opus-5-5-high, opus-5.5-high, opus55-high)\n" +
			"and atomically configures ~/.config/devin/config.json (agent.model) because Orca rejects --model for devin.\n" +
			"--auto falls back across subscription pools without paid overage: --work coding prefers pooled Codex\n" +
			"OAuth (gpt-6.3-astra xhigh, preferring 5H-limited seats) -> Gemini -> Devin; --work hard prefers Devin Max\n" +
			"(claude-opus-5-5-high) while weekly headroom is above reserve -> Gemini -> Codex; creative/research/coordination\n" +
			"use Gemini -> Devin (never Codex).\n" +
			"`prepare-session launch -- <orca command...>` runs the selected Orca launch once and manages leases.",
		Options: []OptionSpec{
			{Flag: "--model <id>", Description: "Explicit model pin (Gemini, Claude, GPT, or Devin UID/alias such as claude-opus-5-5-high)"},
			{Flag: "--agent <id>", Description: "Explicit Orca agent: antigravity, codex, or devin"},
			{Flag: "--effort <level>", Description: "Reasoning effort for Antigravity (default high) or Codex (default xhigh); encoded in --model for Devin"},
			{Flag: "--auto", Description: "Automatic subscription fallback (coding: Codex xhigh -> Gemini -> Devin; creative/etc: Gemini -> Devin; hard: Devin opus55-high -> Gemini -> Codex xhigh)"},
			{Flag: "--work <kind>", Description: "Work routing for --auto: coding (default), creative, research, coordination, or hard"},
			{Flag: "--session <id>", Description: "Bind the launch lease and single-execution guard to a session"},
			{Flag: "--readonly", Description: "Preview the selection without switching, mutating Devin config, reserving a seat, or launching"},
		},
	},
	{
		Name:     "rotate",
		Group:    "Account management",
		Synopsis: "rotate",
		Summary:  "Automatically switch to an account with available quota",
		Usage:    []string{"quotaswitch rotate [--provider <agy|codex|all>] [--target <target>] [--group <auto|gemini|3p|any>] [--relaunch] [--no-relaunch] [--no-auto-continue] [--close-desktop] [--recover-idle-agy] [--dry-run] [--force] [--watch] [--interval <duration>]"},
		Description: "Check 5-hour and weekly quota across all stored accounts and automatically switch\n" +
			"to the healthiest account with remaining quota when the active account or active model\n" +
			"group is exhausted, then auto-continue stopped conversations in Antigravity and/or Codex Desktop.\n" +
			"Use --group=gemini or --group=3p to monitor a specific Antigravity model pool (e.g. for Orca `agy acp`).\n" +
			"Use --provider=all with --watch to monitor both Antigravity and Codex in one daemon.\n" +
			"Use --force to switch even if the active account is not exhausted.",
		Options: []OptionSpec{
			{Flag: "--provider <name>", Description: "Provider to rotate: agy, codex, or all (default \"agy\")"},
			{Flag: "--target <target>", Description: "Switch target: all, cli, or desktop (default \"all\")"},
			{Flag: "--group <name>", Description: "Antigravity quota group to monitor: auto, gemini, 3p, or any (default \"auto\")"},
			{Flag: "--relaunch", Description: "Relaunch Antigravity Desktop after switching"},
			{Flag: "--no-relaunch", Description: "Do not restart Antigravity Desktop language_server after switching"},
			{Flag: "--no-auto-continue", Description: "Do not auto-continue stopped conversations after restarting Desktop"},
			{Flag: "--close-desktop", Description: "Gracefully close Antigravity Desktop before switching"},
			{Flag: "--force", Description: "Rotate even if the active account still has remaining quota"},
			{Flag: "--watch", Description: "Continuously monitor quota and auto-rotate in the background"},
			{Flag: "--interval <duration>", Description: "Poll interval when --watch is enabled (default 1m0s)"},
			{Flag: "--no-ignite", Description: "Disable automatic ignition of untouched 100% rolling windows in --watch"},
			{Flag: "--ignite-interval <duration>", Description: "Interval between full-pool ignition checks in --watch (default 5m0s)"},
			{Flag: "--recover-idle-agy", Description: "Opt-in: terminate confirmed-idle pre-switch Orca `agy acp` sessions (skips working/unknown/self)"},
			{Flag: "--dry-run", Description: "With --recover-idle-agy, preview idle pre-switch `agy acp` targets without switching or terminating"},
		},
		Examples: []string{
			"quotaswitch rotate",
			"quotaswitch rotate --relaunch",
			"quotaswitch rotate --force",
			"quotaswitch rotate --target=cli",
		},
		Notes: []string{
			"Restart agy after switching; an already-running agy process keeps the old",
			"credential in memory.",
		},
	},
	{
		Name:     "ignite",
		Aliases:  []string{"warmup"},
		Group:    "Account management",
		Synopsis: "ignite, warmup [query]",
		Summary:  "Start rolling 5h/weekly refresh timers on untouched 100% quota pools",
		Usage:    []string{"quotaswitch ignite [<query>] [--provider <agy|codex|all>] [--dry-run] [--force]"},
		Description: "Inspect rolling quota windows across Antigravity (Gemini + Claude/GPT groups)\n" +
			"and OpenAI Codex OAuth seats. Whenever an eligible pool is at an untouched 100%\n" +
			"(refresh timer not ticking yet), send a minimal 1-token request to start its\n" +
			"5-hour and weekly countdown clocks. API-key credit grants are never touched.\n" +
			"`quotaswitch rotate --watch` also runs this automatically every 5 minutes.",
		Options: []OptionSpec{
			{Flag: "--provider <name>", Description: "Provider pool to ignite: agy, codex, or all (default \"all\")"},
			{Flag: "--dry-run", Description: "Report untouched 100% windows without sending requests"},
			{Flag: "--force", Description: "Ignite even when windows are already counting down or in cooldown"},
		},
		Examples: []string{
			"quotaswitch ignite",
			"quotaswitch ignite --provider=agy",
			"quotaswitch ignite --dry-run",
			"quotaswitch ignite clfgame1 --force",
		},
	},
	{
		Name:     "remove",
		Aliases:  []string{"rm"},
		Group:    "Account management",
		Synopsis: "remove, rm [query]",
		Summary:  "Remove stored accounts",
		Usage:    []string{"quotaswitch remove [<query>...] [--all] [--logout] [--yes] [--live]"},
		Description: "Remove stored account snapshots. Removing an account does not sign agy out\n" +
			"unless --logout is passed. With no query, an interactive prompt is shown.\n" +
			"--live opens a checkbox view and removes checked accounts on Enter.",
		Options: []OptionSpec{
			{Flag: "--all", Description: "Remove every stored account"},
			{Flag: "--logout", Description: "Also delete the live agy credential when removing the active account"},
			{Flag: "--yes", Description: "Skip the confirmation prompt"},
			{Flag: "--live", Description: "Interactive live view; Space toggles and Enter removes"},
		},
		Examples: []string{"quotaswitch remove work", "quotaswitch remove --all --yes", "quotaswitch remove --live"},
	},
	{
		Name:     "alias",
		Group:    "Account management",
		Synopsis: "alias list|set|clear",
		Summary:  "Manage account aliases",
		Usage: []string{
			"quotaswitch alias list",
			"quotaswitch alias set <query> <alias>",
			"quotaswitch alias clear <query>",
		},
		Description: "Aliases are short, whitespace-free names used by switch and remove.",
		Examples:    []string{"quotaswitch alias list", "quotaswitch alias set 2 work", "quotaswitch alias clear work"},
	},
	{
		Name:        "current",
		Group:       "Account management",
		Synopsis:    "current",
		Summary:     "Print the live agy account",
		Usage:       []string{"quotaswitch current"},
		Description: "Print the account currently stored in agy's credential store.",
	},
	{
		Name:     "status",
		Group:    "Account management",
		Synopsis: "status [--fix] [--recover-idle-agy] [--dry-run]",
		Summary:  "Show credential storage health and optionally recover idle pre-switch agy sessions",
		Usage:    []string{"quotaswitch status [--fix] [--recover-idle-agy [--dry-run]]"},
		Description: "Show the live agy account, token expiry, registry paths, keyring/file/unified-slot\n" +
			"mirror state, running `agy` / Orca `agy acp` processes that predate the last account\n" +
			"switch. Pass --fix to repair the active keyring/file mirror.\n" +
			"Pass --recover-idle-agy (or --recover-idle-agy --dry-run) to inspect pre-switch Orca\n" +
			"`agy acp` sessions via `orca worktree ps` and gracefully terminate only confirmed-idle\n" +
			"sessions (never touching working, active-child, unknown-state, self, or ancestor PIDs)\n" +
			"so Orca transparently respawns a fresh `agy acp` on the next message.",
		Options: []OptionSpec{
			{Flag: "--fix", Description: "Repair the active keyring/file mirror"},
			{Flag: "--recover-idle-agy", Description: "Opt-in: terminate confirmed-idle pre-switch Orca `agy acp` sessions"},
			{Flag: "--dry-run", Description: "Preview --recover-idle-agy targets and skipped sessions without terminating"},
		},
		Examples: []string{
			"quotaswitch status",
			"quotaswitch status --fix",
			"quotaswitch status --recover-idle-agy --dry-run",
			"quotaswitch status --recover-idle-agy",
		},
	},
	{
		Name:     "dash",
		Group:    "Account management",
		Synopsis: "dash [--watch]",
		Summary:  "Show Antigravity, Codex, Devin, API credit burn-rate/expiry, routing, and gateway status",
		Usage:    []string{"quotaswitch dash [--watch]"},
		Description: "Show one compact table per pool: Antigravity accounts with 5-hour/weekly quota,\n" +
			"Codex OAuth seat headroom, separately metered Devin subscription usage, API credit\n" +
			"grants ordered by expiry with live $/d burn rate and days-until-expiry depletion\n" +
			"forecasts, active primary/background routing targets, and the local gateway on\n" +
			"127.0.0.1:18455. --watch repaints in place every live refresh interval\n" +
			"(`quotaswitch config live`); with --json it emits one document per refresh.",
		Options:  []OptionSpec{{Flag: "--watch", Description: "Refresh continuously until interrupted"}},
		Examples: []string{"quotaswitch dash", "quotaswitch dash --watch", "quotaswitch --json dash"},
	},
	{
		Name:     "usage",
		Group:    "Account management",
		Synopsis: "usage [query] [--all] [--model <id>] [--provider <agy|codex|devin|all>]",
		Summary:  "Show Antigravity, Codex, or Devin quota usage",
		Usage: []string{
			"quotaswitch usage [<query>] [--model <id>] [--provider <agy|codex|devin|all>]",
			"quotaswitch usage --all [--model <id>] [--provider <agy|codex|all>]",
		},
		Description: "Show the same quota groups as `agy /usage`: Gemini Models, Claude and GPT\n" +
			"models, and any tier-specific group such as Ultra. Each group shows its 5-hour\n" +
			"and weekly remaining percentage plus reset times. Pass --provider=devin to inspect\n" +
			"Devin Max subscription usage, or --provider=all to compare every provider.",
		Options: []OptionSpec{
			{Flag: "--model <id>", Description: "Sample this Antigravity model (default: active selection or gemini-4-neon)"},
			{Flag: "--provider <name>", Description: "Provider to inspect: agy, codex, devin, or all (default \"agy\")"},
			{Flag: "--all", Description: "Show every stored account"},
		},
		Examples: []string{"quotaswitch usage", "quotaswitch usage work", "quotaswitch usage --all", "quotaswitch usage --provider=devin", "quotaswitch usage --json"},
	},
	{
		Name:     "codex",
		Group:    "Account management",
		Synopsis: "codex <list|usage|credits|billing|summary|exec|switch|rotate|reset|reset-pending|add|login|warmup|status>",
		Summary:  "Manage and auto-rotate OpenAI Codex accounts",
		Usage: []string{
			"quotaswitch codex list [--active] [--no-sync] [--no-usage]",
			"quotaswitch codex usage [<query> | --all]",
			"quotaswitch codex credits [--sync] [--set <query> --grant <usd> --used <usd> --remaining <usd> --expires <date> --alias <name> --admin-key-stdin]",
			"quotaswitch codex billing [--all] [--no-sync]",
			"quotaswitch codex summary [--no-usage]",
			"quotaswitch codex exec [--allow <path>] [-m <model>] [-C <dir>] [--json] [--timeout <duration>] <goal>",
			"quotaswitch codex switch <query|-> [--relaunch] [--close-desktop] [--no-auto-continue]",
			"quotaswitch codex rotate [--relaunch] [--close-desktop] [--no-auto-continue] [--force] [--watch] [--interval <duration>]",
			"quotaswitch codex reset [<query>] [--credit <id>] [--dry-run]",
			"quotaswitch codex reset <seat> --retry <confirmation>",
			"quotaswitch codex reset-pending <seat> [--retire <confirmation>]",
			"quotaswitch codex add [--alias <name>]",
			"quotaswitch codex login [--alias <name>] [--no-browser] [--no-activate]",
			"quotaswitch codex warmup [<query> | --all]",
			"quotaswitch codex status",
		},
		Description: "Manage OpenAI Codex accounts stored in the Quotaswitch config home's\n" +
			"codex/accounts.json and ~/.codex/auth.json. Existing Codex Switcher stores\n" +
			"remain supported; `codex status` shows the selected paths. Reconciles\n" +
			"single-use refresh tokens automatically, fetches 5-hour and weekly ChatGPT\n" +
			"quota windows, automatically redeems soonest-expiring rate-limit reset credits\n" +
			"when a seat exhausts its quota, restarts IDE codex app-server extensions,\n" +
			"relaunches Codex Desktop, and auto-continues quota-stopped sessions via `codex queue`.\n\n" +
			"Inspect `codex reset-pending <seat>` offline. A bound pending request can\n" +
			"be retried with `codex reset <seat> --retry <confirmation>`. This can\n" +
			"spend a credit if the first attempt did not succeed. A named request\n" +
			"reuses its recorded credit. If the original request named no credit,\n" +
			"the provider selects one when the request takes effect.\n" +
			"For an unbound or undated legacy reset, repeat the inspection with the\n" +
			"displayed --retire confirmation. The recorded outcome stays the same.\n" +
			"Retirement spends nothing. Resets pause for seven days or until the recorded\n" +
			"window ends, whichever is later. Afterward, fresh usage and available credits\n" +
			"can trigger a new automatic reset. Other seats and usable quota remain available.",
		Options: []OptionSpec{
			{Flag: "--no-activate", Description: "Save a login without changing live auth or the active account"},
			{Flag: "--retire <confirmation>", Description: "Inspect reset-pending first. Retire one legacy request offline and pause this seat’s manual and automatic resets for at least seven days."},
			{Flag: "--retry <confirmation>", Description: "Retry the same workspace and request, preserving any recorded credit choice."},
			{Flag: "--relaunch", Description: "Gracefully quit and reopen Codex Desktop when switching/rotating"},
			{Flag: "--close-desktop", Description: "Gracefully close running Codex processes before switching"},
			{Flag: "--no-auto-continue", Description: "Do not auto-continue interrupted Codex sessions"},
			{Flag: "--force", Description: "Rotate even if the active Codex account still has quota"},
			{Flag: "--watch", Description: "Continuously monitor Codex quota and auto-rotate"},
		},
		Examples: []string{
			"quotaswitch codex list",
			"quotaswitch codex usage --all",
			"quotaswitch codex switch 2 --relaunch",
			"quotaswitch codex rotate --relaunch",
			"quotaswitch rotate --provider=all --watch --interval=30s --relaunch",
		},
	},
	{
		Name:     "devin",
		Group:    "Account management",
		Synopsis: "devin <status|usage|model>",
		Summary:  "Inspect separately metered Devin CLI usage and configure default model",
		Usage: []string{
			"quotaswitch devin status [--no-usage] [--json]",
			"quotaswitch devin usage [--json]",
			"quotaswitch devin model [<uid|alias> | --clear] [--json]",
		},
		Description: "Inspect local Devin CLI presence, login state, plan tier, remaining included\n" +
			"subscription quota, and reset timing using supported Devin CLI interfaces only.\n" +
			"`devin model` reads or atomically updates `agent.model` in ~/.config/devin/config.json\n" +
			"(preserving all hooks, org settings, and 0600 permissions) so Orca `--agent devin`\n" +
			"sessions launch with models such as claude-opus-5-5-high. Devin is metered separately\n" +
			"from Antigravity and Codex OAuth and never reads or pools raw credentials.",
		Options: []OptionSpec{
			{Flag: "--no-usage", Description: "Check CLI presence and authentication without fetching quota"},
			{Flag: "--clear", Description: "With `devin model`, clear `agent.model` to restore Devin's built-in default"},
		},
		Examples: []string{
			"quotaswitch devin status",
			"quotaswitch devin usage",
			"quotaswitch devin model claude-opus-5-5-high",
			"quotaswitch --json devin usage",
		},
	},
	{
		Name:        "health",
		Group:       "Account management",
		Synopsis:    "health <events|probe>",
		Summary:     "Consume local gateway events or probe loopback routing",
		Usage:       []string{"quotaswitch health events [--json]", "quotaswitch health probe [--listen <addr>] [--json]"},
		Description: "Events drains unread transitions. Probe checks health and authenticated routing without inference.",
		Options:     []OptionSpec{{Flag: "--listen <addr>", Description: "Loopback gateway address for probe"}},
	},
	{
		Name:     "gateway",
		Group:    "Account management",
		Synopsis: "gateway <serve|enable|disable|status|restart|models>",
		Summary:  "Run the local account pool for Codex and Antigravity",
		Usage: []string{
			"quotaswitch gateway serve [--listen <addr>] [--api-key <key>]",
			"quotaswitch gateway enable [--client codex|antigravity] [--listen <addr>] [--default-model <id>] [--no-service]",
			"quotaswitch gateway disable [--client codex|antigravity] [--keep-service]",
			"quotaswitch gateway status",
			"quotaswitch gateway restart [--if-loaded] [--dry-run]",
			"quotaswitch gateway models",
		},
		Description: "Serve OpenAI-compatible Responses and Chat Completions endpoints that route GPT\n" +
			"models to the pooled Codex accounts and Claude/Gemini models to the pooled\n" +
			"Antigravity accounts, failing over to the next account on quota errors.\n" +
			"Use --client codex to pool model requests from the built-in OpenAI provider.\n" +
			"By default, enable writes ~/.antigravity/settings.json (gateway + models) and\n" +
			"installs a LaunchAgent that keeps the gateway running on 127.0.0.1:18455.",
		Options: []OptionSpec{
			{Flag: "--client <name>", Description: "Configure codex or antigravity (default) on enable/disable"},
			{Flag: "--listen <addr>", Description: "Listen address (default \"127.0.0.1:18455\")"},
			{Flag: "--api-key <key>", Description: "Key Antigravity sends to the gateway (default \"quotaswitch-local\")"},
			{Flag: "--default-model <id>", Description: "Default model in Antigravity (default: first Codex model)"},
			{Flag: "--settings <path>", Description: "Antigravity settings file (default ~/.antigravity/settings.json)"},
			{Flag: "--no-service", Description: "Write settings without installing the LaunchAgent"},
			{Flag: "--keep-service", Description: "Leave the LaunchAgent running when disabling"},
		},
		Examples: []string{
			"quotaswitch gateway enable --client codex",
			"quotaswitch gateway enable",
			"quotaswitch gateway status",
			"quotaswitch gateway models",
			"quotaswitch gateway disable",
		},
	},
	{
		Name:     "import",
		Group:    "Import and export",
		Synopsis: "import <path> | --purge",
		Summary:  "Import credential JSON or rebuild the registry",
		Usage: []string{
			"quotaswitch import <file-or-directory> [--alias <alias>] [--activate]",
			"quotaswitch import --purge",
		},
		Description: "Import agy credential JSON files (the same format as\n" +
			"~/.gemini/antigravity-cli/antigravity-oauth-token). Invalid files are skipped\n" +
			"and reported. --alias is only valid for a single file. Imported accounts do not\n" +
			"become active unless --activate is passed (the first account is always selected).\n" +
			"--purge rebuilds registry.json from stored account snapshots, preserving aliases\n" +
			"and active/previous where possible.",
		Options: []OptionSpec{
			{Flag: "--alias <alias>", Description: "Alias for a single imported file"},
			{Flag: "--activate", Description: "Activate a single imported file"},
			{Flag: "--purge", Description: "Rebuild the registry from stored account snapshots"},
		},
		Examples: []string{"quotaswitch import ./token.json --alias work", "quotaswitch import --purge"},
	},
	{
		Name:     "export",
		Group:    "Import and export",
		Synopsis: "export [--dir <dir>]",
		Summary:  "Export stored credential JSON files",
		Usage:    []string{"quotaswitch export [--dir <directory>] [<query>...]"},
		Description: "Write stored credential JSON files to a directory (default: current directory)\n" +
			"with 0600 permissions. Export every account when no query is given. Per-file\n" +
			"results and a summary are printed.",
		Options: []OptionSpec{
			{Flag: "--dir <directory>", Description: "Destination directory (default: current directory)"},
		},
		Examples: []string{"quotaswitch export --dir ./backup"},
	},
	{
		Name:        "path",
		Aliases:     []string{"paths"},
		Group:       "Other",
		Synopsis:    "path, paths",
		Summary:     "Print storage paths",
		Usage:       []string{"quotaswitch path"},
		Description: "Print the registry, credential file, and keyring locations.",
	},
	{
		Name:     "clean",
		Group:    "Other",
		Synopsis: "clean [--dry-run]",
		Summary:  "Prune managed backups and orphan snapshots",
		Usage:    []string{"quotaswitch clean [--dry-run]"},
		Description: "Remove managed backup files beyond retention and snapshot files not\n" +
			"referenced by the registry. Snapshots are preserved when registry.json is\n" +
			"missing so the registry can be rebuilt.",
		Options: []OptionSpec{
			{Flag: "--dry-run", Description: "Show what would be removed"},
		},
		Examples: []string{"quotaswitch clean --dry-run", "quotaswitch clean"},
	},
	{
		Name:     "service",
		Aliases:  []string{"daemon"},
		Group:    "Other",
		Synopsis: "service, daemon <status|restart>",
		Summary:  "Inspect or kickstart background QuotaSwitch LaunchAgents",
		Usage: []string{
			"quotaswitch service status [--role <all|autoswitch|gateway>]",
			"quotaswitch service restart [--role <all|autoswitch|gateway>] [--if-loaded] [--binary <path>] [--dry-run]",
		},
		Description: "Inspect or restart loaded macOS LaunchAgents. Use --if-loaded to skip unloaded services and non-macOS hosts.",
		Options: []OptionSpec{
			{Flag: "--role <name>", Description: "Service role to target: all, autoswitch, or gateway (default \"all\")"},
			{Flag: "--if-loaded", Description: "Exit 0 if no LaunchAgents are loaded or on non-macOS hosts"},
			{Flag: "--binary <path>", Description: "Only restart LaunchAgents running this binary path"},
			{Flag: "--dry-run", Description: "Preview loaded LaunchAgents that would be kickstarted"},
		},
		Examples: []string{
			"quotaswitch service status",
			"quotaswitch service restart",
			"quotaswitch service restart --if-loaded",
			"quotaswitch service restart --dry-run",
		},
	},
	{
		Name:     "config",
		Group:    "Other",
		Synopsis: "config live [--interval <seconds>]",
		Summary:  "Show or set live refresh settings",
		Usage:    []string{"quotaswitch config live [--interval <seconds>]"},
		Description: "Show the effective live refresh interval, or set it to 5-3600 seconds.\n" +
			"The setting is stored in registry.json and applies to the live refresh loop,\n" +
			"dash --watch, and the quota cache.",
		Options:  []OptionSpec{{Flag: "--interval <seconds>", Description: "Live refresh interval (5-3600)"}},
		Examples: []string{"quotaswitch config live", "quotaswitch config live --interval 30"},
	},
	{
		Name:        "update",
		Group:       "Other",
		Synopsis:    "update [--check]",
		Summary:     "Check for or install updates",
		Usage:       []string{"quotaswitch update", "quotaswitch update --check"},
		Description: "Check for a newer release of quotaswitch or install it immediately. Standalone\nrelease binaries verify the SHA-256 checksum before atomic replacement. Background\nauto-updates are enabled by default for writable standalone and npm installs.",
		Options: []OptionSpec{
			{Flag: "--check", Description: "Check the latest published version without installing"},
		},
		Examples: []string{"quotaswitch update", "quotaswitch update --check", "quotaswitch update --check --json"},
		Notes: []string{
			"Disable background auto-updates with DISABLE_AUTOUPDATER=1 or QUOTASWITCH_NO_AUTO_UPDATE=1.",
			"Disable all update checks with QUOTASWITCH_NO_UPDATE_CHECK=1.",
		},
	},
	{
		Name:        "version",
		Group:       "Other",
		Synopsis:    "version [--check]",
		Summary:     "Print the version",
		Usage:       []string{"quotaswitch version", "quotaswitch version --check"},
		Description: "Print the quotaswitch version. --check queries GitHub Releases for a newer release.",
		Options:     []OptionSpec{{Flag: "--check", Description: "Check the latest published version"}},
		Examples:    []string{"quotaswitch version", "quotaswitch version --check"},
	},
	{
		Name:        "help",
		Group:       "Other",
		Synopsis:    "help [command]",
		Summary:     "Show help",
		Usage:       []string{"quotaswitch help [command]"},
		Description: "Show top-level help, or help for one command.",
	},
}

var specIndex = buildSpecIndex()

func buildSpecIndex() map[string]int {
	index := make(map[string]int, len(commandSpecs))
	for i := range commandSpecs {
		index[commandSpecs[i].Name] = i
		for _, alias := range commandSpecs[i].Aliases {
			index[alias] = i
		}
	}
	return index
}

func specForName(name string) *CommandSpec {
	index, ok := specIndex[name]
	if !ok {
		return nil
	}
	return &commandSpecs[index]
}

func canonicalCommand(name string) string {
	switch name {
	case "--version", "-v":
		return "version"
	case "-h", "--help":
		return "help"
	}
	if spec := specForName(name); spec != nil {
		return spec.Name
	}
	return name
}
