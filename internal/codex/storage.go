// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const (
	AuthModeChatGPT = "chat_g_p_t"
	AuthModeAPIKey  = "api_key"
)

var (
	accountsMu sync.Mutex

	ErrNoLiveAuth    = errors.New("no live Codex auth.json found")
	ErrNoAccounts    = errors.New("no stored Codex accounts")
	ErrActiveChanged = errors.New("active Codex account changed during selection")
	ErrNotFound      = errors.New("matching Codex account not found")
	ErrAmbiguous     = errors.New("query matches multiple Codex accounts")
	ErrMissingTokens = errors.New("Codex account is missing OAuth tokens")
)

type AccountsStore struct {
	revision         [sha256.Size]byte
	Version          uint32          `json:"version"`
	Accounts         []StoredAccount `json:"accounts"`
	ActiveAccountID  *string         `json:"active_account_id"`
	MaskedAccountIDs []string        `json:"masked_account_ids,omitempty"`
}

type StoredAccount struct {
	ID                    string     `json:"id"`
	Name                  string     `json:"name"`
	Email                 *string    `json:"email"`
	PlanType              *string    `json:"plan_type"`
	SubscriptionExpiresAt *time.Time `json:"subscription_expires_at,omitempty"`
	AuthMode              string     `json:"auth_mode"`
	AuthData              AuthData   `json:"auth_data"`
	CreatedAt             time.Time  `json:"created_at"`
	LastUsedAt            *time.Time `json:"last_used_at"`
	LastLoginAt           *time.Time `json:"last_login_at,omitempty"`
	LastRefresh           *time.Time `json:"last_refresh,omitempty"`
	AuthStatus            string     `json:"auth_status,omitempty"`
	AuthStatusReason      string     `json:"auth_status_reason,omitempty"`
	AuthStatusCode        string     `json:"auth_status_code,omitempty"`
	AuthStatusCheckedAt   *time.Time `json:"auth_status_checked_at,omitempty"`
	AuthStatusRetryAt     *time.Time `json:"auth_status_retry_at,omitempty"`
	AuthStatusFailures    int        `json:"auth_status_failures,omitempty"`
	AuthStatusTokenHash   string     `json:"auth_status_token_hash,omitempty"`
}

// AuthStatusMatchesCurrentToken reports whether the persisted auth status
// belongs to the account's current refresh token. External credential writes
// (e.g. relogin) automatically invalidate stale status metadata.
func (a StoredAccount) AuthStatusMatchesCurrentToken() bool {
	if strings.TrimSpace(a.AuthStatus) == "" {
		return false
	}
	if a.AuthStatusTokenHash == "" {
		return true
	}
	return a.AuthStatusTokenHash == authTokenFingerprint(a.AuthData.RefreshToken)
}

// IsAuthInvalid reports whether this ChatGPT OAuth seat is persistently marked
// invalid for its current credentials and requires re-authentication.
func (a StoredAccount) IsAuthInvalid() bool {
	return a.AuthMode == AuthModeChatGPT && a.AuthStatus == AuthStatusInvalid && a.AuthStatusMatchesCurrentToken()
}

func (a *StoredAccount) clearAuthStatus() {
	a.AuthStatus = ""
	a.AuthStatusReason = ""
	a.AuthStatusCode = ""
	a.AuthStatusCheckedAt = nil
	a.AuthStatusRetryAt = nil
	a.AuthStatusFailures = 0
	a.AuthStatusTokenHash = ""
}

func (a StoredAccount) DisplayName() string {
	if strings.TrimSpace(a.Name) != "" {
		if a.Email != nil && strings.TrimSpace(*a.Email) != "" && !strings.EqualFold(a.Name, *a.Email) {
			return fmt.Sprintf("%s (%s)", a.Name, *a.Email)
		}
		return a.Name
	}
	if a.Email != nil && strings.TrimSpace(*a.Email) != "" {
		return *a.Email
	}
	return a.ID
}

func (a StoredAccount) EmailString() string {
	if a.Email == nil {
		return ""
	}
	return strings.TrimSpace(*a.Email)
}

func (a StoredAccount) PlanString() string {
	if a.PlanType == nil || strings.TrimSpace(*a.PlanType) == "" {
		if a.IsRelay() {
			return "relay"
		}
		if a.AuthMode == AuthModeAPIKey {
			return "api_key"
		}
		return ""
	}
	return strings.TrimSpace(*a.PlanType)
}

func (a StoredAccount) WorkspaceLabel() string {
	if a.AuthData.AccountID != nil {
		ws := strings.TrimSpace(*a.AuthData.AccountID)
		if ws != "" {
			if len(ws) > 6 {
				ws = ws[len(ws)-6:]
			}
			return "ws-" + strings.ToLower(ws)
		}
	}
	return "primary"
}

type AuthData struct {
	Type         string            `json:"type"`
	Key          *string           `json:"key,omitempty"`
	AdminKey     *string           `json:"admin_key,omitempty"`
	BaseURL      string            `json:"base_url,omitempty"`
	ExtraHeaders map[string]string `json:"extra_headers,omitempty"`
	WireAPI      string            `json:"wire_api,omitempty"`
	Models       []string          `json:"models,omitempty"`
	IDToken      string            `json:"id_token,omitempty"`
	AccessToken  string            `json:"access_token,omitempty"`
	RefreshToken string            `json:"refresh_token,omitempty"`
	AccountID    *string           `json:"account_id,omitempty"`
}

type TokenData struct {
	IDToken      string  `json:"id_token"`
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	AccountID    *string `json:"account_id,omitempty"`
}

type AuthDotJson struct {
	OpenAIAPIKey *string    `json:"OPENAI_API_KEY,omitempty"`
	Tokens       *TokenData `json:"tokens,omitempty"`
	LastRefresh  *time.Time `json:"last_refresh,omitempty"`
}

func (auth *AuthDotJson) BearerToken() string {
	if auth.Tokens != nil && auth.Tokens.AccessToken != "" {
		return auth.Tokens.AccessToken
	}
	if auth.OpenAIAPIKey != nil {
		return *auth.OpenAIAPIKey
	}
	return ""
}

type IDTokenClaims struct {
	Email                 string
	Sub                   string
	ChatGPTAccountID      string
	PlanType              string
	SubscriptionExpiresAt *time.Time
	ExpiresAt             *time.Time
}

type Store struct {
	ActiveCodexInUse func() bool
	RotationSource   *AccountsStore
	SwitcherDir      string
	CodexHome        string
	// RequireOAuthGate enforces fail-closed behavior if codex_oauth_gate.json
	// is missing when evaluated.
	RequireOAuthGate bool
}

func DefaultStore() (*Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	configOverride := strings.TrimSpace(os.Getenv("QUOTASWITCH_HOME"))
	var configBase string
	if configOverride == "" {
		configBase, err = os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("resolve config directory: %w", err)
		}
	}
	accountsDir := resolveAccountsDir(configBase, configOverride)
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	return NewStore(accountsDir, codexHome), nil
}

func resolveAccountsDir(configBase, configOverride string) string {
	if configOverride != "" {
		return filepath.Join(configOverride, "codex")
	}
	return filepath.Join(configBase, "quotaswitch", "codex")
}

func NewStore(switcherDir, codexHome string) *Store {
	return &Store{
		SwitcherDir: switcherDir,
		CodexHome:   codexHome,
	}
}

func (s *Store) AccountsPath() string {
	return filepath.Join(s.SwitcherDir, "accounts.json")
}

func (s *Store) CreditLedgerPath() string {
	return filepath.Join(s.SwitcherDir, "credit_ledger.json")
}

func (s *Store) LiveAuthPath() string {
	return filepath.Join(s.CodexHome, "auth.json")
}

func (s *Store) Exists() bool {
	if s == nil {
		return false
	}
	if _, err := os.Stat(s.AccountsPath()); err == nil {
		return true
	}
	if _, err := os.Stat(s.LiveAuthPath()); err == nil {
		return true
	}
	return false
}

func (s *Store) Load() (*AccountsStore, error) {
	return s.loadIfChanged(nil)
}

func (s *Store) loadIfChanged(known *AccountsStore) (*AccountsStore, error) {
	raw, err := os.ReadFile(s.AccountsPath())
	if errors.Is(err, os.ErrNotExist) {
		return &AccountsStore{Version: 1, Accounts: []StoredAccount{}, revision: sha256.Sum256(nil)}, nil
	}
	if err != nil {
		return nil, err
	}
	revision := sha256.Sum256(raw)
	if known != nil && len(raw) != 0 && revision == known.revision {
		s.mergeAuthStatus(known)
		return known, nil
	}
	var data AccountsStore
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("invalid Codex accounts.json: %w", err)
	}
	if data.Version == 0 {
		data.Version = 1
	}
	if data.Accounts == nil {
		data.Accounts = []StoredAccount{}
	}
	data.revision = revision
	s.mergeAuthStatus(&data)
	return &data, nil
}

func (s *Store) lockAccounts() (func(), error) {
	return lockFile(filepath.Join(s.SwitcherDir, "accounts.lock"), &accountsMu)
}

func (s *Store) Save(data *AccountsStore) error {
	unlock, err := s.lockAccounts()
	if err != nil {
		return err
	}
	defer unlock()
	current, err := s.Load()
	if err != nil {
		return err
	}
	if data.revision != ([sha256.Size]byte{}) {
		if current.revision != data.revision {
			return errors.New("Codex accounts changed since loading")
		}
		previous := make(map[string]string, len(current.Accounts))
		for _, account := range current.Accounts {
			previous[account.ID] = account.AuthData.RefreshToken
		}
		refreshed := time.Now().UTC()
		for i := range data.Accounts {
			account := &data.Accounts[i]
			if token, ok := previous[account.ID]; ok && account.AuthData.RefreshToken != token {
				account.LastRefresh = &refreshed
			}
		}
	}
	if err := s.logRemovals(current, data); err != nil {
		return fmt.Errorf("record Codex removal evidence: %w", err)
	}
	return s.saveAccounts(data)
}

func (s *Store) saveAccounts(data *AccountsStore) error {
	if data.Version == 0 {
		data.Version = 1
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := backup.WriteFileAtomic(s.AccountsPath(), encoded, 0o600); err != nil {
		return err
	}
	data.revision = sha256.Sum256(encoded)
	return nil
}

func (s *Store) ReadLiveAuth() (*AuthDotJson, error) {
	raw, err := os.ReadFile(s.LiveAuthPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoLiveAuth
	}
	if err != nil {
		return nil, err
	}
	var auth AuthDotJson
	if err := json.Unmarshal(raw, &auth); err != nil {
		return nil, fmt.Errorf("invalid Codex auth.json: %w", err)
	}
	return &auth, nil
}

// ByID resolves a stored identity without interpreting a numeric ID as a position.
func (data *AccountsStore) ByID(id string) *StoredAccount {
	for i := range data.Accounts {
		if data.Accounts[i].ID == id {
			return &data.Accounts[i]
		}
	}
	return nil
}

// MatchSeat rejects a reused local ID whose provider account has changed.
// Token rotation and alias edits alone do not change the seat.
func (data *AccountsStore) MatchSeat(sample StoredAccount) *StoredAccount {
	current := data.ByID(sample.ID)
	if current == nil || !current.sameSeat(sample) {
		return nil
	}
	return current
}

func (a StoredAccount) sameSeat(b StoredAccount) bool {
	if a.ID != b.ID || a.AuthMode != b.AuthMode {
		return false
	}
	if a.AuthMode == AuthModeAPIKey {
		aOrg, bOrg := "", ""
		if a.AuthData.AccountID != nil {
			aOrg = strings.ToLower(strings.TrimSpace(*a.AuthData.AccountID))
		}
		if b.AuthData.AccountID != nil {
			bOrg = strings.ToLower(strings.TrimSpace(*b.AuthData.AccountID))
		}
		return a.AuthData.Key != nil && b.AuthData.Key != nil && *a.AuthData.Key == *b.AuthData.Key &&
			a.RelayBaseURL() == b.RelayBaseURL() &&
			aOrg == bOrg
	}
	ac, bc := ParseIDTokenClaims(a.AuthData.IDToken), ParseIDTokenClaims(b.AuthData.IDToken)
	if a.workspaceID(ac) != b.workspaceID(bc) {
		return false
	}
	if ac.Sub != "" || bc.Sub != "" {
		return ac.Sub == bc.Sub
	}
	return strings.EqualFold(ac.Email, bc.Email)
}

func (a StoredAccount) workspaceID(claims IDTokenClaims) string {
	if a.AuthData.AccountID != nil {
		if id := strings.TrimSpace(*a.AuthData.AccountID); id != "" {
			return id
		}
	}
	return claims.ChatGPTAccountID
}

// SeatDigest binds quota observations and reset operations to the provider
// identity. A local slot can outlive its workspace.
func (a StoredAccount) SeatDigest() string {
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

// CheckSelection keeps the starting sign-in distinct from the target seat.
// A concurrent sign-in to the intended target already satisfies the selection.
func (s *Store) CheckSelection(current *AccountsStore, target StoredAccount) error {
	start := s.RotationSource
	if start != nil {
		if current.ActiveAccountID == nil {
			if start.ActiveAccountID != nil {
				return ErrActiveChanged
			}
		} else if id := *current.ActiveAccountID; id != target.ID {
			if start.ActiveAccountID == nil || id != *start.ActiveAccountID {
				return ErrActiveChanged
			}
			if original := start.ByID(id); original != nil && current.MatchSeat(*original) == nil {
				return ErrActiveChanged
			}
		}
	}
	if current.MatchSeat(target) == nil {
		return ErrNotFound
	}
	return nil
}

// CheckOfficialRotationEligibility verifies that an official API-key account
// currently has valid identity-bound no-card proof, is not conflicting or
// exhausted, and has positive usable credit headroom above its safety floor.
func (s *Store) CheckOfficialRotationEligibility(data *AccountsStore, target StoredAccount, now time.Time) error {
	if target.AuthMode != AuthModeAPIKey || target.IsRelay() {
		return nil
	}
	if target.AuthData.Key == nil || strings.TrimSpace(*target.AuthData.Key) == "" {
		return errors.New("official API-key account is missing credential")
	}
	if target.SubscriptionExpiresAt == nil || !target.SubscriptionExpiresAt.After(now) {
		return errors.New("official API-key credit grant is expired or missing expiry")
	}
	if data != nil && ConflictingOfficialAPIKeyIDs(data.Accounts, now)[target.ID] {
		return errors.New("official API-key account shares billing org or key with another active account")
	}
	ledger, err := s.LoadCreditLedger()
	if err != nil {
		return err
	}
	entry, ok := ledger.Lookup(target)
	if !ok || entry.GrantUSD <= 0 {
		return errors.New("official API-key account has no verified credit grant")
	}
	if entry.Exhausted {
		return errors.New("official API-key credit balance is exhausted")
	}
	if !entry.OfficialFreeCreditAllowed(target, now) {
		return errors.New("official API-key account lacks current no-card proof for its org and credential")
	}
	if entry.UsableUSDForAccount(target, now) <= 0.004 {
		return errors.New("official API-key account is at or below its safety floor")
	}
	return nil
}

// ActivateAccount commits the latest credentials for the selected ID under the
// same lock as roster changes and single-use token refreshes.
func (s *Store) ActivateAccount(sample StoredAccount, now time.Time) (StoredAccount, error) {
	return s.activateAccount(sample, now, false)
}

// ActivateRotationAccount commits the selected rotation target under the
// accounts lock after re-verifying identity, proof, and budget for official
// API-key accounts.
func (s *Store) ActivateRotationAccount(sample StoredAccount, now time.Time) (StoredAccount, error) {
	return s.activateAccount(sample, now, true)
}

func (s *Store) activateAccount(sample StoredAccount, now time.Time, requireOfficialFreeCredit bool) (StoredAccount, error) {
	unlock, err := s.lockAccounts()
	if err != nil {
		return StoredAccount{}, err
	}
	defer unlock()
	data, err := s.Load()
	if err != nil {
		return StoredAccount{}, err
	}
	if err := s.CheckSelection(data, sample); err != nil {
		return StoredAccount{}, err
	}
	if _, err := s.syncActiveLocked(data, now); err != nil {
		return StoredAccount{}, err
	}
	if err := s.CheckSelection(data, sample); err != nil {
		return StoredAccount{}, err
	}
	target := data.ByID(sample.ID)
	if target.AuthMode == AuthModeChatGPT && TokenExpiresWithin(target.AuthData.AccessToken, now, 0) {
		return StoredAccount{}, errors.New("Codex access token expired before activation")
	}
	if requireOfficialFreeCredit {
		if err := s.CheckOfficialRotationEligibility(data, *target, now); err != nil {
			return StoredAccount{}, err
		}
	}
	// Commit the roster first so a failed save cannot switch only auth.json.
	previousID, previousUse := data.ActiveAccountID, target.LastUsedAt
	ts := now.UTC()
	target.LastUsedAt = &ts
	data.ActiveAccountID = &target.ID
	if err := s.saveAccounts(data); err != nil {
		return StoredAccount{}, err
	}
	if err := s.WriteLiveAuth(*target, now); err != nil {
		data.ActiveAccountID, target.LastUsedAt = previousID, previousUse
		return StoredAccount{}, errors.Join(&os.PathError{Op: "could not write", Path: s.LiveAuthPath(), Err: err}, s.saveAccounts(data))
	}
	return *target, nil
}

func (s *Store) WriteLiveAuth(account StoredAccount, now time.Time) error {
	var doc AuthDotJson
	switch account.AuthMode {
	case AuthModeAPIKey:
		if account.AuthData.Key == nil || strings.TrimSpace(*account.AuthData.Key) == "" {
			return errors.New("Codex API key account has an empty key")
		}
		key := *account.AuthData.Key
		doc.OpenAIAPIKey = &key
	default:
		if strings.TrimSpace(account.AuthData.AccessToken) == "" || strings.TrimSpace(account.AuthData.RefreshToken) == "" {
			return ErrMissingTokens
		}
		ts := now.UTC()
		doc.Tokens = &TokenData{
			IDToken:      account.AuthData.IDToken,
			AccessToken:  account.AuthData.AccessToken,
			RefreshToken: account.AuthData.RefreshToken,
			AccountID:    account.AuthData.AccountID,
		}
		doc.LastRefresh = &ts
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := backup.WriteFileAtomic(s.LiveAuthPath(), encoded, 0o600); err != nil {
		return err
	}
	s.recordOwnLiveAuthWrite(encoded, now)
	return nil
}

// LoadSynced rejects malformed input before waiting on the refresh lock.
// Reuse the decoded roster only if its revision still matches under lock.
func (s *Store) LoadSynced(now time.Time) (*AccountsStore, error) {
	data, err := s.Load()
	if err != nil {
		return nil, err
	}
	unlock, err := s.lockAccounts()
	if err != nil {
		return data, nil
	}
	defer unlock()
	current, err := s.loadIfChanged(data)
	if err != nil {
		return data, nil
	}
	_, _ = s.syncActiveLocked(current, now)
	return current, nil
}

// SyncActiveFromLiveAuth reconciles single-use refresh tokens rotated by Codex
// in ~/.codex/auth.json back into the selected Codex accounts.json store.
func (s *Store) SyncActiveFromLiveAuth(data *AccountsStore, now time.Time) (bool, error) {
	unlock, err := s.lockAccounts()
	if err != nil {
		return false, err
	}
	defer unlock()
	current, err := s.Load()
	if err != nil {
		return false, err
	}
	*data = *current
	return s.syncActiveLocked(data, now)
}

func (s *Store) syncActiveLocked(data *AccountsStore, now time.Time) (bool, error) {
	live, err := s.ReadLiveAuth()
	if err != nil {
		if errors.Is(err, ErrNoLiveAuth) {
			return false, nil
		}
		return false, err
	}
	if live.Tokens == nil || strings.TrimSpace(live.Tokens.AccessToken) == "" {
		return false, nil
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
		return false, nil
	}

	changed := false
	acct := &data.Accounts[idx]
	tokensDiffer := acct.AuthData.AccessToken != live.Tokens.AccessToken ||
		(live.Tokens.RefreshToken != "" && acct.AuthData.RefreshToken != live.Tokens.RefreshToken) ||
		(live.Tokens.IDToken != "" && acct.AuthData.IDToken != live.Tokens.IDToken)
	if tokensDiffer && !olderLiveTokens(live, acct, liveClaims) {
		acct.LastRefresh = live.LastRefresh
		if acct.LastRefresh == nil {
			ts := now.UTC()
			acct.LastRefresh = &ts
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
		changed = true
	}

	if data.ActiveAccountID == nil || *data.ActiveAccountID != acct.ID {
		id := acct.ID
		data.ActiveAccountID = &id
		ts := now.UTC()
		acct.LastUsedAt = &ts
		changed = true
	}

	if changed {
		if err := s.saveAccounts(data); err != nil {
			return false, err
		}
	}
	return changed, nil
}

func olderLiveTokens(live *AuthDotJson, acct *StoredAccount, liveClaims IDTokenClaims) bool {
	if live.LastRefresh != nil && acct.LastRefresh != nil && live.LastRefresh.Before(*acct.LastRefresh) {
		return true
	}
	liveExpiry := ParseIDTokenClaims(live.Tokens.AccessToken).ExpiresAt
	storedExpiry := ParseIDTokenClaims(acct.AuthData.AccessToken).ExpiresAt
	if liveExpiry != nil && storedExpiry != nil && !liveExpiry.Equal(*storedExpiry) {
		return liveExpiry.Before(*storedExpiry)
	}
	idExpiry := ParseIDTokenClaims(acct.AuthData.IDToken).ExpiresAt
	if liveClaims.ExpiresAt != nil && idExpiry != nil && !liveClaims.ExpiresAt.Equal(*idExpiry) {
		return liveClaims.ExpiresAt.Before(*idExpiry)
	}
	if live.LastRefresh == nil {
		return false
	}
	if acct.LastRefresh != nil {
		return live.LastRefresh.Equal(*acct.LastRefresh)
	}
	return acct.LastUsedAt != nil && live.LastRefresh.Before(*acct.LastUsedAt)
}

const refreshLockTimeout = 30 * time.Second

var seatRefreshLocks sync.Map

func (s *Store) lockSeatRefresh(seatKey string) (func(), error) {
	if seatKey == "" {
		seatKey = "default"
	}
	muKey := filepath.Clean(s.SwitcherDir) + "\x00" + seatKey
	val, _ := seatRefreshLocks.LoadOrStore(muKey, new(sync.Mutex))
	mu := val.(*sync.Mutex)
	lockPath := filepath.Join(s.SwitcherDir, "locks", seatKey+".lock")
	return lockFile(lockPath, mu)
}

type RefreshAccountOptions struct {
	ExpectedSeat     *StoredAccount
	AccountID        string
	OAuth            OAuthConfig
	Force            bool
	RetryRejected    bool
	Now              time.Time
	PreviousAccess   string
	PreviousRefresh  string
	ActiveCodexInUse func() bool
	Verify           func(ctx context.Context, candidate StoredAccount) error
}

var authStatusMu sync.Mutex

type authStatusRecord struct {
	Status    string     `json:"status,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	Code      string     `json:"code,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	RetryAt   *time.Time `json:"retry_at,omitempty"`
	Failures  int        `json:"failures,omitempty"`
	TokenHash string     `json:"token_hash,omitempty"`
}

type authStatusFile struct {
	Version  int                         `json:"version"`
	Accounts map[string]authStatusRecord `json:"accounts,omitempty"`
}

func (s *Store) AuthStatusPath() string {
	return filepath.Join(s.SwitcherDir, "auth_status.json")
}

func (s *Store) lockAuthStatus() (func(), error) {
	return lockFile(filepath.Join(s.SwitcherDir, "auth_status.lock"), &authStatusMu)
}

func (s *Store) loadAuthStatusFile() (*authStatusFile, error) {
	raw, err := os.ReadFile(s.AuthStatusPath())
	if errors.Is(err, os.ErrNotExist) {
		return &authStatusFile{Version: 1, Accounts: map[string]authStatusRecord{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var file authStatusFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("invalid Codex auth_status.json: %w", err)
	}
	if file.Version == 0 {
		file.Version = 1
	}
	if file.Accounts == nil {
		file.Accounts = map[string]authStatusRecord{}
	}
	return &file, nil
}

func (s *Store) saveAuthStatusFile(file *authStatusFile) error {
	if file.Version == 0 {
		file.Version = 1
	}
	encoded, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return backup.WriteFileAtomic(s.AuthStatusPath(), encoded, 0o600)
}

func (s *Store) mergeAuthStatus(data *AccountsStore) {
	if data == nil || len(data.Accounts) == 0 {
		return
	}
	file, err := s.loadAuthStatusFile()
	if err != nil || len(file.Accounts) == 0 {
		return
	}
	for i := range data.Accounts {
		acct := &data.Accounts[i]
		rec, ok := file.Accounts[acct.ID]
		if !ok || strings.TrimSpace(rec.Status) == "" {
			continue
		}
		curHash := authTokenFingerprint(acct.AuthData.RefreshToken)
		if rec.TokenHash != "" && rec.TokenHash != curHash {
			continue
		}
		if acct.AuthStatus != "" && acct.AuthStatusMatchesCurrentToken() &&
			acct.AuthStatusCheckedAt != nil && rec.CheckedAt != nil &&
			rec.CheckedAt.Before(*acct.AuthStatusCheckedAt) {
			continue
		}
		acct.AuthStatus = rec.Status
		acct.AuthStatusReason = rec.Reason
		acct.AuthStatusCode = rec.Code
		acct.AuthStatusCheckedAt = rec.CheckedAt
		acct.AuthStatusRetryAt = rec.RetryAt
		acct.AuthStatusFailures = rec.Failures
		acct.AuthStatusTokenHash = rec.TokenHash
	}
}

func authStatusRecordFromAccount(acct StoredAccount) authStatusRecord {
	return authStatusRecord{
		Status:    acct.AuthStatus,
		Reason:    acct.AuthStatusReason,
		Code:      acct.AuthStatusCode,
		CheckedAt: acct.AuthStatusCheckedAt,
		RetryAt:   acct.AuthStatusRetryAt,
		Failures:  acct.AuthStatusFailures,
		TokenHash: acct.AuthStatusTokenHash,
	}
}

func (s *Store) saveAuthStatusRecord(accountID string, rec authStatusRecord) error {
	unlock, err := s.lockAuthStatus()
	if err != nil {
		return err
	}
	defer unlock()
	file, err := s.loadAuthStatusFile()
	if err != nil {
		file = &authStatusFile{Version: 1, Accounts: map[string]authStatusRecord{}}
	}
	if strings.TrimSpace(rec.Status) == "" {
		delete(file.Accounts, accountID)
	} else {
		file.Accounts[accountID] = rec
	}
	return s.saveAuthStatusFile(file)
}

func (s *Store) deleteAuthStatus(accountID string) error {
	unlock, err := s.lockAuthStatus()
	if err != nil {
		return err
	}
	defer unlock()
	file, err := s.loadAuthStatusFile()
	if err != nil {
		return nil
	}
	if _, ok := file.Accounts[accountID]; !ok {
		return nil
	}
	delete(file.Accounts, accountID)
	return s.saveAuthStatusFile(file)
}

func (s *Store) recordAuthStatusError(accountID, tokenHash string, recordErr error, now time.Time) error {
	unlock, err := s.lockAuthStatus()
	if err != nil {
		return err
	}
	defer unlock()
	file, err := s.loadAuthStatusFile()
	if err != nil {
		file = &authStatusFile{Version: 1, Accounts: map[string]authStatusRecord{}}
	}
	status, reason, retryAt := AuthStatusForErrorAt(recordErr, now)
	prev := file.Accounts[accountID]
	prevFailures := 0
	if (prev.TokenHash == "" || prev.TokenHash == tokenHash) && prev.Status == status {
		prevFailures = prev.Failures
	}
	code := ""
	var rErr *RefreshError
	if errors.As(recordErr, &rErr) {
		code = rErr.Code
		if status == AuthStatusTransient && rErr.RetryAfter <= 0 {
			nextBackoff := transientBackoffDuration(prevFailures + 1)
			if rErr.Status == http.StatusTooManyRequests && nextBackoff < defaultRateLimitBackoff {
				nextBackoff = defaultRateLimitBackoff
			}
			t := now.UTC().Add(nextBackoff)
			retryAt = &t
			if rErr.Status == http.StatusTooManyRequests {
				reason = fmt.Sprintf("rate limited (HTTP 429); retry after %s", t.Format(time.RFC3339))
			} else if rErr.Status > 0 {
				reason = fmt.Sprintf("refresh temporarily unavailable (HTTP %d); retry after %s", rErr.Status, t.Format(time.RFC3339))
			} else {
				reason = fmt.Sprintf("refresh temporarily unavailable; retry after %s", t.Format(time.RFC3339))
			}
		}
	} else if status == AuthStatusTransient {
		var httpErr *usage.HTTPError
		if !(errors.As(recordErr, &httpErr) && httpErr.RetryAfter > 0) {
			nextBackoff := transientBackoffDuration(prevFailures + 1)
			t := now.UTC().Add(nextBackoff)
			retryAt = &t
		}
	}
	ts := now.UTC()
	rec := authStatusRecord{
		Status:    strings.TrimSpace(status),
		Reason:    strings.TrimSpace(reason),
		Code:      strings.TrimSpace(code),
		CheckedAt: &ts,
		TokenHash: tokenHash,
	}
	if retryAt != nil {
		rt := retryAt.UTC()
		rec.RetryAt = &rt
	}
	if rec.Status == AuthStatusValid || rec.Status == AuthStatusQuotaExhausted {
		rec.Failures = 0
		rec.Code = ""
		rec.RetryAt = nil
	} else if prev.Status == AuthStatusInvalid && (prev.TokenHash == "" || prev.TokenHash == tokenHash) && status != AuthStatusInvalid {
		// Once a seat is invalid for its current refresh token, transient/other
		// failed checks must never downgrade invalid to transient/expired.
		rec.Status = AuthStatusInvalid
		rec.RetryAt = nil
		rec.Failures = prev.Failures
		if strings.TrimSpace(prev.Code) != "" {
			rec.Code = prev.Code
		}
		if strings.TrimSpace(prev.Reason) != "" {
			rec.Reason = prev.Reason
		}
	} else if rec.Status == AuthStatusTransient {
		rec.Failures = prevFailures + 1
	} else if rec.Status == AuthStatusInvalid {
		if isPermanentOAuthCode(rec.Code) || errors.Is(recordErr, ErrIdentityMismatch) || errors.Is(recordErr, ErrMissingTokens) {
			rec.Failures = max(prevFailures+1, 2)
		} else {
			rec.Failures = prevFailures + 1
		}
	}
	file.Accounts[accountID] = rec
	return s.saveAuthStatusFile(file)
}

// UpdateAuthStatus records the last provider check in auth_status.json without
// mutating accounts.json or its optimistic concurrency revision.
func (s *Store) UpdateAuthStatus(accountID, status, reason string, checkedAt time.Time, retryAt *time.Time) error {
	data, err := s.Load()
	if err != nil {
		return err
	}
	acct := data.ByID(accountID)
	if acct == nil {
		return ErrNotFound
	}
	tokenHash := authTokenFingerprint(acct.AuthData.RefreshToken)
	unlock, err := s.lockAuthStatus()
	if err != nil {
		return err
	}
	defer unlock()
	file, err := s.loadAuthStatusFile()
	if err != nil {
		file = &authStatusFile{Version: 1, Accounts: map[string]authStatusRecord{}}
	}
	trimmedStatus := strings.TrimSpace(status)
	prev := file.Accounts[accountID]
	prevMatchesToken := prev.TokenHash == "" || prev.TokenHash == tokenHash
	currentlyInvalid := acct.IsAuthInvalid() || (prev.Status == AuthStatusInvalid && prevMatchesToken)
	prevFailures := 0
	if prevMatchesToken && prev.Status == trimmedStatus {
		prevFailures = prev.Failures
	}
	ts := checkedAt.UTC()
	rec := authStatusRecord{
		Status:    trimmedStatus,
		Reason:    strings.TrimSpace(reason),
		CheckedAt: &ts,
		TokenHash: tokenHash,
	}
	if retryAt != nil {
		rt := retryAt.UTC()
		rec.RetryAt = &rt
	}
	if rec.Status == AuthStatusValid || rec.Status == AuthStatusQuotaExhausted {
		rec.Failures = 0
		rec.Code = ""
		rec.RetryAt = nil
	} else if currentlyInvalid {
		// Preserve durable AuthStatusInvalid bound to the current refresh-token
		// hash on any failed provider check; only a verified success or new
		// credentials may clear invalid.
		rec.Status = AuthStatusInvalid
		rec.RetryAt = nil
		if trimmedStatus == AuthStatusInvalid {
			rec.Failures = max(prev.Failures, acct.AuthStatusFailures, 1) + 1
		} else {
			rec.Failures = max(prev.Failures, acct.AuthStatusFailures)
		}
		if prevMatchesToken && strings.TrimSpace(prev.Code) != "" {
			rec.Code = prev.Code
		} else if acct.AuthStatusMatchesCurrentToken() {
			rec.Code = acct.AuthStatusCode
		}
		if trimmedStatus != AuthStatusInvalid || rec.Reason == "" {
			switch {
			case prevMatchesToken && strings.TrimSpace(prev.Reason) != "":
				rec.Reason = prev.Reason
			case acct.AuthStatusMatchesCurrentToken() && strings.TrimSpace(acct.AuthStatusReason) != "":
				rec.Reason = acct.AuthStatusReason
			default:
				rec.Reason = "relogin required: provider verification failed"
			}
		}
	} else if rec.Status == AuthStatusTransient {
		rec.Failures = prevFailures + 1
	} else if rec.Status == AuthStatusInvalid {
		rec.Failures = max(prevFailures+1, 2)
	}
	file.Accounts[accountID] = rec
	return s.saveAuthStatusFile(file)
}

func applyAuthStatus(acct *StoredAccount, status, reason, code string, checkedAt time.Time, retryAt *time.Time) {
	ts := checkedAt.UTC()
	status = strings.TrimSpace(status)
	acct.AuthStatus = status
	acct.AuthStatusReason = strings.TrimSpace(reason)
	acct.AuthStatusCode = strings.TrimSpace(code)
	acct.AuthStatusCheckedAt = &ts
	if retryAt != nil {
		rt := retryAt.UTC()
		acct.AuthStatusRetryAt = &rt
	} else {
		acct.AuthStatusRetryAt = nil
	}
	if status == AuthStatusValid || status == AuthStatusQuotaExhausted {
		acct.AuthStatusFailures = 0
		acct.AuthStatusCode = ""
		acct.AuthStatusRetryAt = nil
	} else if status == AuthStatusTransient {
		acct.AuthStatusFailures++
	}
	acct.AuthStatusTokenHash = authTokenFingerprint(acct.AuthData.RefreshToken)
}

func verifyRefreshedIdentity(expected StoredAccount, refreshed TokenData, requireEvidence bool) error {
	if expected.AuthMode != AuthModeChatGPT {
		return nil
	}
	expClaims := ParseIDTokenClaims(expected.AuthData.IDToken)
	expWS := expected.workspaceID(expClaims)
	expSub := expClaims.Sub
	expEmail := expClaims.Email
	if expEmail == "" {
		expEmail = expected.EmailString()
	}

	gotClaims := ParseIDTokenClaims(refreshed.IDToken)
	gotWS := ""
	if refreshed.AccountID != nil {
		gotWS = strings.TrimSpace(*refreshed.AccountID)
	}
	if gotWS != "" && gotClaims.ChatGPTAccountID != "" && !strings.EqualFold(gotWS, gotClaims.ChatGPTAccountID) {
		return fmt.Errorf("%w: token workspace %q conflicts with account_id %q", ErrIdentityMismatch, gotClaims.ChatGPTAccountID, gotWS)
	}
	if gotWS == "" {
		gotWS = gotClaims.ChatGPTAccountID
	}
	if expWS != "" {
		if gotWS == "" {
			if requireEvidence {
				return fmt.Errorf("%w: refreshed token missing workspace identity (expected %q)", ErrIdentityMismatch, expWS)
			}
		} else if !strings.EqualFold(expWS, gotWS) {
			return fmt.Errorf("%w: expected workspace %q, got %q", ErrIdentityMismatch, expWS, gotWS)
		}
	}
	if expSub != "" {
		if gotClaims.Sub == "" {
			if requireEvidence {
				return fmt.Errorf("%w: refreshed token missing subject identity (expected %q)", ErrIdentityMismatch, expSub)
			}
		} else if expSub != gotClaims.Sub {
			return fmt.Errorf("%w: expected subject %q, got %q", ErrIdentityMismatch, expSub, gotClaims.Sub)
		}
	} else if expEmail != "" {
		if gotClaims.Email == "" {
			if requireEvidence {
				return fmt.Errorf("%w: refreshed token missing email identity (expected %q)", ErrIdentityMismatch, expEmail)
			}
		} else if !strings.EqualFold(expEmail, gotClaims.Email) {
			return fmt.Errorf("%w: expected email %q, got %q", ErrIdentityMismatch, expEmail, gotClaims.Email)
		}
	}
	if expEmail != "" && gotClaims.Email != "" && !strings.EqualFold(expEmail, gotClaims.Email) {
		return fmt.Errorf("%w: expected email %q, got %q", ErrIdentityMismatch, expEmail, gotClaims.Email)
	}
	return nil
}

// RefreshAccount serializes single-use OAuth refresh token redemption per
// stable seat identity across concurrent callers and OS processes:
// seat-lock -> reload -> recheck/cooldown -> bounded OAuth refresh ->
// identity/provider verification -> atomic save.
func (s *Store) RefreshAccount(ctx context.Context, opts RefreshAccountOptions) (StoredAccount, error) {
	if err := ctx.Err(); err != nil {
		return StoredAccount{}, err
	}
	var seatKey string
	if opts.ExpectedSeat != nil {
		seatKey = opts.ExpectedSeat.SeatDigest()
	} else {
		preview, err := s.Load()
		if err != nil {
			return StoredAccount{}, err
		}
		if acct := preview.ByID(opts.AccountID); acct != nil {
			seatKey = acct.SeatDigest()
		} else {
			return StoredAccount{}, ErrNotFound
		}
	}

	seatUnlock, err := s.lockSeatRefresh(seatKey)
	if err != nil {
		return StoredAccount{}, err
	}
	defer seatUnlock()
	if err := ctx.Err(); err != nil {
		return StoredAccount{}, err
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	readState := func() (*AccountsStore, int, StoredAccount, error) {
		unlock, err := s.lockAccounts()
		if err != nil {
			return nil, -1, StoredAccount{}, err
		}
		defer unlock()
		data, err := s.Load()
		if err != nil {
			return nil, -1, StoredAccount{}, err
		}
		if s.RotationSource != nil {
			if _, err := s.syncActiveLocked(data, now); err != nil {
				return nil, -1, StoredAccount{}, err
			}
		}
		idx := slices.IndexFunc(data.Accounts, func(account StoredAccount) bool {
			return account.ID == opts.AccountID
		})
		if idx < 0 {
			return nil, -1, StoredAccount{}, ErrNotFound
		}
		acct := data.Accounts[idx]
		if opts.ExpectedSeat != nil && !acct.sameSeat(*opts.ExpectedSeat) {
			return nil, -1, StoredAccount{}, ErrNotFound
		}
		return data, idx, acct, nil
	}

	data, _, acct, err := readState()
	if err != nil {
		return StoredAccount{}, err
	}
	if acct.AuthMode == AuthModeChatGPT {
		if gate, gateStatus := s.OAuthGate(now); gateStatus == OAuthPoolStatusDisabled || !gate.AllowsSeat(acct, now) {
			return StoredAccount{}, ErrCodexOAuthDisabled
		}
	}

	curAccess := strings.TrimSpace(acct.AuthData.AccessToken)
	curRefresh := strings.TrimSpace(acct.AuthData.RefreshToken)
	prevAccess := strings.TrimSpace(opts.PreviousAccess)
	prevRefresh := strings.TrimSpace(opts.PreviousRefresh)

	wasInvalid := acct.IsAuthInvalid()
	allowSingleInvalidRetry := opts.RetryRejected && acct.AuthStatusFailures == 1 && !isPermanentOAuthCode(acct.AuthStatusCode)
	if wasInvalid && !allowSingleInvalidRetry {
		return StoredAccount{}, &RefreshError{
			Code:        acct.AuthStatusCode,
			Description: acct.AuthStatusReason,
			Cause:       ErrRefreshRejected,
		}
	}

	accessChanged := prevAccess != "" && curAccess != "" && curAccess != prevAccess
	refreshChanged := prevRefresh != "" && curRefresh != "" && curRefresh != prevRefresh
	if !wasInvalid && (accessChanged || refreshChanged) && curAccess != "" && !NeedsRefresh("", curAccess, now) {
		return acct, nil
	}
	if !wasInvalid && !opts.Force && !NeedsRefresh(acct.AuthData.IDToken, curAccess, now) {
		return acct, nil
	}
	if acct.AuthStatusMatchesCurrentToken() && acct.AuthStatus == AuthStatusTransient && acct.AuthStatusRetryAt != nil && now.Before(*acct.AuthStatusRetryAt) {
		status := 0
		if strings.Contains(acct.AuthStatusReason, "429") || strings.Contains(strings.ToLower(acct.AuthStatusCode), "rate_limit") {
			status = http.StatusTooManyRequests
		}
		return StoredAccount{}, &RefreshError{
			Code:        acct.AuthStatusCode,
			Description: acct.AuthStatusReason,
			Status:      status,
			RetryAfter:  acct.AuthStatusRetryAt.Sub(now),
			Cause:       ErrRefreshUnavailable,
		}
	}
	if opts.ActiveCodexInUse != nil && data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID && opts.ActiveCodexInUse() {
		if curAccess != "" && !opts.Force && !TokenExpiresWithin(curAccess, now, 0) {
			return acct, nil
		}
		return StoredAccount{}, errors.New("active Codex account is in use by Codex; skipping token refresh")
	}
	if curRefresh == "" {
		if curAccess != "" && !opts.Force {
			return acct, nil
		}
		_ = s.UpdateAuthStatus(acct.ID, AuthStatusInvalid, "relogin required: missing refresh token", now, nil)
		return StoredAccount{}, ErrMissingTokens
	}

	cfg := opts.OAuth
	if cfg.Issuer == "" {
		cfg = DefaultOAuthConfig()
	}
	refreshCtx, cancel := context.WithTimeout(ctx, refreshLockTimeout)
	refreshed, refreshErr := RefreshTokens(refreshCtx, cfg, curRefresh)
	cancel()

	persistError := func(recordErr error, preserveTokens *TokenData) error {
		tokenHash := authTokenFingerprint(curRefresh)
		var invalidReason string
		if wasInvalid {
			st, reason, _ := AuthStatusForErrorAt(recordErr, now)
			if st == AuthStatusInvalid && strings.TrimSpace(reason) != "" {
				invalidReason = strings.TrimSpace(reason)
			} else if strings.TrimSpace(reason) != "" {
				invalidReason = "relogin required: recovery verification failed (" + strings.TrimSpace(reason) + ")"
			} else {
				invalidReason = "relogin required: recovery verification failed"
			}
		}
		if preserveTokens != nil {
			unlock, lErr := s.lockAccounts()
			if lErr != nil {
				return recordErr
			}
			latest, lErr := s.Load()
			if lErr == nil {
				latestIdx := slices.IndexFunc(latest.Accounts, func(account StoredAccount) bool {
					return account.ID == opts.AccountID
				})
				if latestIdx >= 0 {
					target := &latest.Accounts[latestIdx]
					if strings.TrimSpace(target.AuthData.RefreshToken) == curRefresh {
						target.AuthData.AccessToken = strings.TrimSpace(preserveTokens.AccessToken)
						target.AuthData.RefreshToken = preserveTokens.RefreshToken
						if preserveTokens.IDToken != "" {
							target.AuthData.IDToken = preserveTokens.IDToken
						}
						if preserveTokens.AccountID != nil && strings.TrimSpace(*preserveTokens.AccountID) != "" {
							val := strings.TrimSpace(*preserveTokens.AccountID)
							target.AuthData.AccountID = &val
						}
						ts := now.UTC()
						target.LastRefresh = &ts
						tokenHash = authTokenFingerprint(target.AuthData.RefreshToken)
						if wasInvalid {
							target.AuthStatus = AuthStatusInvalid
							target.AuthStatusReason = invalidReason
							target.AuthStatusCode = ""
							target.AuthStatusCheckedAt = &ts
							target.AuthStatusRetryAt = nil
							target.AuthStatusFailures = 2
							target.AuthStatusTokenHash = tokenHash
						}
						if saveErr := s.saveAccounts(latest); saveErr != nil {
							unlock()
							return errors.Join(recordErr, saveErr)
						}
						if latest.ActiveAccountID != nil && *latest.ActiveAccountID == target.ID {
							_ = s.WriteLiveAuth(*target, now)
						}
					}
				}
			}
			unlock()
		}
		if wasInvalid {
			ts := now.UTC()
			code := ""
			var rErr *RefreshError
			if errors.As(recordErr, &rErr) && isPermanentOAuthCode(rErr.Code) {
				code = strings.TrimSpace(rErr.Code)
			}
			rec := authStatusRecord{
				Status:    AuthStatusInvalid,
				Reason:    invalidReason,
				Code:      code,
				CheckedAt: &ts,
				Failures:  2,
				TokenHash: tokenHash,
			}
			if saveErr := s.saveAuthStatusRecord(opts.AccountID, rec); saveErr != nil {
				return errors.Join(recordErr, saveErr)
			}
			return recordErr
		}
		if saveErr := s.recordAuthStatusError(opts.AccountID, tokenHash, recordErr, now); saveErr != nil {
			return errors.Join(recordErr, saveErr)
		}
		return recordErr
	}

	if refreshErr != nil {
		var rejection *RefreshError
		if errors.As(refreshErr, &rejection) && rejection.Evidence != nil {
			if err := s.RecordAuthEvent(AuthEvent{AccountID: acct.ID, Source: "refresh", At: now, AuthEvidence: *rejection.Evidence}); err != nil {
				return StoredAccount{}, ErrAuthEvidence
			}
		}
		return StoredAccount{}, persistError(refreshErr, nil)
	}

	if idErr := verifyRefreshedIdentity(acct, refreshed, wasInvalid); idErr != nil {
		return StoredAccount{}, persistError(idErr, nil)
	}
	if opts.ExpectedSeat != nil {
		if idErr := verifyRefreshedIdentity(*opts.ExpectedSeat, refreshed, wasInvalid); idErr != nil {
			return StoredAccount{}, persistError(idErr, nil)
		}
	}

	candidate := acct
	candidate.AuthData.AccessToken = strings.TrimSpace(refreshed.AccessToken)
	candidate.AuthData.RefreshToken = refreshed.RefreshToken
	if refreshed.IDToken != "" {
		candidate.AuthData.IDToken = refreshed.IDToken
	}
	if refreshed.AccountID != nil && strings.TrimSpace(*refreshed.AccountID) != "" {
		val := strings.TrimSpace(*refreshed.AccountID)
		candidate.AuthData.AccountID = &val
	}
	if opts.ExpectedSeat != nil && !candidate.sameSeat(*opts.ExpectedSeat) {
		return StoredAccount{}, persistError(ErrIdentityMismatch, nil)
	}

	verified := false
	if opts.Verify != nil {
		if vErr := opts.Verify(ctx, candidate); vErr != nil {
			if errors.Is(vErr, ErrIdentityMismatch) {
				return StoredAccount{}, persistError(vErr, nil)
			}
			// Preserve rotated single-use refresh token for same identity,
			// but never restore valid status or eligibility on failed verify.
			return StoredAccount{}, persistError(vErr, &refreshed)
		}
		verified = true
	}

	unlock, err := s.lockAccounts()
	if err != nil {
		return StoredAccount{}, err
	}
	defer unlock()
	latest, err := s.Load()
	if err != nil {
		return StoredAccount{}, err
	}
	latestIdx := slices.IndexFunc(latest.Accounts, func(account StoredAccount) bool {
		return account.ID == opts.AccountID
	})
	if latestIdx < 0 {
		return StoredAccount{}, ErrNotFound
	}
	if opts.ExpectedSeat != nil && !latest.Accounts[latestIdx].sameSeat(*opts.ExpectedSeat) {
		return StoredAccount{}, ErrNotFound
	}
	if verified {
		applyAuthStatus(&latest.Accounts[latestIdx], AuthStatusValid, "OAuth recovery verified", "", now, nil)
		latest.Accounts[latestIdx].AuthStatusTokenHash = authTokenFingerprint(refreshed.RefreshToken)
	} else if wasInvalid || latest.Accounts[latestIdx].IsAuthInvalid() {
		// Keep persisted invalid status bound to the rotated refresh token until
		// a fresh provider check verifies the seat; never restore eligibility on
		// token refresh alone.
		ts := now.UTC()
		latest.Accounts[latestIdx].AuthStatus = AuthStatusInvalid
		latest.Accounts[latestIdx].AuthStatusReason = "relogin required: refreshed token awaiting provider verification"
		latest.Accounts[latestIdx].AuthStatusCode = ""
		latest.Accounts[latestIdx].AuthStatusCheckedAt = &ts
		latest.Accounts[latestIdx].AuthStatusRetryAt = nil
		latest.Accounts[latestIdx].AuthStatusFailures = 2
		latest.Accounts[latestIdx].AuthStatusTokenHash = authTokenFingerprint(refreshed.RefreshToken)
	} else {
		latest.Accounts[latestIdx].AuthStatusRetryAt = nil
		latest.Accounts[latestIdx].AuthStatusFailures = 0
		latest.Accounts[latestIdx].AuthStatusCode = ""
		latest.Accounts[latestIdx].AuthStatusTokenHash = authTokenFingerprint(refreshed.RefreshToken)
		if latest.Accounts[latestIdx].AuthStatus == AuthStatusTransient {
			latest.Accounts[latestIdx].AuthStatus = AuthStatusExpired
			latest.Accounts[latestIdx].AuthStatusReason = "refreshed; awaiting provider verification"
			ts := now.UTC()
			latest.Accounts[latestIdx].AuthStatusCheckedAt = &ts
		}
	}
	updated, err := s.persistRefreshedAccountLocked(latest, latestIdx, refreshed, curRefresh, now)
	if err == nil {
		_ = s.saveAuthStatusRecord(updated.ID, authStatusRecordFromAccount(updated))
	}
	return updated, err
}

func (s *Store) PersistRefreshedAccount(account StoredAccount, previousToken string, now time.Time) error {
	unlock, err := s.lockAccounts()
	if err != nil {
		return err
	}
	defer unlock()
	data, err := s.Load()
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(data.Accounts, func(stored StoredAccount) bool {
		return stored.ID == account.ID
	})
	if idx < 0 {
		return ErrNotFound
	}
	_, err = s.persistRefreshedAccountLocked(data, idx, TokenData{
		IDToken:      account.AuthData.IDToken,
		AccessToken:  account.AuthData.AccessToken,
		RefreshToken: account.AuthData.RefreshToken,
		AccountID:    account.AuthData.AccountID,
	}, previousToken, now)
	return err
}

func (s *Store) persistRefreshedAccountLocked(data *AccountsStore, idx int, refreshed TokenData, previousToken string, now time.Time) (StoredAccount, error) {
	acct := &data.Accounts[idx]
	if strings.TrimSpace(acct.AuthData.RefreshToken) != previousToken {
		return StoredAccount{}, errors.New("Codex account credentials changed during refresh")
	}
	acct.AuthData.AccessToken = strings.TrimSpace(refreshed.AccessToken)
	acct.AuthData.RefreshToken = refreshed.RefreshToken
	if refreshed.IDToken != "" {
		acct.AuthData.IDToken = refreshed.IDToken
	}
	if refreshed.AccountID != nil && strings.TrimSpace(*refreshed.AccountID) != "" {
		val := strings.TrimSpace(*refreshed.AccountID)
		acct.AuthData.AccountID = &val
	}
	if claims := ParseIDTokenClaims(acct.AuthData.IDToken); claims.PlanType != "" || claims.SubscriptionExpiresAt != nil {
		if claims.PlanType != "" {
			v := claims.PlanType
			acct.PlanType = &v
		}
		if claims.SubscriptionExpiresAt != nil {
			acct.SubscriptionExpiresAt = claims.SubscriptionExpiresAt
		}
	}
	ts := now.UTC()
	acct.LastRefresh = &ts
	if err := s.saveAccounts(data); err != nil {
		return StoredAccount{}, err
	}
	if data.ActiveAccountID != nil && *data.ActiveAccountID == acct.ID {
		if err := s.WriteLiveAuth(*acct, now); err != nil {
			return StoredAccount{}, err
		}
	}
	return *acct, nil
}

func matchStoredAccountIndex(data *AccountsStore, claims IDTokenClaims, accountID string) int {
	if data.ActiveAccountID != nil {
		for i := range data.Accounts {
			a := data.Accounts[i]
			if a.ID == *data.ActiveAccountID && sameIdentity(a, claims, accountID) {
				return i
			}
		}
	}
	for i := range data.Accounts {
		if sameIdentity(data.Accounts[i], claims, accountID) {
			return i
		}
	}
	return -1
}

func sameIdentity(a StoredAccount, claims IDTokenClaims, accountID string) bool {
	if a.AuthMode != AuthModeChatGPT {
		return false
	}
	storedClaims := ParseIDTokenClaims(a.AuthData.IDToken)
	storedAcctID := a.workspaceID(storedClaims)
	if accountID != "" && storedAcctID != "" && accountID != storedAcctID {
		return false
	}
	if claims.Sub != "" && storedClaims.Sub != "" {
		return claims.Sub == storedClaims.Sub
	}
	if claims.Email != "" && a.EmailString() != "" {
		return strings.EqualFold(claims.Email, a.EmailString())
	}
	return false
}

func (s *Store) UpsertTokens(tokens TokenData, alias string, activate bool, now time.Time) (*StoredAccount, bool, error) {
	unlock, err := s.lockAccounts()
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	return s.upsertTokens(tokens, alias, activate, now)
}

func (s *Store) upsertTokens(tokens TokenData, alias string, activate bool, now time.Time) (*StoredAccount, bool, error) {
	if strings.TrimSpace(tokens.AccessToken) == "" || strings.TrimSpace(tokens.RefreshToken) == "" {
		return nil, false, ErrMissingTokens
	}
	data, err := s.Load()
	if err != nil {
		return nil, false, err
	}
	claims := ParseIDTokenClaims(tokens.IDToken)
	acctID := ""
	if tokens.AccountID != nil && strings.TrimSpace(*tokens.AccountID) != "" {
		acctID = strings.TrimSpace(*tokens.AccountID)
	} else if claims.ChatGPTAccountID != "" {
		acctID = claims.ChatGPTAccountID
	}
	var acctIDPtr *string
	if acctID != "" {
		v := acctID
		acctIDPtr = &v
	}

	idx := matchStoredAccountIndex(data, claims, acctID)
	ts := now.UTC()
	added := false
	if idx >= 0 {
		acct := &data.Accounts[idx]
		acct.AuthMode = AuthModeChatGPT
		acct.AuthData = AuthData{
			Type:         AuthModeChatGPT,
			IDToken:      tokens.IDToken,
			AccessToken:  tokens.AccessToken,
			RefreshToken: tokens.RefreshToken,
			AccountID:    acctIDPtr,
		}
		if strings.TrimSpace(alias) != "" {
			acct.Name = uniqueName(data.Accounts, strings.TrimSpace(alias), acct.ID)
		}
		if claims.Email != "" {
			v := claims.Email
			acct.Email = &v
		}
		if claims.PlanType != "" {
			v := claims.PlanType
			acct.PlanType = &v
		}
		if claims.SubscriptionExpiresAt != nil {
			acct.SubscriptionExpiresAt = claims.SubscriptionExpiresAt
		}
		if activate {
			id := acct.ID
			data.ActiveAccountID = &id
			acct.LastUsedAt = &ts
		}
	} else {
		added = true
		id := newUUID()
		baseName := strings.TrimSpace(alias)
		if baseName == "" {
			baseName = claims.Email
		}
		if baseName == "" && acctID != "" {
			suffix := acctID
			if len(suffix) > 8 {
				suffix = suffix[len(suffix)-8:]
			}
			baseName = fmt.Sprintf("Codex (%s)", suffix)
		}
		if baseName == "" {
			baseName = "Codex account"
		}
		var emailPtr, planPtr *string
		if claims.Email != "" {
			v := claims.Email
			emailPtr = &v
		}
		if claims.PlanType != "" {
			v := claims.PlanType
			planPtr = &v
		}
		var lastUsed *time.Time
		if activate {
			lastUsed = &ts
		}
		newAcct := StoredAccount{
			ID:                    id,
			Name:                  uniqueName(data.Accounts, baseName, id),
			Email:                 emailPtr,
			PlanType:              planPtr,
			SubscriptionExpiresAt: claims.SubscriptionExpiresAt,
			AuthMode:              AuthModeChatGPT,
			AuthData: AuthData{
				Type:         AuthModeChatGPT,
				IDToken:      tokens.IDToken,
				AccessToken:  tokens.AccessToken,
				RefreshToken: tokens.RefreshToken,
				AccountID:    acctIDPtr,
			},
			CreatedAt:  ts,
			LastUsedAt: lastUsed,
		}
		data.Accounts = append(data.Accounts, newAcct)
		idx = len(data.Accounts) - 1
		if activate {
			activeID := newAcct.ID
			data.ActiveAccountID = &activeID
		}
	}

	data.Accounts[idx].LastRefresh = &ts
	data.Accounts[idx].LastLoginAt = &ts
	applyAuthStatus(&data.Accounts[idx], AuthStatusValid, "signed in", "", ts, nil)
	if err := s.saveAccounts(data); err != nil {
		return nil, false, err
	}
	_ = s.saveAuthStatusRecord(data.Accounts[idx].ID, authStatusRecordFromAccount(data.Accounts[idx]))
	if activate {
		if err := s.WriteLiveAuth(data.Accounts[idx], now); err != nil {
			return nil, false, err
		}
	}
	result := data.Accounts[idx]
	return &result, added, nil
}

func (s *Store) AddFromLiveAuth(alias string, now time.Time) (*StoredAccount, bool, error) {
	unlock, err := s.lockAccounts()
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	live, err := s.ReadLiveAuth()
	if err != nil {
		return nil, false, err
	}
	if live.Tokens != nil && strings.TrimSpace(live.Tokens.AccessToken) != "" {
		return s.upsertTokens(*live.Tokens, alias, true, now)
	}
	if live.OpenAIAPIKey != nil && strings.TrimSpace(*live.OpenAIAPIKey) != "" {
		data, err := s.Load()
		if err != nil {
			return nil, false, err
		}
		key := strings.TrimSpace(*live.OpenAIAPIKey)
		for i := range data.Accounts {
			if data.Accounts[i].AuthMode == AuthModeAPIKey && data.Accounts[i].AuthData.Key != nil && *data.Accounts[i].AuthData.Key == key {
				id := data.Accounts[i].ID
				data.ActiveAccountID = &id
				if strings.TrimSpace(alias) != "" {
					data.Accounts[i].Name = uniqueName(data.Accounts, strings.TrimSpace(alias), id)
				}
				if err := s.saveAccounts(data); err != nil {
					return nil, false, err
				}
				acct := data.Accounts[i]
				return &acct, false, nil
			}
		}
		ts := now.UTC()
		id := newUUID()
		name := strings.TrimSpace(alias)
		if name == "" {
			name = "API Key account"
		}
		plan := "api_key"
		newAcct := StoredAccount{
			ID:       id,
			Name:     uniqueName(data.Accounts, name, id),
			PlanType: &plan,
			AuthMode: AuthModeAPIKey,
			AuthData: AuthData{
				Type: AuthModeAPIKey,
				Key:  &key,
			},
			CreatedAt:  ts,
			LastUsedAt: &ts,
		}
		data.Accounts = append(data.Accounts, newAcct)
		data.ActiveAccountID = &id
		if err := s.saveAccounts(data); err != nil {
			return nil, false, err
		}
		return &newAcct, true, nil
	}
	return nil, false, ErrNoLiveAuth
}

func Resolve(data *AccountsStore, query string) (*StoredAccount, error) {
	if data == nil || len(data.Accounts) == 0 {
		return nil, ErrNoAccounts
	}
	q := strings.TrimSpace(query)
	if q == "-" {
		active := ""
		if data.ActiveAccountID != nil {
			active = *data.ActiveAccountID
		}
		var candidates []StoredAccount
		for _, a := range data.Accounts {
			if a.ID != active && a.LastUsedAt != nil {
				candidates = append(candidates, a)
			}
		}
		if len(candidates) == 0 {
			for _, a := range data.Accounts {
				if a.ID != active {
					cp := a
					return &cp, nil
				}
			}
			return nil, ErrNotFound
		}
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].LastUsedAt.After(*candidates[j].LastUsedAt)
		})
		cp := candidates[0]
		return &cp, nil
	}

	if num, err := strconv.Atoi(q); err == nil && num >= 1 && num <= len(data.Accounts) {
		cp := data.Accounts[num-1]
		return &cp, nil
	}

	for _, a := range data.Accounts {
		if a.ID == q || strings.EqualFold(a.Name, q) {
			cp := a
			return &cp, nil
		}
		if a.AuthData.AccountID != nil && strings.EqualFold(strings.TrimSpace(*a.AuthData.AccountID), q) {
			cp := a
			return &cp, nil
		}
	}

	var exactWorkspace []StoredAccount
	for _, a := range data.Accounts {
		if strings.EqualFold(a.WorkspaceLabel(), q) {
			exactWorkspace = append(exactWorkspace, a)
		}
	}
	if len(exactWorkspace) == 1 {
		cp := exactWorkspace[0]
		return &cp, nil
	}
	if len(exactWorkspace) > 1 {
		return nil, ErrAmbiguous
	}

	var exactEmail []StoredAccount
	for _, a := range data.Accounts {
		if strings.EqualFold(a.EmailString(), q) {
			exactEmail = append(exactEmail, a)
		}
	}
	if len(exactEmail) == 1 {
		cp := exactEmail[0]
		return &cp, nil
	}
	if len(exactEmail) > 1 {
		return nil, ErrAmbiguous
	}

	lower := strings.ToLower(q)
	var partial []StoredAccount
	for _, a := range data.Accounts {
		if strings.HasPrefix(strings.ToLower(a.ID), lower) ||
			strings.Contains(strings.ToLower(a.Name), lower) ||
			strings.Contains(strings.ToLower(a.EmailString()), lower) {
			partial = append(partial, a)
		}
	}
	if len(partial) == 1 {
		cp := partial[0]
		return &cp, nil
	}
	if len(partial) > 1 {
		return nil, ErrAmbiguous
	}
	return nil, ErrNotFound
}

func ParseIDTokenClaims(jwt string) IDTokenClaims {
	var out IDTokenClaims
	parts := strings.Split(strings.TrimSpace(jwt), ".")
	if len(parts) < 2 {
		return out
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
		if err != nil {
			return out
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil {
		return out
	}
	if v, ok := doc["email"].(string); ok {
		out.Email = strings.TrimSpace(v)
	}
	if v, ok := doc["sub"].(string); ok {
		out.Sub = strings.TrimSpace(v)
	}
	if exp, ok := asInt64(doc["exp"]); ok && exp > 0 {
		t := time.Unix(exp, 0).UTC()
		out.ExpiresAt = &t
	}
	if authObj, ok := doc["https://api.openai.com/auth"].(map[string]any); ok {
		if v, ok := authObj["chatgpt_account_id"].(string); ok {
			out.ChatGPTAccountID = strings.TrimSpace(v)
		}
		if v, ok := authObj["chatgpt_plan_type"].(string); ok {
			out.PlanType = strings.TrimSpace(v)
		}
		if v, ok := authObj["chatgpt_subscription_active_until"].(string); ok && strings.TrimSpace(v) != "" {
			if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(v)); err == nil {
				u := parsed.UTC()
				out.SubscriptionExpiresAt = &u
			}
		} else if ts, ok := asInt64(authObj["chatgpt_subscription_active_until"]); ok && ts > 0 {
			u := time.Unix(ts, 0).UTC()
			out.SubscriptionExpiresAt = &u
		}
	}
	return out
}

func TokenExpiresWithin(jwt string, now time.Time, skew time.Duration) bool {
	claims := ParseIDTokenClaims(jwt)
	if claims.ExpiresAt == nil {
		return false
	}
	return !claims.ExpiresAt.After(now.Add(skew))
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		val, err := n.Int64()
		return val, err == nil
	default:
		return 0, false
	}
}

func uniqueName(accounts []StoredAccount, desired, selfID string) string {
	taken := func(candidate string) bool {
		for _, a := range accounts {
			if a.ID != selfID && strings.EqualFold(strings.TrimSpace(a.Name), candidate) {
				return true
			}
		}
		return false
	}
	if !taken(desired) {
		return desired
	}
	for i := 2; i < 1000; i++ {
		candidate := fmt.Sprintf("%s (%d)", desired, i)
		if !taken(candidate) {
			return candidate
		}
	}
	return desired + "-" + selfID[:6]
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("acct-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}
