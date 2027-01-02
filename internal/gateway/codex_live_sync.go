// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"os"
	"sort"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

const envCodexLiveSync = "QUOTASWITCH_CODEX_LIVE_SYNC"

func (p *Pool) logf(format string, args ...any) {
	if p != nil && p.Logf != nil {
		p.Logf(format, args...)
	}
}

func (p *Pool) codexLiveAuthAutoSyncEnabled() bool {
	if p == nil || p.CodexStore == nil || p.DisableCodexLiveAuthAutoSync {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envCodexLiveSync))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// SyncCodexLiveAuthFromDisk runs Direction B (~/.codex/auth.json -> pool):
// detects external user switches and brand-new OAuth logins while suppressing
// QuotaSwitch's own writes.
func (p *Pool) SyncCodexLiveAuthFromDisk(now time.Time) codex.LiveSyncResult {
	if !p.codexLiveAuthAutoSyncEnabled() {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop}
	}
	res, err := p.CodexStore.SyncLiveAuthToPool(now)
	if err != nil {
		p.logf("codex_live_sync action=error dir=disk_to_pool err=%q", err.Error())
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop}
	}
	switch res.Action {
	case codex.LiveSyncIngestedNew:
		p.logf("codex_live_sync action=ingested_new seat=%s from=%s reason=%s",
			registry.SafeAlias(res.AccountName, res.AccountID),
			safeFromAlias(res.FromName, res.FromID),
			res.Reason)
	case codex.LiveSyncActivatedKnown:
		p.logf("codex_live_sync action=activated_known seat=%s from=%s reason=%s",
			registry.SafeAlias(res.AccountName, res.AccountID),
			safeFromAlias(res.FromName, res.FromID),
			res.Reason)
	case codex.LiveSyncUpdatedToken:
		p.logf("codex_live_sync action=updated_token seat=%s reason=%s",
			registry.SafeAlias(res.AccountName, res.AccountID),
			res.Reason)
	}
	return res
}

// MaybeAutoRotateCodexLiveAuth runs Direction A (pool -> ~/.codex/auth.json):
// if the OAuth seat currently active in ~/.codex/auth.json is genuinely
// exhausted or auth-invalid and a strictly healthier eligible OAuth seat
// exists in the pool, atomically rewrites ~/.codex/auth.json (0600) and
// updates the active marker without restarting any processes.
func (p *Pool) MaybeAutoRotateCodexLiveAuth(now time.Time) (codex.LiveSyncResult, error) {
	if !p.codexLiveAuthAutoSyncEnabled() {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop, Reason: "disabled"}, nil
	}
	gate, gateStatus := p.CodexOAuthGate()
	if gateStatus == codex.OAuthPoolStatusDisabled {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop, Reason: "oauth_disabled"}, nil
	}
	data, err := p.CodexStore.Load()
	if err != nil {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop}, err
	}
	if len(data.Accounts) < 2 {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop, Reason: "single_seat"}, nil
	}

	current, liveHash, ok := p.CodexStore.InspectLiveOAuthAccount(data)
	if !ok || current == nil {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop, Reason: "live_auth_unmatched"}, nil
	}

	exhausted, reason := p.isCodexLiveSeatExhaustedOrInvalid(*current)
	if !exhausted {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop, Reason: "current_seat_healthy"}, nil
	}

	type liveRotateCandidate struct {
		account       codex.StoredAccount
		knownHealthy  bool
		aboveReserve  bool
		remainingPct  int
		noFiveHourCap bool
	}

	candidates := make([]liveRotateCandidate, 0, len(data.Accounts))
	for _, acct := range data.Accounts {
		if acct.ID == current.ID || acct.AuthMode != codex.AuthModeChatGPT {
			continue
		}
		if strings.TrimSpace(acct.AuthData.AccessToken) == "" || strings.TrimSpace(acct.AuthData.RefreshToken) == "" {
			continue
		}
		if codex.TokenExpiresWithin(acct.AuthData.AccessToken, now, 0) {
			continue
		}
		if !gate.AllowsSeat(acct, now) {
			continue
		}
		alias := registry.SafeAlias(acct.Name, acct.ID)
		if acct.IsAuthInvalid() || p.health.auth(alias, BackendCodex).State != "" {
			continue
		}
		if p.isCodexBenched(acct.ID, now) || p.isCoolingDown(BackendCodex, acct.ID, now) {
			continue
		}
		e, known := p.codexHeadroom(acct)
		if known {
			if e.quotaBlocked(true) || e.remainingPct <= 0 {
				continue
			}
		} else if acct.AuthStatusMatchesCurrentToken() && acct.AuthStatus == codex.AuthStatusQuotaExhausted {
			continue
		}
		candidates = append(candidates, liveRotateCandidate{
			account:       acct,
			knownHealthy:  known && e.remainingPct > 0,
			aboveReserve:  known && e.remainingPct > CodexSessionReservePct,
			remainingPct:  e.remainingPct,
			noFiveHourCap: known && e.hasFiveHour != nil && !*e.hasFiveHour,
		})
	}
	if len(candidates) == 0 {
		return codex.LiveSyncResult{Action: codex.LiveSyncNoop, Reason: "no_healthy_alternative"}, nil
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.knownHealthy != b.knownHealthy {
			return a.knownHealthy
		}
		if a.aboveReserve != b.aboveReserve {
			return a.aboveReserve
		}
		if a.remainingPct != b.remainingPct {
			return a.remainingPct > b.remainingPct
		}
		if a.noFiveHourCap != b.noFiveHourCap {
			return a.noFiveHourCap
		}
		return false
	})

	res, err := p.CodexStore.RotateLiveAuthToAccount(liveHash, candidates[0].account, now)
	if err != nil {
		p.logf("codex_live_sync action=error dir=pool_to_disk err=%q", err.Error())
		return res, err
	}
	if res.Action == codex.LiveSyncAutoRotated {
		res.Reason = reason
		p.logf("codex_live_sync action=auto_rotated from=%s to=%s reason=%s",
			safeFromAlias(res.FromName, res.FromID),
			registry.SafeAlias(res.AccountName, res.AccountID),
			reason)
	}
	return res, nil
}

func (p *Pool) isCodexLiveSeatExhaustedOrInvalid(acct codex.StoredAccount) (bool, string) {
	if acct.IsAuthInvalid() {
		return true, "auth_invalid"
	}
	alias := registry.SafeAlias(acct.Name, acct.ID)
	if p.health.auth(alias, BackendCodex).State == "reauth_needed" {
		return true, "reauth_needed"
	}
	if e, known := p.codexHeadroom(acct); known {
		if e.remainingPct == 0 {
			return true, "quota_exhausted"
		}
		return false, ""
	}
	if acct.AuthStatusMatchesCurrentToken() && acct.AuthStatus == codex.AuthStatusQuotaExhausted {
		return true, "quota_exhausted"
	}
	return false, ""
}

func safeFromAlias(name, id string) string {
	if strings.TrimSpace(name) == "" && strings.TrimSpace(id) == "" {
		return "-"
	}
	return registry.SafeAlias(name, id)
}
