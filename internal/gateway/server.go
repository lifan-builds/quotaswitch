// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

// BuildCommit is injected at build time via -ldflags for live daemon verification.
var BuildCommit = "dev"

type Server struct {
	Pool       *Pool
	CodexUsage *codex.UsageClient
	CodexHome  string
	APIKey     string
	// CodexResponsesURL overrides both the OAuth and API-key upstream endpoints.
	CodexResponsesURL string
	// OpenAIBaseURL overrides https://api.openai.com for Platform passthrough endpoints.
	OpenAIBaseURL string
	AgyEndpoint   string
	HTTPClient    *http.Client
	Stats         RouterStats
	Metrics       LocalMetrics
	phases        phaseMetrics
	// Logf receives request metadata only, never prompts, tool arguments, or tokens.
	Logf func(string, ...any)
	// Sleep optionally overrides backoff waiting (primarily for deterministic tests).
	Sleep func(context.Context, time.Duration) error
}

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *Server) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	if s != nil && s.Sleep != nil {
		return s.Sleep(ctx, d)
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

func NewServer(pool *Pool, codexHome, apiKey string) *Server {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 10 * time.Minute
	return &Server{
		Pool:        pool,
		CodexHome:   codexHome,
		APIKey:      apiKey,
		AgyEndpoint: DefaultAgyEndpoint,
		HTTPClient:  &http.Client{Transport: modelTransport{transport}},
	}
}

func (s *Server) isAuthorized(r *http.Request) bool {
	key := strings.TrimSpace(s.APIKey)
	if key == "" {
		return true
	}
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		token = ""
	}
	want := sha256.Sum256([]byte(key))
	bearer := sha256.Sum256([]byte(strings.TrimSpace(token)))
	header := sha256.Sum256([]byte(strings.TrimSpace(r.Header.Get("X-API-Key"))))
	return subtle.ConstantTimeCompare(want[:], bearer[:])|subtle.ConstantTimeCompare(want[:], header[:]) == 1
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == http.MethodHead && path == "/healthz" {
		w.Header().Set("X-Quotaswitch-Native-Codex", "1")
		w.WriteHeader(http.StatusOK)
		return
	}
	if strings.HasPrefix(path, nativeCodexPath+"/") {
		s.handleNativeCodex(w, r)
		return
	}
	if r.Method == http.MethodGet && (path == "/healthz" || path == "/health" || path == "/") {
		s.handleHealth(w, r)
		return
	}
	if !s.isAuthorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		if path == "/v1/messages" {
			writeMessagesError(w, http.StatusUnauthorized, "Invalid or missing gateway API key")
			return
		}
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Invalid or missing gateway API key")
		return
	}
	// Orca may rebuild headers for a retry or a resumed conversation. Pin
	// the entire client base URL after gateway authentication.
	if suffix, ok := strings.CutPrefix(path, "/quotaswitch/codex-oauth/"); ok {
		path = "/" + suffix
		r.Header.Set(HeaderAuth, "oauth")
	}
	switch {
	case r.Method == http.MethodGet && path == "/v1/metrics/timing":
		s.serveTiming(w)
	case r.Method == http.MethodGet && (path == "/v1/metrics" || path == "/metrics"):
		s.handleMetrics(w, r)
	case r.Method == http.MethodGet && (path == "/v1/credits" || path == "/credits"):
		s.handleCredits(w, r)
	case r.Method == http.MethodGet && (path == "/v1/routing" || path == "/routing"):
		s.handleRouting(w, r)
	case r.Method == http.MethodGet && (path == "/v1/models" || path == "/models"):
		s.handleModels(w, r)
	case r.Method == http.MethodPost && path == "/v1/messages":
		s.observeRoute("messages", w, r, s.handleChatCompletions)
	case r.Method == http.MethodPost && (path == "/v1/chat/completions" || path == "/chat/completions"):
		s.observeRoute("chat_completions", w, r, s.handleChatCompletions)
	case r.Method == http.MethodPost && (path == "/v1/responses" || path == "/responses"):
		s.observeRoute("responses", w, r, s.handleCodexResponsesPassthrough)
	case isOpenAIPlatformRoute(r.Method, path):
		if strings.EqualFold(strings.TrimSpace(r.Header.Get(HeaderAuth)), "oauth") {
			writeOpenAIError(w, http.StatusBadRequest, "oauth_unsupported", "this route requires API credits")
			return
		}
		s.observeRoute("platform_passthrough", w, r, s.handleOpenAIPlatformPassthrough)
	default:
		writeOpenAIError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown gateway route %s %s", r.Method, path))
	}
}

func (s *Server) observeRoute(route string, w http.ResponseWriter, r *http.Request, fn func(http.ResponseWriter, *http.Request)) {
	cw := &statusCaptureWriter{ResponseWriter: w, started: time.Now(), anthropic: route == "messages"}
	if route != "platform_passthrough" {
		r = withTiming(r)
	}
	fn(cw, r)
	if timingFor(r.Context()) != nil {
		s.phases.finish(route, r, cw)
	}
	s.finishRoute(route, cw)
}

func setQuotaswitchHeaders(w http.ResponseWriter, provider, account, accountID string) {
	w.Header().Set("X-Quotaswitch-Provider", provider)
	w.Header().Set("X-Quotaswitch-Account", account)
	if accountID != "" {
		w.Header().Set("X-Quotaswitch-Account-ID", accountID)
	} else {
		w.Header().Del("X-Quotaswitch-Account-ID")
	}
}

func setQuotaswitchRouteHeaders(w http.ResponseWriter, provider, account, accountID, authMode, tier, model string) {
	setQuotaswitchHeaders(w, provider, account, accountID)
	if authMode != "" {
		w.Header().Set(HeaderAuth, authMode)
	}
	if tier != "" {
		w.Header().Set(HeaderTier, tier)
	}
	if model != "" {
		w.Header().Set(HeaderModel, model)
	}
}

func authHeaderValue(authMode string) string {
	if authMode == codex.AuthModeAPIKey {
		return "api_key"
	}
	return "oauth"
}

func authHeaderValueForAccount(acct codex.StoredAccount) string {
	if acct.IsRelay() {
		return "relay"
	}
	return authHeaderValue(acct.AuthMode)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{
		"ok":           true,
		"service":      "quotaswitch-gateway",
		"native_codex": true,
	}
	if s.isAuthorized(r) {
		resp["commit"] = BuildCommit
		codexCount, agyCount := 0, 0
		if s.Pool != nil {
			codexCount, agyCount = s.Pool.Summary()
			gate, gateStatus := s.Pool.CodexOAuthGate()
			resp["codex_oauth_pool_status"] = gateStatus
			resp["codex_oauth_disabled"] = gateStatus == codex.OAuthPoolStatusDisabled
			if gate != nil && gate.CooldownUntil != nil {
				resp["codex_oauth_cooldown_until"] = gate.CooldownUntil.Format(time.RFC3339)
			}
			if gate != nil && gateStatus == codex.OAuthPoolStatusCanary && gate.CanarySeatName != "" {
				resp["codex_oauth_canary_seat"] = gate.CanarySeatName
			}
		}
		routing, credits, _ := s.Pool.RoutingSummary(s.CodexHome, &s.Stats)
		resp["codex_accounts"] = codexCount
		resp["agy_accounts"] = agyCount
		resp["models_count"] = len(CombinedModelEntries(s.CodexHome))
		resp["routing"] = routing
		// Routing can import the first account after the health snapshot.
		if codexCount > 0 && credits != nil && credits.TotalGrantUSD > 0 {
			resp["api_credits_remaining_usd"] = credits.TotalRemainingUSD
			resp["api_credits_grant_usd"] = credits.TotalGrantUSD
			resp["api_credits_burn_usd_per_day"] = credits.TotalBurnRateUSDPerDay
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleRouting(w http.ResponseWriter, _ *http.Request) {
	if s.Pool == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "pool_unavailable", "gateway pool is not configured")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	routing, _, _ := s.Pool.RoutingSummary(s.CodexHome, &s.Stats)
	_ = json.NewEncoder(w).Encode(routing)
}

func (s *Server) handleCredits(w http.ResponseWriter, _ *http.Request) {
	if s.Pool == nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "pool_unavailable", "gateway pool is not configured")
		return
	}
	summary, err := s.Pool.CreditsSummary()
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "credits_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(summary)
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	entries := CombinedModelEntries(s.CodexHome)
	data := make([]map[string]any, 0, len(entries))
	now := time.Now().Unix()
	for _, e := range entries {
		data = append(data, map[string]any{
			"id":           e.ModelID,
			"object":       "model",
			"created":      now,
			"owned_by":     e.Provider,
			"display_name": e.DisplayName,
			"description":  e.Description,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

const maxJSONRequestBytes = 32 << 20
const maxResponseCaptureBytes = 1 << 20

func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if requestCanceled(r.Context(), err) {
		return nil, false
	}
	if int64(len(body)) > limit {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return nil, false
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "could not read request body")
		return nil, false
	}
	return body, true
}

func writeCodexPoolError(w http.ResponseWriter, status int, err error) {
	if errors.Is(err, codex.ErrCodexOAuthDisabled) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "codex_oauth_disabled", err.Error())
		return
	}
	if errors.Is(err, ErrModelNotAllowed) {
		writeOpenAIError(w, http.StatusBadRequest, "model_not_found", err.Error())
		return
	}
	if errors.Is(err, ErrAPIKeyCreditsExhausted) {
		writeOpenAIError(w, http.StatusTooManyRequests, "credit_balance_exhausted", err.Error())
		return
	}
	if status == 0 && (errors.Is(err, codex.ErrNoAccounts) || errors.Is(err, codex.ErrNotFound) || (err != nil && strings.Contains(err.Error(), "unknown Codex auth mode")) || (err != nil && strings.Contains(err.Error(), "not configured"))) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_codex_accounts", fmt.Sprintf("no Codex accounts available: %v", err))
		return
	}
	if err == nil {
		err = errors.New("all Codex accounts exhausted or unavailable")
	}
	if isUnsupportedModelError(status, err.Error()) {
		writeOpenAIError(w, status, "model_not_found", err.Error())
		return
	}
	writeOpenAIError(w, nonZeroStatus(status, http.StatusTooManyRequests), "quota_exhausted", fmt.Sprintf("Codex pool exhausted: %v", err))
}

func writeAgyPoolError(w http.ResponseWriter, status int, err error) {
	if status == 0 {
		writeOpenAIError(w, http.StatusServiceUnavailable, "no_agy_accounts", fmt.Sprintf("no Antigravity accounts available: %v", err))
		return
	}
	if err == nil {
		err = errors.New("all Antigravity accounts exhausted or unavailable")
	}
	writeOpenAIError(w, nonZeroStatus(status, http.StatusTooManyRequests), "quota_exhausted", fmt.Sprintf("Antigravity pool exhausted: %v", err))
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	bodyBytes, ok := readRequestBody(w, r, maxJSONRequestBytes)
	if !ok {
		return
	}
	var req ChatCompletionRequest
	capture := w.(*statusCaptureWriter)
	if capture.anthropic {
		var err error
		req, err = parseMessages(bodyBytes)
		if err != nil {
			writeMessagesError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("invalid JSON: %v", err))
		return
	}

	decision, err := ClassifyRequest(req.Model, r.Header.Get(HeaderTier), r.Header.Get(HeaderTask))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_routing_tier", err.Error())
		return
	}

	acctFilter := r.Header.Get(HeaderAccount)
	authPref := r.Header.Get(HeaderAuth)
	steps, err := PlanChatRoutes(decision, acctFilter, authPref)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if decision.ProfileModel && !(decision.Tier == TierBackground && decision.Explicit) && len(steps) >= 2 && s.Pool.preferAgyPrimary(acctFilter, authPref) {
		steps[0], steps[1] = steps[1], steps[0]
	}

	codexModel, codexEffort := codexOAuthModelFor(decision, s.CodexHome)
	agyModel := agyModelFor(decision, decision.RequestedModel)
	if req.Model == "" && len(steps) == 1 && steps[0].Backend == BackendCodex {
		req.Model = codexModel
	}
	promoConfigured := decision.Tier == TierBackground && decision.Explicit && s.Pool.hasMatchingCodexAPIKey(acctFilter, authPref)

	var lastBackend string
	var lastStatus int
	var lastErr error
	for _, step := range steps {
		var handled bool
		var st int
		var stepErr error
		if step.Backend == BackendAgy {
			s.logf("request provider=%s tier=%s model=%q bytes=%d messages=%d tools=%d", BackendAgy, step.Tier, agyModel, len(bodyBytes), len(req.Messages), len(req.Tools))
			handled, st, stepErr = s.tryAgyChatCompletions(capture, r, req, decision, agyModel, step.AcctFilter, step.Tier, step.PromoFallback && promoConfigured)
			if capture.anthropic && !handled && strings.HasPrefix(agyModel, "claude-") && (st == http.StatusTooManyRequests || st == http.StatusNotFound || st == http.StatusBadRequest) {
				handled, st, stepErr = s.tryAgyChatCompletions(capture, r, req, decision, DefaultAgyPrimaryModel, step.AcctFilter, step.Tier, step.PromoFallback && promoConfigured)
			}
		} else {
			s.logf("request provider=%s tier=%s model=%q bytes=%d messages=%d tools=%d", BackendCodex, step.Tier, codexModel, len(bodyBytes), len(req.Messages), len(req.Tools))
			handled, st, stepErr = s.tryCodexChatCompletions(capture, r, bodyBytes, req, decision, codexModel, codexEffort, step.AcctFilter, step.AuthPref, step.PromoFallback && promoConfigured)
		}
		if handled {
			if stepErr != nil && capture.status == http.StatusOK {
				capture.status = nonZeroStatus(st, http.StatusBadGateway)
			}
			return
		}
		if st != 0 || lastStatus == 0 {
			lastBackend, lastStatus, lastErr = step.Backend, st, stepErr
		}
	}

	if lastBackend == BackendAgy {
		writeAgyPoolError(w, lastStatus, lastErr)
		return
	}
	writeCodexPoolError(w, lastStatus, lastErr)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, message string) {
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	if capture, ok := w.(*statusCaptureWriter); ok && capture.anthropic {
		writeMessagesError(w, status, message)
		return
	}
	errorType := code
	if code == "model_not_found" {
		errorType = "invalid_request_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errorType,
			"code":    code,
		},
	})
}

func requestCanceled(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

func flushResponse(w http.ResponseWriter) error {
	err := http.NewResponseController(w).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

var errDownstreamWrite = errors.New("writing response to client")

func writeSSEData(w http.ResponseWriter, data []byte) error {
	_, err := fmt.Fprintf(w, "data: %s\n\n", data)
	if err == nil {
		err = flushResponse(w)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errDownstreamWrite, err)
	}
	return nil
}

func nonZeroStatus(status, fallback int) int {
	if status > 0 {
		return status
	}
	return fallback
}
