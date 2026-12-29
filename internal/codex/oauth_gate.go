// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
)

const (
	OAuthPoolStatusFull     = "full"
	OAuthPoolStatusDisabled = "disabled"
	OAuthPoolStatusCanary   = "canary"

	DefaultCooldownDuration   = 72 * time.Hour
	DefaultCanaryConfirmDelay = 20 * time.Minute
	MinCanaryConfirmDelay     = 15 * time.Minute
	MaxCanaryConfirmDelay     = 30 * time.Minute

	envCodexOAuthDisabled = "QUOTASWITCH_CODEX_OAUTH_DISABLED"
	envCodexOAuthGatePath = "QUOTASWITCH_CODEX_OAUTH_GATE_PATH"
)

var (
	ErrCodexOAuthDisabled = errors.New("Codex OAuth pool is disabled")
	ErrCooldownActive     = errors.New("Codex OAuth cooldown window has not elapsed")
	ErrCanaryNotReady     = errors.New("Codex OAuth canary confirmation window has not elapsed")
)

// OAuthPoolGate persists the Codex OAuth pool lifecycle:
// disabled (zero seats, zero OpenAI polling) -> canary (strictly 1 seat after
// 72h cooldown) -> full (only after a second confirmation check 15-30m later).
type OAuthPoolGate struct {
	Version          int        `json:"version"`
	Status           string     `json:"status"`
	Reason           string     `json:"reason,omitempty"`
	ItemRef          string     `json:"item_ref,omitempty"`
	DisabledAt       *time.Time `json:"disabled_at,omitempty"`
	CooldownUntil    *time.Time `json:"cooldown_until,omitempty"`
	CanarySeatID     string     `json:"canary_seat_id,omitempty"`
	CanarySeatName   string     `json:"canary_seat_name,omitempty"`
	CanaryStartedAt  *time.Time `json:"canary_started_at,omitempty"`
	ConfirmAfter     *time.Time `json:"confirm_after,omitempty"`
	ConfirmDelayMins int        `json:"confirm_delay_minutes,omitempty"`
	ConfirmedAt      *time.Time `json:"confirmed_at,omitempty"`
	MaxSeats         int        `json:"max_seats,omitempty"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

func envTruthy(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// OAuthGatePath returns the persisted Codex OAuth gate state path.
func (s *Store) OAuthGatePath() string {
	if override := strings.TrimSpace(os.Getenv(envCodexOAuthGatePath)); override != "" {
		return override
	}
	if s == nil || strings.TrimSpace(s.SwitcherDir) == "" {
		return ""
	}
	return filepath.Join(s.SwitcherDir, "codex_oauth_gate.json")
}

// LoadOAuthPoolGate loads the persisted gate state. Absent file returns nil, nil
// (defaulting to full mode unless QUOTASWITCH_CODEX_OAUTH_DISABLED is set).
func (s *Store) LoadOAuthPoolGate() (*OAuthPoolGate, error) {
	path := s.OAuthGatePath()
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var gate OAuthPoolGate
	if err := json.Unmarshal(raw, &gate); err != nil {
		return nil, fmt.Errorf("parse codex_oauth_gate.json: %w", err)
	}
	return &gate, nil
}

// SaveOAuthPoolGate atomically persists the gate state with 0600 permissions.
func (s *Store) SaveOAuthPoolGate(gate *OAuthPoolGate) error {
	path := s.OAuthGatePath()
	if path == "" {
		return errors.New("Codex switcher directory is not configured")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if gate.Version == 0 {
		gate.Version = 1
	}
	raw, err := json.MarshalIndent(gate, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return backup.WriteFileAtomic(path, raw, 0o600)
}

// EffectiveStatus returns the active operational status at time now.
func (g *OAuthPoolGate) EffectiveStatus(now time.Time) string {
	if envTruthy(envCodexOAuthDisabled) {
		return OAuthPoolStatusDisabled
	}
	if g == nil {
		return OAuthPoolStatusFull
	}
	switch strings.ToLower(strings.TrimSpace(g.Status)) {
	case OAuthPoolStatusDisabled:
		return OAuthPoolStatusDisabled
	case OAuthPoolStatusCanary:
		if g.CooldownUntil != nil && now.Before(*g.CooldownUntil) {
			return OAuthPoolStatusDisabled
		}
		if strings.TrimSpace(g.CanarySeatID) == "" {
			return OAuthPoolStatusDisabled
		}
		return OAuthPoolStatusCanary
	case "", OAuthPoolStatusFull:
		if g.CooldownUntil != nil && now.Before(*g.CooldownUntil) {
			return OAuthPoolStatusDisabled
		}
		return OAuthPoolStatusFull
	default:
		// Unknown gate state fails closed.
		return OAuthPoolStatusDisabled
	}
}

// IsDisabled reports whether the Codex OAuth pool must send zero traffic and
// run zero background polling at time now.
func (g *OAuthPoolGate) IsDisabled(now time.Time) bool {
	return g.EffectiveStatus(now) == OAuthPoolStatusDisabled
}

// AllowsSeat reports whether a ChatGPT OAuth seat is permitted by the gate.
func (g *OAuthPoolGate) AllowsSeat(acct StoredAccount, now time.Time) bool {
	if acct.AuthMode != AuthModeChatGPT {
		return true
	}
	switch g.EffectiveStatus(now) {
	case OAuthPoolStatusDisabled:
		return false
	case OAuthPoolStatusCanary:
		return g != nil && strings.TrimSpace(g.CanarySeatID) != "" && acct.ID == g.CanarySeatID
	default:
		return true
	}
}

// Disable transitions the gate to disabled with a mandatory cooldown deadline.
func (g *OAuthPoolGate) Disable(now, cooldownUntil time.Time, reason, itemRef string) {
	nowUTC := now.UTC()
	if cooldownUntil.IsZero() {
		cooldownUntil = now.Add(DefaultCooldownDuration)
	}
	g.Version = 1
	g.Status = OAuthPoolStatusDisabled
	g.Reason = strings.TrimSpace(reason)
	g.ItemRef = strings.TrimSpace(itemRef)
	g.DisabledAt = &nowUTC
	g.CooldownUntil = &cooldownUntil
	g.CanarySeatID = ""
	g.CanarySeatName = ""
	g.CanaryStartedAt = nil
	g.ConfirmAfter = nil
	g.ConfirmDelayMins = 0
	g.ConfirmedAt = nil
	g.MaxSeats = 0
	g.UpdatedAt = nowUTC
}

// StartCanary enables strictly 1 canary OAuth seat once the 72h cooldown ends.
func (g *OAuthPoolGate) StartCanary(now time.Time, seatID, seatName string, confirmDelay time.Duration) error {
	if g.CooldownUntil != nil && now.Before(*g.CooldownUntil) {
		return fmt.Errorf("%w: wait until %s", ErrCooldownActive, g.CooldownUntil.Format(time.RFC3339))
	}
	seatID = strings.TrimSpace(seatID)
	if seatID == "" {
		return errors.New("exactly 1 canary seat must be specified")
	}
	if confirmDelay == 0 {
		confirmDelay = DefaultCanaryConfirmDelay
	}
	if confirmDelay < MinCanaryConfirmDelay || confirmDelay > MaxCanaryConfirmDelay {
		return fmt.Errorf("confirm delay %s must be between %s and %s", confirmDelay, MinCanaryConfirmDelay, MaxCanaryConfirmDelay)
	}
	nowUTC := now.UTC()
	confirmAt := nowUTC.Add(confirmDelay)
	g.Version = 1
	g.Status = OAuthPoolStatusCanary
	g.CanarySeatID = seatID
	g.CanarySeatName = strings.TrimSpace(seatName)
	g.CanaryStartedAt = &nowUTC
	g.ConfirmAfter = &confirmAt
	g.ConfirmDelayMins = int(confirmDelay / time.Minute)
	g.ConfirmedAt = nil
	g.MaxSeats = 1
	g.UpdatedAt = nowUTC
	return nil
}

// ConfirmFull promotes a healthy canary to full pool status only after the
// second confirmation window (15-30m, default 20m) has elapsed.
func (g *OAuthPoolGate) ConfirmFull(now time.Time, canaryHealthy bool) error {
	if strings.ToLower(strings.TrimSpace(g.Status)) != OAuthPoolStatusCanary {
		return errors.New("gate must be in canary status before promoting to full")
	}
	if g.CooldownUntil != nil && now.Before(*g.CooldownUntil) {
		return fmt.Errorf("%w: wait until %s", ErrCooldownActive, g.CooldownUntil.Format(time.RFC3339))
	}
	if g.ConfirmAfter == nil || now.Before(*g.ConfirmAfter) {
		until := ""
		if g.ConfirmAfter != nil {
			until = g.ConfirmAfter.Format(time.RFC3339)
		}
		return fmt.Errorf("%w: second confirmation check allowed at %s", ErrCanaryNotReady, until)
	}
	if !canaryHealthy {
		return errors.New("canary seat must pass the second confirmation health check before enabling full pool")
	}
	nowUTC := now.UTC()
	g.Status = OAuthPoolStatusFull
	g.ConfirmedAt = &nowUTC
	g.MaxSeats = 0
	g.UpdatedAt = nowUTC
	return nil
}

// OAuthGate loads the gate state and computes its effective status at now.
// On parse/read error (other than ErrNotExist), it fails closed as disabled.
func (s *Store) OAuthGate(now time.Time) (*OAuthPoolGate, string) {
	if envTruthy(envCodexOAuthDisabled) {
		gate, _ := s.LoadOAuthPoolGate()
		return gate, OAuthPoolStatusDisabled
	}
	gate, err := s.LoadOAuthPoolGate()
	if err != nil {
		return nil, OAuthPoolStatusDisabled
	}
	return gate, gate.EffectiveStatus(now)
}

// OAuthGateDisabled reports whether the Codex OAuth pool is disabled at now.
func (s *Store) OAuthGateDisabled(now time.Time) bool {
	_, status := s.OAuthGate(now)
	return status == OAuthPoolStatusDisabled
}
