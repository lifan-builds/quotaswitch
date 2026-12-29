// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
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

const codexPoolStateFilename = "codex_pool_state.json"

type persistedSessionAffinity struct {
	SeatID                 string    `json:"seat_id"`
	UpstreamSessionID      string    `json:"upstream_session_id,omitempty"`
	UpstreamPromptCacheKey string    `json:"upstream_prompt_cache_key,omitempty"`
	ExpiresAt              time.Time `json:"expires_at"`
}

type persistedCodexPoolState struct {
	Version         int                                 `json:"version"`
	UpdatedAt       time.Time                           `json:"updated_at"`
	BenchedUntil    map[string]time.Time                `json:"benched_until,omitempty"`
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
	defer p.mu.Unlock()
	if p.benchedUntil == nil {
		p.benchedUntil = make(map[string]time.Time)
	}
	if p.cooldownUntil == nil {
		p.cooldownUntil = make(map[string]time.Time)
	}
	if p.sessionAffinity == nil {
		p.sessionAffinity = make(map[string]sessionAffinityBinding)
	}
	for id, until := range state.BenchedUntil {
		id = strings.TrimSpace(id)
		if id == "" || until.IsZero() {
			continue
		}
		if until.After(p.benchedUntil[id]) {
			p.benchedUntil[id] = until
		}
		key := p.cooldownKey(BackendCodex, id)
		if until.After(p.cooldownUntil[key]) {
			p.cooldownUntil[key] = until
		}
	}
	for k, entry := range state.SessionAffinity {
		k = strings.TrimSpace(k)
		seatID := strings.TrimSpace(entry.SeatID)
		if k == "" || seatID == "" || entry.ExpiresAt.IsZero() {
			continue
		}
		if prev, ok := p.sessionAffinity[k]; !ok || entry.ExpiresAt.After(prev.expiresAt) {
			p.sessionAffinity[k] = sessionAffinityBinding{
				seatID:                 seatID,
				upstreamSessionID:      strings.TrimSpace(entry.UpstreamSessionID),
				upstreamPromptCacheKey: strings.TrimSpace(entry.UpstreamPromptCacheKey),
				expiresAt:              entry.ExpiresAt,
			}
		}
	}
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

	now := p.now()
	state := persistedCodexPoolState{
		Version:   1,
		UpdatedAt: now.UTC(),
	}

	p.mu.Lock()
	for id, until := range p.benchedUntil {
		if !until.After(now) {
			delete(p.benchedUntil, id)
			continue
		}
		if state.BenchedUntil == nil {
			state.BenchedUntil = make(map[string]time.Time)
		}
		state.BenchedUntil[id] = until.UTC()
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

	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, err := filelock.Acquire(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return backup.WriteFileAtomic(path, raw, 0o600)
}
