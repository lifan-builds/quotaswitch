// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func (a *App) cmdCodexGate(args []string) int {
	if len(args) == 0 {
		return a.cmdCodexGateStatus(nil)
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "-h", "--help":
		return a.printCommandHelp("codex")
	case "status":
		a.Command = "codex.gate.status"
		return a.cmdCodexGateStatus(rest)
	case "disable":
		a.Command = "codex.gate.disable"
		return a.cmdCodexGateDisable(rest)
	case "canary":
		a.Command = "codex.gate.canary"
		return a.cmdCodexGateCanary(rest)
	case "confirm":
		a.Command = "codex.gate.confirm"
		return a.cmdCodexGateConfirm(rest)
	case "clear":
		a.Command = "codex.gate.clear"
		return a.cmdCodexGateClear(rest)
	default:
		return a.usageFor("codex", "unknown gate subcommand %q (expected status, disable, canary, confirm, or clear)", sub)
	}
}

func (a *App) emitCodexGate(store *codex.Store, gate *codex.OAuthPoolGate, now time.Time) int {
	effective := gate.EffectiveStatus(now)
	payload := map[string]any{
		"gate_path":        store.OAuthGatePath(),
		"effective_status": effective,
		"disabled":         effective == codex.OAuthPoolStatusDisabled,
		"gate":             gate,
	}
	if a.JSON {
		return a.okJSON(payload)
	}
	fmt.Fprintf(a.Out, "Codex OAuth gate: %s\n", effective)
	if gate != nil {
		if gate.CooldownUntil != nil {
			fmt.Fprintf(a.Out, "  cooldown_until: %s\n", gate.CooldownUntil.Format(time.RFC3339))
		}
		if gate.CooldownKind != "" {
			fmt.Fprintf(a.Out, "  cooldown_kind:  %s (auto_recover=%t)\n", gate.CooldownKind, gate.AutoRecover)
		}
		if gate.CanarySeatID != "" {
			fmt.Fprintf(a.Out, "  canary_seat:    %s (%s)\n", gate.CanarySeatName, gate.CanarySeatID)
		}
		if gate.ConfirmAfter != nil {
			fmt.Fprintf(a.Out, "  confirm_after:  %s\n", gate.ConfirmAfter.Format(time.RFC3339))
		}
		if tel := gate.CanaryTelemetry; tel != nil {
			lastOK := "none"
			if tel.LastSuccessAt != nil {
				lastOK = tel.LastSuccessAt.Format(time.RFC3339)
			}
			fmt.Fprintf(a.Out, "  canary_health:  successes=%d 429=%d 401=%d other=%d last_success=%s\n",
				tel.SuccessCount, tel.Error429Count, tel.Error401Count, tel.OtherErrorCount, lastOK)
		}
		if gate.TripCount > 0 {
			fmt.Fprintf(a.Out, "  circuit_trips:  %d\n", gate.TripCount)
		}
		if gate.Reason != "" {
			fmt.Fprintf(a.Out, "  reason:         %s\n", gate.Reason)
		}
	}
	fmt.Fprintf(a.Out, "  path:           %s\n", store.OAuthGatePath())
	return 0
}

func (a *App) cmdCodexGateStatus(args []string) int {
	fs := a.newFlagSet("codex")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	gate, err := store.LoadOAuthPoolGate()
	if err != nil {
		return a.failCode("codex_gate_error", "", "could not read Codex OAuth gate (failing closed as disabled): %v", err)
	}
	return a.emitCodexGate(store, gate, a.now())
}

func (a *App) cmdCodexGateDisable(args []string) int {
	fs := a.newFlagSet("codex")
	untilRaw := fs.String("until", "", "RFC3339 cooldown deadline (default: now + 72h)")
	reason := fs.String("reason", "Item 633 72h zero-traffic cooldown", "reason for disabling Codex OAuth pool")
	itemRef := fs.String("item", "633", "tracking item reference")
	kind := fs.String("kind", "", "cooldown kind (downgrade, ban_wave, quota_reset)")
	autoRecover := fs.Bool("auto-recover", false, "automatically restore full pool once cooldown_until elapses")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	now := a.now()
	cooldownUntil := now.Add(codex.DefaultCooldownDuration)
	if trimmed := strings.TrimSpace(*untilRaw); trimmed != "" {
		parsed, err := time.Parse(time.RFC3339, trimmed)
		if err != nil {
			return a.usageFor("codex", "invalid --until timestamp %q (expected RFC3339): %v", trimmed, err)
		}
		cooldownUntil = parsed
	}
	gate := &codex.OAuthPoolGate{}
	if *autoRecover || strings.TrimSpace(*kind) != "" {
		k := strings.TrimSpace(*kind)
		if k == "" && *autoRecover {
			k = codex.OAuthCooldownKindQuotaReset
		}
		gate.DisableWithPolicy(now, cooldownUntil, *reason, *itemRef, k, *autoRecover)
	} else {
		gate.Disable(now, cooldownUntil, *reason, *itemRef)
	}
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		return a.failCode("codex_gate_error", "", "could not save Codex OAuth gate: %v", err)
	}
	return a.emitCodexGate(store, gate, now)
}

func (a *App) cmdCodexGateCanary(args []string) int {
	fs := a.newFlagSet("codex")
	confirmDelay := fs.Duration("confirm-delay", codex.DefaultCanaryConfirmDelay, "confirmation wait before full promotion (15m-30m)")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() != 1 {
		return a.usageFor("codex", "codex gate canary requires exactly 1 seat query")
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	data, err := store.Load()
	if err != nil {
		return a.failCode("codex_store_error", "", "could not load Codex accounts: %v", err)
	}
	acct, err := codex.Resolve(data, fs.Arg(0))
	if err != nil {
		return a.failCode("account_not_found", "", "could not resolve canary seat %q: %v", fs.Arg(0), err)
	}
	if acct.AuthMode != codex.AuthModeChatGPT {
		return a.usageFor("codex", "canary seat %q is not a ChatGPT OAuth seat", acct.DisplayName())
	}
	gate, err := store.LoadOAuthPoolGate()
	if err != nil && !errors.Is(err, codex.ErrOAuthGateMissing) {
		return a.failCode("codex_gate_error", "", "could not read Codex OAuth gate: %v", err)
	}
	if gate == nil {
		gate = &codex.OAuthPoolGate{Version: 1}
	}
	now := a.now()
	if err := gate.StartCanary(now, acct.ID, acct.DisplayName(), *confirmDelay); err != nil {
		return a.failCode("codex_gate_blocked", "", "%v", err)
	}
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		return a.failCode("codex_gate_error", "", "could not save Codex OAuth gate: %v", err)
	}
	return a.emitCodexGate(store, gate, now)
}

func (a *App) cmdCodexGateConfirm(args []string) int {
	fs := a.newFlagSet("codex")
	healthy := fs.Bool("healthy", false, "confirm the second health check passed for the canary seat")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	gate, err := store.LoadOAuthPoolGate()
	if err != nil {
		return a.failCode("codex_gate_error", "", "could not read Codex OAuth gate: %v", err)
	}
	if gate == nil {
		return a.failCode("codex_gate_blocked", "", "no Codex OAuth gate state exists; run canary first")
	}
	now := a.now()
	if err := gate.ConfirmFull(now, *healthy); err != nil {
		return a.failCode("codex_gate_blocked", "", "%v", err)
	}
	if err := store.SaveOAuthPoolGate(gate); err != nil {
		return a.failCode("codex_gate_error", "", "could not save Codex OAuth gate: %v", err)
	}
	return a.emitCodexGate(store, gate, now)
}

func (a *App) cmdCodexGateClear(args []string) int {
	fs := a.newFlagSet("codex")
	reason := fs.String("reason", "cleared temporary quota_reset pause", "reason for clearing the quota_reset pause")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	store, code := a.requireCodexStore()
	if code != 0 {
		return code
	}
	now := a.now()
	gate, cleared, err := store.ClearQuotaResetGate(now, *reason)
	if err != nil {
		return a.failCode("codex_gate_error", "", "could not clear Codex OAuth gate: %v", err)
	}
	if !cleared {
		if gate == nil || gate.EffectiveStatus(now) == codex.OAuthPoolStatusFull {
			return a.emitCodexGate(store, gate, now)
		}
		return a.failCode("codex_gate_blocked", "", "codex gate clear only clears temporary quota_reset pauses; active %q locks require canary + confirm after cooldown", gate.CooldownKind)
	}
	return a.emitCodexGate(store, gate, now)
}
