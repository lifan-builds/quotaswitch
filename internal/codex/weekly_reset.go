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
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

var ErrResetPending = errors.New("weekly reset already redeemed for the current window")

// WHAM derives reset_at from a rounded remaining duration, so one window's
// end can drift slightly between reads. A genuinely older window ends well
// before the recorded end.
const resetEndJitter = time.Minute

func (w *Window) endsBefore(end *time.Time) bool {
	return w != nil && w.ResetsAt != nil && end != nil && w.ResetsAt.Before(end.Add(-resetEndJitter))
}

// weeklyRedemption is a lightweight per-(account, seat) lock record that
// deduplicates concurrent and same-window reset credit redemptions.
type weeklyRedemption struct {
	RequestID string     `json:"request_id,omitempty"`
	CreditID  string     `json:"credit_id,omitempty"`
	WindowEnd *time.Time `json:"window_end,omitempty"`
	Redeemed  bool       `json:"redeemed,omitempty"`
}

func (s *Store) weeklyResetPath(account StoredAccount) string {
	key := account.ID + "\x00" + account.SeatDigest()
	return filepath.Join(s.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(key))))
}

func readRedemption(path string) (weeklyRedemption, error) {
	var pending weeklyRedemption
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return pending, nil
	}
	if err != nil {
		return pending, err
	}
	err = json.Unmarshal(raw, &pending)
	return pending, err
}

func (r weeklyRedemption) save(path string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(path, raw, 0o600)
}

func (r weeklyRedemption) observeRecovery(path string, quota QuotaSnapshot) error {
	if r.RequestID == "" || quota.Weekly == nil || quota.WeeklyResetDue() {
		return nil
	}
	end := quota.Weekly.ResetsAt
	if end == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if r.WindowEnd != nil && end.Before(r.WindowEnd.Add(-resetEndJitter)) {
		return nil
	}
	// Keep the recovered window end as a watermark so a stale older depleted
	// window cannot re-trigger a reset credit spend.
	return (weeklyRedemption{WindowEnd: end}).save(path)
}

// ClearWeeklyReset removes the local weekly reset lock file for a seat so a
// fresh reset can be attempted without waiting for window expiry.
func (s *Store) ClearWeeklyReset(account StoredAccount) (bool, error) {
	path := s.weeklyResetPath(account)
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return false, err
	}
	defer unlock()
	err = os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *UsageClient) FetchUsageWithAutoReset(ctx context.Context, store *Store, account StoredAccount, activeRunning bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	quota, err := c.fetchUsage(ctx, store, &account, activeRunning, false)
	if err != nil || account.AuthMode == AuthModeAPIKey {
		return quota, nil, err
	}
	path := store.weeklyResetPath(account)
	if !quota.WeeklyResetDue() {
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
			return quota, nil, nil
		}
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return quota, nil, err
	}
	defer unlock()

	pending, err := readRedemption(path)
	if err != nil {
		return quota, nil, err
	}
	if !quota.WeeklyResetDue() && pending.RequestID == "" {
		if quota.Weekly.endsBefore(pending.WindowEnd) {
			quota.WeeklyResetPending = true
		}
		return quota, nil, nil
	}

	quota, err = c.fetchUsage(ctx, store, &account, activeRunning, false)
	if err != nil || quota.Weekly == nil {
		quota.WeeklyResetPending = pending.Redeemed && (quota.Weekly == nil || quota.WeeklyResetDue())
		return quota, nil, err
	}

	now := c.now()
	end := quota.Weekly.ResetsAt
	if end != nil && !end.After(now) {
		quota.WeeklyResetPending = pending.Redeemed && quota.WeeklyResetDue()
		return quota, nil, nil
	}
	if pending.WindowEnd != nil {
		if quota.Weekly.endsBefore(pending.WindowEnd) {
			quota.WeeklyResetPending = true
			return quota, nil, nil
		}
		if !now.Before(*pending.WindowEnd) && (end == nil || end.After(pending.WindowEnd.Add(resetEndJitter))) {
			pending = weeklyRedemption{}
		}
	}
	if !quota.WeeklyResetDue() {
		return quota, nil, pending.observeRecovery(path, quota)
	}
	if pending.Redeemed {
		quota.WeeklyResetPending = true
		return quota, nil, nil
	}

	var creditID string
	if pending.RequestID == "" {
		credits, err := c.FetchResetCredits(ctx, account)
		if err != nil || !credits.HasAvailable(c.now()) {
			return quota, nil, err
		}
		if next := credits.NextExpiringCredit(c.now()); next != nil {
			creditID = next.ID
		}
	}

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
	account = *current.ByID(account.ID)

	if pending.RequestID == "" {
		pending = weeklyRedemption{
			RequestID: newRedeemRequestID(),
			CreditID:  creditID,
			WindowEnd: end,
		}
		if err := pending.save(path); err != nil {
			return quota, nil, err
		}
	}

	result, err := c.consumeResetCredit(ctx, store, &account, pending.CreditID, pending.RequestID, activeRunning)
	if err != nil {
		return quota, nil, errors.Join(ErrResetPending, err)
	}
	if !result.Redeemed() {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return quota, result, rmErr
		}
		return quota, result, nil
	}
	pending.Redeemed = true
	if err := pending.save(path); err != nil {
		return quota, result, err
	}
	updated, err := c.fetchUsage(ctx, store, &account, activeRunning, false)
	if err == nil {
		updated.WeeklyResetPending = updated.Weekly == nil || updated.WeeklyResetDue()
		if !updated.WeeklyResetPending {
			err = pending.observeRecovery(path, updated)
		}
	}
	return updated, result, err
}

// ConsumeResetCredit redeems a reset credit for an explicit manual reset,
// serializing through the seat's lock file to prevent duplicate same-window spends.
func (c *UsageClient) ConsumeResetCredit(ctx context.Context, store *Store, account StoredAccount, creditID string, windowEnd *time.Time, running bool) (QuotaSnapshot, *ConsumeResetResult, error) {
	if store != nil && account.AuthMode == AuthModeChatGPT {
		now := c.now()
		if gate, status := store.OAuthGate(now); status == OAuthPoolStatusDisabled || !gate.AllowsSeat(account, now) {
			return QuotaSnapshot{}, nil, ErrCodexOAuthDisabled
		}
	}
	path := store.weeklyResetPath(account)
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return QuotaSnapshot{}, nil, err
	}
	defer unlock()

	pending, err := readRedemption(path)
	if err != nil {
		return QuotaSnapshot{}, nil, err
	}
	current, err := store.Load()
	if err != nil {
		return QuotaSnapshot{}, nil, err
	}
	if err := store.CheckSelection(current, account); err != nil {
		return QuotaSnapshot{}, nil, err
	}
	account = *current.ByID(account.ID)

	now := c.now()
	if pending.Redeemed {
		if pending.WindowEnd != nil && !now.Before(*pending.WindowEnd) {
			pending = weeklyRedemption{}
		} else {
			return QuotaSnapshot{}, nil, ErrResetPending
		}
	}
	if pending.RequestID == "" {
		pending = weeklyRedemption{
			RequestID: newRedeemRequestID(),
			CreditID:  strings.TrimSpace(creditID),
			WindowEnd: windowEnd,
		}
		if err := pending.save(path); err != nil {
			return QuotaSnapshot{}, nil, err
		}
	}

	result, err := c.consumeResetCredit(ctx, store, &account, pending.CreditID, pending.RequestID, running)
	if err != nil {
		return QuotaSnapshot{}, nil, errors.Join(ErrResetPending, err)
	}
	if !result.Redeemed() {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return QuotaSnapshot{}, result, rmErr
		}
		return QuotaSnapshot{}, result, nil
	}
	pending.Redeemed = true
	if err := pending.save(path); err != nil {
		return QuotaSnapshot{}, result, err
	}
	updated, uErr := c.fetchUsage(ctx, store, &account, running, true)
	if uErr != nil {
		result.UsageError = uErr
		return QuotaSnapshot{}, result, nil
	}
	updated.WeeklyResetPending = updated.Weekly == nil || updated.WeeklyResetDue()
	if !updated.WeeklyResetPending {
		err = pending.observeRecovery(path, updated)
	}
	return updated, result, err
}
