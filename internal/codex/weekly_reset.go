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
)

// WHAM can report the old weekly usage after consuming a credit. Keep the same
// redemption across processes until the weekly balance recovers or the window expires.
type weeklyRedemption struct {
	RequestID string     `json:"request_id"`
	CreditID  string     `json:"credit_id,omitempty"`
	WindowEnd *time.Time `json:"window_end,omitempty"`
	Redeemed  bool       `json:"redeemed,omitempty"`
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
	path := filepath.Join(store.SwitcherDir, fmt.Sprintf("weekly-reset-%x", sha256.Sum256([]byte(account.ID))))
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

	var pending weeklyRedemption
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(raw, &pending); err != nil {
			return quota, nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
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
	if end != nil && pending.WindowEnd != nil {
		if end.Before(*pending.WindowEnd) {
			return quota, nil, nil
		}
		if end.After(*pending.WindowEnd) && !pending.WindowEnd.After(c.now()) {
			pending = weeklyRedemption{}
			quota.WeeklyResetPending = false
		}
	}
	if !quota.WeeklyResetDue() {
		return quota, nil, pending.observeRecovery(path, quota)
	}
	if pending.Redeemed {
		return quota, nil, nil
	}

	newRequest := pending.RequestID == ""
	if newRequest {
		credits, err := c.FetchResetCredits(ctx, account)
		if err != nil || !credits.HasAvailable(c.now()) {
			return quota, nil, err
		}
		pending.RequestID = newRedeemRequestID()
		pending.WindowEnd = quota.Weekly.ResetsAt
		if next := credits.NextExpiringCredit(c.now()); next != nil {
			pending.CreditID = next.ID
		}
	}
	// A seat may have disappeared while the quota and credit requests ran.
	current, err := store.Load()
	if err != nil {
		return quota, nil, err
	}
	seat := current.MatchSeat(account)
	if seat == nil {
		return quota, nil, ErrNotFound
	}
	account = *seat
	if newRequest {
		if err := pending.save(path); err != nil {
			return quota, nil, err
		}
	}
	result, err := c.consumeResetCredit(ctx, store, &account, pending.CreditID, pending.RequestID, activeRunning)
	if err != nil {
		return quota, nil, err
	}
	if !result.Redeemed() {
		return quota, result, os.Remove(path)
	}
	pending.Redeemed = true
	if err := pending.save(path); err != nil {
		return quota, result, err
	}
	quota, err = c.fetchUsage(ctx, store, &account, activeRunning, false)
	if err == nil {
		quota.WeeklyResetPending = quota.Weekly == nil || quota.WeeklyResetDue()
		err = pending.observeRecovery(path, quota)
	}
	return quota, result, err
}
