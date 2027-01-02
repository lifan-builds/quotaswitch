// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

const nativeCodexPath = codex.NativePoolPath

func (s *Server) handleNativeCodex(dst http.ResponseWriter, r *http.Request) {
	w := &statusCaptureWriter{ResponseWriter: dst, started: time.Now(), seat: "-"}
	if r.Method == http.MethodPost && r.URL.Path == nativeCodexPath+"/responses" {
		r = withTiming(r)
	}
	defer func() {
		if timingFor(r.Context()) != nil {
			s.phases.finish("native_codex", r, w)
		}
		duration := s.finishRoute("native_codex", w)
		if w.quotaSkips+w.upstream429 > 0 {
			s.logf("native_codex_quota quota_skips=%d upstream_429=%d final_status=%d", w.quotaSkips, w.upstream429, w.status)
		}
		s.logf("native_codex status=%d seat=%s ttfb_ms=%d dur_ms=%d committed=%t", w.status, w.seat, w.ttfb.Milliseconds(), duration.Milliseconds(), w.committed)
	}()

	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !net.ParseIP(host).IsLoopback() {
		writeOpenAIError(w, http.StatusForbidden, "forbidden", "Codex pooling requires a local connection")
		return
	}
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if s.Pool == nil || s.Pool.CodexStore == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "pool_unavailable", "Codex account store is unavailable")
		return
	}
	auth, err := s.Pool.CodexStore.ReadLiveAuth()
	var active string
	if err == nil {
		active = auth.BearerToken()
	}
	want, got := sha256.Sum256([]byte(active)), sha256.Sum256([]byte(token))
	if active == "" || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Sign in to the local Codex account to use its pool")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, nativeCodexPath)
	switch {
	case r.Method == http.MethodPost && path == "/responses":
		s.handleCodexResponsesPassthrough(w, r)
	case r.Method == http.MethodGet && path == "/responses":
		if websocket.IsWebSocketUpgrade(r) {
			s.serveNativeCodexWebSocket(w, r)
		} else {
			w.WriteHeader(http.StatusUpgradeRequired)
		}
	case r.Method == http.MethodGet && path == "/models" && auth.Tokens != nil:
		s.serveNativeCodexModels(w, r, active, auth.Tokens.AccountID)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown Codex pool route")
	}
}

func decodeNativeRequest(body []byte, encoding string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
	case "zstd":
		decoder, err := zstd.NewReader(bytes.NewReader(body), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxJSONRequestBytes))
		if err != nil {
			return nil, err
		}
		defer decoder.Close()
		body, err = io.ReadAll(io.LimitReader(decoder, maxJSONRequestBytes+1))
		if err != nil || len(body) > maxJSONRequestBytes {
			return nil, errors.New("invalid or oversized compressed Codex request")
		}
	default:
		return nil, errors.New("unsupported Codex request encoding")
	}
	return body, nil
}

func (s *Server) serveNativeCodexModels(w *statusCaptureWriter, r *http.Request, activeToken string, activeAccountID *string) {
	var gateStatus string
	if s.Pool != nil {
		_, gateStatus = s.Pool.CodexOAuthGate()
		if gateStatus == codex.OAuthPoolStatusDisabled {
			writeOpenAIError(w, http.StatusServiceUnavailable, "codex_oauth_disabled", codex.ErrCodexOAuthDisabled.Error())
			return
		}
	}
	base := strings.TrimSpace(s.CodexResponsesURL)
	if base == "" {
		base = DefaultCodexResponsesURL
	}
	endpoint := strings.TrimSuffix(base, "/responses") + "/models"

	doFetch := func(bearer, acctID string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.URL.RawQuery = r.URL.RawQuery
		req.Header.Set("Authorization", "Bearer "+bearer)
		if acctID != "" {
			req.Header.Set("ChatGPT-Account-Id", acctID)
		}
		for _, key := range []string{"User-Agent", "Originator"} {
			if v := r.Header.Get(key); v != "" {
				req.Header.Set(key, v)
			}
		}
		return s.HTTPClient.Do(req)
	}

	acctID := ""
	if activeAccountID != nil {
		acctID = strings.TrimSpace(*activeAccountID)
	}
	var (
		resp *http.Response
		err  error
	)
	if gateStatus == codex.OAuthPoolStatusCanary {
		cands, cErr := s.Pool.CodexCandidatesWithMode("", "oauth")
		if cErr != nil || len(cands) == 0 {
			writeOpenAIError(w, http.StatusServiceUnavailable, "codex_oauth_disabled", codex.ErrCodexOAuthDisabled.Error())
			return
		}
		cand := cands[0]
		if tErr := s.Pool.EnsureCodexToken(r.Context(), &cand, false); tErr != nil {
			writeOpenAIError(w, http.StatusBadGateway, "models_unavailable", "could not refresh canary Codex token")
			return
		}
		resp, err = doFetch(cand.AccessToken, cand.AccountID)
		if err == nil {
			w.seat = registry.SafeAlias(cand.Account.Name, cand.ID)
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				s.Pool.recordCodexCanarySuccess(cand.ID)
			} else if resp.StatusCode == http.StatusTooManyRequests {
				var peek []byte
				if resp.Body != nil {
					peek, _ = io.ReadAll(io.LimitReader(resp.Body, 16*1024))
					resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(peek), resp.Body))
				}
				failure := &codexFailure{
					status:     resp.StatusCode,
					message:    strings.TrimSpace(string(peek)),
					retryAfter: resp.Header.Get("Retry-After"),
				}
				if isCodexTrueExhaustion(failure) {
					s.Pool.recordCodexOAuthCircuitEvent(codex.OAuthCircuitEvent429, cand.ID, resp.StatusCode, "native /models 429")
				} else {
					s.Pool.recordCodexShortCooldown(cand.ID, s.Pool.now(), failure)
				}
			} else if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				s.Pool.alertCodex(cand, resp.StatusCode, nil)
				if resp.StatusCode == http.StatusUnauthorized {
					s.Pool.recordCodexOAuthCircuitEvent(codex.OAuthCircuitEvent401, cand.ID, resp.StatusCode, "native /models 401")
				}
			}
		}
	} else {
		resp, err = doFetch(activeToken, acctID)
		if err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			s.Pool.alertAuth(BackendCodex, "active", resp.StatusCode, nil)
			if cands, cErr := s.Pool.CodexCandidatesWithMode("", "oauth"); cErr == nil {
				for i := range cands {
					cand := cands[i]
					if cand.AccessToken == activeToken {
						continue
					}
					if s.Pool.EnsureCodexToken(r.Context(), &cand, false) != nil {
						continue
					}
					nextResp, nextErr := doFetch(cand.AccessToken, cand.AccountID)
					if nextErr != nil {
						continue
					}
					if nextResp.StatusCode != http.StatusUnauthorized && nextResp.StatusCode != http.StatusForbidden {
						_ = resp.Body.Close()
						resp = nextResp
						w.seat = registry.SafeAlias(cand.Account.Name, cand.ID)
						break
					}
					s.Pool.alertCodex(cand, nextResp.StatusCode, nil)
					_ = nextResp.Body.Close()
				}
			}
		}
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "models_unavailable", "could not fetch Codex model catalog")
		return
	}
	defer resp.Body.Close()
	for _, key := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	if w.seat == "-" {
		if data, err := s.Pool.CodexStore.Load(); err == nil {
			for _, account := range data.Accounts {
				if account.AuthData.AccessToken == activeToken {
					w.seat = registry.SafeAlias(account.Name, account.ID)
					break
				}
			}
		}
	}
	if resp.StatusCode == http.StatusOK {
		var catalog map[string]json.RawMessage
		var models []map[string]json.RawMessage
		if json.NewDecoder(io.LimitReader(resp.Body, maxJSONRequestBytes)).Decode(&catalog) != nil || json.Unmarshal(catalog["models"], &models) != nil {
			writeOpenAIError(w, 502, "models_unavailable", "invalid Codex catalog")
			return
		}
		kept := models[:0]
		for _, m := range models {
			var slug string
			if json.Unmarshal(m["slug"], &slug) != nil || slug != DefaultCodexModel {
				continue
			}
			m["default_reasoning_level"], _ = json.Marshal(codex.GPTEffort)
			m["supported_reasoning_levels"] = json.RawMessage(`[{"effort":"high","description":"High reasoning effort"}]`)
			kept = append(kept, m)
		}
		catalog["models"], _ = json.Marshal(kept)
		w.committed = true
		_ = json.NewEncoder(w).Encode(catalog)
		return
	}
	w.committed = true
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
