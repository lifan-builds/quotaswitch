// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const CodexSessionReservePct = 10

var (
	errNoIncludedQuota  = errors.New("no included subscription quota available")
	errQuotaUnavailable = errors.New("could not verify included subscription quota")
)

// Weekly-only plans hide the short window. Keep the last observation of
// each decreasing integer percentage (at most 101 samples). A ten-point
// drop within five hours breaks stickiness without inventing a hard limit.
type weeklySample struct {
	at        time.Time
	remaining int
}

type weeklyHistory struct {
	owner   string
	samples []weeklySample
}

func (h *weeklyHistory) prune(now time.Time) {
	for len(h.samples) > 0 && now.Sub(h.samples[0].at) >= 5*time.Hour {
		h.samples = h.samples[1:]
	}
}

func (h *weeklyHistory) observe(now time.Time, remaining int) {
	h.prune(now)
	if n := len(h.samples); n > 0 {
		switch last := h.samples[n-1].remaining; {
		case remaining > last:
			h.samples = nil // weekly reset
		case remaining == last:
			h.samples = h.samples[:n-1]
		}
	}
	h.samples = append(h.samples, weeklySample{now, remaining})
}

// A sign-in can reuse a local slot. Only the workspace that supplied
// a quota reading can inherit its ranking, reserve or cached refusal.
func (p *Pool) codexHeadroom(account codex.StoredAccount) (seatHeadroomEntry, bool) {
	e, ok := p.seatHeadroomEntry(BackendCodex, account.ID)
	if e.owner == "" || e.owner == account.SeatDigest() {
		return e, ok
	}
	p.mu.Lock()
	key := p.cooldownKey(BackendCodex, account.ID)
	if p.weeklyHistory[account.ID].owner == e.owner {
		delete(p.weeklyHistory, account.ID)
	}
	if p.seatHeadroom[key].owner == e.owner {
		delete(p.seatHeadroom, key)
	}
	p.mu.Unlock()
	return seatHeadroomEntry{}, false
}

func (p *Pool) codexQuotaBlocked(account codex.StoredAccount, canCheckReset bool) bool {
	e, ok := p.seatHeadroomEntry(BackendCodex, account.ID)
	return ok && e.quotaBlocked(canCheckReset) && (e.owner == "" || e.owner == account.SeatDigest())
}

func (e seatHeadroomEntry) quotaBlocked(canCheckReset bool) bool {
	return e.remainingPct == 0 && !(canCheckReset && e.checkWeeklyReset)
}

// The sampler never redeems a banked weekly reset. Leave that check to the
// native request, unless a separate exhausted five-hour window blocks it.
func (p *Pool) observeCodexQuota(id, owner string, q codex.QuotaSnapshot, checkedReset bool) {
	five := q.HasFiveHourWindow()
	e := seatHeadroomEntry{owner: owner, remainingPct: q.MinRemainingPercent(), hasFiveHour: &five}
	if q.FiveHour != nil && q.FiveHour.ResetsAt != nil {
		e.fiveHourResetAt = *q.FiveHour.ResetsAt
	}
	if q.IncludedLimitReached || q.WeeklyResetPending {
		e.remainingPct = 0
	}
	if e.remainingPct == 0 {
		now := p.now()
		checkWindow := func(w *codex.Window, limit time.Duration) {
			if w == nil || w.RemainingPercent > 0 || w.ResetsAt == nil {
				return
			}
			if wait := w.ResetsAt.Sub(now); wait > 0 && wait <= limit && w.ResetsAt.After(e.retryAt) {
				e.retryAt = *w.ResetsAt
			}
		}
		checkWindow(q.FiveHour, 5*time.Hour)
		if !checkedReset && q.WeeklyResetDue() && (q.FiveHour == nil || q.FiveHour.RemainingPercent > 0) {
			e.checkWeeklyReset = true
		} else {
			if checkedReset && !q.WeeklyResetPending {
				checkWindow(q.Weekly, 7*24*time.Hour)
			}
			if e.retryAt.IsZero() {
				e.retryAt = now.Add(seatZeroHeadroomTTL)
			}
		}
	}
	p.updateSeatHeadroom(BackendCodex, id, e)
}

// Exclude SeatDigest's opaque-token fallback. Token rotation alone cannot
// prove a workspace change on accounts without a provider identity.
func benchOwner(acct codex.StoredAccount) string {
	acct.AuthData.AccessToken = ""
	return acct.SeatDigest()
}

// recheckCodexBench probes a benched seat when its login/workspace changed,
// when its observed reset time has passed, or on a bounded recheck interval
// when the reset time was unknown. Admin downgrade/ban_wave gates are never
// bypassed, and stale samples never lift a newer denial.
func (p *Pool) recheckCodexBench(ctx context.Context, client *codex.UsageClient, acct codex.StoredAccount) {
	now := p.now()
	gate, gateStatus := p.CodexOAuthGate()
	if gateStatus == codex.OAuthPoolStatusDisabled && !gate.IsQuotaResetLock() {
		return
	}
	owner := benchOwner(acct)
	p.mu.Lock()
	bench := p.benchInfo[acct.ID]
	changed := bench.At
	if acct.LastLoginAt != nil && acct.LastLoginAt.After(changed) {
		changed = *acct.LastLoginAt
	}
	if acct.LastUsedAt != nil && acct.LastUsedAt.After(changed) {
		changed = *acct.LastUsedAt
	}
	identityChanged := changed.After(bench.At) || (bench.Owner != "" && bench.Owner != owner)
	resetDue := !bench.ExpectedResetAt.IsZero() && !now.Before(bench.ExpectedResetAt)
	if !resetDue {
		if e, ok := p.seatHeadroom[p.cooldownKey(BackendCodex, acct.ID)]; ok && !e.fiveHourResetAt.IsZero() && !now.Before(e.fiveHourResetAt) && e.fiveHourResetAt.After(bench.At) {
			resetDue = true
		}
	}
	unknownDue := !bench.ResetKnown && !bench.At.IsZero() && now.Sub(bench.At) >= unknownResetRecheckInterval
	if !identityChanged && !resetDue && !unknownDue {
		p.mu.Unlock()
		return
	}
	if !now.Before(bench.nextProbe) || (identityChanged && (bench.probeOwner != owner || !bench.probeChange.Equal(changed))) {
		bench.probeChange, bench.probeOwner, bench.nextProbe = changed, owner, now.Add(unknownResetRecheckInterval)
		p.benchInfo[acct.ID] = bench
		p.mu.Unlock()
	} else {
		p.mu.Unlock()
		return
	}
	q, err := client.FetchUsage(ctx, nil, acct, true)
	if err != nil || ctx.Err() != nil || q.UpdatedAt.Before(changed) || !q.UpdatedAt.After(bench.At) ||
		q.IncludedLimitReached || q.WeeklyResetPending || q.MinRemainingPercent() <= CodexSessionReservePct {
		return
	}
	data, err := p.CodexStore.Load()
	if err != nil {
		return
	}
	current := data.MatchSeat(acct)
	if current == nil || codexCredentialHash(*current) != codexCredentialHash(acct) {
		return
	}
	p.mu.Lock()
	if p.benchInfo[acct.ID] != bench {
		p.mu.Unlock()
		return
	}
	p.clearCodexBenchLocked(acct.ID)
	p.mu.Unlock()
	p.observeCodexQuota(acct.ID, acct.SeatDigest(), q, false)
	p.observeCodexSeat(acct, nil, true, "gateway_sampler")
	_ = p.persistCodexPoolState()
}

// Share only overlapping live checks. A previous positive reading never
// authorizes a new native request when the usage service is unavailable.
type nativeQuotaCheck struct {
	owner string
	done  chan struct{}
	quota codex.QuotaSnapshot
	err   error
}

func (s *Server) nativeQuota(ctx context.Context, cand CodexCandidate) (codex.QuotaSnapshot, error) {
	p := s.Pool
	owner := cand.Account.SeatDigest()
	for {
		p.mu.Lock()
		if other := p.quotaChecks[cand.ID]; other != nil && other.owner == owner {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return codex.QuotaSnapshot{}, ctx.Err()
			case <-other.done:
				if errors.Is(other.err, context.Canceled) || errors.Is(other.err, context.DeadlineExceeded) {
					continue // The other client disconnected.
				}
				return other.quota, other.err
			}
		}
		if p.quotaChecks == nil {
			p.quotaChecks = make(map[string]*nativeQuotaCheck)
		}
		check := &nativeQuotaCheck{owner: owner, done: make(chan struct{})}
		p.quotaChecks[cand.ID] = check
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			if p.quotaChecks[cand.ID] == check {
				delete(p.quotaChecks, cand.ID)
			}
			p.mu.Unlock()
			close(check.done)
		}()
		if p.codexQuotaBlocked(cand.Account, true) {
			check.err = errNoIncludedQuota
			return check.quota, check.err
		}
		activeRunning := cand.Active && p.CodexRunning != nil && p.CodexRunning()
		var reset *codex.ConsumeResetResult
		check.quota, reset, check.err = s.CodexUsage.FetchUsageWithAutoReset(ctx, p.CodexStore, cand.Account, activeRunning)
		if reset.Redeemed() {
			s.logf("reset_credit_redeemed seat=%s outcome=%q", registry.SafeAlias(cand.Account.Name, cand.ID), reset.Outcome)
		}
		if ctx.Err() != nil {
			check.err = ctx.Err()
		} else if check.err == nil {
			p.observeCodexQuota(cand.ID, owner, check.quota, true)
		} else {
			p.observeCodexSeat(cand.Account, check.err, false, "gateway_quota")
		}
		return check.quota, check.err
	}
}

func (s *Server) verifyNativeCodexQuota(ctx context.Context, cand CodexCandidate, hasGrant bool) (int, error) {
	if s.CodexUsage == nil {
		return http.StatusServiceUnavailable, errQuotaUnavailable
	}
	q, err := s.nativeQuota(ctx, cand)
	if err != nil && !errors.Is(err, errNoIncludedQuota) {
		if quotaCheckNeedsSignIn(err) {
			return http.StatusServiceUnavailable, &seatSignInError{seat: cand.DisplayName, err: err}
		}
		return http.StatusServiceUnavailable, fmt.Errorf("%w: %w", errQuotaUnavailable, err)
	}
	remaining := q.MinRemainingPercent()
	if q.WeeklyResetPending || q.IncludedLimitReached || remaining == 0 {
		return http.StatusTooManyRequests, errNoIncludedQuota
	}
	if (cand.Active || hasGrant) && remaining <= CodexSessionReservePct {
		return http.StatusTooManyRequests, fmt.Errorf("preserving the workspace’s last %d%% of included quota", CodexSessionReservePct)
	}
	return 0, nil
}

// seatSignInError means a seat's quota could not be read because its
// OAuth sign-in was rejected. Retrying cannot help; only a new login can.
type seatSignInError struct {
	seat string
	err  error
}

func (e *seatSignInError) Error() string {
	return fmt.Sprintf("Codex seat %s needs sign-in (run `quotaswitch login codex`): %v", e.seat, e.err)
}

func (e *seatSignInError) Unwrap() []error { return []error{errQuotaUnavailable, e.err} }

func quotaCheckNeedsSignIn(err error) bool {
	return errors.Is(err, usage.ErrAuth) || errors.Is(err, usage.ErrMissingAuth) || healthClass(err) == "refresh_failed"
}

// codexExhaustedSeats counts OAuth seats whose cached reading shows no
// included quota and returns the earliest time one of them recovers.
func (p *Pool) codexExhaustedSeats() (count int, nextReset time.Time) {
	now := p.now()
	prefix := p.cooldownKey(BackendCodex, "")
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, e := range p.seatHeadroom {
		if !strings.HasPrefix(key, prefix) || !e.quotaBlocked(true) || !e.retryAt.After(now) {
			continue
		}
		count++
		if nextReset.IsZero() || e.retryAt.Before(nextReset) {
			nextReset = e.retryAt
		}
	}
	return count, nextReset
}

// writeCodexQuotaError reports why no OAuth seat could take a native
// request: exhausted seats with their next reset, seats that need a new
// sign-in, and unreadable quota. It returns false for unrelated errors.
func (s *Server) writeCodexQuotaError(w http.ResponseWriter, status int, err error) bool {
	var signIn *seatSignInError
	needsSignIn := errors.As(err, &signIn)
	if !needsSignIn && !errors.Is(err, errQuotaUnavailable) && !errors.Is(err, errNoIncludedQuota) {
		return false
	}
	var parts []string
	code := "quota_unavailable"
	status = http.StatusServiceUnavailable
	exhausted, nextReset := s.Pool.codexExhaustedSeats()
	if errors.Is(err, errNoIncludedQuota) || needsSignIn {
		// A seat that needs a login is not a transient outage: report the
		// pool as exhausted so clients back off until the next reset.
		code, status = "quota_exhausted", http.StatusTooManyRequests
	}
	if exhausted > 0 {
		noun := "seats are"
		if exhausted == 1 {
			noun = "seat is"
		}
		wait := nextReset.Sub(s.Pool.now())
		if wait < time.Second {
			wait = time.Second
		}
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
		}
		parts = append(parts, fmt.Sprintf("%d ChatGPT %s out of included quota; next reset in %s (%s)",
			exhausted, noun, strings.TrimSuffix(wait.Round(time.Minute).String(), "0s"), nextReset.Local().Format("15:04 MST")))
	} else if errors.Is(err, errNoIncludedQuota) {
		parts = append(parts, errNoIncludedQuota.Error())
	}
	if needsSignIn {
		parts = append(parts, fmt.Sprintf("seat %s needs sign-in (run `quotaswitch login codex`)", signIn.seat))
	} else if errors.Is(err, errQuotaUnavailable) {
		parts = append(parts, errQuotaUnavailable.Error())
	}
	writeOpenAIError(w, status, code, "Codex pool unavailable: "+strings.Join(parts, "; "))
	return true
}

func transientQuotaCheck(err error) bool {
	var httpErr *usage.HTTPError
	return healthClass(err) == "network" || (errors.As(err, &httpErr) && httpErr.Status >= 500)
}

func codexExplicitRetryWait(now time.Time, err error) (time.Duration, bool) {
	const maxWait = 7 * 24 * time.Hour
	var failure *codexFailure
	if !errors.As(err, &failure) {
		return 0, false
	}
	if at := time.Unix(int64(failure.resetsAt), 0); at.After(now) && at.Sub(now) <= maxWait {
		return at.Sub(now), true
	}
	if n := failure.resetsIn; n > 0 && n <= maxWait.Seconds() {
		return time.Duration(n * float64(time.Second)), true
	}
	if n, e := strconv.ParseInt(strings.TrimSpace(failure.retryAfter), 10, 64); e == nil && n > 0 && n <= int64(maxWait/time.Second) {
		return time.Duration(n) * time.Second, true
	}
	if date, e := http.ParseTime(strings.TrimSpace(failure.retryAfter)); e == nil && date.After(now) && date.Sub(now) <= maxWait {
		return date.Sub(now), true
	}
	return 0, false
}

func codexRetryAt(now time.Time, err error) time.Time {
	if d, ok := codexExplicitRetryWait(now, err); ok {
		return now.Add(d)
	}
	return now.Add(seatZeroHeadroomTTL)
}
