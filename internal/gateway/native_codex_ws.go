// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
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

const wsAuthBodyLimit = codexErrorBodyLimit

// Gorilla keeps only 1024 bytes of a rejected upgrade, then calls Close.
// During DialContext the caller owns the socket so it can finish reading the
// same response, including bytes already buffered by Gorilla. After a 101
// Gorilla owns the socket and frames pass straight through.
type wsHandshakeConn struct {
	net.Conn
	prefix   []byte
	upgraded bool
}

func (c *wsHandshakeConn) Read(p []byte) (int, error) {
	if c.upgraded {
		return c.Conn.Read(p)
	}
	if len(c.prefix) == wsAuthBodyLimit {
		return 0, errors.New("Codex WebSocket handshake headers too large")
	}
	n, err := c.Conn.Read(p[:min(len(p), wsAuthBodyLimit-len(c.prefix))])
	c.prefix = append(c.prefix, p[:n]...)
	return n, err
}

func (c *wsHandshakeConn) Close() error {
	if !c.upgraded {
		return nil
	}
	return c.Conn.Close()
}

// Decode framing from the start, including chunk boundaries. Close the
// underlying socket directly after logging instead of draining an unbounded
// HTTP error body. The original handshake deadline still applies.
func (c *wsHandshakeConn) authBody() io.ReadCloser {
	wire := io.MultiReader(bytes.NewReader(c.prefix), c.Conn)
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(wire, 2*wsAuthBodyLimit+1)), nil)
	var body io.Reader = http.NoBody
	if err == nil {
		body = resp.Body
	}
	return struct {
		io.Reader
		io.Closer
	}{body, c.Conn}
}

func (s *Server) dialCodexWebSocket(ctx context.Context, endpoint string, headers http.Header, subprotocols []string) (*websocket.Conn, *http.Response, error) {
	var baseTLS *tls.Config
	if s.HTTPClient != nil {
		if tr, ok := s.HTTPClient.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			baseTLS = tr.TLSClientConfig.Clone()
		}
	}
	var wire *wsHandshakeConn
	wrap := func(conn net.Conn, err error) (net.Conn, error) {
		if err != nil {
			return nil, err
		}
		wire = &wsHandshakeConn{Conn: conn}
		return wire, nil
	}
	dialer := websocket.Dialer{
		HandshakeTimeout:  30 * time.Second,
		EnableCompression: true,
		Subprotocols:      subprotocols,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return wrap((&net.Dialer{}).DialContext(ctx, network, addr))
		},
		NetDialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return wrap(codex.DialCodexTLS(ctx, network, addr, []string{"http/1.1"}, baseTLS))
		},
	}
	conn, resp, err := dialer.DialContext(ctx, endpoint, headers)
	if err == nil {
		wire.prefix = nil
		wire.upgraded = true
	} else if wire != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			resp.Body = wire.authBody()
		} else {
			_ = wire.Conn.Close()
		}
	}
	return conn, resp, err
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
	subprotocols := websocket.Subprotocols(r)

	var (
		upConn   *websocket.Conn
		upResp   *http.Response
		selected CodexCandidate
		selOv    codexSessionOverrides
		lastErr  error
		lastCode int
		wsDenied bool
	)

seats:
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
			if s.Pool.codexRateLimitRemaining(cand.ID, s.Pool.now()) > 0 {
				lastCode, lastErr = http.StatusTooManyRequests, fmt.Errorf("Codex account %s is cooling down after rate limit", cand.DisplayName)
				continue
			}
			if s.Pool.codexCreditBlocked(cand.Account, true, creditReservePrimaryUSD) {
				lastCode, lastErr = http.StatusTooManyRequests, ErrAPIKeyCreditsExhausted
				continue
			}
		}
		if cand.AuthMode == codex.AuthModeChatGPT {
			now := s.Pool.now()
			if s.Pool.CodexOAuthDisabled() || s.Pool.isCodexBenched(cand.ID, now) || s.Pool.codexRateLimitRemaining(cand.ID, now) > 0 || s.Pool.codexQuotaBlocked(cand.Account, true) {
				if s.Pool.codexRateLimitRemaining(cand.ID, now) > 0 {
					lastCode, lastErr = http.StatusTooManyRequests, fmt.Errorf("Codex seat %s is cooling down after rate limit", cand.DisplayName)
				}
				continue
			}
			if err := s.Pool.EnsureCodexToken(ctx, &cand, false); err != nil {
				if requestCanceled(ctx, err) || writeCodexEvidenceError(w, err) {
					return
				}
				s.Pool.MarkCooldown(BackendCodex, cand.ID, defaultCooldown)
				lastErr = err
				continue
			}
			if s.CodexUsage != nil {
				if status, qErr := s.verifyNativeCodexQuota(ctx, cand, hasAPIKey || hasRelay); qErr != nil {
					if requestCanceled(ctx, qErr) || writeCodexEvidenceError(w, qErr) {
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

		for attempt := range 2 {
			attemptStart := s.Pool.now()
			upHeaders := s.buildCodexWSUpstreamHeaders(r, cand, sessionOv)
			conn, resp, dialErr := s.dialCodexWebSocket(ctx, wsURL, upHeaders, subprotocols)
			if dialErr == nil {
				upConn, upResp, selected, selOv = conn, resp, cand, sessionOv
				break seats
			}

			// Consume each failed handshake once, before refreshing or cooling the seat.
			if resp == nil {
				if !requestCanceled(ctx, dialErr) {
					writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "Codex websocket connection failed")
				}
				return
			}
			failure, err := s.Pool.readCodexFailure(cand, resp, "websocket")
			if requestCanceled(ctx, dialErr) || requestCanceled(ctx, err) || writeCodexEvidenceError(w, err) {
				return
			}
			if err != nil {
				writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "Codex websocket connection failed")
				return
			}
			code := failure.status
			recordAuthCircuit := true
			if attempt == 0 && code == http.StatusUnauthorized && cand.AuthMode == codex.AuthModeChatGPT && !failure.deactivated {
				refErr := s.Pool.EnsureCodexToken(ctx, &cand, true)
				if requestCanceled(ctx, refErr) || writeCodexEvidenceError(w, refErr) {
					return
				}
				recordAuthCircuit = !refreshRecordedAuthFailure(refErr)
				if refErr == nil && !s.Pool.codexQuotaBlocked(cand.Account, true) {
					continue
				}
			}
			lastCode, lastErr = code, failure
			if code == http.StatusUpgradeRequired || code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
				wsDenied = true
				break
			}
			if code == http.StatusTooManyRequests {
				w.upstream429++
			}
			if shouldFailoverStatus(code, failure.message) {
				s.coolCodexCandidateWithAuth(cand, code, failure, attemptStart, recordAuthCircuit)
			}
			break
		}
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

type wsTurn struct {
	eventID     string
	responseID  string
	releaseSlot func()
	creditRes   *creditReservation
	startedAt   time.Time
	inputBytes  int
	outputBytes int
	sawOutput   bool
}

func wsFrameEventID(payload []byte) string {
	var hdr struct {
		EventID string `json:"event_id"`
	}
	if json.Unmarshal(payload, &hdr) != nil {
		return ""
	}
	return strings.TrimSpace(hdr.EventID)
}

func wsEventErrorEventID(event map[string]any) string {
	if errObj, ok := event["error"].(map[string]any); ok {
		if id, ok := errObj["event_id"].(string); ok {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed
			}
		}
	}
	if id, ok := event["event_id"].(string); ok {
		return strings.TrimSpace(id)
	}
	return ""
}

func wsEventResponseID(event map[string]any) string {
	if resp, ok := event["response"].(map[string]any); ok {
		if id, ok := resp["id"].(string); ok {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed
			}
		}
	}
	if id, ok := event["response_id"].(string); ok {
		return strings.TrimSpace(id)
	}
	return ""
}

func (s *Server) proxyCodexWebSocket(ctx context.Context, downConn, upConn *websocket.Conn, cand CodexCandidate, ov codexSessionOverrides) {
	proxyCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		downWriteMu        sync.Mutex
		upWriteMu          sync.Mutex
		turnMu             sync.Mutex
		activeTurns        []*wsTurn
		settledResponseIDs = make(map[string]struct{})
		retireAfterDrain   bool
		ovCopy             = ov
	)

	settleUnfinishedTurn := func(turn *wsTurn) {
		if turn == nil {
			return
		}
		if turn.releaseSlot != nil {
			turn.releaseSlot()
		}
		if cand.AuthMode == codex.AuthModeAPIKey && turn.creditRes != nil {
			s.settleAPIKeyTurn(turn.creditRes, cand.Account, DefaultCodexModel, nil, turn.sawOutput, turn.inputBytes, turn.outputBytes, false)
		}
	}

	releaseAllTurns := func() {
		turnMu.Lock()
		pending := activeTurns
		activeTurns = nil
		turnMu.Unlock()
		for _, turn := range pending {
			settleUnfinishedTurn(turn)
		}
	}
	defer releaseAllTurns()

	removeTurn := func(target *wsTurn) bool {
		if target == nil {
			return false
		}
		turnMu.Lock()
		found := false
		for i, t := range activeTurns {
			if t == target {
				copy(activeTurns[i:], activeTurns[i+1:])
				activeTurns[len(activeTurns)-1] = nil
				activeTurns = activeTurns[:len(activeTurns)-1]
				found = true
				break
			}
		}
		turnMu.Unlock()
		return found
	}

	bindTurnResponseID := func(responseID string) {
		if responseID == "" {
			return
		}
		turnMu.Lock()
		defer turnMu.Unlock()
		if _, settled := settledResponseIDs[responseID]; settled {
			return
		}
		for _, t := range activeTurns {
			if t.responseID == responseID {
				return
			}
		}
		for _, t := range activeTurns {
			if t.responseID == "" {
				t.responseID = responseID
				return
			}
		}
	}

	markTurnOutput := func(responseID string, addBytes, minTotalBytes int) {
		turnMu.Lock()
		defer turnMu.Unlock()
		if len(activeTurns) == 0 {
			return
		}
		var target *wsTurn
		if responseID != "" {
			for _, t := range activeTurns {
				if t.responseID == responseID {
					target = t
					break
				}
			}
			if target == nil {
				for _, t := range activeTurns {
					if t.responseID == "" {
						t.responseID = responseID
						target = t
						break
					}
				}
			}
		}
		if target == nil {
			target = activeTurns[0]
		}
		target.sawOutput = true
		target.outputBytes += addBytes
		if minTotalBytes > target.outputBytes {
			target.outputBytes = minTotalBytes
		}
	}

	popTurnForSettlement := func(responseID, errEventID string, isError bool) (*wsTurn, bool) {
		turnMu.Lock()
		defer turnMu.Unlock()
		if responseID != "" {
			if _, settled := settledResponseIDs[responseID]; settled {
				return nil, retireAfterDrain && len(activeTurns) == 0
			}
		}
		if len(activeTurns) == 0 {
			return nil, retireAfterDrain
		}
		idx := -1
		if responseID != "" {
			for i, t := range activeTurns {
				if t.responseID == responseID {
					idx = i
					break
				}
			}
			if idx < 0 {
				for i, t := range activeTurns {
					if t.responseID == "" {
						idx = i
						break
					}
				}
			}
		} else if errEventID != "" {
			for i, t := range activeTurns {
				if t.eventID == errEventID {
					idx = i
					break
				}
			}
			// An error carrying an explicit client event_id that does not
			// match any active turn (for example a failed response.cancel for
			// another response) must never settle an unrelated active turn.
			if idx < 0 {
				return nil, retireAfterDrain && len(activeTurns) == 0
			}
		} else {
			if isError {
				for i, t := range activeTurns {
					if t.responseID == "" {
						idx = i
						break
					}
				}
			}
			if idx < 0 {
				idx = 0
			}
		}
		if idx < 0 {
			return nil, false
		}
		turn := activeTurns[idx]
		copy(activeTurns[idx:], activeTurns[idx+1:])
		activeTurns[len(activeTurns)-1] = nil
		activeTurns = activeTurns[:len(activeTurns)-1]
		if responseID != "" {
			settledResponseIDs[responseID] = struct{}{}
		} else if turn.responseID != "" {
			settledResponseIDs[turn.responseID] = struct{}{}
		}
		return turn, retireAfterDrain && len(activeTurns) == 0
	}

	rejectDownstreamCreate := func(errFrame []byte, permanent bool) bool {
		downWriteMu.Lock()
		turnMu.Lock()
		hasActive := len(activeTurns) > 0
		if hasActive && permanent {
			retireAfterDrain = true
		}
		turnMu.Unlock()
		_ = downConn.WriteMessage(websocket.TextMessage, errFrame)
		if !hasActive {
			_ = downConn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		}
		downWriteMu.Unlock()
		return !hasActive
	}

	isOAuthWSBlocked := func() bool {
		now := s.Pool.now()
		return s.Pool.CodexOAuthDisabled() ||
			s.Pool.isCodexBenched(cand.ID, now) ||
			s.Pool.codexRateLimitRemaining(cand.ID, now) > 0 ||
			s.Pool.codexQuotaBlocked(cand.Account, true)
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
		const (
			creditErrFrame = `{"type":"error","error":{"type":"insufficient_quota","code":"credit_balance_exhausted","message":"API key credit balance is exhausted or at its safety floor"}}`
			oauthErrFrame  = `{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Codex OAuth seat is currently unavailable or cooling down"}}`
			binaryErrFrame = `{"type":"error","error":{"type":"invalid_request_error","code":"unsupported_frame","message":"Binary non-JSON WebSocket frames are not allowed on API-key connections"}}`
		)
		for frame := range downFrames {
			msgType, payload := frame.msgType, frame.payload
			var pushedTurn *wsTurn
			if msgType == websocket.TextMessage || msgType == websocket.BinaryMessage {
				if msgType == websocket.BinaryMessage && cand.AuthMode == codex.AuthModeAPIKey {
					var obj map[string]json.RawMessage
					if json.Unmarshal(payload, &obj) != nil || obj == nil {
						if rejectDownstreamCreate([]byte(binaryErrFrame), false) {
							return
						}
						continue
					}
				}
				normalized, isCreate := s.normalizeCodexWSCreatePayload(payload, cand, &ovCopy)
				if isCreate {
					turnMu.Lock()
					draining := retireAfterDrain
					turnMu.Unlock()
					if draining {
						errFrame := []byte(oauthErrFrame)
						if cand.AuthMode == codex.AuthModeAPIKey {
							errFrame = []byte(creditErrFrame)
						}
						if rejectDownstreamCreate(errFrame, true) {
							return
						}
						continue
					}
					if cand.AuthMode == codex.AuthModeAPIKey {
						if s.Pool.codexRateLimitRemaining(cand.ID, s.Pool.now()) > 0 {
							if rejectDownstreamCreate([]byte(oauthErrFrame), false) {
								return
							}
							continue
						}
						reserveUSD := creditReserveForRequest(DefaultCodexModel, TierPrimary, normalized)
						res, ok := s.Pool.reserveAPIKeyCredit(cand.Account, reserveUSD, true)
						if !ok {
							perm := s.Pool.codexCreditBlockedIgnoringInFlight(cand.Account, true, reserveUSD)
							if rejectDownstreamCreate([]byte(creditErrFrame), perm) {
								return
							}
							continue
						}
						if !cand.Account.IsRelay() && res != nil && res.reservedUSD > 0 {
							bounded, fits := boundAPIKeyOutputTokens(normalized, DefaultCodexModel, res.reservedUSD)
							if !fits {
								res.Release()
								if rejectDownstreamCreate([]byte(creditErrFrame), false) {
									return
								}
								continue
							}
							normalized = bounded
						}
						pushedTurn = &wsTurn{
							eventID:    wsFrameEventID(normalized),
							creditRes:  res,
							startedAt:  s.Pool.now(),
							inputBytes: len(normalized),
						}
						turnMu.Lock()
						activeTurns = append(activeTurns, pushedTurn)
						turnMu.Unlock()
					} else if cand.AuthMode == codex.AuthModeChatGPT {
						if isOAuthWSBlocked() {
							if rejectDownstreamCreate([]byte(oauthErrFrame), true) {
								return
							}
							continue
						}
						rel, slotErr := s.Pool.acquireCodexSeatSlot(proxyCtx, cand.ID, false, s.sleep)
						if slotErr != nil {
							return
						}
						if isOAuthWSBlocked() {
							rel()
							if rejectDownstreamCreate([]byte(oauthErrFrame), true) {
								return
							}
							continue
						}
						pushedTurn = &wsTurn{
							eventID:     wsFrameEventID(normalized),
							releaseSlot: rel,
							startedAt:   s.Pool.now(),
							inputBytes:  len(normalized),
						}
						turnMu.Lock()
						activeTurns = append(activeTurns, pushedTurn)
						turnMu.Unlock()
					}
					payload = normalized
				}
			}
			upWriteMu.Lock()
			writeErr := upConn.WriteMessage(msgType, payload)
			upWriteMu.Unlock()
			if writeErr != nil {
				if pushedTurn != nil && removeTurn(pushedTurn) {
					if pushedTurn.releaseSlot != nil {
						pushedTurn.releaseSlot()
					}
					if pushedTurn.creditRes != nil {
						pushedTurn.creditRes.Release()
					}
				}
				return
			}
		}
	}()

	// Upstream -> Downstream
	go func() {
		defer wg.Done()
		defer func() {
			// Commit any unsettled turns that already emitted output before
			// closing downConn so callers reading after EOF see accurate state.
			releaseAllTurns()
			closeBoth()
		}()
		for {
			msgType, payload, err := upConn.ReadMessage()
			if err != nil {
				return
			}
			isDataFrame := msgType == websocket.TextMessage || msgType == websocket.BinaryMessage
			retire := isDataFrame && s.observeCodexWSServerFrame(payload, cand, bindTurnResponseID, markTurnOutput, popTurnForSettlement)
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
	bindTurnResponseID func(string),
	markTurnOutput func(string, int, int),
	popTurnForSettlement func(string, string, bool) (*wsTurn, bool),
) bool {
	var event map[string]any
	if json.Unmarshal(payload, &event) != nil {
		return false
	}
	kind, _ := event["type"].(string)
	respID := wsEventResponseID(event)
	errEventID := wsEventErrorEventID(event)
	if addB, minB, sawOut := responseEventOutputBytes(kind, event); sawOut {
		markTurnOutput(respID, addB, minB)
	}
	switch kind {
	case "codex.rate_limits":
		if rem, ok := extractCodexStreamHeadroom(event); ok {
			s.Pool.observeCodexStreamHeadroom(cand, rem, true)
		}
	case "response.created", "response.in_progress":
		bindTurnResponseID(respID)
	case "response.completed":
		turn, drainRetire := popTurnForSettlement(respID, errEventID, false)
		if turn == nil {
			return drainRetire
		}
		if cand.AuthMode == codex.AuthModeAPIKey {
			var usage *ChatCompletionUsage
			if response, ok := event["response"].(map[string]any); ok {
				usage = parseResponsesUsage(response["usage"])
			}
			s.settleAPIKeyTurn(turn.creditRes, cand.Account, DefaultCodexModel, usage, turn.sawOutput, turn.inputBytes, turn.outputBytes, true)
		}
		if turn.releaseSlot != nil {
			turn.releaseSlot()
		}
		if cand.AuthMode == codex.AuthModeChatGPT {
			started := turn.startedAt
			if started.IsZero() {
				started = s.Pool.now()
			}
			s.Pool.recordCodexSeatSuccess(cand.ID, started)
			s.Pool.recordCodexCanarySuccess(cand.ID)
			s.Pool.markHealthy(BackendCodex, cand.ID, true)
		}
		return drainRetire
	case "response.cancelled", "response.canceled":
		turn, drainRetire := popTurnForSettlement(respID, errEventID, false)
		if turn == nil {
			return drainRetire
		}
		if cand.AuthMode == codex.AuthModeAPIKey && turn.creditRes != nil {
			var usage *ChatCompletionUsage
			if response, ok := event["response"].(map[string]any); ok {
				usage = parseResponsesUsage(response["usage"])
			}
			s.settleAPIKeyTurn(turn.creditRes, cand.Account, DefaultCodexModel, usage, turn.sawOutput, turn.inputBytes, turn.outputBytes, false)
		}
		if turn.releaseSlot != nil {
			turn.releaseSlot()
		}
		return drainRetire
	}
	if codexFailureEvent(event, kind) {
		failure := codexEventFailure(event, kind)
		turn, drainRetire := popTurnForSettlement(respID, errEventID, true)
		if turn != nil {
			if cand.AuthMode == codex.AuthModeAPIKey && turn.creditRes != nil {
				s.settleAPIKeyTurn(turn.creditRes, cand.Account, DefaultCodexModel, failure.usage, turn.sawOutput, turn.inputBytes, turn.outputBytes, false)
			}
			if turn.releaseSlot != nil {
				turn.releaseSlot()
			}
		}
		return s.observeCodexStreamFailure(cand, failure) || drainRetire
	}
	return false
}
