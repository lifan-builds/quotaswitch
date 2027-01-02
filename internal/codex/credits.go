// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

const (
	DefaultOpenAIBaseURL = "https://api.openai.com"
	// CreditSafetyFloorUSD is the hard minimum remaining balance kept per tracked
	// API-key credit org so metering drift and concurrent in-flight calls never
	// cross past free grants into paid out-of-pocket overage.
	CreditSafetyFloorUSD = 3.00
	// CreditNoCardProofTTL is the maximum age of an explicit verified-no-card
	// attestation before an official OpenAI API org fails closed.
	CreditNoCardProofTTL = 7 * 24 * time.Hour
)

var creditLedgerMu sync.Mutex

func lockFile(path string, mu *sync.Mutex) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	mu.Lock()
	unlock, err := filelock.Acquire(path)
	if err != nil {
		mu.Unlock()
		return nil, err
	}
	return func() {
		unlock()
		mu.Unlock()
	}, nil
}

type CreditSpendBucket struct {
	HourUnix int64   `json:"hour_unix"`
	CostUSD  float64 `json:"cost_usd"`
	Requests int64   `json:"requests"`
}

// CreditLedger persists zero-browser OpenAI API credit grants, baseline usage,
// and live gateway token/multimodal metering in <SwitcherDir>/credit_ledger.json.
type CreditLedger struct {
	Version      int                            `json:"version"`
	Accounts     map[string]CreditEntry         `json:"accounts"`
	SpendBuckets map[string][]CreditSpendBucket `json:"spend_buckets,omitempty"`
}

type CreditEntry struct {
	AccountID              string     `json:"account_id"`
	Alias                  string     `json:"alias,omitempty"`
	GrantUSD               float64    `json:"grant_usd"`
	CustomSafetyFloorUSD   *float64   `json:"safety_floor_usd,omitempty"`
	BaselineUsedUSD        float64    `json:"baseline_used_usd"`
	MeteredUSD             float64    `json:"metered_usd"`
	FirstMeteredUnix       int64      `json:"first_metered_unix,omitempty"`
	Requests               int64      `json:"requests"`
	InputTokens            int64      `json:"input_tokens"`
	CachedTokens           int64      `json:"cached_tokens"`
	OutputTokens           int64      `json:"output_tokens"`
	EmbeddingTokens        int64      `json:"embedding_tokens,omitempty"`
	Images                 int64      `json:"images,omitempty"`
	AudioChars             int64      `json:"audio_chars,omitempty"`
	Exhausted              bool       `json:"exhausted,omitempty"`
	CardOnFile             bool       `json:"card_on_file,omitempty"`
	NoCardVerified         bool       `json:"no_card_verified,omitempty"`
	NoCardVerifiedAt       *time.Time `json:"no_card_verified_at,omitempty"`
	NoCardVerifiedIdentity string     `json:"no_card_verified_identity,omitempty"`
	LastModel              string     `json:"last_model,omitempty"`
	LastSyncedAt           *time.Time `json:"last_synced_at,omitempty"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

type CreditCallDelta struct {
	Model           string
	CostUSD         float64
	Requests        int64
	InputTokens     int64
	CachedTokens    int64
	OutputTokens    int64
	EmbeddingTokens int64
	Images          int64
	AudioChars      int64
}

type CreditCalibration struct {
	GrantUSD       *float64
	SafetyFloorUSD *float64
	UsedUSD        *float64
	RemainingUSD   *float64
	ResetMetered   bool
	Exhausted      *bool
	CardOnFile     *bool
	NoCardVerified *bool
	Synced         bool
}

// NoCardProofIdentity returns a non-secret SHA-256 fingerprint binding an
// official OpenAI API account's no-card proof to its billing organization
// (AuthData.AccountID) and credential (AuthData.Key). Returns "" when the
// account is not an official API-key account with a non-empty key.
func (a StoredAccount) NoCardProofIdentity() string {
	if a.AuthMode != AuthModeAPIKey || a.IsRelay() || a.AuthData.Key == nil {
		return ""
	}
	key := strings.TrimSpace(*a.AuthData.Key)
	if key == "" {
		return ""
	}
	org := ""
	if a.AuthData.AccountID != nil {
		org = strings.ToLower(strings.TrimSpace(*a.AuthData.AccountID))
	}
	sum := sha256.Sum256([]byte("no-card-v1\x00" + org + "\x00" + key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// NoCardProofMatches reports whether this ledger entry's no-card proof is
// bound to acct's current billing organization and API key identity.
func (e CreditEntry) NoCardProofMatches(acct StoredAccount) bool {
	want := acct.NoCardProofIdentity()
	got := strings.TrimSpace(e.NoCardVerifiedIdentity)
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// ConflictingOfficialAPIKeyIDs quarantines non-expired official API-key
// accounts that share an OpenAI organization ID or API key, because separate
// ledger rows for one billing org cannot enforce an independent safety floor.
func ConflictingOfficialAPIKeyIDs(accounts []StoredAccount, now time.Time) map[string]bool {
	owners := make(map[string]string)
	conflicts := make(map[string]bool)
	for _, a := range accounts {
		if a.AuthMode != AuthModeAPIKey || a.IsRelay() || (a.SubscriptionExpiresAt != nil && !a.SubscriptionExpiresAt.After(now)) {
			continue
		}
		var keys []string
		if a.AuthData.AccountID != nil {
			if id := strings.ToLower(strings.TrimSpace(*a.AuthData.AccountID)); id != "" {
				keys = append(keys, "org:"+id)
			}
		}
		if a.AuthData.Key != nil {
			if key := strings.TrimSpace(*a.AuthData.Key); key != "" {
				keys = append(keys, "key:"+key)
			}
		}
		for _, k := range keys {
			if other, exists := owners[k]; exists && other != a.ID {
				conflicts[a.ID] = true
				conflicts[other] = true
			}
			owners[k] = a.ID
		}
	}
	return conflicts
}

// OfficialFreeCreditAllowed reports whether an API-key account may spend
// automated gateway traffic. Third-party relays are explicitly distinguished;
// official OpenAI API orgs fail closed unless CardOnFile is false and a fresh
// identity-bound NoCardVerified proof within CreditNoCardProofTTL is recorded.
func (e CreditEntry) OfficialFreeCreditAllowed(acct StoredAccount, now time.Time) bool {
	if acct.IsRelay() {
		return true
	}
	if e.CardOnFile || !e.NoCardVerified || e.NoCardVerifiedAt == nil || !e.NoCardProofMatches(acct) {
		return false
	}
	if e.NoCardVerifiedAt.After(now.Add(time.Minute)) {
		return false
	}
	return now.Sub(*e.NoCardVerifiedAt) <= CreditNoCardProofTTL
}

func (e CreditEntry) UsedUSD() float64 {
	used := e.BaselineUsedUSD + e.MeteredUSD
	if used < 0 {
		used = 0
	}
	if e.Exhausted && e.GrantUSD > used {
		return e.GrantUSD
	}
	return used
}

func (e CreditEntry) RemainingUSD(now time.Time, expiresAt *time.Time) float64 {
	if e.Exhausted || e.GrantUSD <= 0 {
		return 0
	}
	if expiresAt != nil && !expiresAt.After(now) {
		return 0
	}
	rem := e.GrantUSD - (e.BaselineUsedUSD + e.MeteredUSD)
	if rem < 0 {
		return 0
	}
	return rem
}

func CreditSafetyFloorForGrant(grantUSD float64) float64 {
	if grantUSD <= 0 {
		return 0
	}
	return math.Min(grantUSD, CreditSafetyFloorUSD)
}

func (e CreditEntry) SafetyFloorUSD() float64 {
	return CreditSafetyFloorForGrant(e.GrantUSD)
}

// EffectiveSafetyFloorUSD returns the configured stop floor when set,
// defaulting to CreditSafetyFloorUSD ($3.00) on official OpenAI API accounts
// and $0.00 on relays. Paid-card or unverified official accounts cannot drop
// below CreditSafetyFloorForGrant.
func (e CreditEntry) EffectiveSafetyFloorUSD(acct StoredAccount) float64 {
	if e.GrantUSD <= 0 {
		return 0
	}
	if !acct.IsRelay() && (e.CardOnFile || !e.NoCardVerified || e.NoCardVerifiedAt == nil || !e.NoCardProofMatches(acct)) {
		minFloor := CreditSafetyFloorForGrant(e.GrantUSD)
		if e.CustomSafetyFloorUSD != nil && *e.CustomSafetyFloorUSD > minFloor {
			return math.Min(e.GrantUSD, *e.CustomSafetyFloorUSD)
		}
		return minFloor
	}
	if e.CustomSafetyFloorUSD != nil {
		return math.Min(e.GrantUSD, math.Max(0, *e.CustomSafetyFloorUSD))
	}
	if !acct.IsRelay() {
		return CreditSafetyFloorForGrant(e.GrantUSD)
	}
	return 0
}

func (e CreditEntry) UsableUSD(now time.Time, expiresAt *time.Time) float64 {
	rem := e.RemainingUSD(now, expiresAt)
	if e.GrantUSD <= 0 {
		return rem
	}
	usable := rem - e.SafetyFloorUSD()
	if usable <= 0 {
		return 0
	}
	return usable
}

func (e CreditEntry) UsableUSDForAccount(acct StoredAccount, now time.Time) float64 {
	rem := e.RemainingUSD(now, acct.SubscriptionExpiresAt)
	if e.GrantUSD <= 0 {
		return rem
	}
	usable := rem - e.EffectiveSafetyFloorUSD(acct)
	if usable <= 0 {
		return 0
	}
	return usable
}

func (e CreditEntry) RemainingPercent(now time.Time, expiresAt *time.Time) int {
	if e.GrantUSD <= 0 {
		return 0
	}
	rem := e.RemainingUSD(now, expiresAt)
	pct := int(math.Round((rem / e.GrantUSD) * 100))
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func FormatCreditGrantLabel(rem, grant float64) string {
	if math.Abs(grant-math.Round(grant)) < 0.005 {
		return fmt.Sprintf("$%.2f/$%.0f", rem, grant)
	}
	return fmt.Sprintf("$%.2f/$%.2f", rem, grant)
}

func (l *CreditLedger) Lookup(acct StoredAccount) (CreditEntry, bool) {
	key, ok := l.lookupKey(acct)
	if !ok {
		return CreditEntry{}, false
	}
	return l.Accounts[key], true
}

func (l *CreditLedger) lookupKey(acct StoredAccount) (string, bool) {
	if l == nil || len(l.Accounts) == 0 {
		return "", false
	}
	if acct.ID != "" {
		if entry, ok := l.Accounts[acct.ID]; ok && strings.EqualFold(entry.AccountID, acct.ID) {
			return acct.ID, true
		}
		for key, entry := range l.Accounts {
			if strings.EqualFold(entry.AccountID, acct.ID) {
				return key, true
			}
		}
	}
	if acct.Name != "" {
		if entry, ok := l.Accounts[acct.Name]; ok && entry.AccountID == "" && (entry.Alias == "" || strings.EqualFold(entry.Alias, acct.Name)) {
			return acct.Name, true
		}
		for key, entry := range l.Accounts {
			if entry.AccountID == "" && strings.EqualFold(entry.Alias, acct.Name) {
				return key, true
			}
		}
	}
	return "", false
}

const creditSpendRetention = 7 * 24 * time.Hour

func (l *CreditLedger) upsert(acct StoredAccount, entry CreditEntry) string {
	if l.Accounts == nil {
		l.Accounts = make(map[string]CreditEntry)
	}
	oldKey, found := l.lookupKey(acct)
	key := acct.ID
	if key == "" {
		key = "alias:" + acct.Name
	}
	// An older ledger can have any raw ID or alias at the preferred key.
	for !found || key != oldKey {
		if _, occupied := l.Accounts[key]; !occupied {
			break
		}
		key = ":" + key
	}
	if found && oldKey != key {
		delete(l.Accounts, oldKey)
		if buckets, ok := l.SpendBuckets[oldKey]; ok {
			l.SpendBuckets[key] = buckets
			delete(l.SpendBuckets, oldKey)
		}
	}
	entry.AccountID = acct.ID
	if acct.Name != "" {
		entry.Alias = acct.Name
	}
	l.Accounts[key] = entry
	return key
}

func (l *CreditLedger) recordSpendBucket(key string, costUSD float64, reqs int64, now time.Time) {
	if costUSD <= 0 && reqs <= 0 {
		return
	}
	if l.SpendBuckets == nil {
		l.SpendBuckets = make(map[string][]CreditSpendBucket)
	}
	hourUnix := now.UTC().Truncate(time.Hour).Unix()
	cutoffUnix := now.UTC().Add(-creditSpendRetention).Truncate(time.Hour).Unix()

	existing := l.SpendBuckets[key]
	pruned := make([]CreditSpendBucket, 0, len(existing)+1)
	merged := false
	for _, b := range existing {
		if b.HourUnix < cutoffUnix {
			continue
		}
		if b.HourUnix == hourUnix {
			b.CostUSD += math.Max(0, costUSD)
			b.Requests += reqs
			merged = true
		}
		pruned = append(pruned, b)
	}
	if !merged {
		pruned = append(pruned, CreditSpendBucket{
			HourUnix: hourUnix,
			CostUSD:  math.Max(0, costUSD),
			Requests: reqs,
		})
	}
	l.SpendBuckets[key] = pruned
}

// Trailing24hBurnRateUSDPerDay returns the live trailing-24h metered USD/day burn rate
// across the exact 24 hourly buckets ending at now's hour (zero if no trailing-24h spend).
func (l *CreditLedger) Trailing24hBurnRateUSDPerDay(acct StoredAccount, now time.Time) float64 {
	key, ok := l.lookupKey(acct)
	if !ok {
		return 0
	}
	entry := l.Accounts[key]
	nowUTC := now.UTC()
	nowHour := nowUTC.Truncate(time.Hour).Unix()
	cutoff24h := nowHour - 23*3600

	var cost24h float64
	var earliestBucket int64
	for _, b := range l.SpendBuckets[key] {
		if b.HourUnix < cutoff24h || b.HourUnix > nowHour {
			continue
		}
		cost24h += b.CostUSD
		if earliestBucket == 0 || b.HourUnix < earliestBucket {
			earliestBucket = b.HourUnix
		}
	}
	if cost24h <= 0 {
		return 0
	}
	originUnix := earliestBucket
	if entry.FirstMeteredUnix > 0 && (originUnix == 0 || entry.FirstMeteredUnix < originUnix) {
		originUnix = entry.FirstMeteredUnix
	}
	elapsedHours := 1.0
	if originUnix > 0 {
		elapsedHours = nowUTC.Sub(time.Unix(originUnix, 0).UTC()).Hours()
	}
	if elapsedHours < 1.0 {
		elapsedHours = 1.0
	} else if elapsedHours > 24.0 {
		elapsedHours = 24.0
	}
	return cost24h / (elapsedHours / 24.0)
}

// BurnRateUSDPerDay returns the observed USD/day burn rate for an API-key credit org,
// preferring live trailing-24h metered gateway spend and falling back to elapsed grant spend.
func (l *CreditLedger) BurnRateUSDPerDay(acct StoredAccount, now time.Time) float64 {
	if live := l.Trailing24hBurnRateUSDPerDay(acct, now); live > 0 {
		return live
	}
	entry, ok := l.Lookup(acct)
	if !ok {
		return 0
	}
	nowUTC := now.UTC()
	used := entry.UsedUSD()
	if used > 0 && !acct.CreatedAt.IsZero() && nowUTC.Sub(acct.CreatedAt.UTC()) >= time.Minute {
		days := math.Max(nowUTC.Sub(acct.CreatedAt.UTC()).Hours()/24.0, 1.0/24.0)
		return used / days
	}
	return 0
}

func (s *Store) LoadCreditLedger() (*CreditLedger, error) {
	if s == nil {
		return &CreditLedger{Version: 1, Accounts: map[string]CreditEntry{}}, nil
	}
	creditLedgerMu.Lock()
	defer creditLedgerMu.Unlock()
	return s.loadCreditLedgerUnlocked()
}

func (s *Store) loadCreditLedgerUnlocked() (*CreditLedger, error) {
	raw, err := os.ReadFile(s.CreditLedgerPath())
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(raw)) == 0) {
		return &CreditLedger{Version: 1, Accounts: map[string]CreditEntry{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var ledger CreditLedger
	if err := json.Unmarshal(raw, &ledger); err != nil {
		return nil, fmt.Errorf("invalid Codex credit_ledger.json: %w", err)
	}
	if ledger.Version == 0 {
		ledger.Version = 1
	}
	if ledger.Accounts == nil {
		ledger.Accounts = map[string]CreditEntry{}
	}
	return &ledger, nil
}

func (s *Store) saveCreditLedgerUnlocked(ledger *CreditLedger) error {
	if ledger.Version == 0 {
		ledger.Version = 1
	}
	if ledger.Accounts == nil {
		ledger.Accounts = map[string]CreditEntry{}
	}
	encoded, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return backup.WriteFileAtomic(s.CreditLedgerPath(), encoded, 0o600)
}

func (s *Store) lockCreditLedger() (func(), error) {
	if s == nil {
		return nil, errors.New("missing Codex store")
	}
	return lockFile(filepath.Join(s.SwitcherDir, "credit_ledger.lock"), &creditLedgerMu)
}

func (s *Store) RecordCreditCall(acct StoredAccount, delta CreditCallDelta, now time.Time) error {
	unlock, err := s.lockCreditLedger()
	if err != nil {
		return err
	}
	defer unlock()

	ledger, err := s.loadCreditLedgerUnlocked()
	if err != nil {
		return err
	}
	entry, _ := ledger.Lookup(acct)
	reqs := delta.Requests
	if reqs <= 0 {
		reqs = 1
	}
	ts := now.UTC()
	if entry.FirstMeteredUnix == 0 {
		entry.FirstMeteredUnix = ts.Unix()
	}
	entry.Requests += reqs
	entry.MeteredUSD += math.Max(0, delta.CostUSD)
	entry.InputTokens += delta.InputTokens
	entry.CachedTokens += delta.CachedTokens
	entry.OutputTokens += delta.OutputTokens
	entry.EmbeddingTokens += delta.EmbeddingTokens
	entry.Images += delta.Images
	entry.AudioChars += delta.AudioChars
	if strings.TrimSpace(delta.Model) != "" {
		entry.LastModel = strings.TrimSpace(delta.Model)
	}
	entry.UpdatedAt = ts
	key := ledger.upsert(acct, entry)
	ledger.recordSpendBucket(key, delta.CostUSD, reqs, ts)
	return s.saveCreditLedgerUnlocked(ledger)
}

func (s *Store) MarkCreditExhausted(acct StoredAccount, now time.Time) error {
	unlock, err := s.lockCreditLedger()
	if err != nil {
		return err
	}
	defer unlock()

	ledger, err := s.loadCreditLedgerUnlocked()
	if err != nil {
		return err
	}
	entry, _ := ledger.Lookup(acct)
	entry.Exhausted = true
	entry.UpdatedAt = now.UTC()
	ledger.upsert(acct, entry)
	return s.saveCreditLedgerUnlocked(ledger)
}

func (s *Store) CalibrateCredit(acct StoredAccount, cal CreditCalibration, now time.Time) (CreditEntry, error) {
	unlock, err := s.lockCreditLedger()
	if err != nil {
		return CreditEntry{}, err
	}
	defer unlock()

	ledger, err := s.loadCreditLedgerUnlocked()
	if err != nil {
		return CreditEntry{}, err
	}
	entry, _ := ledger.Lookup(acct)
	if cal.GrantUSD != nil {
		entry.GrantUSD = math.Max(0, *cal.GrantUSD)
	}
	if cal.CardOnFile != nil {
		if acct.IsRelay() {
			return CreditEntry{}, errors.New("card_on_file applies only to official OpenAI API accounts")
		}
		entry.CardOnFile = *cal.CardOnFile
		if entry.CardOnFile {
			entry.NoCardVerified = false
			entry.NoCardVerifiedAt = nil
			entry.NoCardVerifiedIdentity = ""
		}
	}
	if cal.NoCardVerified != nil {
		if acct.IsRelay() {
			return CreditEntry{}, errors.New("no_card_verified applies only to official OpenAI API accounts")
		}
		if *cal.NoCardVerified {
			if entry.CardOnFile {
				return CreditEntry{}, errors.New("cannot verify no-card billing while card_on_file is true")
			}
			proofID := acct.NoCardProofIdentity()
			if proofID == "" {
				return CreditEntry{}, errors.New("cannot verify no-card billing without an official API key")
			}
			vts := now.UTC()
			entry.NoCardVerified = true
			entry.NoCardVerifiedAt = &vts
			entry.NoCardVerifiedIdentity = proofID
		} else {
			entry.NoCardVerified = false
			entry.NoCardVerifiedAt = nil
			entry.NoCardVerifiedIdentity = ""
		}
	} else if !acct.IsRelay() && entry.NoCardVerified && !entry.NoCardProofMatches(acct) {
		entry.NoCardVerified = false
		entry.NoCardVerifiedAt = nil
		entry.NoCardVerifiedIdentity = ""
	}
	if cal.SafetyFloorUSD != nil {
		if *cal.SafetyFloorUSD < 0 {
			return CreditEntry{}, errors.New("safety floor must be >= 0")
		}
		if !acct.IsRelay() && !entry.OfficialFreeCreditAllowed(acct, now) {
			minFloor := CreditSafetyFloorForGrant(entry.GrantUSD)
			if *cal.SafetyFloorUSD == 0 || (minFloor > 0 && *cal.SafetyFloorUSD < minFloor) {
				return CreditEntry{}, errors.New("cannot set safety floor below default on paid-card or unverified official OpenAI API account")
			}
		}
		v := *cal.SafetyFloorUSD
		entry.CustomSafetyFloorUSD = &v
	}
	if !acct.IsRelay() && entry.CustomSafetyFloorUSD != nil && !entry.OfficialFreeCreditAllowed(acct, now) {
		minFloor := CreditSafetyFloorForGrant(entry.GrantUSD)
		if *entry.CustomSafetyFloorUSD == 0 || (minFloor > 0 && *entry.CustomSafetyFloorUSD < minFloor) {
			entry.CustomSafetyFloorUSD = nil
		}
	}
	clearSpendBuckets := false
	if cal.Synced && cal.UsedUSD != nil {
		// Authoritative org-cost APIs lag behind recent local calls. Advance
		// BaselineUsedUSD monotonically and deduct only the newly absorbed
		// delta from MeteredUSD so unreconciled local spend is preserved
		// without double counting.
		syncedUsed := math.Max(0, *cal.UsedUSD)
		prevBaseline := entry.BaselineUsedUSD
		if syncedUsed > prevBaseline {
			absorbed := syncedUsed - prevBaseline
			entry.BaselineUsedUSD = syncedUsed
			entry.MeteredUSD = math.Max(0, entry.MeteredUSD-absorbed)
		}
		if entry.MeteredUSD <= 1e-9 {
			entry.MeteredUSD = 0
			entry.FirstMeteredUnix = 0
			clearSpendBuckets = cal.ResetMetered
		}
	} else {
		if cal.ResetMetered {
			entry.MeteredUSD = 0
			entry.FirstMeteredUnix = 0
			clearSpendBuckets = true
		}
		if cal.UsedUSD != nil {
			entry.BaselineUsedUSD = math.Max(0, *cal.UsedUSD)
			if cal.ResetMetered {
				entry.MeteredUSD = 0
			}
		} else if cal.RemainingUSD != nil && entry.GrantUSD > 0 {
			rem := math.Max(0, *cal.RemainingUSD)
			used := math.Max(0, entry.GrantUSD-rem)
			if cal.ResetMetered {
				entry.BaselineUsedUSD = used
				entry.MeteredUSD = 0
			} else {
				entry.BaselineUsedUSD = math.Max(0, used-entry.MeteredUSD)
			}
		}
	}
	if cal.Exhausted != nil {
		entry.Exhausted = *cal.Exhausted
	} else if !cal.Synced {
		if cal.RemainingUSD != nil && *cal.RemainingUSD > 0.005 {
			entry.Exhausted = false
		} else if cal.UsedUSD != nil && entry.GrantUSD > 0 && *cal.UsedUSD+0.005 < entry.GrantUSD {
			entry.Exhausted = false
		}
	}
	ts := now.UTC()
	if cal.Synced {
		entry.LastSyncedAt = &ts
		if entry.GrantUSD > 0 && entry.UsedUSD()+0.005 >= entry.GrantUSD {
			entry.Exhausted = true
		}
	}
	entry.UpdatedAt = ts
	key := ledger.upsert(acct, entry)
	if clearSpendBuckets {
		delete(ledger.SpendBuckets, key)
	}
	if err := s.saveCreditLedgerUnlocked(ledger); err != nil {
		return CreditEntry{}, err
	}
	return entry, nil
}

// EstimateTokenCostUSD estimates OpenAI API USD spend from prompt, cached, and completion tokens.
func EstimateTokenCostUSD(model string, inputTokens, cachedTokens, outputTokens int, isBatch bool) float64 {
	if inputTokens < 0 {
		inputTokens = 0
	}
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	if cachedTokens > inputTokens {
		cachedTokens = inputTokens
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	uncached := inputTokens - cachedTokens

	m := strings.ToLower(strings.TrimSpace(model))
	var inPerM, cachedPerM, outPerM float64
	switch {
	case m == "gpt-6.3-astra":
		// Standard tier, including cached input in the long-context threshold.
		// https://developers.openai.com/api/docs/pricing/
		inPerM, cachedPerM, outPerM = 8, 0.40, 40
		if inputTokens > 272000 {
			inPerM, cachedPerM, outPerM = 16, 0.80, 60
		}
	case strings.Contains(m, "nano") || strings.Contains(m, "4o-mini"):
		inPerM, cachedPerM, outPerM = 0.15, 0.0375, 0.60
	case strings.Contains(m, "mini"):
		inPerM, cachedPerM, outPerM = 0.75, 0.1875, 3.00
	case strings.HasSuffix(m, "-pro") || strings.Contains(m, "-pro-"):
		inPerM, cachedPerM, outPerM = 15.00, 3.75, 60.00
	default:
		inPerM, cachedPerM, outPerM = 2.50, 0.625, 10.00
	}

	cost := (float64(uncached)*inPerM + float64(cachedTokens)*cachedPerM + float64(outputTokens)*outPerM) / 1_000_000.0
	if isBatch {
		cost *= 0.5
	}
	return cost
}

func EstimateEmbeddingCostUSD(model string, tokens int) float64 {
	if tokens <= 0 {
		return 0
	}
	m := strings.ToLower(strings.TrimSpace(model))
	perM := 0.13
	if strings.Contains(m, "small") {
		perM = 0.02
	}
	return (float64(tokens) * perM) / 1_000_000.0
}

func EstimateImageCostUSD(model, quality, size string, count int) float64 {
	if count <= 0 {
		count = 1
	}
	q := strings.ToLower(strings.TrimSpace(quality))
	sz := strings.ToLower(strings.TrimSpace(size))
	perImg := 0.17
	switch q {
	case "low":
		perImg = 0.015
	case "medium":
		perImg = 0.05
	default:
		if sz == "1536x1024" || sz == "1024x1536" || sz == "1792x1024" || sz == "1024x1792" {
			perImg = 0.20
		}
	}
	_ = model
	return float64(count) * perImg
}

func EstimateAudioSpeechCostUSD(model string, chars int) float64 {
	if chars <= 0 {
		return 0
	}
	m := strings.ToLower(strings.TrimSpace(model))
	perM := 15.0
	if strings.Contains(m, "tts-1-hd") {
		perM = 30.0
	}
	return (float64(chars) * perM) / 1_000_000.0
}

const maxOrgCostPages = 12

// ErrOrgCostsTruncated is returned when /v1/organization/costs pagination does
// not reach has_more=false, preventing incomplete spend from being treated as complete.
var ErrOrgCostsTruncated = errors.New("organization costs pagination truncated")

// FetchOpenAIOrgCosts queries OpenAI's official GET /v1/organization/costs endpoint
// using an optional sk-admin-... Admin API key (zero browser, ~150 ms).
func FetchOpenAIOrgCosts(ctx context.Context, client *http.Client, baseURL, adminKey string, startUnix int64) (float64, error) {
	key := strings.TrimSpace(adminKey)
	if key == "" {
		return 0, errors.New("empty OpenAI admin key")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultOpenAIBaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}

	var total float64
	page := ""
	for iter := 0; iter < maxOrgCostPages; iter++ {
		q := url.Values{}
		q.Set("start_time", strconv.FormatInt(startUnix, 10))
		q.Set("limit", "180")
		if page != "" {
			q.Set("page", page)
		}
		endpoint := base + "/v1/organization/costs?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return 0, fmt.Errorf("read organization costs: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return 0, fmt.Errorf("organization costs HTTP %d", resp.StatusCode)
		}

		var doc struct {
			Data []struct {
				Results []struct {
					Amount struct {
						Value any `json:"value"`
					} `json:"amount"`
				} `json:"results"`
			} `json:"data"`
			HasMore  bool   `json:"has_more"`
			NextPage string `json:"next_page"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return 0, fmt.Errorf("decode organization costs: %w", err)
		}
		for _, bucket := range doc.Data {
			for _, res := range bucket.Results {
				switch v := res.Amount.Value.(type) {
				case float64:
					total += v
				case string:
					if parsed, pErr := strconv.ParseFloat(strings.TrimSpace(v), 64); pErr == nil {
						total += parsed
					}
				}
			}
		}
		if !doc.HasMore {
			return math.Max(0, total), nil
		}
		nextPage := strings.TrimSpace(doc.NextPage)
		if nextPage == "" {
			return 0, fmt.Errorf("%w: has_more=true with empty next_page after %d page(s)", ErrOrgCostsTruncated, iter+1)
		}
		if nextPage == page {
			return 0, fmt.Errorf("%w: next_page cursor %q did not advance after %d page(s)", ErrOrgCostsTruncated, nextPage, iter+1)
		}
		page = nextPage
	}
	return 0, fmt.Errorf("%w: exceeded %d pages with has_more=true", ErrOrgCostsTruncated, maxOrgCostPages)
}
