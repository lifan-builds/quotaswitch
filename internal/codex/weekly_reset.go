// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

var (
	errStaleReset    = errors.New("waiting for updated quota after the previous reset")
	ErrResetPending  = errors.New("previous Codex reset outcome is unresolved")
	ErrResetUnbound  = fmt.Errorf("%w: cannot verify the original workspace", ErrResetPending)
	ErrResetHeld     = errors.New("manual and automatic resets are paused for this account")
	ErrResetMismatch = errors.New("the pending reset or workspace changed. Check reset-pending again")
)

// An ambiguous attempt may have taken effect against a different limit
// from the one selected when the operation was first created.
type resetAttempt struct {
	Short bool       `json:"five_hour"`
	End   *time.Time `json:"window_end,omitempty"`
}

// A healthy reading can advance both limits at once. Keep their ends
// independently of which reset completed, including across later resets.
type resetHistory struct {
	// Released completed records had a slot and a weekly end, but no workspace.
	LegacyWeeklyEnd   *time.Time `json:"legacy_weekly_end,omitempty"`
	WeeklyObservedEnd *time.Time `json:"weekly_observed_end,omitempty"`
	ShortObservedEnd  *time.Time `json:"short_observed_end,omitempty"`
}

func (h *resetHistory) record(end *time.Time, short bool) {
	last := &h.WeeklyObservedEnd
	if short {
		last = &h.ShortObservedEnd
	}
	if end != nil && (*last == nil || end.After(**last)) {
		*last = end
	}
}

// An observed end orders quota samples independently of the operation's
// outcome. Even an unknown period can retain a verified healthy end.
func (r *weeklyRedemption) observe(q QuotaSnapshot, now time.Time) bool {
	before := r.resetHistory
	if w := q.Weekly; r.current(w, false, now) && w.UsedPercent < 99 {
		r.record(w.ResetsAt, false)
	}
	if w := q.FiveHour; r.current(w, true, now) && w.UsedPercent < 99 {
		r.record(w.ResetsAt, true)
	}
	return before != r.resetHistory
}

// WHAM derives reset_at from a rounded remaining duration, so one window's
// end drifts by a second between reads. A genuinely older window ends a
// whole period earlier.
const resetEndJitter = time.Minute

func (w *Window) endsBefore(end *time.Time) bool {
	return w != nil && w.ResetsAt != nil && end != nil && w.ResetsAt.Before(end.Add(-resetEndJitter))
}

// Only an actual end of the same confirmed limit orders samples. A
// fallback hold or an unresolved attempt does not date a usage window.
func (r weeklyRedemption) older(w *Window, short bool) bool {
	if r.Redeemed && !r.PeriodUnknown && r.Short == short && w.endsBefore(r.WindowEnd) {
		return true
	}
	if short {
		return w.endsBefore(r.ShortObservedEnd)
	}
	return w.endsBefore(r.WeeklyObservedEnd) || w.endsBefore(r.LegacyWeeklyEnd)
}

func (r weeklyRedemption) current(w *Window, short bool, now time.Time) bool {
	return w != nil && (w.ResetsAt == nil || w.ResetsAt.After(now) && !r.older(w, short))
}

// WHAM can report the old weekly usage after consuming a credit. Keep the same
// redemption across processes until the weekly balance recovers or the window expires.
type weeklyRedemption struct {
	resetHistory
	path          string
	revision      [sha256.Size]byte
	Previous      string        `json:"previous_request,omitempty"`
	Short         bool          `json:"five_hour,omitempty"`
	ConfirmedAt   *time.Time    `json:"confirmed_at,omitempty"`
	PeriodUnknown bool          `json:"period_unknown,omitempty"`
	Seat          string        `json:"seat,omitempty"`
	RequestID     string        `json:"request_id"`
	CreditID      string        `json:"credit_id,omitempty"`
	Attempt       *resetAttempt `json:"attempt,omitempty"`
	WindowEnd     *time.Time    `json:"window_end,omitempty"`
	Redeemed      bool          `json:"redeemed,omitempty"`
	RetiredUntil  *time.Time    `json:"retired_until,omitempty"`
}

func (s *Store) weeklyResetPath(id string) string {
	return filepath.Join(s.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(id))))
}

func readRedemption(path string) (weeklyRedemption, error) {
	pending := weeklyRedemption{path: path}
	raw, err := os.ReadFile(path)
	if err == nil {
		pending.revision = sha256.Sum256(raw)
		err = json.Unmarshal(raw, &pending)
		if err == nil && pending.RequestID == "" && !pending.Redeemed && pending.WindowEnd != nil {
			// A completed record predates previous_request on released builds.
			switch {
			case pending.Short:
				pending.ShortObservedEnd = pending.WindowEnd
			case pending.Seat == "":
				pending.LegacyWeeklyEnd = pending.WindowEnd
			default:
				pending.WeeklyObservedEnd = pending.WindowEnd
			}
			pending.WindowEnd = nil
		}
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return pending, err
}

type ResetStatus struct {
	Account          string     `json:"account"`
	State            string     `json:"state"`
	Outcome          string     `json:"outcome,omitempty"`
	Confirmation     string     `json:"confirmation,omitempty"`
	Action           string     `json:"action,omitempty"`
	CreditSelection  string     `json:"credit_selection,omitempty"`
	MaySpend         bool       `json:"may_spend,omitempty"`
	WorkspaceUnknown bool       `json:"workspace_unknown,omitempty"`
	PeriodElapsed    bool       `json:"period_elapsed,omitempty"`
	PeriodUnknown    bool       `json:"period_unknown,omitempty"`
	ProposedUntil    *time.Time `json:"proposed_hold_until,omitempty"`
	HoldUntil        *time.Time `json:"hold_until,omitempty"`
	Scope            string     `json:"scope,omitempty"`
}

// PendingReset only inspects local state. Confirmation retires one unbound
// request without guessing the original workspace, window, or outcome.
func (s *Store) PendingReset(sample StoredAccount, confirmation string, clock func() time.Time) (ResetStatus, error) {
	path := s.weeklyResetPath(sample.ID)
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return ResetStatus{}, err
	}
	defer unlock()
	release, err := s.lockAccounts()
	if err != nil {
		return ResetStatus{}, err
	}
	defer release()
	data, err := s.Load()
	if err != nil {
		return ResetStatus{}, err
	}
	account := data.MatchSeat(sample)
	if account == nil {
		return ResetStatus{}, ErrResetMismatch
	}
	pending, err := s.resetRecord(*account)
	if err != nil {
		return ResetStatus{}, err
	}
	status := ResetStatus{Account: account.DisplayName(), State: "none"}
	status.WorkspaceUnknown = pending.RequestID != "" && pending.Seat == ""
	code, err := pending.confirmation(*account)
	if err != nil {
		return ResetStatus{}, err
	}
	now := clock().UTC()
	switch {
	case pending.RequestID == "":
	case pending.RetiredUntil != nil || pending.Seat == "" && !pending.Redeemed || pending.Redeemed && pending.deadline() == nil:
		status.Outcome, status.Scope = "unknown", "manual_and_automatic"
		if pending.Redeemed {
			status.Outcome = "confirmed"
		}
		if confirmation != "" && confirmation != code {
			return ResetStatus{}, ErrResetMismatch
		}
		if pending.RetiredUntil == nil {
			end := now.Add(7 * 24 * time.Hour)
			if pending.WindowEnd != nil && pending.WindowEnd.After(end) {
				end = pending.WindowEnd.UTC()
			}
			if confirmation == "" {
				status.Action = "retire"
				status.State, status.Confirmation, status.ProposedUntil = "unbound", code, &end
				if pending.Redeemed {
					status.State = "confirmed_undated"
				}
				return status, nil
			}
			pending.RetiredUntil = &end
			if err := pending.save(pending.path); err != nil {
				return ResetStatus{}, err
			}
		}
		status.State, status.HoldUntil = "retired", pending.RetiredUntil
		if !now.Before(*status.HoldUntil) {
			status.State = "hold_elapsed"
		}
		return status, nil
	case pending.Redeemed:
		status.State, status.Outcome, status.HoldUntil = "redeemed", "confirmed", pending.deadline()
		status.PeriodElapsed = !now.Before(*status.HoldUntil)
		status.PeriodUnknown = pending.PeriodUnknown
	case pending.Seat != account.SeatDigest():
		status.State, status.Outcome = "workspace_changed", "unknown"
	default:
		status.State, status.Outcome, status.Confirmation = "retry_pending", "unknown", code
		status.Action = "retry"
		status.CreditSelection, status.MaySpend = pending.creditSelection(), true
	}
	if confirmation != "" {
		return ResetStatus{}, ErrResetMismatch
	}
	return status, nil
}

func (r weeklyRedemption) save(path string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(path, raw, 0o600)
}

func (r weeklyRedemption) confirmation(a StoredAccount) (string, error) {
	r.RetiredUntil = nil
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(raw, []byte("\x00"+a.ID+"\x00"+a.SeatDigest())...))
	return fmt.Sprintf("%x", sum[:16]), nil
}

// The original slot file remains authoritative for legacy and unresolved
// operations. A confirmed receipt belongs to its workspace even when another
// workspace later occupies the slot. All records still share the slot lock.
func (s *Store) resetRecord(a StoredAccount) (weeklyRedemption, error) {
	path := s.weeklyResetPath(a.ID)
	r, err := readRedemption(path)
	if err != nil || r.Seat == "" {
		return r, err
	}
	seat := a.SeatDigest()
	if r.Seat == seat {
		return r, nil
	}
	other, err := readRedemption(path + "." + seat)
	if err != nil || other.revision != ([sha256.Size]byte{}) || r.Redeemed || r.RequestID == "" {
		other.LegacyWeeklyEnd = r.LegacyWeeklyEnd
		return other, err
	}
	return r, nil
}

func (r weeklyRedemption) period(q QuotaSnapshot) *Window {
	if r.PeriodUnknown {
		return nil
	}
	if r.Short {
		return q.FiveHour
	}
	return q.Weekly
}

func (r weeklyRedemption) creditSelection() string {
	if r.CreditID == "" {
		return "provider"
	}
	return "recorded"
}

// The applicable limit depends on the reading, regardless of the caller.
// Only a due weekly limit can authorize an automatic request.
func (q QuotaSnapshot) resetLimit() *Window {
	if !q.WeeklyResetDue() && q.FiveHour != nil {
		return q.FiveHour
	}
	return q.Weekly
}

func (r weeklyRedemption) freshLimit(q QuotaSnapshot, now time.Time) *Window {
	w := q.resetLimit()
	if !r.current(w, w == q.FiveHour, now) {
		return nil
	}
	return w
}

func (r weeklyRedemption) waitingForReset(q QuotaSnapshot, now time.Time) bool {
	return r.Redeemed && q.WeeklyResetDue() ||
		!r.current(q.FiveHour, true, now) && !r.current(q.Weekly, false, now)
}

func (r weeklyRedemption) deadline() *time.Time {
	if !r.PeriodUnknown && r.WindowEnd != nil {
		return r.WindowEnd
	}
	if !r.Redeemed || r.ConfirmedAt == nil {
		return nil
	}
	// An unverified period has a seven-day fallback, not a known end.
	duration := 7 * 24 * time.Hour
	if !r.PeriodUnknown && r.Short {
		duration = 5 * time.Hour
	}
	end := r.ConfirmedAt.Add(duration)
	return &end
}

// Keep the completed operation as a revision even with no reset_at. A
// concurrent caller can then detect a full send/recovery between its reads.
func (r weeklyRedemption) completed() weeklyRedemption {
	// A healthy undated reading can recover a limit, but cannot erase a
	// confirmed end or turn an inferred hold into an observed window.
	if r.Redeemed && !r.PeriodUnknown {
		r.record(r.WindowEnd, r.Short)
	}
	return weeklyRedemption{path: r.path, Seat: r.Seat, Previous: r.RequestID, resetHistory: r.resetHistory}
}

func (r weeklyRedemption) recovered(q QuotaSnapshot, now time.Time) bool {
	w := r.period(q)
	return r.Redeemed && r.Seat != "" && r.current(w, r.Short, now) && w.UsedPercent < 99
}

// A retry may be confirmed without a usable quota reading. A later
// observation can identify the duration, but cannot date the original
// window. Count the whole interval from the persisted confirmation.
func (r *weeklyRedemption) identifyPeriod(q QuotaSnapshot, now time.Time) bool {
	if !r.PeriodUnknown {
		return false
	}
	w := r.freshLimit(q, now)
	if w == nil {
		return false
	}
	r.Short, r.PeriodUnknown, r.WindowEnd = w == q.FiveHour, false, nil
	return true
}

// Manual and automatic decisions use the same receipt and window. An
// explicit retry repeats the original targeting and request ID.
func (r weeklyRedemption) decide(store *Store, account StoredAccount, q *QuotaSnapshot, now time.Time, plan ResetPlan) (weeklyRedemption, error) {
	if plan.retry != "" {
		code, err := r.confirmation(account)
		if err != nil {
			return r, err
		}
		if r.RequestID == "" || r.Redeemed || r.Seat != account.SeatDigest() || code != plan.retry {
			return r, ErrResetMismatch
		}
		return r, nil
	}
	if r.RetiredUntil != nil {
		if now.Before(*r.RetiredUntil) {
			return r, ErrResetHeld
		}
		if r.freshLimit(*q, now) == nil {
			return r, errStaleReset
		}
		return weeklyRedemption{path: r.path, resetHistory: r.resetHistory}, nil
	}
	// A second lookup decides whether to spend, but it can carry an
	// older end than the first. Retain both healthy observations.
	observed := plan.automatic && r.Seat != "" && r.observedOperation() != "" && r.observe(plan.Quota, now)
	limit := q.resetLimit()
	w := r.period(*q)
	stale := r.older(limit, limit == q.FiveHour) || w.endsBefore(r.WindowEnd)
	if r.RequestID == "" || r.Redeemed {
		// A stale limit cannot resolve the receipt or authorize a send.
		// The independently measured other limit may still advance.
		identified := !stale && r.identifyPeriod(*q, now)
		observed = (r.Seat != "" && r.observe(*q, now)) || observed
		recovered := !stale && r.recovered(*q, now)
		if recovered {
			r = r.completed()
		}
		if identified || observed || recovered {
			if err := store.saveObservation(account, r); err != nil {
				if plan.automatic && (!q.WeeklyResetDue() || stale) {
					q.ResetHistoryError = err
					return r, errStaleReset
				}
				return r, err
			}
		}
		if stale {
			return r, errStaleReset
		}
		if r.RequestID == "" {
			return r, nil
		}
		if end := r.deadline(); end != nil && !now.Before(*end) && r.freshLimit(*q, now) != nil {
			return weeklyRedemption{path: r.path, resetHistory: r.resetHistory}, nil
		}
		return r, errStaleReset
	}
	if stale {
		return r, errStaleReset
	}
	// Only a proven subsequent period supersedes a legacy request. An
	// uncertain bound operation always keeps its own request and credit.
	if r.Seat == "" && r.WindowEnd != nil && !now.Before(*r.WindowEnd) && w != nil && w.ResetsAt != nil && w.ResetsAt.After(now) {
		return weeklyRedemption{path: r.path, resetHistory: r.resetHistory}, nil
	}
	if r.Seat != account.SeatDigest() {
		return r, ErrResetUnbound
	}
	if r.Short || (!plan.automatic && plan.CreditID != r.CreditID) {
		return r, ErrResetPending
	}
	return r, nil
}

type ResetPlan struct {
	automatic bool
	Quota     QuotaSnapshot
	Credit    *ResetCredit
	CreditID  string
	retry     string
	before    weeklyRedemption
}

// PrepareManualReset binds a credit choice to the state before both HTTP
// reads. An operation may finish and be fully recovered before they return.
func (c *UsageClient) PrepareManualReset(ctx context.Context, store *Store, account StoredAccount, creditID, retry string, running bool) (ResetPlan, error) {
	r, err := store.resetRecord(account)
	if err != nil {
		return ResetPlan{}, err
	}
	plan := ResetPlan{CreditID: creditID, retry: retry, before: r}
	if retry != "" {
		return plan, nil
	}
	plan.Quota, err = c.FetchUsageWithResets(ctx, store, account, running)
	if err == nil && plan.CreditID == "" {
		plan.Credit = plan.Quota.ResetCredits.NextExpiringCredit(c.now())
		if plan.Credit != nil {
			plan.CreditID = plan.Credit.ID
		}
	}
	return plan, err
}

// A failed history lookup blocks redemption, but a healthy measurement
// remains usable whether the first read or the locked reread failed.
func (r weeklyRedemption) historyReadFailed(q QuotaSnapshot, now time.Time, err error) (QuotaSnapshot, *ConsumeResetResult, error) {
	if q.WeeklyResetDue() || q.resetLimit() == nil || q.Exhausted() {
		return q, nil, err
	}
	if r.waitingForReset(q, now) {
		q.WeeklyResetPending = true
	} else {
		q.ResetHistoryError = err
	}
	return q, nil, nil
}

func (c *UsageClient) FetchUsageWithAutoReset(ctx context.Context, store *Store, account StoredAccount, activeRunning bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	before, readErr := store.resetRecord(account)
	q, err := c.fetchUsage(ctx, store, &account, activeRunning, false)
	if err != nil || account.AuthMode == AuthModeAPIKey {
		return q, nil, err
	}
	if readErr != nil {
		return weeklyRedemption{}.historyReadFailed(q, c.now(), readErr)
	}
	now := c.now()
	if !q.WeeklyResetDue() && before.RequestID == "" && (before.Seat == "" || !before.observe(q, now)) {
		// An unchanged reading needs no write. A concurrent operation can
		// still have advanced its end during the usage lookup.
		if q.FiveHour != nil && q.FiveHour.ResetsAt != nil || q.Weekly != nil && q.Weekly.ResetsAt != nil {
			current, err := store.resetRecord(account)
			if err != nil {
				return before.historyReadFailed(q, c.now(), err)
			}
			q.WeeklyResetPending = current.waitingForReset(q, c.now())
		}
		return q, nil, nil
	}
	return c.ConsumeResetCredit(ctx, store, account, ResetPlan{Quota: q, before: before, automatic: true}, activeRunning)
}

// The slot lock protects the operation. Check the roster too before
// recording observations, since a slot can be rebound during a usage GET.
// A provider confirmation itself must always be saved for its original seat.
func (s *Store) saveObservation(account StoredAccount, current weeklyRedemption) error {
	release, err := s.lockAccounts()
	if err != nil {
		return err
	}
	defer release()
	data, err := s.Load()
	if err != nil || data.MatchSeat(account) == nil || current.Seat != account.SeatDigest() {
		return err
	}
	return current.save(current.path)
}

// Only a confirmed or completed operation can accept more evidence.
func (r weeklyRedemption) observedOperation() string {
	if r.Redeemed {
		return r.RequestID
	}
	return r.Previous
}

// ConsumeResetCredit serializes the final check, durable operation, POST
// and verification for automatic maintenance and interactive resets.
func (c *UsageClient) ConsumeResetCredit(ctx context.Context, store *Store, account StoredAccount, plan ResetPlan, running bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	quota := plan.Quota
	observeOnly := plan.automatic && plan.before.RequestID == "" && !quota.WeeklyResetDue()
	unlock, err := filelock.Acquire(store.weeklyResetPath(account.ID) + ".lock")
	var prior weeklyRedemption
	if err == nil {
		defer unlock()
		prior, err = store.resetRecord(account)
	}
	if err != nil {
		if plan.automatic {
			return plan.before.historyReadFailed(quota, c.now(), err)
		}
		return quota, nil, err
	}
	overtaken := plan.before.revision != prior.revision
	if overtaken && !plan.automatic {
		return quota, nil, ErrResetMismatch
	}
	if plan.automatic {
		observeOnly = observeOnly || overtaken && (prior.RequestID == "" || prior.Redeemed)
		if !observeOnly {
			quota, err = c.fetchUsage(ctx, store, &account, running, false)
		}
		now := c.now()
		expired := quota.Weekly != nil && quota.Weekly.ResetsAt != nil && !quota.Weekly.ResetsAt.After(now)
		// A companion limit cannot make regressing headroom authoritative.
		// Compare the reads even if no receipt can accept observations yet.
		regressed := plan.Quota.Weekly != nil && quota.Weekly.endsBefore(plan.Quota.Weekly.ResetsAt) ||
			!quota.WeeklyResetDue() && plan.Quota.FiveHour != nil && quota.FiveHour.endsBefore(plan.Quota.FiveHour.ResetsAt)
		if observeOnly || expired || regressed || err != nil {
			// The other limit may still advance on an expired or overtaken
			// sample. Merge evidence only, never recover or spend from it.
			op := prior.observedOperation()
			if op != "" && op == plan.before.observedOperation() && prior.Seat != "" && prior.Seat == plan.before.Seat {
				changed := prior.observe(plan.Quota, now)
				if changedAgain := err == nil && !observeOnly && prior.observe(quota, now); changed || changedAgain {
					quota.ResetHistoryError = store.saveObservation(account, prior)
				}
			}
			quota.WeeklyResetPending = regressed || overtaken && quota.WeeklyResetDue() || prior.waitingForReset(quota, c.now())
			return quota, nil, err
		}
	}
	pending, err := prior.decide(store, account, &quota, c.now(), plan)
	if plan.automatic {
		if errors.Is(err, errStaleReset) || !quota.WeeklyResetDue() {
			quota.WeeklyResetPending = pending.waitingForReset(quota, c.now())
			if errors.Is(err, errStaleReset) || errors.Is(err, ErrResetPending) || errors.Is(err, ErrResetHeld) {
				err = nil
			}
			return quota, nil, err
		}
	}
	if err != nil {
		return quota, nil, err
	}
	if pending.RequestID == "" {
		if !plan.automatic {
			pending.CreditID = plan.CreditID
		} else {
			credits, err := c.FetchResetCredits(ctx, account)
			if err != nil || !credits.HasAvailable(c.now()) {
				return quota, nil, err
			}
			if next := credits.NextExpiringCredit(c.now()); next != nil {
				pending.CreditID = next.ID
			}
		}
	}
	var current *AccountsStore
	if plan.automatic {
		current = new(AccountsStore)
		_, err = store.SyncActiveFromLiveAuth(current, c.now())
	} else {
		current, err = store.Load()
	}
	if err != nil {
		return quota, nil, err
	}
	if err := store.CheckSelection(current, account); err != nil {
		if pending.RequestID != "" {
			return quota, nil, errors.Join(ErrResetPending, err)
		}
		return quota, nil, err
	}
	account = *current.ByID(account.ID)
	// The durable request identifies what to retry. Only a window still
	// current when an attempt finishes can bound an earlier acceptance.
	previous := pending.Attempt
	checked := c.now()
	if plan.automatic && pending.freshLimit(quota, checked) == nil {
		return quota, nil, nil
	}
	if pending.RequestID == "" {
		pending = weeklyRedemption{
			path: pending.path, Seat: account.SeatDigest(), resetHistory: pending.resetHistory,
			RequestID: newRedeemRequestID(), CreditID: pending.CreditID,
			Short: quota.FiveHour != nil && quota.resetLimit() == quota.FiveHour,
		}
		// The first operation has no saved history to merge into until
		// it is bound here. Both reads can advance the other limit.
		if plan.automatic {
			pending.observe(plan.Quota, checked)
		}
		pending.observe(quota, checked)
	} else if pending.Seat != account.SeatDigest() {
		return quota, nil, ErrResetUnbound
	}
	// A crash, lost reply or failed confirmation write must not make this
	// attempt look as though it necessarily finished in a previous period.
	if prior.RequestID != pending.RequestID || previous != nil || pending.WindowEnd != nil {
		pending.Attempt, pending.WindowEnd = nil, nil
		if err := pending.save(pending.path); err != nil {
			return quota, nil, err
		}
	}
	result, err := c.consumeResetCredit(ctx, store, &account, pending.CreditID, pending.RequestID, running)
	now := c.now().UTC()
	limit := pending.freshLimit(quota, now)
	if err != nil {
		if limit != nil {
			pending.Attempt = &resetAttempt{Short: limit == quota.FiveHour, End: limit.ResetsAt}
			err = errors.Join(err, pending.save(pending.path))
		}
		return quota, nil, errors.Join(ErrResetPending, err)
	}
	result.CreditSelection = pending.creditSelection()
	switch result.Outcome {
	case "reset", "already_redeemed":
		pending.Redeemed = true
		if result.Outcome == "already_redeemed" && previous != nil {
			pending.Short, pending.WindowEnd = previous.Short, previous.End
		} else {
			// Explicit retries have no usage sample. Protect the longest
			// interval until verification identifies the applicable limit.
			pending.PeriodUnknown = limit == nil
			pending.Short = limit != nil && limit == quota.FiveHour
			if limit != nil {
				pending.WindowEnd = limit.ResetsAt
			}
		}
		if pending.WindowEnd == nil {
			pending.ConfirmedAt = &now
		}
	case "no_credit", "nothing_to_reset":
		pending = pending.completed()
	default:
		return quota, nil, errors.Join(ErrResetPending, usage.ErrInvalidResponse)
	}
	if err := pending.save(pending.path); err != nil {
		return quota, result, err
	}
	if !pending.Redeemed && plan.automatic {
		return quota, result, nil
	}
	updated, err := c.fetchUsage(ctx, store, &account, running, !plan.automatic)
	if err != nil && !plan.automatic {
		if plan.retry != "" {
			result.UsageError = err
		}
		return quota, result, nil
	}
	if err == nil {
		verified := c.now()
		updated.WeeklyResetPending = pending.waitingForReset(updated, verified)
		identified := pending.identifyPeriod(updated, verified)
		observed := pending.Redeemed && pending.observe(updated, verified)
		originalEnd := pending.WindowEnd
		if w := pending.period(updated); pending.Redeemed && pending.WindowEnd == nil && pending.current(w, pending.Short, verified) {
			pending.WindowEnd = w.ResetsAt
		}
		if pending.recovered(updated, verified) {
			err = store.saveObservation(account, pending.completed())
		} else if pending.WindowEnd != originalEnd || identified || observed {
			err = store.saveObservation(account, pending)
		}
	}
	return updated, result, err
}
