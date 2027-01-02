// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

const codexPoolStateFilename = "codex_pool_state.json"

type persistedSessionAffinity struct {
	SeatID                 string    `json:"seat_id"`
	UpstreamSessionID      string    `json:"upstream_session_id,omitempty"`
	UpstreamPromptCacheKey string    `json:"upstream_prompt_cache_key,omitempty"`
	ExpiresAt              time.Time `json:"expires_at"`
}

type codexBenchInfo struct {
	At              time.Time `json:"at"`
	Owner           string    `json:"owner,omitempty"`
	ResetKnown      bool      `json:"reset_known,omitempty"`
	ExpectedResetAt time.Time `json:"expected_reset_at,omitempty"`
	// A changed login or workspace bypasses the sampler backoff.
	probeOwner             string
	probeChange, nextProbe time.Time
}

type persistedCodexPoolState struct {
	BenchInfo       map[string]codexBenchInfo           `json:"bench_info,omitempty"`
	Cleared         map[string]time.Time                `json:"cleared,omitempty"`
	Version         int                                 `json:"version"`
	UpdatedAt       time.Time                           `json:"updated_at"`
	BenchedUntil    map[string]time.Time                `json:"benched_until,omitempty"`
	SeatInstallIDs  map[string]string                   `json:"seat_installation_ids,omitempty"`
	SessionAffinity map[string]persistedSessionAffinity `json:"session_affinity,omitempty"`
}

// CodexPoolStateFilePath returns the atomic persistence path for Codex pool
// anti-clustering state (sessionAffinity bindings and benchedUntil windows).
func (p *Pool) CodexPoolStateFilePath() string {
	if p == nil {
		return ""
	}
	if override := strings.TrimSpace(p.CodexPoolStatePath); override != "" {
		return override
	}
	if p.CodexStore != nil && strings.TrimSpace(p.CodexStore.SwitcherDir) != "" {
		return filepath.Join(p.CodexStore.SwitcherDir, codexPoolStateFilename)
	}
	return ""
}

// LoadCodexPoolState reloads persisted Codex sessionAffinity bindings and
// benchedUntil entries from disk so gateway restarts never lose anti-clustering
// protections. Expired entries are filtered lazily against p.now() on lookup
// and pruned on the next save.
func (p *Pool) LoadCodexPoolState() error {
	path := p.CodexPoolStateFilePath()
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", codexPoolStateFilename, err)
	}
	var state persistedCodexPoolState
	if err := json.Unmarshal(raw, &state); err != nil {
		return fmt.Errorf("parse %s: %w", codexPoolStateFilename, err)
	}
	p.mu.Lock()
	if p.benchedUntil == nil {
		p.benchedUntil = make(map[string]time.Time)
	}
	if p.benchInfo == nil {
		p.benchInfo = make(map[string]codexBenchInfo)
	}
	if p.cooldownUntil == nil {
		p.cooldownUntil = make(map[string]time.Time)
	}
	if p.seatInstallIDs == nil {
		p.seatInstallIDs = make(map[string]string)
	}
	if p.sessionAffinity == nil {
		p.sessionAffinity = make(map[string]sessionAffinityBinding)
	}
	p.applyCodexClearsLocked(state.Cleared)
	for id, until := range state.BenchedUntil {
		id = strings.TrimSpace(id)
		if id == "" || until.IsZero() {
			continue
		}
		if until.After(p.benchedUntil[id]) {
			p.benchedUntil[id] = until
			info := state.BenchInfo[id]
			if info.At.IsZero() {
				info.At = state.UpdatedAt // Legacy benches have no per-seat timestamp.
				if info.At.IsZero() {
					info.At = p.now()
				}
			}
			p.benchInfo[id] = info
		}
		key := p.cooldownKey(BackendCodex, id)
		if until.After(p.cooldownUntil[key]) {
			p.cooldownUntil[key] = until
		}
	}
	for seatID, installID := range state.SeatInstallIDs {
		seatID = strings.TrimSpace(seatID)
		installID = strings.TrimSpace(installID)
		if seatID == "" || installID == "" {
			continue
		}
		if _, exists := p.seatInstallIDs[seatID]; !exists {
			p.seatInstallIDs[seatID] = installID
		}
	}
	// Transparently migrate any legacy "qs-" prefixed prompt_cache_key entries
	// to clean native UUIDs so no proxy watermark is emitted after upgrade.
	migratedKeys := map[string]string{}
	migrated := false
	for k, entry := range state.SessionAffinity {
		k = strings.TrimSpace(k)
		seatID := strings.TrimSpace(entry.SeatID)
		if k == "" || seatID == "" || entry.ExpiresAt.IsZero() {
			continue
		}
		pck := strings.TrimSpace(entry.UpstreamPromptCacheKey)
		if strings.HasPrefix(pck, "qs-") {
			clean, ok := migratedKeys[pck]
			if !ok {
				clean = newAffinityUUID()
				migratedKeys[pck] = clean
			}
			pck = clean
			migrated = true
		}
		if strings.HasPrefix(k, "pck:qs-") {
			oldKey := strings.TrimPrefix(k, "pck:")
			clean, ok := migratedKeys[oldKey]
			if !ok {
				clean = newAffinityUUID()
				migratedKeys[oldKey] = clean
			}
			k = "pck:" + clean
			migrated = true
		}
		if prev, ok := p.sessionAffinity[k]; !ok || entry.ExpiresAt.After(prev.expiresAt) {
			p.sessionAffinity[k] = sessionAffinityBinding{
				seatID:                 seatID,
				upstreamSessionID:      strings.TrimSpace(entry.UpstreamSessionID),
				upstreamPromptCacheKey: pck,
				expiresAt:              entry.ExpiresAt,
			}
		}
	}
	p.mu.Unlock()
	if migrated {
		_ = p.persistCodexPoolState()
	}
	return nil
}

// codexSeatInstallationID returns a stable, distinct persistent installation_id
// UUID for a Codex seat so seats never share one host-level installation_id.
func (p *Pool) codexSeatInstallationID(seatID string) string {
	seatID = strings.TrimSpace(seatID)
	if p == nil || seatID == "" {
		return ""
	}
	p.mu.Lock()
	if p.seatInstallIDs == nil {
		p.seatInstallIDs = make(map[string]string)
	}
	if id := p.seatInstallIDs[seatID]; id != "" {
		p.mu.Unlock()
		return id
	}
	id := newAffinityUUID()
	p.seatInstallIDs[seatID] = id
	p.mu.Unlock()
	_ = p.persistCodexPoolState()
	return id
}

// ClearCodexBench updates the offline state and records a per-seat reset
// timestamp. Every pool sharing this store applies each reset once.
func ClearCodexBench(dir, id string) (bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	path := filepath.Join(dir, codexPoolStateFilename)
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return false, err
	}
	defer unlock()
	state := persistedCodexPoolState{Version: 1}
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(raw, &state); err != nil {
			return false, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if state.Cleared == nil {
		state.Cleared = make(map[string]time.Time)
	}
	now := time.Now().UTC()
	benched := state.BenchedUntil[id].After(now)
	benchAt := state.BenchInfo[id].At
	if benchAt.IsZero() && benched {
		benchAt = state.UpdatedAt
	}
	at := now
	for _, prev := range []time.Time{benchAt, state.Cleared[id]} {
		if !at.After(prev) {
			at = prev.Add(time.Nanosecond)
		}
	}
	state.Cleared[id] = at
	delete(state.BenchedUntil, id)
	delete(state.BenchInfo, id)
	return benched, writeCodexPoolState(path, state)
}

func (p *Pool) clearCodexBenchLocked(id string) {
	key := p.cooldownKey(BackendCodex, id)
	delete(p.benchedUntil, id)
	delete(p.benchInfo, id)
	delete(p.cooldownUntil, key)
	delete(p.rateLimitUntil, key)
	delete(p.seatHeadroom, key)
	delete(p.weeklyHistory, id)
	if pacer := p.seatPacers[id]; pacer != nil {
		pacer.paceUntil = time.Time{}
	}
}

func (p *Pool) applyCodexClearsLocked(cleared map[string]time.Time) {
	for id, at := range cleared {
		if at.After(p.benchClearedAt[id]) && at.After(p.benchInfo[id].At) {
			p.clearCodexBenchLocked(id)
		}
	}
	p.benchClearedAt = cleared
}

func (p *Pool) syncCodexClears() {
	path := p.CodexPoolStateFilePath()
	if path == "" {
		return
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	// Leave in-memory benches intact on I/O or parse failure. Persistence
	// still returns the error and refuses to overwrite the unreadable file.
	_ = p.readCodexClears(path)
}

// Pool state is replaced atomically. Skip parsing session affinity on the
// request path unless another process has replaced the file.
func (p *Pool) readCodexClears(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if prev := p.poolStateFile; prev != nil && os.SameFile(info, prev) && info.ModTime().Equal(prev.ModTime()) {
		return nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var state struct {
		Cleared map[string]time.Time `json:"cleared"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return err
	}
	p.mu.Lock()
	p.applyCodexClearsLocked(state.Cleared)
	p.mu.Unlock()
	p.poolStateFile = info
	return nil
}

// persistCodexPoolState atomically persists active benchedUntil and
// sessionAffinity state via temp file + fsync + rename (backup.WriteFileAtomic).
// Callers MUST NOT hold p.mu when invoking this method.
func (p *Pool) persistCodexPoolState() error {
	path := p.CodexPoolStateFilePath()
	if path == "" {
		return nil
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if err := p.readCodexClears(path); err != nil {
		return err
	}

	now := p.now()
	state := persistedCodexPoolState{
		Version:   1,
		UpdatedAt: now.UTC(),
	}

	p.mu.Lock()
	state.Cleared = maps.Clone(p.benchClearedAt)
	for id, until := range p.benchedUntil {
		if !until.After(now) {
			delete(p.benchedUntil, id)
			continue
		}
		if state.BenchedUntil == nil {
			state.BenchedUntil = make(map[string]time.Time)
			state.BenchInfo = make(map[string]codexBenchInfo)
		}
		state.BenchedUntil[id] = until.UTC()
		state.BenchInfo[id] = p.benchInfo[id]
	}
	for seatID, installID := range p.seatInstallIDs {
		if strings.TrimSpace(seatID) == "" || strings.TrimSpace(installID) == "" {
			continue
		}
		if state.SeatInstallIDs == nil {
			state.SeatInstallIDs = make(map[string]string)
		}
		state.SeatInstallIDs[seatID] = installID
	}
	for k, entry := range p.sessionAffinity {
		if !entry.expiresAt.After(now) {
			delete(p.sessionAffinity, k)
			continue
		}
		if state.SessionAffinity == nil {
			state.SessionAffinity = make(map[string]persistedSessionAffinity)
		}
		state.SessionAffinity[k] = persistedSessionAffinity{
			SeatID:                 entry.seatID,
			UpstreamSessionID:      entry.upstreamSessionID,
			UpstreamPromptCacheKey: entry.upstreamPromptCacheKey,
			ExpiresAt:              entry.expiresAt.UTC(),
		}
	}
	p.mu.Unlock()

	if err := writeCodexPoolState(path, state); err != nil {
		return err
	}
	p.poolStateFile, err = os.Stat(path)
	return err
}

func writeCodexPoolState(path string, state persistedCodexPoolState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(path, append(raw, '\n'), 0o600)
}
