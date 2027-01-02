// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
)

const liveAuthSyncFilename = "live_auth_sync.json"

type LiveSyncAction string

const (
	LiveSyncNoop           LiveSyncAction = "noop"
	LiveSyncActivatedKnown LiveSyncAction = "activated_known"
	LiveSyncUpdatedToken   LiveSyncAction = "updated_token"
	LiveSyncIngestedNew    LiveSyncAction = "ingested_new"
	LiveSyncAutoRotated    LiveSyncAction = "auto_rotated"
)

// LiveSyncResult describes the outcome of a 2-way ~/.codex/auth.json sync step.
// All fields contain non-secret account metadata only.
type LiveSyncResult struct {
	Action      LiveSyncAction
	AccountID   string
	AccountName string
	FromID      string
	FromName    string
	Reason      string
}

type liveAuthSyncState struct {
	Version           int       `json:"version"`
	LastWrittenSHA256 string    `json:"last_written_sha256,omitempty"`
	UpdatedAt         time.Time `json:"updated_at,omitempty"`
}

var ownLiveAuthHashes sync.Map // filepath.Clean(liveAuthPath) -> sha256 hex string

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Store) liveAuthSyncStatePath() string {
	if s == nil || strings.TrimSpace(s.SwitcherDir) == "" {
		return ""
	}
	return filepath.Join(s.SwitcherDir, liveAuthSyncFilename)
}

func (s *Store) recordOwnLiveAuthWrite(encoded []byte, now time.Time) {
	if s == nil || len(encoded) == 0 {
		return
	}
	hash := sha256Hex(encoded)
	ownLiveAuthHashes.Store(filepath.Clean(s.LiveAuthPath()), hash)
	statePath := s.liveAuthSyncStatePath()
	if statePath == "" {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	raw, err := json.MarshalIndent(liveAuthSyncState{
		Version:           1,
		LastWrittenSHA256: hash,
		UpdatedAt:         now.UTC(),
	}, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	_ = backup.WriteFileAtomic(statePath, raw, 0o600)
}

func (s *Store) lastOwnLiveAuthHash() string {
	if s == nil {
		return ""
	}
	key := filepath.Clean(s.LiveAuthPath())
	if v, ok := ownLiveAuthHashes.Load(key); ok {
		if hash, ok := v.(string); ok && hash != "" {
			return hash
		}
	}
	statePath := s.liveAuthSyncStatePath()
	if statePath == "" {
		return ""
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return ""
	}
	var state liveAuthSyncState
	if err := json.Unmarshal(raw, &state); err != nil || strings.TrimSpace(state.LastWrittenSHA256) == "" {
		return ""
	}
	hash := strings.TrimSpace(state.LastWrittenSHA256)
	ownLiveAuthHashes.Store(key, hash)
	return hash
}

func (s *Store) clearOwnLiveAuthHash() {
	if s == nil {
		return
	}
	ownLiveAuthHashes.Delete(filepath.Clean(s.LiveAuthPath()))
	if statePath := s.liveAuthSyncStatePath(); statePath != "" {
		_ = os.Remove(statePath)
	}
}

// InspectLiveOAuthAccount reads ~/.codex/auth.json and matches it against data.
// Returns ok=false for missing, malformed, API-key-only, or unrecognized files.
func (s *Store) InspectLiveOAuthAccount(data *AccountsStore) (*StoredAccount, string, bool) {
	if s == nil || data == nil {
		return nil, "", false
	}
	raw, err := os.ReadFile(s.LiveAuthPath())
	if err != nil {
		return nil, "", false
	}
	rawHash := sha256Hex(raw)
	var live AuthDotJson
	if err := json.Unmarshal(raw, &live); err != nil {
		return nil, rawHash, false
	}
	if live.Tokens == nil || strings.TrimSpace(live.Tokens.AccessToken) == "" {
		return nil, rawHash, false
	}
	liveClaims := ParseIDTokenClaims(live.Tokens.IDToken)
	liveAcctID := ""
	if live.Tokens.AccountID != nil {
		liveAcctID = strings.TrimSpace(*live.Tokens.AccountID)
	}
	if liveAcctID == "" {
		liveAcctID = liveClaims.ChatGPTAccountID
	}
	idx := matchStoredAccountIndex(data, liveClaims, liveAcctID)
	if idx < 0 {
		return nil, rawHash, false
	}
	acct := data.Accounts[idx]
	return &acct, rawHash, true
}

// SyncLiveAuthToPool implements Direction B (~/.codex/auth.json -> pool):
//   - Suppresses loops when ~/.codex/auth.json matches QuotaSwitch's own last write.
//   - Ignores missing, malformed, partial, or API-key-only auth.json files safely.
//   - For a known seat: activates it in accounts.json and updates tokens if newer.
//   - For a brand-new OAuth account: ingests it into accounts.json and marks it active.
//
// Never writes or clobbers ~/.codex/auth.json.
func (s *Store) SyncLiveAuthToPool(now time.Time) (LiveSyncResult, error) {
	if s == nil {
		return LiveSyncResult{Action: LiveSyncNoop}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	unlock, err := s.lockAccounts()
	if err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}
	defer unlock()

	raw, err := os.ReadFile(s.LiveAuthPath())
	if errors.Is(err, os.ErrNotExist) {
		s.clearOwnLiveAuthHash()
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "no_live_auth"}, nil
	}
	if err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}
	rawHash := sha256Hex(raw)
	if own := s.lastOwnLiveAuthHash(); own != "" {
		if own == rawHash {
			return LiveSyncResult{Action: LiveSyncNoop, Reason: "own_write"}, nil
		}
		s.clearOwnLiveAuthHash()
	}

	var live AuthDotJson
	if err := json.Unmarshal(raw, &live); err != nil {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "malformed_live_auth"}, nil
	}
	if live.Tokens == nil || strings.TrimSpace(live.Tokens.AccessToken) == "" {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "non_oauth_live_auth"}, nil
	}

	data, err := s.Load()
	if err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}

	liveClaims := ParseIDTokenClaims(live.Tokens.IDToken)
	liveAcctID := ""
	if live.Tokens.AccountID != nil {
		liveAcctID = strings.TrimSpace(*live.Tokens.AccountID)
	}
	if liveAcctID == "" {
		liveAcctID = liveClaims.ChatGPTAccountID
	}

	var prevID, prevName string
	if data.ActiveAccountID != nil {
		prevID = *data.ActiveAccountID
		if prev := data.ByID(prevID); prev != nil {
			prevName = prev.DisplayName()
		}
	}

	idx := matchStoredAccountIndex(data, liveClaims, liveAcctID)
	ts := now.UTC()
	if idx >= 0 {
		acct := &data.Accounts[idx]
		tokenUpdated := false
		tokensDiffer := acct.AuthData.AccessToken != live.Tokens.AccessToken ||
			(live.Tokens.RefreshToken != "" && acct.AuthData.RefreshToken != live.Tokens.RefreshToken) ||
			(live.Tokens.IDToken != "" && acct.AuthData.IDToken != live.Tokens.IDToken)
		if tokensDiffer && !olderLiveTokens(&live, acct, liveClaims) {
			acct.LastRefresh = live.LastRefresh
			if acct.LastRefresh == nil {
				t := ts
				acct.LastRefresh = &t
			}
			acct.AuthData.AccessToken = live.Tokens.AccessToken
			if live.Tokens.RefreshToken != "" {
				acct.AuthData.RefreshToken = live.Tokens.RefreshToken
			}
			if live.Tokens.IDToken != "" {
				acct.AuthData.IDToken = live.Tokens.IDToken
			}
			if liveAcctID != "" {
				val := liveAcctID
				acct.AuthData.AccountID = &val
			}
			if liveClaims.Email != "" {
				val := liveClaims.Email
				acct.Email = &val
			}
			if liveClaims.PlanType != "" {
				val := liveClaims.PlanType
				acct.PlanType = &val
			}
			if liveClaims.SubscriptionExpiresAt != nil {
				acct.SubscriptionExpiresAt = liveClaims.SubscriptionExpiresAt
			}
			acct.clearAuthStatus()
			_ = s.deleteAuthStatus(acct.ID)
			tokenUpdated = true
		}

		activeChanged := data.ActiveAccountID == nil || *data.ActiveAccountID != acct.ID
		if activeChanged {
			id := acct.ID
			data.ActiveAccountID = &id
			t := ts
			acct.LastUsedAt = &t
		}

		if !tokenUpdated && !activeChanged {
			return LiveSyncResult{Action: LiveSyncNoop, AccountID: acct.ID, AccountName: acct.DisplayName()}, nil
		}
		if err := s.saveAccounts(data); err != nil {
			return LiveSyncResult{Action: LiveSyncNoop}, err
		}
		action := LiveSyncUpdatedToken
		reason := "token_refreshed"
		if activeChanged {
			action = LiveSyncActivatedKnown
			reason = "external_switch"
		}
		return LiveSyncResult{
			Action:      action,
			AccountID:   acct.ID,
			AccountName: acct.DisplayName(),
			FromID:      prevID,
			FromName:    prevName,
			Reason:      reason,
		}, nil
	}

	// Brand-new OAuth account: require refresh token and at least one identity
	// claim so partial or synthetic files are never ingested as junk seats.
	if strings.TrimSpace(live.Tokens.RefreshToken) == "" ||
		(liveClaims.Sub == "" && liveClaims.Email == "" && liveAcctID == "") {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "incomplete_live_auth"}, nil
	}

	id := newUUID()
	baseName := liveClaims.Email
	if baseName == "" && liveAcctID != "" {
		suffix := liveAcctID
		if len(suffix) > 8 {
			suffix = suffix[len(suffix)-8:]
		}
		baseName = fmt.Sprintf("Codex (%s)", suffix)
	}
	if baseName == "" {
		baseName = "Codex account"
	}
	var acctIDPtr, emailPtr, planPtr *string
	if liveAcctID != "" {
		v := liveAcctID
		acctIDPtr = &v
	}
	if liveClaims.Email != "" {
		v := liveClaims.Email
		emailPtr = &v
	}
	if liveClaims.PlanType != "" {
		v := liveClaims.PlanType
		planPtr = &v
	}
	lastRefresh := live.LastRefresh
	if lastRefresh == nil {
		t := ts
		lastRefresh = &t
	}
	lastUsed := ts
	newAcct := StoredAccount{
		ID:                    id,
		Name:                  uniqueName(data.Accounts, baseName, id),
		Email:                 emailPtr,
		PlanType:              planPtr,
		SubscriptionExpiresAt: liveClaims.SubscriptionExpiresAt,
		AuthMode:              AuthModeChatGPT,
		AuthData: AuthData{
			Type:         AuthModeChatGPT,
			IDToken:      live.Tokens.IDToken,
			AccessToken:  live.Tokens.AccessToken,
			RefreshToken: live.Tokens.RefreshToken,
			AccountID:    acctIDPtr,
		},
		CreatedAt:   ts,
		LastUsedAt:  &lastUsed,
		LastRefresh: lastRefresh,
	}
	applyAuthStatus(&newAcct, AuthStatusValid, "auto-ingested from live auth.json", "", ts, nil)
	data.Accounts = append(data.Accounts, newAcct)
	activeID := newAcct.ID
	data.ActiveAccountID = &activeID

	if err := s.saveAccounts(data); err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}
	_ = s.saveAuthStatusRecord(newAcct.ID, authStatusRecordFromAccount(newAcct))
	return LiveSyncResult{
		Action:      LiveSyncIngestedNew,
		AccountID:   newAcct.ID,
		AccountName: newAcct.DisplayName(),
		FromID:      prevID,
		FromName:    prevName,
		Reason:      "external_login",
	}, nil
}

// RotateLiveAuthToAccount atomically updates accounts.json's active marker and
// rewrites ~/.codex/auth.json (0600, OAuth-only) to target without touching any
// running processes. If expectedLiveHash is non-empty and ~/.codex/auth.json
// changed on disk since inspection, rotation is aborted so concurrent external
// logins are never clobbered.
func (s *Store) RotateLiveAuthToAccount(expectedLiveHash string, target StoredAccount, now time.Time) (LiveSyncResult, error) {
	if s == nil {
		return LiveSyncResult{Action: LiveSyncNoop}, nil
	}
	if target.AuthMode != AuthModeChatGPT {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "non_oauth_target"}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	unlock, err := s.lockAccounts()
	if err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}
	defer unlock()

	if expectedLiveHash != "" {
		raw, err := os.ReadFile(s.LiveAuthPath())
		if err != nil {
			return LiveSyncResult{Action: LiveSyncNoop, Reason: "live_auth_unavailable"}, nil
		}
		if sha256Hex(raw) != expectedLiveHash {
			return LiveSyncResult{Action: LiveSyncNoop, Reason: "live_auth_changed_concurrently"}, nil
		}
	}

	data, err := s.Load()
	if err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}
	stored := data.MatchSeat(target)
	if stored == nil || stored.AuthMode != AuthModeChatGPT {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "target_missing"}, nil
	}
	if strings.TrimSpace(stored.AuthData.AccessToken) == "" || strings.TrimSpace(stored.AuthData.RefreshToken) == "" {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "target_missing_tokens"}, nil
	}
	if TokenExpiresWithin(stored.AuthData.AccessToken, now, 0) {
		return LiveSyncResult{Action: LiveSyncNoop, Reason: "target_token_expired"}, nil
	}

	var prevID, prevName string
	if data.ActiveAccountID != nil {
		prevID = *data.ActiveAccountID
		if prev := data.ByID(prevID); prev != nil {
			prevName = prev.DisplayName()
		}
	}
	previousIDPtr, previousUse := data.ActiveAccountID, stored.LastUsedAt
	ts := now.UTC()
	stored.LastUsedAt = &ts
	activeID := stored.ID
	data.ActiveAccountID = &activeID
	if err := s.saveAccounts(data); err != nil {
		return LiveSyncResult{Action: LiveSyncNoop}, err
	}
	if err := s.WriteLiveAuth(*stored, now); err != nil {
		data.ActiveAccountID, stored.LastUsedAt = previousIDPtr, previousUse
		return LiveSyncResult{Action: LiveSyncNoop}, errors.Join(
			&os.PathError{Op: "could not write", Path: s.LiveAuthPath(), Err: err},
			s.saveAccounts(data),
		)
	}
	return LiveSyncResult{
		Action:      LiveSyncAutoRotated,
		AccountID:   stored.ID,
		AccountName: stored.DisplayName(),
		FromID:      prevID,
		FromName:    prevName,
	}, nil
}
