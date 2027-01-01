// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

const (
	OAuthPoolStatusFull     = "full"
	OAuthPoolStatusDisabled = "disabled"
	OAuthPoolStatusCanary   = "canary"

	DefaultCooldownDuration   = 72 * time.Hour
	DefaultCircuit429Cooldown = 20 * time.Minute
	MaxCircuit429Cooldown     = 5*time.Hour + 30*time.Minute
	DefaultCanaryConfirmDelay = 20 * time.Minute
	MinCanaryConfirmDelay     = 15 * time.Minute
	MaxCanaryConfirmDelay     = 30 * time.Minute
	MaxCanaryTelemetryAge     = 30 * time.Minute

	OAuthCooldownKindDowngrade  = "downgrade"
	OAuthCooldownKindBanWave    = "ban_wave"
	OAuthCooldownKindQuotaReset = "quota_reset"

	DefaultCircuit429Window        = 5 * time.Minute
	DefaultCircuit429DistinctSeats = 3
	DefaultCircuit401Window        = 10 * time.Minute
	DefaultCircuit401Threshold     = 5
	DefaultCircuit401DistinctSeats = 2
	DefaultCanary429Threshold      = 2
	DefaultCanary401Threshold      = 1

	OAuthCircuitEvent429 = "429"
	OAuthCircuitEvent401 = "401"

	envCodexOAuthDisabled     = "QUOTASWITCH_CODEX_OAUTH_DISABLED"
	envCodexOAuthGatePath     = "QUOTASWITCH_CODEX_OAUTH_GATE_PATH"
	envCodexOAuthGateRequired = "QUOTASWITCH_CODEX_OAUTH_GATE_REQUIRED"
)

var (
	ErrCodexOAuthDisabled       = errors.New("Codex OAuth pool is disabled")
	ErrCooldownActive           = errors.New("Codex OAuth cooldown window has not elapsed")
	ErrCanaryNotReady           = errors.New("Codex OAuth canary confirmation window has not elapsed")
	ErrCanaryTelemetryUnhealthy = errors.New("Codex OAuth canary seat lacks recorded healthy telemetry")
	ErrOAuthGateMissing         = errors.New("configured Codex OAuth gate file is missing")
	ErrOAuthGateCorrupt         = errors.New("Codex OAuth gate file is corrupted or invalid")
)

// CanaryTelemetry persists observed health evidence for the designated canary
// seat during the canary window so ConfirmFull verifies real telemetry instead
// of blindly trusting a bare CLI flag.
type CanaryTelemetry struct {
	SuccessCount     int        `json:"success_count"`
	Error429Count    int        `json:"error_429_count,omitempty"`
	Error401Count    int        `json:"error_401_count,omitempty"`
	OtherErrorCount  int        `json:"other_error_count,omitempty"`
	FirstSuccessAt   *time.Time `json:"first_success_at,omitempty"`
	LastSuccessAt    *time.Time `json:"last_success_at,omitempty"`
	LastErrorAt      *time.Time `json:"last_error_at,omitempty"`
	LastErrorReason  string     `json:"last_error_reason,omitempty"`
	LastProbeAt      *time.Time `json:"last_probe_at,omitempty"`
	LastProbeHealthy bool       `json:"last_probe_healthy,omitempty"`
}

// OAuthPoolGate persists the Codex OAuth pool lifecycle:
// disabled (zero seats, zero OpenAI polling) -> canary (strictly 1 seat after
// 72h cooldown) -> full (only after a second confirmation check 15-30m later
// backed by recorded healthy canary telemetry).
type OAuthPoolGate struct {
	Version          int              `json:"version"`
	Status           string           `json:"status"`
	Reason           string           `json:"reason,omitempty"`
	ItemRef          string           `json:"item_ref,omitempty"`
	CooldownKind     string           `json:"cooldown_kind,omitempty"`
	AutoRecover      bool             `json:"auto_recover,omitempty"`
	DisabledAt       *time.Time       `json:"disabled_at,omitempty"`
	CooldownUntil    *time.Time       `json:"cooldown_until,omitempty"`
	CanarySeatID     string           `json:"canary_seat_id,omitempty"`
	CanarySeatName   string           `json:"canary_seat_name,omitempty"`
	CanaryStartedAt  *time.Time       `json:"canary_started_at,omitempty"`
	ConfirmAfter     *time.Time       `json:"confirm_after,omitempty"`
	ConfirmDelayMins int              `json:"confirm_delay_minutes,omitempty"`
	ConfirmedAt      *time.Time       `json:"confirmed_at,omitempty"`
	MaxSeats         int              `json:"max_seats,omitempty"`
	CanaryTelemetry  *CanaryTelemetry `json:"canary_telemetry,omitempty"`
	TripCount        int              `json:"trip_count,omitempty"`
	LastTrippedAt    *time.Time       `json:"last_tripped_at,omitempty"`
	UpdatedAt        time.Time        `json:"updated_at"`
}

func envTruthy(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func failClosedGate(reason string) *OAuthPoolGate {
	return &OAuthPoolGate{
		Version: 1,
		Status:  OAuthPoolStatusDisabled,
		Reason:  strings.TrimSpace(reason),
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

type oauthGateRuntime struct {
	mu       sync.Mutex
	observed atomic.Bool
}

var oauthGateRuntimes sync.Map

func gateRuntimeFor(path string) *oauthGateRuntime {
	key := filepath.Clean(path)
	if v, ok := oauthGateRuntimes.Load(key); ok {
		return v.(*oauthGateRuntime)
	}
	rt := &oauthGateRuntime{}
	actual, _ := oauthGateRuntimes.LoadOrStore(key, rt)
	return actual.(*oauthGateRuntime)
}

func (s *Store) oauthGateRequired(path string) bool {
	if strings.TrimSpace(os.Getenv(envCodexOAuthGatePath)) != "" {
		return true
	}
	if envTruthy(envCodexOAuthGateRequired) {
		return true
	}
	if s != nil && s.RequireOAuthGate {
		return true
	}
	if path != "" {
		if v, ok := oauthGateRuntimes.Load(filepath.Clean(path)); ok && v.(*oauthGateRuntime).observed.Load() {
			return true
		}
	}
	return false
}

// LoadOAuthPoolGate loads and validates the persisted gate state.
// If the gate file is absent and no gate is configured/expected, it returns
// nil, nil. If a gate is configured/expected or the file is unreadable or
// corrupted, it returns a non-nil error so callers fail closed.
func (s *Store) LoadOAuthPoolGate() (*OAuthPoolGate, error) {
	path := s.OAuthGatePath()
	if path == "" {
		if s.oauthGateRequired("") {
			return nil, ErrOAuthGateMissing
		}
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if s.oauthGateRequired(path) {
			return nil, fmt.Errorf("%w: %s", ErrOAuthGateMissing, path)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read codex_oauth_gate.json: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("%w: expected JSON object", ErrOAuthGateCorrupt)
	}
	var gate OAuthPoolGate
	if err := json.Unmarshal(trimmed, &gate); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOAuthGateCorrupt, err)
	}
	switch strings.ToLower(strings.TrimSpace(gate.Status)) {
	case OAuthPoolStatusDisabled, OAuthPoolStatusFull:
	case OAuthPoolStatusCanary:
		if strings.TrimSpace(gate.CanarySeatID) == "" {
			return nil, fmt.Errorf("%w: canary status missing canary_seat_id", ErrOAuthGateCorrupt)
		}
	default:
		return nil, fmt.Errorf("%w: invalid or missing status %q", ErrOAuthGateCorrupt, gate.Status)
	}
	gateRuntimeFor(path).observed.Store(true)
	return &gate, nil
}

func (s *Store) saveOAuthPoolGateLocked(gate *OAuthPoolGate) error {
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
	if err := backup.WriteFileAtomic(path, raw, 0o600); err != nil {
		return err
	}
	gateRuntimeFor(path).observed.Store(true)
	return nil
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
	rt := gateRuntimeFor(path)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return s.saveOAuthPoolGateLocked(gate)
}

// EffectiveStatus returns the active operational status at time now.
// Non-nil gates with empty or unknown status fail closed as disabled.
func (g *OAuthPoolGate) EffectiveStatus(now time.Time) string {
	if envTruthy(envCodexOAuthDisabled) {
		return OAuthPoolStatusDisabled
	}
	if g == nil {
		return OAuthPoolStatusFull
	}
	switch strings.ToLower(strings.TrimSpace(g.Status)) {
	case OAuthPoolStatusDisabled:
		if g.AutoRecover && g.CooldownUntil != nil && !now.Before(*g.CooldownUntil) {
			return OAuthPoolStatusFull
		}
		return OAuthPoolStatusDisabled
	case OAuthPoolStatusCanary:
		if g.CooldownUntil != nil && now.Before(*g.CooldownUntil) {
			return OAuthPoolStatusDisabled
		}
		if strings.TrimSpace(g.CanarySeatID) == "" {
			return OAuthPoolStatusDisabled
		}
		return OAuthPoolStatusCanary
	case OAuthPoolStatusFull:
		if g.CooldownUntil != nil && now.Before(*g.CooldownUntil) {
			return OAuthPoolStatusDisabled
		}
		return OAuthPoolStatusFull
	default:
		// Missing or unknown gate state fails closed.
		return OAuthPoolStatusDisabled
	}
}

// IsDisabled reports whether the Codex OAuth pool must send zero traffic and
// run zero background polling at time now.
func (g *OAuthPoolGate) IsDisabled(now time.Time) bool {
	return g.EffectiveStatus(now) == OAuthPoolStatusDisabled
}

// IsQuotaResetLock reports whether the gate is a temporary auto-recovering
// 429/quota-reset pause (never a confirmed Item 633 downgrade lock, 401 ban
// wave, canary gate, or env-forced disable).
func (g *OAuthPoolGate) IsQuotaResetLock() bool {
	if g == nil || envTruthy(envCodexOAuthDisabled) {
		return false
	}
	return strings.ToLower(strings.TrimSpace(g.Status)) == OAuthPoolStatusDisabled &&
		g.AutoRecover &&
		strings.ToLower(strings.TrimSpace(g.CooldownKind)) == OAuthCooldownKindQuotaReset &&
		strings.TrimSpace(g.ItemRef) == ""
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
	kind := ""
	if strings.TrimSpace(itemRef) != "" {
		kind = OAuthCooldownKindDowngrade
	}
	g.DisableWithPolicy(now, cooldownUntil, reason, itemRef, kind, false)
}

// DisableWithPolicy transitions the gate to disabled with an explicit cooldown
// kind and auto-recovery policy. Confirmed downgrade locks (Item 633) and 401
// ban waves always use autoRecover=false; temporary 429 quota-reset pauses use
// autoRecover=true so OAuth resumes automatically at the next 5h seat reset.
func (g *OAuthPoolGate) DisableWithPolicy(now, cooldownUntil time.Time, reason, itemRef, cooldownKind string, autoRecover bool) {
	nowUTC := now.UTC()
	if cooldownUntil.IsZero() {
		cooldownUntil = now.Add(DefaultCooldownDuration)
	}
	g.Version = 1
	g.Status = OAuthPoolStatusDisabled
	g.Reason = strings.TrimSpace(reason)
	g.ItemRef = strings.TrimSpace(itemRef)
	g.CooldownKind = strings.TrimSpace(cooldownKind)
	g.AutoRecover = autoRecover
	g.DisabledAt = &nowUTC
	g.CooldownUntil = &cooldownUntil
	g.CanarySeatID = ""
	g.CanarySeatName = ""
	g.CanaryStartedAt = nil
	g.ConfirmAfter = nil
	g.ConfirmDelayMins = 0
	g.ConfirmedAt = nil
	g.MaxSeats = 0
	g.CanaryTelemetry = nil
	g.UpdatedAt = nowUTC
}

// Trip disables the gate due to an automatic circuit-breaker event without
// shortening any longer active cooldown window.
func (g *OAuthPoolGate) Trip(now time.Time, cooldown time.Duration, reason string) {
	g.TripWithPolicy(now, cooldown, reason, g.ItemRef, "", false)
}

// TripWithPolicy disables the gate due to an automatic circuit-breaker event
// with explicit cooldown kind and auto-recovery semantics, without shortening
// any longer active cooldown window.
func (g *OAuthPoolGate) TripWithPolicy(now time.Time, cooldown time.Duration, reason, itemRef, cooldownKind string, autoRecover bool) {
	if cooldown <= 0 {
		if autoRecover {
			cooldown = DefaultCircuit429Cooldown
		} else {
			cooldown = DefaultCooldownDuration
		}
	}
	deadline := now.Add(cooldown)
	if g.CooldownUntil != nil && g.CooldownUntil.After(deadline) {
		deadline = *g.CooldownUntil
		if !g.AutoRecover {
			autoRecover = false
			if g.CooldownKind != "" {
				cooldownKind = g.CooldownKind
			}
			if g.ItemRef != "" {
				itemRef = g.ItemRef
			}
		}
	}
	prevTrips := g.TripCount
	g.DisableWithPolicy(now, deadline, reason, itemRef, cooldownKind, autoRecover)
	nowUTC := now.UTC()
	g.TripCount = prevTrips + 1
	g.LastTrippedAt = &nowUTC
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
	g.AutoRecover = false
	g.CooldownKind = ""
	g.CanarySeatID = seatID
	g.CanarySeatName = strings.TrimSpace(seatName)
	g.CanaryStartedAt = &nowUTC
	g.ConfirmAfter = &confirmAt
	g.ConfirmDelayMins = int(confirmDelay / time.Minute)
	g.ConfirmedAt = nil
	g.MaxSeats = 1
	g.CanaryTelemetry = &CanaryTelemetry{}
	g.UpdatedAt = nowUTC
	return nil
}

// RecordCanarySuccess records a verified healthy request or probe on the active
// canary seat so ConfirmFull can validate recorded telemetry.
func (g *OAuthPoolGate) RecordCanarySuccess(now time.Time, seatID string) bool {
	if g == nil || strings.ToLower(strings.TrimSpace(g.Status)) != OAuthPoolStatusCanary {
		return false
	}
	seatID = strings.TrimSpace(seatID)
	if seatID == "" || seatID != g.CanarySeatID {
		return false
	}
	if g.CanaryTelemetry == nil {
		g.CanaryTelemetry = &CanaryTelemetry{}
	}
	nowUTC := now.UTC()
	g.CanaryTelemetry.SuccessCount++
	if g.CanaryTelemetry.FirstSuccessAt == nil {
		first := nowUTC
		g.CanaryTelemetry.FirstSuccessAt = &first
	}
	last := nowUTC
	probe := nowUTC
	g.CanaryTelemetry.LastSuccessAt = &last
	g.CanaryTelemetry.LastProbeAt = &probe
	g.CanaryTelemetry.LastProbeHealthy = true
	g.UpdatedAt = nowUTC
	return true
}

// RecordCanaryFailure records an unhealthy response or auth failure on the
// active canary seat.
func (g *OAuthPoolGate) RecordCanaryFailure(now time.Time, seatID string, status int, reason string) bool {
	if g == nil || strings.ToLower(strings.TrimSpace(g.Status)) != OAuthPoolStatusCanary {
		return false
	}
	seatID = strings.TrimSpace(seatID)
	if seatID == "" || seatID != g.CanarySeatID {
		return false
	}
	if g.CanaryTelemetry == nil {
		g.CanaryTelemetry = &CanaryTelemetry{}
	}
	nowUTC := now.UTC()
	switch status {
	case 429:
		g.CanaryTelemetry.Error429Count++
	case 401:
		g.CanaryTelemetry.Error401Count++
	default:
		g.CanaryTelemetry.OtherErrorCount++
	}
	errAt := nowUTC
	probe := nowUTC
	g.CanaryTelemetry.LastErrorAt = &errAt
	g.CanaryTelemetry.LastErrorReason = strings.TrimSpace(reason)
	g.CanaryTelemetry.LastProbeAt = &probe
	g.CanaryTelemetry.LastProbeHealthy = false
	g.UpdatedAt = nowUTC
	return true
}

// ConfirmFull promotes a healthy canary to full pool status only after the
// second confirmation window (15-30m, default 20m) has elapsed AND recorded
// canary telemetry confirms clean, fresh health with zero 429/401/other errors.
func (g *OAuthPoolGate) ConfirmFull(now time.Time, canaryHealthy bool) error {
	if g == nil || strings.ToLower(strings.TrimSpace(g.Status)) != OAuthPoolStatusCanary || strings.TrimSpace(g.CanarySeatID) == "" {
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
	tel := g.CanaryTelemetry
	if tel == nil || tel.SuccessCount <= 0 || tel.LastSuccessAt == nil {
		return fmt.Errorf("%w: no healthy canary requests or probes recorded for seat %s", ErrCanaryTelemetryUnhealthy, g.CanarySeatID)
	}
	if g.CanaryStartedAt != nil && tel.LastSuccessAt.Before(*g.CanaryStartedAt) {
		return fmt.Errorf("%w: recorded canary success predates canary start", ErrCanaryTelemetryUnhealthy)
	}
	if tel.Error429Count > 0 || tel.Error401Count > 0 || tel.OtherErrorCount > 0 {
		return fmt.Errorf("%w: canary recorded errors (429=%d, 401=%d, other=%d, last=%q)",
			ErrCanaryTelemetryUnhealthy, tel.Error429Count, tel.Error401Count, tel.OtherErrorCount, tel.LastErrorReason)
	}
	if !tel.LastProbeHealthy {
		return fmt.Errorf("%w: latest canary probe was not healthy", ErrCanaryTelemetryUnhealthy)
	}
	maxAge := MaxCanaryTelemetryAge
	if g.ConfirmDelayMins > 0 {
		if d := time.Duration(g.ConfirmDelayMins) * time.Minute; d > maxAge {
			maxAge = d
		}
	}
	if now.Sub(*tel.LastSuccessAt) > maxAge {
		return fmt.Errorf("%w: last healthy canary telemetry at %s is stale (> %s old)",
			ErrCanaryTelemetryUnhealthy, tel.LastSuccessAt.Format(time.RFC3339), maxAge)
	}
	nowUTC := now.UTC()
	g.Status = OAuthPoolStatusFull
	g.AutoRecover = false
	g.CooldownKind = ""
	g.ConfirmedAt = &nowUTC
	g.MaxSeats = 0
	g.UpdatedAt = nowUTC
	return nil
}

// OAuthGate loads the gate state and computes its effective status at now.
// On any read/parse error, env disable, or missing required gate, it fails
// closed with a non-nil disabled *OAuthPoolGate so callers checking either
// status or gate.AllowsSeat() are unconditionally blocked.
func (s *Store) OAuthGate(now time.Time) (*OAuthPoolGate, string) {
	if envTruthy(envCodexOAuthDisabled) {
		gate, _ := s.LoadOAuthPoolGate()
		if gate == nil {
			gate = failClosedGate("QUOTASWITCH_CODEX_OAUTH_DISABLED is set")
		}
		return gate, OAuthPoolStatusDisabled
	}
	gate, err := s.LoadOAuthPoolGate()
	if err != nil {
		return failClosedGate("fail-closed: " + err.Error()), OAuthPoolStatusDisabled
	}
	return gate, gate.EffectiveStatus(now)
}

// OAuthGateDisabled reports whether the Codex OAuth pool is disabled at now.
func (s *Store) OAuthGateDisabled(now time.Time) bool {
	_, status := s.OAuthGate(now)
	return status == OAuthPoolStatusDisabled
}

// RecordCanarySuccess atomically records a healthy telemetry reading when the
// persisted gate is currently in canary mode for seatID.
func (s *Store) RecordCanarySuccess(now time.Time, seatID string) error {
	if s == nil || strings.TrimSpace(seatID) == "" {
		return nil
	}
	path := s.OAuthGatePath()
	if path == "" {
		return nil
	}
	rt := gateRuntimeFor(path)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	gate, err := s.LoadOAuthPoolGate()
	if err != nil || gate == nil {
		return err
	}
	if !gate.RecordCanarySuccess(now, seatID) {
		return nil
	}
	return s.saveOAuthPoolGateLocked(gate)
}

// RecordCanaryFailure atomically records an unhealthy telemetry reading when
// the persisted gate is currently in canary mode for seatID.
func (s *Store) RecordCanaryFailure(now time.Time, seatID string, status int, reason string) error {
	if s == nil || strings.TrimSpace(seatID) == "" {
		return nil
	}
	path := s.OAuthGatePath()
	if path == "" {
		return nil
	}
	rt := gateRuntimeFor(path)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	gate, err := s.LoadOAuthPoolGate()
	if err != nil || gate == nil {
		return err
	}
	if !gate.RecordCanaryFailure(now, seatID, status, reason) {
		return nil
	}
	return s.saveOAuthPoolGateLocked(gate)
}

// TripOAuthGate atomically transitions codex_oauth_gate.json back to disabled
// on an automatic circuit-breaker event. If the gate is already disabled or
// unreadable (already failing closed), it leaves the existing file intact.
func (s *Store) TripOAuthGate(now time.Time, cooldown time.Duration, reason string) (*OAuthPoolGate, bool, error) {
	return s.TripOAuthGateWithPolicy(now, cooldown, reason, "", "", false, true)
}

// TripOAuthGateWithPolicy atomically transitions codex_oauth_gate.json to
// disabled with explicit cooldown kind and auto-recovery policy. When
// preserveItemRef is true, any existing gate item_ref is preserved.
func (s *Store) TripOAuthGateWithPolicy(now time.Time, cooldown time.Duration, reason, itemRef, cooldownKind string, autoRecover, preserveItemRef bool) (*OAuthPoolGate, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	path := s.OAuthGatePath()
	if path == "" {
		return nil, false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	rt := gateRuntimeFor(path)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return nil, false, err
	}
	defer unlock()

	gate, err := s.LoadOAuthPoolGate()
	if err != nil {
		if errors.Is(err, ErrOAuthGateMissing) {
			gate = &OAuthPoolGate{Version: 1}
		} else {
			// Already failing closed due to unreadable/corrupted file; do not clobber.
			return failClosedGate("fail-closed: " + err.Error()), false, nil
		}
	}
	if gate != nil && gate.EffectiveStatus(now) == OAuthPoolStatusDisabled {
		return gate, false, nil
	}
	if gate == nil {
		gate = &OAuthPoolGate{Version: 1}
	}
	if preserveItemRef && itemRef == "" {
		itemRef = gate.ItemRef
	}
	gate.TripWithPolicy(now, cooldown, reason, itemRef, cooldownKind, autoRecover)
	if err := s.saveOAuthPoolGateLocked(gate); err != nil {
		return nil, false, err
	}
	return gate, true, nil
}

// ClearQuotaResetGate atomically restores codex_oauth_gate.json to full status
// if and only if it currently holds a temporary quota_reset auto-recover lock.
// Confirmed downgrade locks (Item 633), 401 ban waves, canary gates, corrupt
// files, and env-forced disables are never cleared.
func (s *Store) ClearQuotaResetGate(now time.Time, reason string) (*OAuthPoolGate, bool, error) {
	if s == nil || envTruthy(envCodexOAuthDisabled) {
		return nil, false, nil
	}
	path := s.OAuthGatePath()
	if path == "" {
		return nil, false, nil
	}
	rt := gateRuntimeFor(path)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return nil, false, err
	}
	defer unlock()

	gate, err := s.LoadOAuthPoolGate()
	if err != nil || gate == nil || !gate.IsQuotaResetLock() {
		return gate, false, err
	}
	nowUTC := now.UTC()
	gate.Status = OAuthPoolStatusFull
	gate.Reason = strings.TrimSpace(reason)
	gate.CooldownKind = ""
	gate.AutoRecover = false
	gate.DisabledAt = nil
	gate.CooldownUntil = nil
	gate.UpdatedAt = nowUTC
	if err := s.saveOAuthPoolGateLocked(gate); err != nil {
		return nil, false, err
	}
	return gate, true, nil
}

// OAuthCircuitBreakerConfig configures the sliding windows and trip thresholds
// that automatically disable codex_oauth_gate.json on 429 storms and 401 ban waves.
type OAuthCircuitBreakerConfig struct {
	Window429        time.Duration
	DistinctSeats429 int
	Canary429        int
	Window401        time.Duration
	Threshold401     int
	DistinctSeats401 int
	Canary401        int
	Cooldown         time.Duration
	Cooldown429      time.Duration
}

func DefaultOAuthCircuitBreakerConfig() OAuthCircuitBreakerConfig {
	return OAuthCircuitBreakerConfig{
		Window429:        DefaultCircuit429Window,
		DistinctSeats429: DefaultCircuit429DistinctSeats,
		Canary429:        DefaultCanary429Threshold,
		Window401:        DefaultCircuit401Window,
		Threshold401:     DefaultCircuit401Threshold,
		DistinctSeats401: DefaultCircuit401DistinctSeats,
		Canary401:        DefaultCanary401Threshold,
		Cooldown:         DefaultCooldownDuration,
		Cooldown429:      DefaultCircuit429Cooldown,
	}
}

type circuitEvent struct {
	at     time.Time
	seatID string
}

// OAuthCircuitBreaker tracks ChatGPT OAuth 429 and unrecovered 401 events over
// sliding windows and atomically trips codex_oauth_gate.json back to disabled
// on 429 storms or 401 ban waves.
type OAuthCircuitBreaker struct {
	mu        sync.Mutex
	cfg       OAuthCircuitBreakerConfig
	events429 []circuitEvent
	events401 []circuitEvent
}

func NewOAuthCircuitBreaker(cfg OAuthCircuitBreakerConfig) *OAuthCircuitBreaker {
	def := DefaultOAuthCircuitBreakerConfig()
	if cfg.Window429 <= 0 {
		cfg.Window429 = def.Window429
	}
	if cfg.DistinctSeats429 <= 0 {
		cfg.DistinctSeats429 = def.DistinctSeats429
	}
	if cfg.Canary429 <= 0 {
		cfg.Canary429 = def.Canary429
	}
	if cfg.Window401 <= 0 {
		cfg.Window401 = def.Window401
	}
	if cfg.Threshold401 <= 0 {
		cfg.Threshold401 = def.Threshold401
	}
	if cfg.DistinctSeats401 <= 0 {
		cfg.DistinctSeats401 = def.DistinctSeats401
	}
	if cfg.Canary401 <= 0 {
		cfg.Canary401 = def.Canary401
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = def.Cooldown
	}
	if cfg.Cooldown429 <= 0 {
		cfg.Cooldown429 = def.Cooldown429
	}
	return &OAuthCircuitBreaker{cfg: cfg}
}

func pruneCircuitEvents(events []circuitEvent, now time.Time, window time.Duration) ([]circuitEvent, map[string]struct{}) {
	kept := events[:0]
	seats := make(map[string]struct{}, len(events))
	for _, ev := range events {
		if now.Sub(ev.at) <= window && !ev.at.After(now.Add(time.Minute)) {
			kept = append(kept, ev)
			if ev.seatID != "" {
				seats[ev.seatID] = struct{}{}
			}
		}
	}
	return kept, seats
}

// Record records a ChatGPT OAuth 429 or unrecovered 401/revocation event and
// trips the persisted OAuthPoolGate back to disabled if storm/ban-wave
// thresholds are reached.
func (cb *OAuthCircuitBreaker) Record(store *Store, now time.Time, eventType, seatID string, status int, detail string) (bool, string, error) {
	return cb.RecordWithReset(store, now, eventType, seatID, status, detail, time.Time{})
}

// RecordWithReset behaves like Record while allowing callers to supply the
// earliest upcoming 5h seat reset timestamp for 429-storm recovery. Full-pool
// 429 storms pause OAuth only when no other eligible seat remains usable, using
// nextResetAt (or Cooldown429 when unknown) with auto-recovery enabled,
// reserving the 72h hard lock for confirmed downgrade locks (Item 633), 401
// ban waves, and failed canary checks.
func (cb *OAuthCircuitBreaker) RecordWithReset(store *Store, now time.Time, eventType, seatID string, status int, detail string, nextResetAt time.Time) (bool, string, error) {
	return cb.RecordWithResetAndRemaining(store, now, eventType, seatID, status, detail, nextResetAt, -1)
}

// RecordWithResetAndRemaining is like RecordWithReset, with otherHealthySeats
// reporting how many other eligible ChatGPT OAuth seats still have usable quota
// (negative means infer from store accounts not yet in the 429 window). When
// otherHealthySeats > 0 in full mode, a 429 storm never trips a global lock.
func (cb *OAuthCircuitBreaker) RecordWithResetAndRemaining(store *Store, now time.Time, eventType, seatID string, status int, detail string, nextResetAt time.Time, otherHealthySeats int) (bool, string, error) {
	if cb == nil || store == nil {
		return false, "", nil
	}
	gate, gateStatus := store.OAuthGate(now)
	if gateStatus == OAuthPoolStatusDisabled {
		return false, "", nil
	}
	inCanary := gateStatus == OAuthPoolStatusCanary
	if inCanary && gate != nil && seatID == gate.CanarySeatID {
		_ = store.RecordCanaryFailure(now, seatID, status, detail)
	}

	var shouldTrip bool
	var reason string
	var cooldown time.Duration
	var cooldownKind string
	var autoRecover bool
	preserveItemRef := true

	cb.mu.Lock()
	switch eventType {
	case OAuthCircuitEvent429:
		cb.events429 = append(cb.events429, circuitEvent{at: now, seatID: strings.TrimSpace(seatID)})
		var seats map[string]struct{}
		cb.events429, seats = pruneCircuitEvents(cb.events429, now, cb.cfg.Window429)
		total, distinct := len(cb.events429), len(seats)
		// Overlapping requests can all fail on the same rate-limited seats.
		// Individual seats are cooled/benched per seat by the gateway; never
		// trip a pool-wide lock in full mode while any other eligible seat
		// still has usable quota.
		if inCanary {
			shouldTrip = total >= cb.cfg.Canary429
		} else if otherHealthySeats <= 0 && distinct >= cb.cfg.DistinctSeats429 {
			accounts, err := store.Load()
			if err != nil {
				cb.mu.Unlock()
				return false, "", err
			}
			// Use the same membership for both counts, even if a seat
			// was removed or lost authentication during the window.
			eligible := 0
			distinct = 0
			for _, acct := range accounts.Accounts {
				if acct.AuthMode != AuthModeChatGPT || acct.IsAuthInvalid() {
					continue
				}
				if _, hit := seats[acct.ID]; hit {
					eligible++
					distinct++
					continue
				}
				if acct.AuthStatus == AuthStatusQuotaExhausted {
					continue
				}
				eligible++
			}
			if otherHealthySeats == 0 {
				shouldTrip = distinct >= cb.cfg.DistinctSeats429
			} else {
				shouldTrip = distinct >= cb.cfg.DistinctSeats429 && distinct >= eligible
			}
		}
		if shouldTrip {
			reason = fmt.Sprintf("circuit breaker tripped: 429 storm (%d events across %d seats in %s)", total, distinct, cb.cfg.Window429)
			cb.events429 = nil
			if inCanary {
				cooldown = cb.cfg.Cooldown
				cooldownKind = OAuthCooldownKindDowngrade
				autoRecover = false
				preserveItemRef = true
			} else {
				cooldown = cb.cfg.Cooldown429
				if !nextResetAt.IsZero() && nextResetAt.After(now) {
					if wait := nextResetAt.Sub(now); wait > cooldown {
						cooldown = wait
					}
				}
				if cooldown > MaxCircuit429Cooldown {
					cooldown = MaxCircuit429Cooldown
				}
				cooldownKind = OAuthCooldownKindQuotaReset
				autoRecover = true
				preserveItemRef = false
			}
		}
	case OAuthCircuitEvent401:
		cb.events401 = append(cb.events401, circuitEvent{at: now, seatID: strings.TrimSpace(seatID)})
		var seats map[string]struct{}
		cb.events401, seats = pruneCircuitEvents(cb.events401, now, cb.cfg.Window401)
		total, distinct := len(cb.events401), len(seats)
		if (inCanary && total >= cb.cfg.Canary401) || (!inCanary && (total >= cb.cfg.Threshold401 || distinct >= cb.cfg.DistinctSeats401)) {
			shouldTrip = true
			reason = fmt.Sprintf("circuit breaker tripped: 401 ban wave (%d events across %d seats in %s)", total, distinct, cb.cfg.Window401)
			cb.events401 = nil
			cooldown = cb.cfg.Cooldown
			cooldownKind = OAuthCooldownKindBanWave
			autoRecover = false
			preserveItemRef = true
		}
	}
	cb.mu.Unlock()

	if !shouldTrip {
		return false, "", nil
	}
	_, tripped, err := store.TripOAuthGateWithPolicy(now, cooldown, reason, "", cooldownKind, autoRecover, preserveItemRef)
	return tripped, reason, err
}
