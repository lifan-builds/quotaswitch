// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

var nativeCodexWSUpgrader = websocket.Upgrader{
	EnableCompression: true,
	CheckOrigin:       func(*http.Request) bool { return true },
}

func (s *Server) codexWebSocketEndpoint(cand CodexCandidate, rawQuery string) (string, error) {
	base := strings.TrimSpace(s.CodexResponsesURL)
	if base == "" {
		if cand.AuthMode == codex.AuthModeAPIKey {
			if apiBase := strings.TrimRight(strings.TrimSpace(s.OpenAIBaseURL), "/"); apiBase != "" {
				base = apiBase + "/v1/responses"
			} else {
				base = DefaultOpenAIResponsesURL
			}
		} else {
			base = DefaultCodexResponsesURL
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
	default:
		return "", fmt.Errorf("unsupported websocket upstream scheme %q", u.Scheme)
	}
	if rawQuery != "" {
		if u.RawQuery != "" {
			u.RawQuery += "&" + rawQuery
		} else {
			u.RawQuery = rawQuery
		}
	}
	return u.String(), nil
}

func (s *Server) codexWSDialer(subprotocols []string) *websocket.Dialer {
	var baseTLS *tls.Config
	if s.HTTPClient != nil {
		if tr, ok := s.HTTPClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			baseTLS = tr.TLSClientConfig.Clone()
		}
	}
	return &websocket.Dialer{
		HandshakeTimeout:  30 * time.Second,
		EnableCompression: true,
		Subprotocols:      subprotocols,
		NetDialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return codex.DialCodexTLS(ctx, network, addr, []string{"http/1.1"}, baseTLS)
		},
	}
}

func (s *Server) buildCodexWSUpstreamHeaders(r *http.Request, cand CodexCandidate, ov codexSessionOverrides) http.Header {
	hdr := make(http.Header)
	token := cand.AccessToken
	if cand.AuthMode == codex.AuthModeAPIKey {
		token = cand.APIKey
	}
	hdr.Set("Authorization", "Bearer "+token)
	hdr.Set("User-Agent", codexCLIUserAgent)
	if cand.AuthMode != codex.AuthModeAPIKey {
		hdr.Set("originator", "codex_cli_rs")
		if cand.AccountID != "" {
			hdr.Set("ChatGPT-Account-Id", cand.AccountID)
		}
		for _, name := range []string{
			"User-Agent", "Originator", "OpenAI-Beta", "version",
			"session_id", "session-id", "conversation_id", "thread-id",
			"x-client-request-id", "x-codex-beta-features", "x-codex-window-id",
			"x-codex-routing-hint", "x-codex-turn-metadata", "x-codex-turn-state",
			"x-openai-internal-codex-responses-lite",
		} {
			if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
				hdr.Set(name, v)
			}
		}
		tmpReq := &http.Request{Header: hdr}
		applyCodexSessionHeaderOverrides(tmpReq, ov)
	} else {
		for _, name := range []string{"User-Agent", "OpenAI-Beta"} {
			if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
				hdr.Set(name, v)
			}
		}
	}
	return hdr
}

func readWSHandshakeError(resp *http.Response) *codexFailure {
	if resp == nil {
		return &codexFailure{status: http.StatusBadGateway, message: "upstream websocket handshake failed"}
	}
	status := resp.StatusCode
	if resp.Body == nil {
		return &codexFailure{
			status:     status,
			message:    fmt.Sprintf("Codex upstream WS HTTP %d", status),
			retryAfter: resp.Header.Get("Retry-After"),
		}
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	_ = resp.Body.Close()
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	failure := &codexFailure{
		status:     status,
		message:    fmt.Sprintf("Codex upstream WS HTTP %d: %s", status, msg),
		retryAfter: resp.Header.Get("Retry-After"),
	}
	var payload struct {
		Error struct {
			Code       string  `json:"code"`
			Type       string  `json:"type"`
			Message    string  `json:"message"`
			At         float64 `json:"resets_at"`
			In         float64 `json:"resets_in_seconds"`
			RetryAfter float64 `json:"retry_after_seconds"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &payload) == nil {
		failure.resetsAt, failure.resetsIn = payload.Error.At, payload.Error.In
		if failure.resetsIn == 0 && payload.Error.RetryAfter > 0 {
			failure.resetsIn = payload.Error.RetryAfter
		}
		if isBenignCodexWSLimitError(payload.Error.Code, payload.Error.Message) || isBenignCodexWSLimitError(payload.Error.Type, "") {
			failure.benign = true
		} else if codexStreamQuotaCode(payload.Error.Code) || codexStreamQuotaCode(payload.Error.Type) || codexStreamQuotaCode(payload.Error.Message) {
			failure.exhausted = true
		}
	}
	if !failure.benign && isBenignCodexWSLimitError("", msg) {
		failure.benign = true
	}
	return failure
}

func (s *Server) serveNativeCodexWebSocket(w *statusCaptureWriter, r *http.Request) {
	ctx := r.Context()
	authPref := ""
	if strings.EqualFold(strings.TrimSpace(r.Header.Get(HeaderAuth)), "oauth") {
		authPref = "oauth"
	} else if s.Pool.CodexOAuthDisabled() {
		authPref = "apikey"
	}
	candidates, err := s.Pool.CodexCandidatesForTier("", authPref, TierPrimary)
	if err != nil || len(candidates) == 0 {
		if s.Pool.CodexOAuthDisabled() {
			writeOpenAIError(w, http.StatusServiceUnavailable, "codex_oauth_disabled", codex.ErrCodexOAuthDisabled.Error())
			return
		}
		w.WriteHeader(http.StatusUpgradeRequired)
		return
	}

	sessionInfo := extractRequestSessionInfo(r, nil, "")
	var boundSession sessionAffinityBinding
	candidates, boundSession = s.Pool.applyCodexSessionAffinity(candidates, sessionInfo)
	candidates = s.Pool.reorderCodexCandidatesForAvailability(candidates, boundSession)
	attemptedSeats := make(map[string]bool, len(candidates))
	_, hasAPIKey, hasRelay := candidateModes(candidates)
	dialer := s.codexWSDialer(websocket.Subprotocols(r))

	var (
		upConn   *websocket.Conn
		upResp   *http.Response
		selected CodexCandidate
		selOv    codexSessionOverrides
		lastErr  error
		lastCode int
		wsDenied bool
	)

	for i := range candidates {
		if ctx.Err() != nil {
			return
		}
		cand := candidates[i]
		if cand.Account.IsRelay() {
			// Third-party relays are served over HTTP SSE fallback.
			continue
		}
		if cand.AuthMode == codex.AuthModeAPIKey {
			if s.Pool.codexCreditBlocked(cand.Account, true, creditReservePrimaryUSD) {
				lastCode, lastErr = http.StatusTooManyRequests, ErrAPIKeyCreditsExhausted
				continue
			}
		}
		if cand.AuthMode == codex.AuthModeChatGPT {
			if s.Pool.CodexOAuthDisabled() || s.Pool.isCodexBenched(cand.ID, s.Pool.now()) || s.Pool.codexQuotaBlocked(cand.Account, true) {
				continue
			}
			if err := s.Pool.EnsureCodexToken(ctx, &cand, false); err != nil {
				if requestCanceled(ctx, err) {
					return
				}
				s.Pool.MarkCooldown(BackendCodex, cand.ID, defaultCooldown)
				lastErr = err
				continue
			}
			if s.CodexUsage != nil {
				if status, qErr := s.verifyNativeCodexQuota(ctx, cand, hasAPIKey || hasRelay); qErr != nil {
					if requestCanceled(ctx, qErr) {
						return
					}
					w.quotaSkips++
					lastCode, lastErr = status, qErr
					continue
				}
			}
		}

		wsURL, err := s.codexWebSocketEndpoint(cand, r.URL.RawQuery)
		if err != nil {
			lastCode, lastErr = http.StatusBadGateway, err
			continue
		}
		sessionOv, _ := s.Pool.prepareCodexSeatSession(cand, sessionInfo, boundSession, attemptedSeats, nil, "")
		attemptedSeats[cand.ID] = true

		attemptStart := s.Pool.now()
		upHeaders := s.buildCodexWSUpstreamHeaders(r, cand, sessionOv)
		conn, resp, dialErr := dialer.DialContext(ctx, wsURL, upHeaders)
		if dialErr != nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && cand.AuthMode == codex.AuthModeChatGPT && !requestCanceled(ctx, dialErr) {
			_ = readWSHandshakeError(resp)
			if refErr := s.Pool.EnsureCodexToken(ctx, &cand, true); refErr == nil && !s.Pool.codexQuotaBlocked(cand.Account, true) {
				attemptStart = s.Pool.now()
				upHeaders = s.buildCodexWSUpstreamHeaders(r, cand, sessionOv)
				conn, resp, dialErr = dialer.DialContext(ctx, wsURL, upHeaders)
			}
		}
		if dialErr != nil {
			if requestCanceled(ctx, dialErr) {
				return
			}
			failure := readWSHandshakeError(resp)
			if resp == nil {
				writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "Codex websocket connection failed")
				return
			}
			code, msg := failure.status, failure.Error()
			if code == http.StatusUpgradeRequired || code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
				wsDenied = true
				lastCode, lastErr = code, failure
				continue
			}
			if code == http.StatusTooManyRequests {
				w.upstream429++
			}
			if shouldFailoverStatus(code, msg) {
				s.coolCodexCandidateAt(cand, code, failure, attemptStart)
			}
			lastCode, lastErr = code, failure
			continue
		}

		upConn = conn
		upResp = resp
		selected = cand
		selOv = sessionOv
		break
	}

	if upConn == nil {
		if wsDenied || lastErr == nil {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		writeOpenAIError(w, nonZeroStatus(lastCode, http.StatusBadGateway), "upstream_error", codex.RedactSecret(lastErr.Error(), ""))
		return
	}
	defer upConn.Close()

	respHeaders := make(http.Header)
	if upResp != nil {
		if ts := strings.TrimSpace(upResp.Header.Get("x-codex-turn-state")); ts != "" {
			respHeaders.Set("x-codex-turn-state", ts)
		}
		if proto := upConn.Subprotocol(); proto != "" {
			respHeaders.Set("Sec-WebSocket-Protocol", proto)
		}
	}
	respHeaders.Set(HeaderAccount, selected.DisplayName)
	respHeaders.Set("X-Quotaswitch-Account-ID", selected.ID)
	respHeaders.Set(HeaderAuth, authHeaderValueForAccount(selected.Account))
	respHeaders.Set(HeaderModel, DefaultCodexModel)

	w.seat = registry.SafeAlias(selected.Account.Name, selected.ID)
	w.committed = true
	downConn, err := nativeCodexWSUpgrader.Upgrade(w, r, respHeaders)
	if err != nil {
		return
	}
	defer downConn.Close()

	s.proxyCodexWebSocket(ctx, downConn, upConn, selected, selOv)
}

func (s *Server) normalizeCodexWSCreatePayload(payload []byte, cand CodexCandidate, ov *codexSessionOverrides) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return payload, false
	}
	var msgType string
	if rawType, ok := fields["type"]; !ok || json.Unmarshal(rawType, &msgType) != nil || msgType != "response.create" {
		return payload, false
	}

	// Pin GPT model & reasoning effort just like HTTP /responses.
	fields["model"] = json.RawMessage(`"` + DefaultCodexModel + `"`)
	if _, hasReasoning := fields["reasoning"]; hasReasoning {
		var rObj map[string]any
		if json.Unmarshal(fields["reasoning"], &rObj) == nil && rObj != nil {
			rObj["effort"] = codex.GPTEffort
			if enc, err := json.Marshal(rObj); err == nil {
				fields["reasoning"] = enc
			}
		} else {
			fields["reasoning"] = json.RawMessage(`{"effort":"` + codex.GPTEffort + `"}`)
		}
	} else {
		fields["reasoning"] = json.RawMessage(`{"effort":"` + codex.GPTEffort + `"}`)
	}
	oauthTier, platformTier := codexServiceTiers(fields["service_tier"])
	if cand.AuthMode == codex.AuthModeAPIKey {
		fields["service_tier"] = platformTier
		delete(fields, "client_metadata")
	} else if oauthTier == nil {
		delete(fields, "service_tier")
	} else {
		fields["service_tier"] = oauthTier
	}

	// Enforce per-seat prompt_cache_key and client_metadata isolation.
	if rawPCK, ok := fields["prompt_cache_key"]; ok {
		var pck string
		if json.Unmarshal(rawPCK, &pck) == nil && strings.TrimSpace(pck) != "" {
			if ov.rotated {
				if ov.promptCacheKey == "" {
					ov.promptCacheKey = perAccountPromptCacheKey(cand.ID)
				}
				if enc, err := json.Marshal(ov.promptCacheKey); err == nil {
					fields["prompt_cache_key"] = enc
				}
			}
			if cand.AuthMode == codex.AuthModeChatGPT {
				s.Pool.recordCodexSessionBinding([]string{"pck:" + strings.TrimSpace(pck)}, sessionAffinityBinding{
					seatID:                 cand.ID,
					upstreamSessionID:      ov.sessionID,
					upstreamPromptCacheKey: ov.promptCacheKey,
					expiresAt:              s.Pool.now().Add(s.Pool.sessionAffinityTTL()),
				})
			}
		}
	}
	if cand.AuthMode != codex.AuthModeAPIKey {
		if rawMeta, ok := fields["client_metadata"]; ok && len(rawMeta) > 0 {
			var meta map[string]any
			if json.Unmarshal(rawMeta, &meta) == nil && meta != nil {
				rotSID := ""
				if ov.rotated {
					rotSID = ov.sessionID
				}
				if sanitizeMetadataObject(meta, ov.installationID, rotSID) {
					if enc, err := json.Marshal(meta); err == nil {
						fields["client_metadata"] = enc
					}
				}
			} else if ov.rotated {
				delete(fields, "client_metadata")
			}
		}
	}

	out, err := json.Marshal(fields)
	if err != nil {
		return payload, true
	}
	return out, true
}

func (s *Server) proxyCodexWebSocket(ctx context.Context, downConn, upConn *websocket.Conn, cand CodexCandidate, ov codexSessionOverrides) {
	proxyCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		downWriteMu      sync.Mutex
		upWriteMu        sync.Mutex
		turnMu           sync.Mutex
		releaseTurn      func()
		activeCreditRes  *creditReservation
		creditTurnActive bool
		turnStart        time.Time
		ovCopy           = ov
	)

	releaseActiveTurn := func() time.Time {
		turnMu.Lock()
		rel := releaseTurn
		res := activeCreditRes
		started := turnStart
		releaseTurn = nil
		activeCreditRes = nil
		creditTurnActive = false
		turnStart = time.Time{}
		turnMu.Unlock()
		if rel != nil {
			rel()
		}
		if res != nil {
			res.Release()
		}
		return started
	}
	defer releaseActiveTurn()

	completeActiveCreditTurn := func(usage *ChatCompletionUsage) {
		if cand.AuthMode != codex.AuthModeAPIKey {
			return
		}
		turnMu.Lock()
		active := creditTurnActive
		res := activeCreditRes
		creditTurnActive = false
		activeCreditRes = nil
		turnMu.Unlock()
		if !active {
			return
		}
		s.completeAPIKeyTokenUsage(res, cand.Account, DefaultCodexModel, usage)
	}

	closeBoth := func() {
		cancel()
		_ = downConn.Close()
		_ = upConn.Close()
	}

	type wsFrame struct {
		msgType int
		payload []byte
	}
	downFrames := make(chan wsFrame, 8)

	var wg sync.WaitGroup
	wg.Add(3)

	// Dedicated downstream reader so TCP close/EOF immediately cancels proxyCtx
	// even if the forwarder goroutine is waiting in acquireCodexSeatSlot.
	go func() {
		defer wg.Done()
		defer close(downFrames)
		defer closeBoth()
		for {
			msgType, payload, err := downConn.ReadMessage()
			if err != nil {
				return
			}
			select {
			case downFrames <- wsFrame{msgType: msgType, payload: payload}:
			case <-proxyCtx.Done():
				return
			}
		}
	}()

	// Downstream -> Upstream
	go func() {
		defer wg.Done()
		defer closeBoth()
		for frame := range downFrames {
			msgType, payload := frame.msgType, frame.payload
			if msgType == websocket.TextMessage {
				normalized, isCreate := s.normalizeCodexWSCreatePayload(payload, cand, &ovCopy)
				if isCreate {
					releaseActiveTurn()
					if cand.AuthMode == codex.AuthModeAPIKey {
						reserveUSD := creditReserveForRequest(DefaultCodexModel, TierPrimary, normalized)
						res, ok := s.Pool.reserveAPIKeyCredit(cand.Account, reserveUSD, true)
						if !ok {
							errFrame := []byte(`{"type":"error","error":{"type":"insufficient_quota","code":"credit_balance_exhausted","message":"API key credit balance is exhausted or at its safety floor"}}`)
							downWriteMu.Lock()
							_ = downConn.WriteMessage(websocket.TextMessage, errFrame)
							_ = downConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
							downWriteMu.Unlock()
							return
						}
						turnMu.Lock()
						activeCreditRes = res
						creditTurnActive = true
						turnStart = s.Pool.now()
						turnMu.Unlock()
					} else if cand.AuthMode == codex.AuthModeChatGPT {
						rel, slotErr := s.Pool.acquireCodexSeatSlot(proxyCtx, cand.ID, false, s.sleep)
						if slotErr != nil {
							return
						}
						turnMu.Lock()
						releaseTurn = rel
						turnStart = s.Pool.now()
						turnMu.Unlock()
					}
					payload = normalized
				}
			}
			upWriteMu.Lock()
			writeErr := upConn.WriteMessage(msgType, payload)
			upWriteMu.Unlock()
			if writeErr != nil {
				return
			}
		}
	}()

	// Upstream -> Downstream
	go func() {
		defer wg.Done()
		defer closeBoth()
		for {
			msgType, payload, err := upConn.ReadMessage()
			if err != nil {
				return
			}
			retire := msgType == websocket.TextMessage && s.observeCodexWSServerFrame(payload, cand, releaseActiveTurn, completeActiveCreditTurn)
			downWriteMu.Lock()
			writeErr := downConn.WriteMessage(msgType, payload)
			if writeErr == nil && retire {
				// This socket is bound to the denied or closed seat. Deliver the
				// terminal frame once, then let the next turn select cleanly.
				_ = downConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			}
			downWriteMu.Unlock()
			if writeErr != nil || retire {
				return
			}
		}
	}()

	wg.Wait()
}

func (s *Server) observeCodexWSServerFrame(
	payload []byte,
	cand CodexCandidate,
	releaseActiveTurn func() time.Time,
	completeActiveCreditTurn func(*ChatCompletionUsage),
) bool {
	var event map[string]any
	if json.Unmarshal(payload, &event) != nil {
		return false
	}
	kind, _ := event["type"].(string)
	switch kind {
	case "codex.rate_limits":
		if rem, ok := extractCodexStreamHeadroom(event); ok {
			s.Pool.observeCodexStreamHeadroom(cand, rem, true)
		}
	case "response.completed":
		if cand.AuthMode == codex.AuthModeAPIKey {
			var usage *ChatCompletionUsage
			if response, ok := event["response"].(map[string]any); ok {
				usage = parseResponsesUsage(response["usage"])
			}
			completeActiveCreditTurn(usage)
		}
		started := releaseActiveTurn()
		if cand.AuthMode == codex.AuthModeChatGPT {
			if started.IsZero() {
				started = s.Pool.now()
			}
			s.Pool.recordCodexSeatSuccess(cand.ID, started)
			s.Pool.recordCodexCanarySuccess(cand.ID)
			s.Pool.markHealthy(BackendCodex, cand.ID, true)
		}
	}
	if codexFailureEvent(event, kind) {
		failure := codexEventFailure(event, kind)
		if cand.AuthMode == codex.AuthModeAPIKey && failure.usage != nil &&
			(failure.usage.PromptTokens > 0 || failure.usage.CompletionTokens > 0 || failure.usage.TotalTokens > 0) {
			completeActiveCreditTurn(failure.usage)
		}
		releaseActiveTurn()
		return s.observeCodexStreamFailure(cand, failure)
	}
	return false
}
