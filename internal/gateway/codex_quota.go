// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const CodexSessionReservePct = 1

var (
	errNoIncludedQuota  = errors.New("no included subscription quota available")
	errQuotaUnavailable = errors.New("could not verify included subscription quota")
)

// A sign-in can reuse a local slot. Only the workspace that supplied
// a quota reading can inherit its ranking, reserve or cached refusal.
func (p *Pool) codexHeadroom(account codex.StoredAccount) (seatHeadroomEntry, bool) {
	e, ok := p.seatHeadroomEntry(BackendCodex, account.ID)
	if !ok || e.owner == "" || e.owner == account.SeatDigest() {
		return e, ok
	}
	p.mu.Lock()
	key := p.cooldownKey(BackendCodex, account.ID)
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
		if check.quota.ResetHistoryError != nil {
			s.logf("reset_history_update_failed seat=%s", registry.SafeAlias(cand.Account.Name, cand.ID))
		}
		if reset.Redeemed() {
			s.logf("reset_credit_redeemed seat=%s outcome=%q", registry.SafeAlias(cand.Account.Name, cand.ID), reset.Outcome)
		}
		if ctx.Err() != nil {
			check.err = ctx.Err()
		} else if check.err == nil {
			p.observeCodexQuota(cand.ID, owner, check.quota, true)
		} else {
			p.observeSeat(registry.SafeAlias(cand.Account.Name, cand.ID), BackendCodex, check.err, false)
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
		return http.StatusServiceUnavailable, fmt.Errorf("%w: %w", errQuotaUnavailable, err)
	}
	remaining := q.MinRemainingPercent()
	if q.WeeklyResetPending || q.IncludedLimitReached || remaining == 0 {
		return http.StatusTooManyRequests, errNoIncludedQuota
	}
	if (cand.Active || hasGrant) && remaining <= CodexSessionReservePct {
		return http.StatusTooManyRequests, errors.New("preserving the workspace’s last 1% of included quota")
	}
	return 0, nil
}

func transientQuotaCheck(err error) bool {
	var httpErr *usage.HTTPError
	return healthClass(err) == "network" || (errors.As(err, &httpErr) && httpErr.Status >= 500)
}

func codexRetryAt(now time.Time, err error) time.Time {
	const maxWait = 7 * 24 * time.Hour
	var failure *codexFailure
	if errors.As(err, &failure) {
		if n, e := strconv.ParseInt(failure.retryAfter, 10, 64); e == nil && n > 0 && n <= int64(maxWait/time.Second) {
			return now.Add(time.Duration(n) * time.Second)
		}
		if date, e := http.ParseTime(failure.retryAfter); e == nil && date.After(now) && date.Sub(now) <= maxWait {
			return date
		}
		if at := time.Unix(int64(failure.resetsAt), 0); at.After(now) && at.Sub(now) <= maxWait {
			return at
		}
		if n := failure.resetsIn; n > 0 && n <= maxWait.Seconds() {
			return now.Add(time.Duration(n * float64(time.Second)))
		}
	}
	return now.Add(seatZeroHeadroomTTL)
}
