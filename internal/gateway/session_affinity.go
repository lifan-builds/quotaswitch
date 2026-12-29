// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const (
	defaultSessionAffinityTTL = 36 * time.Hour
	minSessionAffinityTTL     = 24 * time.Hour
	maxSessionAffinityTTL     = 48 * time.Hour
	envSessionAffinityTTL     = "QUOTASWITCH_SESSION_AFFINITY_TTL"
)

var sessionIdentityHeaders = []string{
	"session_id",
	"session-id",
	"conversation_id",
	"thread-id",
}

type sessionAffinityBinding struct {
	seatID                 string
	upstreamSessionID      string
	upstreamPromptCacheKey string
	expiresAt              time.Time
}

type requestSessionInfo struct {
	keys           []string
	promptCacheKey string
	hadZstd        bool
}

type codexSessionOverrides struct {
	rotated              bool
	sessionID            string
	promptCacheKey       string
	clientRequestID      string
	stripTurnHeaders     bool
	clearContentEncoding bool
}

func (p *Pool) sessionAffinityTTL() time.Duration {
	ttl := defaultSessionAffinityTTL
	if p != nil && p.SessionAffinityTTL > 0 {
		ttl = p.SessionAffinityTTL
	} else if raw := strings.TrimSpace(os.Getenv(envSessionAffinityTTL)); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil && parsed > 0 {
			ttl = parsed
		}
	}
	if ttl < minSessionAffinityTTL {
		return minSessionAffinityTTL
	}
	if ttl > maxSessionAffinityTTL {
		return maxSessionAffinityTTL
	}
	return ttl
}

func decodeCodexRequestBody(raw []byte, contentEncoding string) ([]byte, bool) {
	if len(raw) == 0 {
		return raw, false
	}
	if !strings.EqualFold(strings.TrimSpace(contentEncoding), "zstd") {
		return raw, false
	}
	dec, err := zstd.NewReader(bytes.NewReader(raw), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxJSONRequestBytes))
	if err != nil {
		return nil, true
	}
	defer dec.Close()
	out, err := io.ReadAll(io.LimitReader(dec, maxJSONRequestBytes+1))
	if err != nil || len(out) > maxJSONRequestBytes {
		return nil, true
	}
	return out, true
}

func extractRequestSessionInfo(r *http.Request, body []byte, contentEncoding string) requestSessionInfo {
	var info requestSessionInfo
	seen := make(map[string]bool, 6)
	addKey := func(prefix, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		k := prefix + val
		if !seen[k] {
			seen[k] = true
			info.keys = append(info.keys, k)
		}
	}
	if r != nil {
		for _, hdr := range sessionIdentityHeaders {
			addKey("sid:", r.Header.Get(hdr))
		}
	}
	decoded, wasZstd := decodeCodexRequestBody(body, contentEncoding)
	info.hadZstd = wasZstd
	if len(decoded) > 0 {
		var envelope struct {
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		if json.Unmarshal(decoded, &envelope) == nil {
			if pck := strings.TrimSpace(envelope.PromptCacheKey); pck != "" {
				info.promptCacheKey = pck
				addKey("pck:", pck)
			}
		}
	}
	return info
}

func newAffinityUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		copy(b[:], sum[:16])
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func perAccountPromptCacheKey(seatID string) string {
	sum := sha256.Sum256([]byte("quotaswitch-seat:" + seatID))
	return fmt.Sprintf("qs-%s-%s", hex.EncodeToString(sum[:4]), newAffinityUUID())
}

func rewritePromptCacheKey(rawBody []byte, contentEncoding, newKey string) ([]byte, bool) {
	if len(rawBody) == 0 || newKey == "" {
		return rawBody, false
	}
	decoded, wasZstd := decodeCodexRequestBody(rawBody, contentEncoding)
	if len(decoded) == 0 {
		return rawBody, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(decoded, &fields) != nil || fields == nil {
		return rawBody, false
	}
	if _, exists := fields["prompt_cache_key"]; !exists {
		return rawBody, false
	}
	encoded, err := json.Marshal(newKey)
	if err != nil {
		return rawBody, false
	}
	fields["prompt_cache_key"] = encoded
	updated, err := json.Marshal(fields)
	if err != nil {
		return rawBody, false
	}
	return updated, wasZstd
}

// applyCodexSessionAffinity enforces 24-48h sticky session-to-account pinning
// so an existing session_id or prompt_cache_key stays on its bound OAuth seat.
func (p *Pool) applyCodexSessionAffinity(candidates []CodexCandidate, info requestSessionInfo) ([]CodexCandidate, sessionAffinityBinding) {
	if p == nil || len(info.keys) == 0 {
		return candidates, sessionAffinityBinding{}
	}
	now := p.now()
	pruned := false
	p.mu.Lock()
	var bound sessionAffinityBinding
	for _, key := range info.keys {
		entry, ok := p.sessionAffinity[key]
		if !ok {
			continue
		}
		if !entry.expiresAt.After(now) {
			delete(p.sessionAffinity, key)
			pruned = true
			continue
		}
		bound = entry
		break
	}
	p.mu.Unlock()
	if pruned {
		_ = p.persistCodexPoolState()
	}
	if bound.seatID == "" {
		return candidates, sessionAffinityBinding{}
	}
	for i, cand := range candidates {
		if cand.AuthMode == codex.AuthModeChatGPT && cand.ID == bound.seatID {
			if i == 0 {
				return candidates, bound
			}
			// Preserve explicit non-OAuth priority (e.g. credits_first), reserve-based
			// rotation (<= CodexSessionReservePct), and cooldown/rate-limit demotion.
			// Leaving candidates ordered routes to the next healthy seat while returning
			// bound so prepareCodexSeatSession rotates session_id and prompt_cache_key.
			if candidates[0].AuthMode != codex.AuthModeChatGPT ||
				p.isCoolingDown(BackendCodex, cand.ID, now) ||
				p.isCodexTransientRateLimited(cand.ID, now) {
				return candidates, bound
			}
			if e, known := p.codexHeadroom(cand.Account); known && e.remainingPct <= CodexSessionReservePct {
				return candidates, bound
			}
			ordered := make([]CodexCandidate, 0, len(candidates))
			ordered = append(ordered, cand)
			ordered = append(ordered, candidates[:i]...)
			ordered = append(ordered, candidates[i+1:]...)
			return ordered, bound
		}
	}
	// Bound seat is not currently in candidates (e.g. benched or exhausted);
	// return bound so the next seat knows to rotate session_id and prompt_cache_key.
	return candidates, bound
}

func (p *Pool) recordCodexSessionBinding(keys []string, binding sessionAffinityBinding) {
	if p == nil || binding.seatID == "" || len(keys) == 0 {
		return
	}
	now := p.now()
	p.mu.Lock()
	if p.sessionAffinity == nil {
		p.sessionAffinity = make(map[string]sessionAffinityBinding)
	}
	for k, existing := range p.sessionAffinity {
		if !existing.expiresAt.After(now) {
			delete(p.sessionAffinity, k)
		}
	}
	for _, k := range keys {
		if k != "" {
			p.sessionAffinity[k] = binding
		}
	}
	if binding.upstreamSessionID != "" {
		p.sessionAffinity["sid:"+binding.upstreamSessionID] = binding
	}
	if binding.upstreamPromptCacheKey != "" {
		p.sessionAffinity["pck:"+binding.upstreamPromptCacheKey] = binding
	}
	p.mu.Unlock()
	_ = p.persistCodexPoolState()
}

// prepareCodexSeatSession ensures a session_id or prompt_cache_key from Seat A
// is never reused on Seat B. On any cross-seat routing or failover, it strips
// turn-state headers and rotates to a fresh session_id and per-account prompt_cache_key.
func (p *Pool) prepareCodexSeatSession(
	cand CodexCandidate,
	info requestSessionInfo,
	bound sessionAffinityBinding,
	attemptedSeats map[string]bool,
	rawBody []byte,
	contentEncoding string,
) (codexSessionOverrides, []byte) {
	switched := len(attemptedSeats) > 0 || (bound.seatID != "" && bound.seatID != cand.ID)
	ttl := p.sessionAffinityTTL()
	expiresAt := p.now().Add(ttl)

	if switched {
		ov := codexSessionOverrides{
			rotated:          true,
			sessionID:        newAffinityUUID(),
			clientRequestID:  newAffinityUUID(),
			stripTurnHeaders: true,
		}
		updatedBody := rawBody
		if info.promptCacheKey != "" {
			ov.promptCacheKey = perAccountPromptCacheKey(cand.ID)
			var clearedEnc bool
			updatedBody, clearedEnc = rewritePromptCacheKey(rawBody, contentEncoding, ov.promptCacheKey)
			ov.clearContentEncoding = clearedEnc
		}
		if cand.AuthMode == codex.AuthModeChatGPT && len(info.keys) > 0 {
			p.recordCodexSessionBinding(info.keys, sessionAffinityBinding{
				seatID:                 cand.ID,
				upstreamSessionID:      ov.sessionID,
				upstreamPromptCacheKey: ov.promptCacheKey,
				expiresAt:              expiresAt,
			})
		}
		return ov, updatedBody
	}

	if bound.seatID == cand.ID && bound.seatID != "" {
		if cand.AuthMode == codex.AuthModeChatGPT && len(info.keys) > 0 {
			bound.expiresAt = expiresAt
			p.recordCodexSessionBinding(info.keys, bound)
		}
		if bound.upstreamSessionID != "" || bound.upstreamPromptCacheKey != "" {
			ov := codexSessionOverrides{
				rotated:          true,
				sessionID:        bound.upstreamSessionID,
				promptCacheKey:   bound.upstreamPromptCacheKey,
				clientRequestID:  newAffinityUUID(),
				stripTurnHeaders: true,
			}
			updatedBody := rawBody
			if bound.upstreamPromptCacheKey != "" {
				var clearedEnc bool
				updatedBody, clearedEnc = rewritePromptCacheKey(rawBody, contentEncoding, bound.upstreamPromptCacheKey)
				ov.clearContentEncoding = clearedEnc
			}
			return ov, updatedBody
		}
		return codexSessionOverrides{}, rawBody
	}

	// Fresh session landing on its first seat: bind for 24-48h and preserve exact wire payload.
	if cand.AuthMode == codex.AuthModeChatGPT && len(info.keys) > 0 {
		p.recordCodexSessionBinding(info.keys, sessionAffinityBinding{
			seatID:    cand.ID,
			expiresAt: expiresAt,
		})
	}
	return codexSessionOverrides{}, rawBody
}

func applyCodexSessionHeaderOverrides(req *http.Request, ov codexSessionOverrides) {
	if ov.clearContentEncoding {
		req.Header.Del("Content-Encoding")
	}
	if !ov.rotated {
		return
	}
	for _, name := range sessionIdentityHeaders {
		if req.Header.Get(name) != "" {
			if ov.sessionID != "" {
				req.Header.Set(name, ov.sessionID)
			} else {
				req.Header.Del(name)
			}
		}
	}
	if ov.stripTurnHeaders {
		req.Header.Del("x-codex-turn-state")
		req.Header.Del("x-codex-window-id")
	}
	if ov.clientRequestID != "" && req.Header.Get("x-client-request-id") != "" {
		req.Header.Set("x-client-request-id", ov.clientRequestID)
	}
}
