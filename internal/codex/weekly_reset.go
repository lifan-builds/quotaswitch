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
	ErrResetPending  = errors.New("previous Codex reset outcome is unresolved")
	ErrResetUnbound  = fmt.Errorf("%w: cannot verify the original workspace", ErrResetPending)
	ErrResetHeld     = errors.New("manual and automatic resets are paused for this account")
	ErrResetMismatch = errors.New("the pending reset or workspace changed. Check reset-pending again")
)

// A local ID can outlive its workspace. Bind an in-flight redemption to
// stable provider identity, independent of credential and alias changes.
func resetSeatDigest(a StoredAccount) string {
	claims := ParseIDTokenClaims(a.AuthData.IDToken)
	subject := claims.Sub
	if subject == "" {
		subject = claims.Email
	}
	workspace := a.workspaceID(claims)
	if workspace == "" && subject == "" {
		subject = a.AuthData.AccessToken
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(workspace+"\x00"+subject)))
}

// WHAM can report the old weekly usage after consuming a credit. Keep the same
// redemption across processes until the weekly balance recovers or the window expires.
type weeklyRedemption struct {
	Seat         string     `json:"seat,omitempty"`
	RequestID    string     `json:"request_id"`
	CreditID     string     `json:"credit_id,omitempty"`
	WindowEnd    *time.Time `json:"window_end,omitempty"`
	Redeemed     bool       `json:"redeemed,omitempty"`
	RetiredUntil *time.Time `json:"retired_until,omitempty"`
}

func (s *Store) weeklyResetPath(id string) string {
	return filepath.Join(s.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(id))))
}

func readRedemption(path string) (weeklyRedemption, error) {
	var pending weeklyRedemption
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &pending)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return pending, err
}

type ResetStatus struct {
	Account       string     `json:"account"`
	State         string     `json:"state"`
	Outcome       string     `json:"outcome,omitempty"`
	Confirmation  string     `json:"confirmation,omitempty"`
	ProposedUntil *time.Time `json:"proposed_hold_until,omitempty"`
	HoldUntil     *time.Time `json:"hold_until,omitempty"`
	Scope         string     `json:"scope,omitempty"`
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
	pending, err := readRedemption(path)
	if err != nil {
		return ResetStatus{}, err
	}
	status := ResetStatus{Account: account.DisplayName(), State: "none"}
	switch {
	case pending.RequestID == "":
	case pending.Redeemed:
		status.State, status.Outcome = "redeemed", "confirmed"
	case pending.Seat != "":
		status.State, status.Outcome = "retry_pending", "unknown"
		if pending.Seat != resetSeatDigest(*account) {
			status.State = "workspace_changed"
		}
	default:
		now := clock().UTC()
		status.Outcome, status.Scope = "unknown", "manual_and_automatic"
		// The fingerprint includes the current identity and exact original
		// operation. Repeating it never extends an existing hold.
		until := pending.RetiredUntil
		pending.RetiredUntil = nil
		raw, err := json.Marshal(pending)
		if err != nil {
			return ResetStatus{}, err
		}
		sum := sha256.Sum256(append(raw, []byte("\x00"+account.ID+"\x00"+resetSeatDigest(*account))...))
		code := fmt.Sprintf("%x", sum[:16])
		if confirmation != "" && confirmation != code {
			return ResetStatus{}, ErrResetMismatch
		}
		if until == nil {
			end := now.Add(7 * 24 * time.Hour)
			if pending.WindowEnd != nil && pending.WindowEnd.After(end) {
				end = pending.WindowEnd.UTC()
			}
			if confirmation == "" {
				status.State, status.Confirmation, status.ProposedUntil = "unbound", code, &end
				return status, nil
			}
			pending.RetiredUntil = &end
			if err := pending.save(path); err != nil {
				return ResetStatus{}, err
			}
			until = &end
		}
		status.State, status.HoldUntil = "retired", until
		if !now.Before(*until) {
			status.State = "hold_elapsed"
		}
		return status, nil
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

// Manual requests share the weekly lock and durable operation with rotation.
// A credit list can update before the usage snapshot reflects a redemption.
func (c *UsageClient) ConsumeResetCredit(ctx context.Context, store *Store, account StoredAccount, quota QuotaSnapshot, creditID string, activeRunning bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	path := store.weeklyResetPath(account.ID)
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return quota, nil, err
	}
	defer unlock()
	pending, err := readRedemption(path)
	if err != nil {
		return quota, nil, err
	}
	now := c.now()
	if until := pending.RetiredUntil; until != nil {
		if now.Before(*until) {
			return quota, nil, ErrResetHeld
		}
		if quota.Weekly == nil || (quota.Weekly.ResetsAt != nil && !quota.Weekly.ResetsAt.After(now)) {
			return quota, nil, errors.New("fresh weekly usage is required after a reset hold")
		}
		pending = weeklyRedemption{}
	}
	if pending.nextWindow(quota, now) {
		pending = weeklyRedemption{}
	}
	if pending.WindowEnd != nil && quota.Weekly != nil && quota.Weekly.ResetsAt != nil && quota.Weekly.ResetsAt.Before(*pending.WindowEnd) {
		return quota, nil, errors.New("weekly usage is older than the last reset")
	}
	if pending.Redeemed {
		if quota.WeeklyResetDue() || (quota.Weekly == nil && pending.WindowEnd != nil) {
			return quota, nil, errors.New("a reset was already redeemed. Wait for updated quota before requesting another")
		}
		// Healthy weekly quota does not preclude an intentional manual
		// reset of a separate five-hour limit.
		pending = weeklyRedemption{}
	}
	if pending.RequestID == "" {
		pending.CreditID = creditID
	} else if pending.CreditID != creditID {
		return quota, nil, ErrResetPending
	}
	data, err := store.Load()
	if err != nil {
		return quota, nil, err
	}
	current := data.MatchSeat(account)
	if current == nil {
		return quota, nil, ErrNotFound
	}
	return c.submitResetLocked(ctx, store, *current, quota, pending, activeRunning, true)
}

func (r weeklyRedemption) nextWindow(quota QuotaSnapshot, now time.Time) bool {
	return r.WindowEnd != nil && !r.WindowEnd.After(now) && quota.Weekly != nil &&
		quota.Weekly.ResetsAt != nil && quota.Weekly.ResetsAt.After(now)
}

func (r weeklyRedemption) observeRecovery(path string, quota QuotaSnapshot) error {
	if !r.Redeemed || quota.Weekly == nil || quota.WeeklyResetDue() {
		return nil
	}
	end := quota.Weekly.ResetsAt
	if end == nil {
		return os.Remove(path)
	}
	if r.WindowEnd != nil && end.Before(*r.WindowEnd) {
		return nil
	}
	// Keep the recovered window as a watermark: WHAM can serve the
	// exhausted older window again after another client saw recovery.
	return (weeklyRedemption{WindowEnd: end}).save(path)
}

func (c *UsageClient) FetchUsageWithAutoReset(ctx context.Context, store *Store, account StoredAccount, activeRunning bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	quota, err := c.fetchUsage(ctx, store, &account, activeRunning, false)
	if err != nil || account.AuthMode == AuthModeAPIKey {
		return quota, nil, err
	}
	path := store.weeklyResetPath(account.ID)
	if !quota.WeeklyResetDue() {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return quota, nil, nil
		}
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return QuotaSnapshot{}, nil, err
	}
	defer unlock()

	pending, err := readRedemption(path)
	if err != nil {
		return quota, nil, err
	}
	if !quota.WeeklyResetDue() && pending.RequestID == "" {
		return quota, nil, nil
	}
	quota, err = c.fetchUsage(ctx, store, &account, activeRunning, false)
	quota.WeeklyResetPending = pending.Redeemed && (quota.Weekly == nil || quota.WeeklyResetDue())
	if err != nil || quota.Weekly == nil {
		return quota, nil, err
	}
	end := quota.Weekly.ResetsAt
	if end != nil && !end.After(c.now()) {
		return quota, nil, nil
	}
	if until := pending.RetiredUntil; until != nil {
		if !quota.WeeklyResetDue() {
			return quota, nil, nil
		}
		if c.now().Before(*until) {
			return quota, nil, ErrResetHeld
		}
		// The elapsed hold permits a new operation only on fresh quota
		// evidence. Never reuse the legacy credit or request ID.
		pending = weeklyRedemption{}
	}
	if end != nil && pending.WindowEnd != nil {
		if end.Before(*pending.WindowEnd) {
			return quota, nil, nil
		}
		if pending.nextWindow(quota, c.now()) {
			pending = weeklyRedemption{}
			quota.WeeklyResetPending = false
		}
	}
	if pending.RequestID != "" && !pending.Redeemed && pending.Seat != resetSeatDigest(account) {
		// An old or rebound request cannot be replayed or marked recovered
		// from this seat's usage. Its current quota is still usable.
		if !quota.WeeklyResetDue() {
			return quota, nil, nil
		}
		return quota, nil, ErrResetUnbound
	}
	if !quota.WeeklyResetDue() {
		return quota, nil, pending.observeRecovery(path, quota)
	}
	if pending.Redeemed {
		return quota, nil, nil
	}

	if pending.RequestID == "" {
		credits, err := c.FetchResetCredits(ctx, account)
		if err != nil || !credits.HasAvailable(c.now()) {
			return quota, nil, err
		}
		if next := credits.NextExpiringCredit(c.now()); next != nil {
			pending.CreditID = next.ID
		}
	}
	// A seat may have disappeared while the quota and credit requests ran.
	current := new(AccountsStore)
	if _, err := store.SyncActiveFromLiveAuth(current, c.now()); err != nil {
		return quota, nil, err
	}
	if err := store.CheckSelection(current, account); err != nil {
		if pending.RequestID != "" {
			return quota, nil, errors.Join(ErrResetPending, err)
		}
		return quota, nil, err
	}
	return c.submitResetLocked(ctx, store, *current.ByID(account.ID), quota, pending, activeRunning, false)
}

// Both callers hold the per-seat lock from the last state read through
// verification. Persist the exact operation before a potentially lost reply.
func (c *UsageClient) submitResetLocked(ctx context.Context, store *Store, account StoredAccount, quota QuotaSnapshot, pending weeklyRedemption, activeRunning, manual bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	path := store.weeklyResetPath(account.ID)
	if pending.RequestID == "" {
		pending.Seat = resetSeatDigest(account)
		pending.RequestID = newRedeemRequestID()
		if quota.Weekly != nil {
			pending.WindowEnd = quota.Weekly.ResetsAt
		}
		if err := pending.save(path); err != nil {
			return quota, nil, err
		}
	} else if pending.Seat != resetSeatDigest(account) {
		return quota, nil, ErrResetUnbound
	}
	result, err := c.consumeResetCredit(ctx, store, &account, pending.CreditID, pending.RequestID, activeRunning)
	if err != nil {
		if errors.Is(err, usage.ErrNetwork) || errors.Is(err, usage.ErrTimeout) || errors.Is(err, usage.ErrInvalidResponse) {
			return quota, nil, errors.Join(ErrResetPending, err)
		}
		return quota, nil, err
	}
	pending.Redeemed = result.Redeemed()
	if pending.Redeemed {
		err = pending.save(path)
	} else {
		err = os.Remove(path)
	}
	if err != nil || (!pending.Redeemed && !manual) {
		return quota, result, err
	}
	updated, err := c.fetchUsage(ctx, store, &account, activeRunning, manual)
	if err != nil && manual {
		// Manual reset has always returned the original snapshot if the
		// post-reset usage endpoint is temporarily unavailable.
		return quota, result, nil
	}
	if err == nil {
		updated.WeeklyResetPending = pending.Redeemed && (updated.Weekly == nil || updated.WeeklyResetDue())
		err = pending.observeRecovery(path, updated)
	}
	return updated, result, err
}
