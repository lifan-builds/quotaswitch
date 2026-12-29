// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

const (
	defaultAutoReloginCooldown       = 15 * time.Minute
	defaultAutoReloginMaxAttempts    = 2
	defaultAutoReloginInterSeatDelay = 12 * time.Second
	defaultAutoReloginTimeout        = 5 * time.Minute
	autoReloginStateFilename         = "auto_relogin_state.json"
	autoReloginLockFilename          = "relogin.lock"
	autoReloginStateVersion          = 1
)

// AutoReloginRequest describes a Codex OAuth seat that transitioned into an
// invalid/reauth-needed state and should be re-authenticated automatically.
type AutoReloginRequest struct {
	AccountID string
	Seat      string
	Email     string
	Reason    string
	Source    string
	Force     bool
}

// AutoReloginResult captures the structured outcome of one auto-relogin attempt.
type AutoReloginResult struct {
	Outcome string // "recovered", "hard_stopped", "failed", "skipped"
	Reason  string
}

// AutoReloginSeatState is persisted per Codex account ID in auto_relogin_state.json.
type AutoReloginSeatState struct {
	AccountID        string     `json:"account_id"`
	Seat             string     `json:"seat,omitempty"`
	TokenFingerprint string     `json:"token_fingerprint,omitempty"`
	Attempts         int        `json:"attempts"`
	LastOutcome      string     `json:"last_outcome"`
	LastReason       string     `json:"last_reason,omitempty"`
	LastSource       string     `json:"last_source,omitempty"`
	LastAttemptAt    *time.Time `json:"last_attempt_at,omitempty"`
	LastRecoveredAt  *time.Time `json:"last_recovered_at,omitempty"`
	NextAllowedAt    *time.Time `json:"next_allowed_at,omitempty"`
}

// AutoReloginStateFile tracks serialized auto-relogin attempts across processes.
type AutoReloginStateFile struct {
	Version        int                             `json:"version"`
	LastFinishedAt *time.Time                      `json:"last_finished_at,omitempty"`
	Seats          map[string]AutoReloginSeatState `json:"seats"`
}

// AutoReloginer serializes immediate Codex OAuth re-authentication across both
// in-process callers and sibling daemons (gateway + autoswitch) via a file lock.
type AutoReloginer struct {
	Store          *Store
	StateDir       string
	ScriptPath     string
	PythonBin      string
	Enabled        bool
	Cooldown       time.Duration
	MaxAttempts    int
	InterSeatDelay time.Duration
	AttemptTimeout time.Duration
	Now            func() time.Time
	Sleep          func(ctx context.Context, d time.Duration) error
	Logf           func(format string, args ...any)
	Run            func(ctx context.Context, req AutoReloginRequest) AutoReloginResult
	OnRecovered    func(req AutoReloginRequest)

	mu        sync.Mutex
	started   bool
	runningID string
	queued    map[string]struct{}
	queue     []AutoReloginRequest
	notify    chan struct{}
	idleCh    chan struct{}
}

// NewAutoReloginer constructs a default AutoReloginer backed by relogin.py.
// Set QUOTASWITCH_AUTO_RELOGIN=0 to disable automatic background relogin.
func NewAutoReloginer(store *Store, stateDir string, logf func(string, ...any)) *AutoReloginer {
	if strings.TrimSpace(stateDir) == "" && store != nil {
		stateDir = DefaultAutoReloginStateDir(store.SwitcherDir)
	}
	scriptPath := resolveReloginScriptPath()
	enabled := !envDisabled(os.Getenv("QUOTASWITCH_AUTO_RELOGIN")) && scriptPath != ""
	return &AutoReloginer{
		Store:          store,
		StateDir:       stateDir,
		ScriptPath:     scriptPath,
		PythonBin:      resolveReloginPython(),
		Enabled:        enabled,
		Cooldown:       defaultAutoReloginCooldown,
		MaxAttempts:    defaultAutoReloginMaxAttempts,
		InterSeatDelay: defaultAutoReloginInterSeatDelay,
		AttemptTimeout: defaultAutoReloginTimeout,
		Now:            time.Now,
		Logf:           logf,
	}
}

func envDisabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

func resolveReloginScriptPath() string {
	if custom := strings.TrimSpace(os.Getenv("QUOTASWITCH_RELOGIN_SCRIPT")); custom != "" {
		if info, err := os.Stat(custom); err == nil && !info.IsDir() {
			return custom
		}
		return ""
	}
	const relSkillPath = ".agents/skills/quotaswitch-relogin/scripts/relogin.py"
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = resolved
		}
		dir := filepath.Dir(exe)
		for range 4 {
			candidates = append(candidates, filepath.Join(dir, relSkillPath))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, relSkillPath))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates,
			filepath.Join(home, "Project", "quotaswitch", relSkillPath),
			filepath.Join(home, ".agents", "skills", "quotaswitch-relogin", "scripts", "relogin.py"),
			filepath.Join(home, ".gemini", "skills", "quotaswitch-relogin", "scripts", "relogin.py"),
		)
	}
	for _, path := range candidates {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path
		}
	}
	return ""
}

func resolveReloginPython() string {
	if custom := strings.TrimSpace(os.Getenv("QUOTASWITCH_RELOGIN_PYTHON")); custom != "" {
		return custom
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		uvPy := filepath.Join(home, ".local", "share", "uv", "tools", "agent-autofill", "bin", "python3")
		if info, err := os.Stat(uvPy); err == nil && !info.IsDir() {
			return uvPy
		}
	}
	return "python3"
}

func (a *AutoReloginer) now() time.Time {
	if a != nil && a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

func (a *AutoReloginer) cooldown() time.Duration {
	if a.Cooldown > 0 {
		return a.Cooldown
	}
	return defaultAutoReloginCooldown
}

func (a *AutoReloginer) maxAttempts() int {
	if a.MaxAttempts > 0 {
		return a.MaxAttempts
	}
	return defaultAutoReloginMaxAttempts
}

func (a *AutoReloginer) interSeatDelay() time.Duration {
	if a.InterSeatDelay < 0 {
		return 0
	}
	if a.InterSeatDelay > 0 {
		return a.InterSeatDelay
	}
	return defaultAutoReloginInterSeatDelay
}

func (a *AutoReloginer) attemptTimeout() time.Duration {
	if a.AttemptTimeout > 0 {
		return a.AttemptTimeout
	}
	return defaultAutoReloginTimeout
}

// DefaultAutoReloginStateDir maps a Codex switcher dir (<home>/codex) back to
// the shared QuotaSwitch state dir (<home>) so CLI, daemons, and relogin.py
// share relogin.lock and auto_relogin_state.json.
func DefaultAutoReloginStateDir(switcherDir string) string {
	dir := strings.TrimSpace(switcherDir)
	if dir == "" {
		return ""
	}
	if filepath.Base(dir) == "codex" {
		return filepath.Dir(dir)
	}
	return dir
}

func (a *AutoReloginer) stateDir() string {
	if strings.TrimSpace(a.StateDir) != "" {
		return a.StateDir
	}
	if a.Store != nil {
		return DefaultAutoReloginStateDir(a.Store.SwitcherDir)
	}
	return ""
}

func (a *AutoReloginer) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if a.Sleep != nil {
		return a.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *AutoReloginer) logf(format string, args ...any) {
	if a != nil && a.Logf != nil {
		a.Logf(format, args...)
	}
}

// Start launches the single background worker goroutine that drains queued
// relogin requests sequentially. Calling Start more than once is a no-op.
func (a *AutoReloginer) Start(ctx context.Context) {
	if a == nil || !a.Enabled {
		return
	}
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return
	}
	a.started = true
	if a.queued == nil {
		a.queued = make(map[string]struct{})
	}
	if a.notify == nil {
		a.notify = make(chan struct{}, 1)
	}
	a.mu.Unlock()

	go a.worker(ctx)
}

// Trigger enqueues a seat for immediate serialized auto-relogin. It is safe for
// concurrent callers and deduplicates while the seat is queued or running.
func (a *AutoReloginer) Trigger(req AutoReloginRequest) bool {
	if a == nil || !a.Enabled {
		return false
	}
	req.AccountID = strings.TrimSpace(req.AccountID)
	if req.AccountID == "" {
		return false
	}
	a.mu.Lock()
	if !a.started {
		a.mu.Unlock()
		return false
	}
	if a.runningID == req.AccountID {
		a.mu.Unlock()
		return false
	}
	if _, exists := a.queued[req.AccountID]; exists {
		a.mu.Unlock()
		return false
	}
	a.queued[req.AccountID] = struct{}{}
	a.queue = append(a.queue, req)
	notify := a.notify
	a.mu.Unlock()

	select {
	case notify <- struct{}{}:
	default:
	}
	return true
}

// WaitIdle waits until all queued and running auto-relogin attempts finish.
func (a *AutoReloginer) WaitIdle(ctx context.Context) error {
	if a == nil {
		return nil
	}
	for {
		a.mu.Lock()
		if len(a.queue) == 0 && a.runningID == "" {
			a.mu.Unlock()
			return nil
		}
		if a.idleCh == nil {
			a.idleCh = make(chan struct{})
		}
		ch := a.idleCh
		a.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (a *AutoReloginer) worker(ctx context.Context) {
	defer func() {
		a.mu.Lock()
		a.started = false
		a.queue = nil
		a.queued = make(map[string]struct{})
		a.runningID = ""
		ch := a.idleCh
		a.idleCh = nil
		a.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}()

	for {
		if ctx.Err() != nil {
			return
		}
		req, ok := a.nextRequest()
		if !ok {
			a.signalIdle()
			select {
			case <-ctx.Done():
				return
			case <-a.notify:
				continue
			}
		}
		a.processRequest(ctx, req)
		a.finishRequest()
		if ctx.Err() != nil {
			return
		}
	}
}

func (a *AutoReloginer) nextRequest() (AutoReloginRequest, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.queue) == 0 {
		return AutoReloginRequest{}, false
	}
	req := a.queue[0]
	a.queue = a.queue[1:]
	delete(a.queued, req.AccountID)
	a.runningID = req.AccountID
	return req, true
}

func (a *AutoReloginer) finishRequest() {
	a.mu.Lock()
	a.runningID = ""
	idle := len(a.queue) == 0
	var ch chan struct{}
	if idle && a.idleCh != nil {
		ch = a.idleCh
		a.idleCh = nil
	}
	a.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (a *AutoReloginer) signalIdle() {
	a.mu.Lock()
	var ch chan struct{}
	if len(a.queue) == 0 && a.runningID == "" && a.idleCh != nil {
		ch = a.idleCh
		a.idleCh = nil
	}
	a.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

// LoadAutoReloginState reads auto_relogin_state.json from stateDir.
func LoadAutoReloginState(stateDir string) (*AutoReloginStateFile, error) {
	state := &AutoReloginStateFile{
		Version: autoReloginStateVersion,
		Seats:   make(map[string]AutoReloginSeatState),
	}
	if strings.TrimSpace(stateDir) == "" {
		return state, nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, autoReloginStateFilename))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(raw, state); err != nil {
		return nil, err
	}
	if state.Version == 0 {
		state.Version = autoReloginStateVersion
	}
	if state.Seats == nil {
		state.Seats = make(map[string]AutoReloginSeatState)
	}
	return state, nil
}

func saveAutoReloginState(stateDir string, state *AutoReloginStateFile) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if state.Version == 0 {
		state.Version = autoReloginStateVersion
	}
	if state.Seats == nil {
		state.Seats = make(map[string]AutoReloginSeatState)
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(filepath.Join(stateDir, autoReloginStateFilename), raw, 0o600)
}

func (a *AutoReloginer) processRequest(ctx context.Context, req AutoReloginRequest) AutoReloginResult {
	if ctx.Err() != nil {
		return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
	}
	dir := a.stateDir()
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			a.logf("auto_relogin seat=%s id=%s outcome=failed reason=%q", req.Seat, req.AccountID, "state_dir_error")
			return AutoReloginResult{Outcome: "failed", Reason: err.Error()}
		}
		unlock, err := filelock.AcquireContext(ctx, filepath.Join(dir, autoReloginLockFilename))
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
			}
			a.logf("auto_relogin seat=%s id=%s outcome=failed reason=%q", req.Seat, req.AccountID, "lock_error")
			return AutoReloginResult{Outcome: "failed", Reason: err.Error()}
		}
		defer unlock()
	}
	if ctx.Err() != nil {
		return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
	}

	now := a.now()
	var tokenFP string
	seatLabel := strings.TrimSpace(req.Seat)
	if a.Store != nil {
		data, err := a.Store.Load()
		if err != nil {
			a.logf("auto_relogin seat=%s id=%s outcome=failed reason=%q", seatLabel, req.AccountID, "store_load_error")
			return AutoReloginResult{Outcome: "failed", Reason: err.Error()}
		}
		acct := data.ByID(req.AccountID)
		if acct == nil {
			return AutoReloginResult{Outcome: "skipped", Reason: "account_not_found"}
		}
		if acct.AuthMode != AuthModeChatGPT {
			return AutoReloginResult{Outcome: "skipped", Reason: "non_oauth_account"}
		}
		if gate, status := a.Store.OAuthGate(now); status == OAuthPoolStatusDisabled || !gate.AllowsSeat(*acct, now) {
			return AutoReloginResult{Outcome: "skipped", Reason: "oauth_pool_disabled"}
		}
		if seatLabel == "" {
			seatLabel = acct.DisplayName()
		}
		if req.Email == "" {
			req.Email = acct.EmailString()
		}
		if !req.Force && !acct.IsAuthInvalid() {
			return AutoReloginResult{Outcome: "skipped", Reason: "already_recovered"}
		}
		tokenFP = authTokenFingerprint(acct.AuthData.RefreshToken)
	}
	if seatLabel == "" {
		seatLabel = req.AccountID
	}
	req.Seat = seatLabel

	state, err := LoadAutoReloginState(dir)
	if err != nil {
		state = &AutoReloginStateFile{
			Version: autoReloginStateVersion,
			Seats:   make(map[string]AutoReloginSeatState),
		}
	}

	seatState := state.Seats[req.AccountID]
	seatState.AccountID = req.AccountID
	seatState.Seat = seatLabel
	if tokenFP != "" && seatState.TokenFingerprint != "" && seatState.TokenFingerprint != tokenFP {
		// Token changed on disk (e.g. renewed seat later revoked again): reset budget.
		seatState.Attempts = 0
		seatState.NextAllowedAt = nil
	}

	maxAttempts := a.maxAttempts()
	if !req.Force {
		if seatState.Attempts >= maxAttempts {
			return AutoReloginResult{Outcome: "skipped", Reason: "retry_budget_exhausted"}
		}
		if seatState.NextAllowedAt != nil && now.Before(*seatState.NextAllowedAt) {
			return AutoReloginResult{Outcome: "skipped", Reason: "cooldown"}
		}
	}

	if delay := a.interSeatDelay(); delay > 0 && state.LastFinishedAt != nil {
		if wait := delay - now.Sub(*state.LastFinishedAt); wait > 0 {
			if err := a.sleep(ctx, wait); err != nil {
				return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
			}
			now = a.now()
		}
	}
	if ctx.Err() != nil {
		return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
	}

	prevAttempts := seatState.Attempts
	prevNextAllowedAt := seatState.NextAllowedAt
	attempt := prevAttempts + 1
	seatState.TokenFingerprint = tokenFP
	seatState.Attempts = attempt
	seatState.LastOutcome = "running"
	seatState.LastReason = strings.TrimSpace(req.Reason)
	seatState.LastSource = strings.TrimSpace(req.Source)
	startedAt := now
	seatState.LastAttemptAt = &startedAt
	state.Seats[req.AccountID] = seatState
	_ = saveAutoReloginState(dir, state)

	a.logf("auto_relogin seat=%s id=%s source=%s outcome=started attempt=%d reason=%q", seatLabel, req.AccountID, req.Source, attempt, req.Reason)

	runCtx, cancel := context.WithTimeout(ctx, a.attemptTimeout())
	var res AutoReloginResult
	if a.Run != nil {
		res = a.Run(runCtx, req)
	} else {
		res = a.runReloginScript(runCtx, req)
	}
	cancel()

	// Daemon shutdown/restart canceled the parent context: abort cleanly without
	// burning retry budget or applying a failure cooldown.
	if ctx.Err() != nil {
		seatState.Attempts = prevAttempts
		seatState.NextAllowedAt = prevNextAllowedAt
		seatState.LastOutcome = "canceled"
		seatState.LastReason = "canceled"
		state.Seats[req.AccountID] = seatState
		_ = saveAutoReloginState(dir, state)
		a.logf("auto_relogin seat=%s id=%s source=%s outcome=skipped attempt=%d reason=%q", seatLabel, req.AccountID, req.Source, prevAttempts, "canceled")
		return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
	}

	finished := a.now()
	if res.Outcome == "" {
		res.Outcome = "failed"
	}

	if res.Outcome == "noop" {
		if a.Store != nil {
			if fresh, lErr := a.Store.Load(); lErr == nil {
				if acct := fresh.ByID(req.AccountID); acct != nil && !acct.IsAuthInvalid() {
					res = AutoReloginResult{Outcome: "skipped", Reason: "already_recovered"}
				} else {
					res = AutoReloginResult{Outcome: "failed", Reason: "relogin_noop_seat_still_invalid"}
				}
			} else {
				res = AutoReloginResult{Outcome: "failed", Reason: "relogin_noop_seat_still_invalid"}
			}
		} else {
			res = AutoReloginResult{Outcome: "failed", Reason: "relogin_noop"}
		}
	}

	// Reload store to confirm new token fingerprint on recovery.
	if res.Outcome == "recovered" && a.Store != nil {
		if fresh, lErr := a.Store.Load(); lErr == nil {
			if acct := fresh.ByID(req.AccountID); acct != nil {
				seatState.TokenFingerprint = authTokenFingerprint(acct.AuthData.RefreshToken)
			}
		}
	}

	switch res.Outcome {
	case "recovered":
		seatState.Attempts = 0
		seatState.NextAllowedAt = nil
		seatState.LastRecoveredAt = &finished
		state.LastFinishedAt = &finished
	case "skipped":
		// Do not burn retry budget or cooldown on lock contention or already-recovered no-ops.
		seatState.Attempts = prevAttempts
		seatState.NextAllowedAt = prevNextAllowedAt
	case "hard_stopped":
		// Exhaust the budget for this token so genuinely blocked seats do not loop.
		seatState.Attempts = maxAttempts
		next := finished.Add(a.cooldown())
		seatState.NextAllowedAt = &next
		state.LastFinishedAt = &finished
	default:
		next := finished.Add(a.cooldown())
		seatState.NextAllowedAt = &next
		state.LastFinishedAt = &finished
	}
	seatState.LastOutcome = res.Outcome
	seatState.LastReason = strings.TrimSpace(res.Reason)
	state.Seats[req.AccountID] = seatState
	_ = saveAutoReloginState(dir, state)

	a.logf("auto_relogin seat=%s id=%s source=%s outcome=%s attempt=%d reason=%q", seatLabel, req.AccountID, req.Source, res.Outcome, seatState.Attempts, res.Reason)

	if res.Outcome == "recovered" && a.OnRecovered != nil {
		a.OnRecovered(req)
	}
	return res
}

type reloginScriptReport struct {
	Status      string              `json:"status"`
	Error       string              `json:"error"`
	Reason      string              `json:"reason"`
	Total       int                 `json:"total"`
	Recovered   []reloginScriptItem `json:"recovered"`
	Renewed     []reloginScriptItem `json:"renewed"`
	HardStopped []reloginScriptItem `json:"hard_stopped"`
	Failed      []reloginScriptItem `json:"failed"`
	Blocked     []reloginScriptItem `json:"blocked"`
}

type reloginScriptItem struct {
	AccountID string `json:"account_id"`
	ID        string `json:"id"`
	Reason    string `json:"reason"`
	Status    string `json:"status"`
}

func (item reloginScriptItem) matchesAccount(accountID string) bool {
	if accountID == "" {
		return true
	}
	return item.AccountID == accountID || item.ID == accountID
}

func (item reloginScriptItem) matchesOrUnspecified(accountID string) bool {
	if item.AccountID == "" && item.ID == "" {
		return true
	}
	return item.matchesAccount(accountID)
}

func (a *AutoReloginer) buildReloginScriptEnv(baseEnv []string) []string {
	env := append([]string(nil), baseEnv...)
	home := getEnvVar(env, "HOME")
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = h
		}
	}
	if home != "" {
		localBin := filepath.Join(home, ".local", "bin")
		env = ensurePathEntry(env, localBin)
		if strings.TrimSpace(getEnvVar(env, "FMU_BIN")) == "" {
			fmuCandidate := filepath.Join(localBin, "fmu")
			if info, err := os.Stat(fmuCandidate); err == nil && !info.IsDir() {
				env = setEnvVar(env, "FMU_BIN", fmuCandidate)
			}
		}
	}
	if a.Store != nil {
		if a.Store.SwitcherDir != "" {
			if filepath.Base(a.Store.SwitcherDir) == "codex" {
				env = setEnvVar(env, "QUOTASWITCH_HOME", filepath.Dir(a.Store.SwitcherDir))
				env = unsetEnvVar(env, "CODEX_SWITCHER_HOME")
			} else {
				env = setEnvVar(env, "CODEX_SWITCHER_HOME", a.Store.SwitcherDir)
				if dir := a.stateDir(); dir != "" {
					env = setEnvVar(env, "QUOTASWITCH_HOME", dir)
				}
			}
		} else if dir := a.stateDir(); dir != "" {
			env = setEnvVar(env, "QUOTASWITCH_HOME", dir)
		}
		if a.Store.CodexHome != "" {
			env = setEnvVar(env, "CODEX_HOME", a.Store.CodexHome)
		}
	} else if dir := a.stateDir(); dir != "" {
		env = setEnvVar(env, "QUOTASWITCH_HOME", dir)
	}
	return env
}

func getEnvVar(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix)
		}
	}
	return ""
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+value)
}

func unsetEnvVar(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return out
}

func ensurePathEntry(env []string, dir string) []string {
	if strings.TrimSpace(dir) == "" {
		return env
	}
	cur := getEnvVar(env, "PATH")
	for _, part := range filepath.SplitList(cur) {
		if part == dir {
			return env
		}
	}
	if cur == "" {
		return setEnvVar(env, "PATH", dir)
	}
	return setEnvVar(env, "PATH", dir+string(os.PathListSeparator)+cur)
}

func (a *AutoReloginer) runReloginScript(ctx context.Context, req AutoReloginRequest) AutoReloginResult {
	script := strings.TrimSpace(a.ScriptPath)
	if script == "" {
		return AutoReloginResult{Outcome: "hard_stopped", Reason: "relogin_script_missing"}
	}
	py := strings.TrimSpace(a.PythonBin)
	if py == "" {
		py = "python3"
	}
	args := []string{script, "run", "--account", req.AccountID, "--no-activate"}
	if a.stateDir() != "" {
		args = append(args, "--lock-held")
	}
	cmd := exec.CommandContext(ctx, py, args...)
	cmd.Env = a.buildReloginScriptEnv(os.Environ())

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	if errors.Is(ctx.Err(), context.Canceled) {
		return AutoReloginResult{Outcome: "skipped", Reason: "canceled"}
	}
	if report, ok := parseReloginScriptReport(stdout.Bytes()); ok {
		return classifyReloginScriptReport(report, req.AccountID, runErr)
	}
	if runErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return AutoReloginResult{Outcome: "failed", Reason: "relogin_timeout"}
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = runErr.Error()
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return AutoReloginResult{Outcome: "failed", Reason: msg}
	}
	return AutoReloginResult{Outcome: "failed", Reason: "relogin_unparseable_output"}
}

func hasReloginReportFields(report reloginScriptReport) bool {
	return report.Status != "" ||
		len(report.Recovered) > 0 ||
		len(report.Renewed) > 0 ||
		len(report.HardStopped) > 0 ||
		len(report.Failed) > 0 ||
		len(report.Blocked) > 0 ||
		report.Error != "" ||
		report.Reason != ""
}

func parseReloginScriptReport(raw []byte) (reloginScriptReport, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return reloginScriptReport{}, false
	}
	var report reloginScriptReport
	if err := json.Unmarshal(trimmed, &report); err == nil && hasReloginReportFields(report) {
		return report, true
	}
	// If warnings preceded the JSON report on stdout, scan complete lines from the
	// bottom up and decode the final top-level JSON object (never LastIndexByte('{')).
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var candidate reloginScriptReport
		if err := json.Unmarshal(line, &candidate); err == nil && hasReloginReportFields(candidate) {
			return candidate, true
		}
	}
	return reloginScriptReport{}, false
}

func classifyReloginScriptReport(report reloginScriptReport, accountID string, runErr error) AutoReloginResult {
	for _, item := range append(append([]reloginScriptItem(nil), report.Recovered...), report.Renewed...) {
		if item.matchesAccount(accountID) {
			return AutoReloginResult{Outcome: "recovered", Reason: "relogin_succeeded"}
		}
	}
	for _, item := range report.HardStopped {
		if item.matchesOrUnspecified(accountID) {
			reason := strings.TrimSpace(item.Reason)
			if reason == "" {
				reason = "relogin_hard_stopped"
			}
			if reason == "relogin_already_running" {
				return AutoReloginResult{Outcome: "skipped", Reason: reason}
			}
			return AutoReloginResult{Outcome: "hard_stopped", Reason: reason}
		}
	}
	for _, item := range report.Failed {
		if item.matchesOrUnspecified(accountID) {
			reason := strings.TrimSpace(item.Reason)
			if reason == "" {
				reason = "relogin_failed"
			}
			if reason == "relogin_already_running" {
				return AutoReloginResult{Outcome: "skipped", Reason: reason}
			}
			if isReloginHardStopReason(reason) {
				return AutoReloginResult{Outcome: "hard_stopped", Reason: reason}
			}
			return AutoReloginResult{Outcome: "failed", Reason: reason}
		}
	}
	for _, item := range report.Blocked {
		if item.matchesOrUnspecified(accountID) {
			reason := strings.TrimSpace(item.Reason)
			if reason == "" {
				reason = "relogin_blocked"
			}
			if reason == "relogin_already_running" {
				return AutoReloginResult{Outcome: "skipped", Reason: reason}
			}
			if isReloginHardStopReason(reason) {
				return AutoReloginResult{Outcome: "hard_stopped", Reason: reason}
			}
			return AutoReloginResult{Outcome: "failed", Reason: reason}
		}
	}
	if (report.Status == "ok" || report.Status == "completed") && runErr == nil &&
		len(report.Recovered) == 0 && len(report.Renewed) == 0 &&
		len(report.HardStopped) == 0 && len(report.Failed) == 0 && len(report.Blocked) == 0 {
		return AutoReloginResult{Outcome: "noop", Reason: "no_seat_relogged"}
	}
	reason := strings.TrimSpace(report.Reason)
	if reason == "" {
		reason = strings.TrimSpace(report.Error)
	}
	if reason == "" && runErr != nil {
		reason = runErr.Error()
	}
	if reason == "" {
		reason = fmt.Sprintf("relogin_status_%s", report.Status)
	}
	if reason == "relogin_already_running" {
		return AutoReloginResult{Outcome: "skipped", Reason: reason}
	}
	if isReloginHardStopReason(reason) {
		return AutoReloginResult{Outcome: "hard_stopped", Reason: reason}
	}
	return AutoReloginResult{Outcome: "failed", Reason: reason}
}

func isReloginHardStopReason(reason string) bool {
	lower := strings.ToLower(strings.TrimSpace(reason))
	for _, token := range []string{
		"captcha",
		"human_verification",
		"workspace_selection",
		"workspace_mismatch",
		"identity_mismatch",
		"google_2fa",
		"password_required",
		"otp_resend_limit",
		"unsupported_auth_method",
		"account_disabled",
		"account_suspended",
		"manual_intervention",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
