// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

type HealthEvent struct {
	Sample  *usage.Sample `json:"sample,omitempty"`
	Alias   string        `json:"account_alias"`
	Bucket  string        `json:"bucket"`
	Class   string        `json:"error_class"`
	State   string        `json:"state"`
	At      time.Time     `json:"timestamp"`
	Expires *time.Time    `json:"expires_at,omitempty"`
}

type healthFile struct {
	Active map[string]HealthEvent `json:"active"`
	Unread []HealthEvent          `json:"unread"`
}

func updateHealth(dir string, change func(*healthFile) bool) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "health.json")
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	state := healthFile{Active: map[string]HealthEvent{}}
	raw, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(raw, &state); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !change(&state) {
		return nil
	}
	raw, err = json.Marshal(state)
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(path, raw, 0600)
}

// ConsumeHealthEvents acknowledges transitions only after delivery succeeds.
func ConsumeHealthEvents(dir string, send func([]HealthEvent) error) error {
	var delivery error
	err := updateHealth(dir, func(f *healthFile) bool {
		delivery = send(append([]HealthEvent{}, f.Unread...))
		if delivery != nil || len(f.Unread) == 0 {
			return false
		}
		f.Unread = nil
		return true
	})
	return errors.Join(delivery, err)
}

type healthTracker struct {
	mu             sync.Mutex
	dir            string
	active         map[string]HealthEvent
	codexTokenHash map[string]string
	writeFailed    bool
}

func (p *Pool) EnableHealth(dir string) error {
	p.health.dir = dir
	return updateHealth(dir, func(f *healthFile) bool {
		p.health.active = f.Active
		return false
	})
}

func (h *healthTracker) auth(alias, bucket string) HealthEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.active[alias+"/"+bucket+"/refresh_failed"]
}

func (h *healthTracker) setCodexTokenHash(alias, hash string) {
	if alias == "" || hash == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.codexTokenHash == nil {
		h.codexTokenHash = make(map[string]string)
	}
	h.codexTokenHash[alias] = hash
}

func (h *healthTracker) clearCodexTokenHash(alias string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.codexTokenHash, alias)
}

func (h *healthTracker) codexTokenChanged(alias, curHash string) bool {
	if alias == "" || curHash == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	prev := h.codexTokenHash[alias]
	return prev != "" && prev != curHash
}

func codexCredentialHash(acct codex.StoredAccount) string {
	raw := strings.TrimSpace(acct.AuthData.AccessToken) + "\x00" + strings.TrimSpace(acct.AuthData.RefreshToken)
	if raw == "\x00" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

func (h *healthTracker) transition(e HealthEvent) {
	if h.dir == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := e.Alias + "/" + e.Bucket + "/" + e.Class
	old := h.active[key]
	if e.State == "recovered" && old.State == "" {
		return
	}
	if old.State == e.State && (e.Expires == nil || (old.Expires != nil && old.Expires.Equal(*e.Expires))) {
		return
	}
	if old.State != "" && e.State == "failed" {
		return
	}
	if e.State == "recovered" {
		delete(h.active, key)
	} else {
		h.active[key] = e
	}
	err := updateHealth(h.dir, func(f *healthFile) bool {
		f.Active = h.active
		if e.State != "retrying" {
			f.Unread = append(f.Unread, e)
		}
		return true
	})
	h.writeFailed = err != nil
}

func (p *Pool) observeQuota(alias string, s *usage.Sample) {
	if s == nil || s.SampledGroup == "unknown" || s.ExpectedGroup == "unknown" {
		return
	}
	for _, code := range []string{usage.GroupMismatch, usage.LowWeekly} {
		state := "recovered"
		if slices.Contains(s.Warnings, code) {
			state = "warning"
		} else if code == usage.LowWeekly && s.Weekly.RemainingPercent == nil {
			// A missing sample cannot establish recovery.
			continue
		}
		p.health.transition(HealthEvent{Alias: alias, Bucket: BackendAgy + "/" + s.ExpectedGroup, Class: code, State: state, At: s.SampledAt, Sample: s})
	}
}

func (p *Pool) observeCredits(report *CreditsReport) {
	now := p.now().UTC()
	for _, st := range report.Accounts {
		if st.ExpiresAt == nil || st.Exhausted || st.Expired || (st.rawRemainingUSD <= 0 && st.RemainingUSD <= 0) {
			continue
		}
		days := int(math.Ceil(st.ExpiresAt.Sub(now).Hours() / 24))
		if days == 7 || days == 3 || days == 1 {
			p.health.transition(HealthEvent{Alias: registry.SafeAlias(st.Alias, st.ID), Bucket: "api_credits", Class: "expiring", State: strconv.Itoa(days) + "d", At: now, Expires: st.ExpiresAt})
		}
	}
}

func healthClass(err error) string {
	var transport net.Error
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return ""
	case errors.As(err, &transport), errors.Is(err, usage.ErrNetwork), errors.Is(err, usage.ErrTimeout), errors.Is(err, codex.ErrRefreshUnavailable):
		return "network"
	case errors.Is(err, usage.ErrRefresh), errors.Is(err, codex.ErrRefreshRejected), errors.Is(err, codex.ErrMissingTokens), errors.Is(err, codex.ErrIdentityMismatch):
		return "refresh_failed"
	case strings.Contains(err.Error(), "refresh_failed"):
		return "refresh_failed"
	}
	return ""
}

func (p *Pool) observeSeat(alias, bucket string, err error, retry bool) {
	if err != nil {
		p.alertAuth(bucket, alias, 0, err)
	}
	e := HealthEvent{Alias: alias, Bucket: bucket, At: p.now().UTC(), Class: healthClass(err), State: "failed"}
	if err == nil {
		e.State = "recovered"
		for _, class := range []string{"refresh_failed", "network"} {
			e.Class = class
			p.health.transition(e)
		}
	} else if e.Class != "" {
		if e.Class == "refresh_failed" && (retry || codex.IsPermanentAuthError(err)) {
			e.State = "reauth_needed"
		}
		p.health.transition(e)
	}
}

func (p *Pool) triggerCodexAutoRelogin(acct codex.StoredAccount, err error, source string) {
	if p == nil || p.AutoRelogin == nil || p.CodexOAuthDisabled() || acct.AuthMode != codex.AuthModeChatGPT || acct.ID == "" {
		return
	}
	reason := strings.TrimSpace(acct.AuthStatusReason)
	if err != nil {
		if _, errReason, _ := codex.AuthStatusForErrorAt(err, p.now()); errReason != "" {
			reason = errReason
		} else {
			reason = strings.TrimSpace(err.Error())
		}
	}
	if reason == "" {
		reason = "reauth_needed"
	}
	p.AutoRelogin.Trigger(codex.AutoReloginRequest{
		AccountID: acct.ID,
		Seat:      registry.SafeAlias(acct.Name, acct.ID),
		Email:     acct.EmailString(),
		Reason:    reason,
		Source:    source,
	})
}

func (p *Pool) observeCodexSeat(acct codex.StoredAccount, err error, retry bool, source string) {
	if errors.Is(err, codex.ErrAuthEvidence) {
		return
	}
	alias := registry.SafeAlias(acct.Name, acct.ID)
	p.observeSeat(alias, BackendCodex, err, retry)
	if err == nil {
		p.health.clearCodexTokenHash(alias)
		if acct.AuthMode == codex.AuthModeChatGPT {
			p.recordCodexCanarySuccess(acct.ID)
		}
		return
	}
	if acct.AuthMode != codex.AuthModeChatGPT {
		return
	}
	staleCredential := healthClass(err) == "refresh_failed" || codex.IsPermanentAuthError(err)
	if staleCredential || (retry && errors.Is(err, usage.ErrAuth)) {
		// Background checks (sampler re-probes of isolated/invalid seats,
		// expiry-driven token refresh, quota checks) find per-seat staleness,
		// e.g. refresh_token_invalidated after an idle cooldown: isolate and
		// relogin that seat. Only live-request 401s and refreshes forced by
		// them count toward the ban-wave breaker.
		if !proactiveCodexRefreshSource(source) {
			p.recordCodexOAuthCircuitEvent(codex.OAuthCircuitEvent401, acct.ID, http.StatusUnauthorized, err.Error())
		}
		p.health.setCodexTokenHash(alias, codexCredentialHash(acct))
		if retry || codex.IsPermanentAuthError(err) || acct.IsAuthInvalid() {
			p.triggerCodexAutoRelogin(acct, err, source)
		}
	}
}

func proactiveCodexRefreshSource(source string) bool {
	switch source {
	case "gateway_sampler", "gateway_token", "gateway_quota":
		return true
	}
	return false
}

// Retry only from the minute sampler. Never let queued requests bypass
// quarantine, including when every other seat is cooling down.
func (p *Pool) sampleCodex(ctx context.Context, c *codex.UsageClient, acct codex.StoredAccount, activeRunning bool) {
	alias := registry.SafeAlias(acct.Name, acct.ID)
	failure := p.health.auth(alias, BackendCodex)
	isolated := failure.State != ""
	curTokenHash := codexCredentialHash(acct)
	tokenChanged := isolated && p.health.codexTokenChanged(alias, curTokenHash)
	if isolated && !tokenChanged && !acct.IsAuthInvalid() && acct.LastRefresh != nil && acct.LastRefresh.After(failure.At) {
		tokenChanged = true
	}
	if isolated && !tokenChanged && curTokenHash != "" {
		p.health.setCodexTokenHash(alias, curTokenHash)
	}
	if acct.IsAuthInvalid() {
		p.triggerCodexAutoRelogin(acct, nil, "gateway_sampler")
	}
	if (failure.State == "reauth_needed" || (!isolated && acct.IsAuthInvalid())) && acct.ShouldSkipInvalidPoll(p.now()) {
		return
	}
	if e, ok := p.codexHeadroom(acct); !isolated && ok && !e.retryAt.IsZero() {
		return
	}
	if isolated && !tokenChanged && p.now().Sub(failure.At) < time.Minute {
		return
	}
	if failure.State == "failed" && !activeRunning {
		// Persist the attempt before exchanging the grant. A timeout or a
		// restart must not replay an ambiguous single-use refresh.
		failure.State = "retrying"
		p.health.transition(failure)
		var verifiedSnap codex.QuotaSnapshot
		verifiedOK := false
		refreshed, err := p.CodexStore.RefreshAccount(ctx, codex.RefreshAccountOptions{
			AccountID: acct.ID, ExpectedSeat: &acct, OAuth: c.OAuth, Now: p.now(), Force: true, RetryRejected: true,
			PreviousAccess: acct.AuthData.AccessToken, PreviousRefresh: acct.AuthData.RefreshToken, ActiveCodexInUse: p.CodexRunning,
			Verify: func(vctx context.Context, candidate codex.StoredAccount) error {
				snap, vErr := c.VerifyUsage(vctx, p.CodexStore, candidate)
				if vErr != nil {
					if errors.Is(vErr, usage.ErrAuth) {
						return &codex.RefreshError{
							Code:        "post_refresh_unauthorized",
							Description: "provider returned 401 after refresh",
							Status:      http.StatusUnauthorized,
							Cause:       codex.ErrRefreshRejected,
						}
					}
					return vErr
				}
				verifiedSnap = snap
				verifiedOK = true
				return nil
			},
		})
		if err != nil {
			p.observeCodexSeat(acct, err, true, "gateway_sampler")
			return
		}
		acct = refreshed
		if verifiedOK {
			authStatus, authReason := codex.AuthStatusForUsage(verifiedSnap)
			_ = p.CodexStore.UpdateAuthStatus(acct.ID, authStatus, authReason, p.now(), nil)
			p.observeCodexSeat(acct, nil, true, "gateway_sampler")
			p.observeCodexQuota(acct.ID, acct.SeatDigest(), verifiedSnap, false)
			return
		}
		failure.State = "refreshed"
	}
	// After escalation only verify the current access token. Re-authorization
	// can recover the seat without repeatedly exchanging a single-use grant.
	snap, err := c.FetchUsage(ctx, p.CodexStore, acct, activeRunning || isolated || acct.IsAuthInvalid())
	if failure.State == "refreshed" && errors.Is(err, usage.ErrAuth) {
		_ = p.CodexStore.UpdateAuthStatus(acct.ID, codex.AuthStatusInvalid, "relogin required: provider returned 401 after refresh", p.now(), nil)
		err = usage.ErrRefresh
	}
	p.observeCodexSeat(acct, err, isolated, "gateway_sampler")
	if err == nil {
		p.observeCodexQuota(acct.ID, acct.SeatDigest(), snap, false)
	}
}
