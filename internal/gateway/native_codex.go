// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

const nativeCodexPath = codex.NativePoolPath

func (s *Server) handleNativeCodex(dst http.ResponseWriter, r *http.Request) {
	w := &statusCaptureWriter{ResponseWriter: dst, started: time.Now(), seat: "-"}
	defer func() {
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
	if err == nil && auth.Tokens != nil {
		active = auth.Tokens.AccessToken
	} else if err == nil && auth.OpenAIAPIKey != nil {
		active = *auth.OpenAIAPIKey
	}
	want, got := sha256.Sum256([]byte(active)), sha256.Sum256([]byte(token))
	if active == "" || !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Sign in to the local Codex account to use its pool")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, nativeCodexPath)
	switch {
	case r.Method == http.MethodPost && path == "/responses":
		if s.CodexUsage == nil {
			writeOpenAIError(w, http.StatusServiceUnavailable, "quota_unavailable", "Codex subscription quota checks are unavailable")
			return
		}
		r.Header.Set("X-Quotaswitch-Auth", "oauth")
		r.Header.Del("X-Quotaswitch-Account")
		s.handleCodexResponsesPassthrough(w, r)
	case r.Method == http.MethodGet && path == "/responses":
		w.WriteHeader(http.StatusUpgradeRequired)
	case r.Method == http.MethodGet && path == "/models" && auth.Tokens != nil:
		s.serveNativeCodexModels(w, r, active, auth.Tokens.AccountID)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", "unknown Codex pool route")
	}
}

func (s *Server) serveNativeCodexModels(w *statusCaptureWriter, r *http.Request, activeToken string, activeAccountID *string) {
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
		for _, key := range []string{"User-Agent", "Originator", "If-None-Match"} {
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
	resp, err := doFetch(activeToken, acctID)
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
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "models_unavailable", "could not fetch Codex model catalog")
		return
	}
	defer resp.Body.Close()
	for _, key := range []string{"ETag", "Content-Type", "Cache-Control"} {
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
	w.committed = true
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
