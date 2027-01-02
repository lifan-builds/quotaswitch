// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// skipThoughtSignature is Google's documented placeholder for function calls whose
// original thought signature is unknown (e.g. history from another model).
const (
	skipThoughtSignature = "skip_thought_signature_validator"
	maxThoughtSignatures = 4096
)

type thoughtSignatureEntry struct {
	key string
	val string
}

type thoughtSignatureCache struct {
	mu      sync.Mutex
	maxSize int
	entries map[string]*list.Element
	order   *list.List
}

func newThoughtSignatureCache(maxSize int) *thoughtSignatureCache {
	if maxSize <= 0 {
		maxSize = maxThoughtSignatures
	}
	return &thoughtSignatureCache{
		maxSize: maxSize,
		entries: make(map[string]*list.Element),
		order:   list.New(),
	}
}

func (c *thoughtSignatureCache) Set(key, val string) {
	if key == "" || val == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		elem.Value.(*thoughtSignatureEntry).val = val
		c.order.MoveToFront(elem)
		return
	}
	elem := c.order.PushFront(&thoughtSignatureEntry{key: key, val: val})
	c.entries[key] = elem
	for c.order.Len() > c.maxSize {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		delete(c.entries, oldest.Value.(*thoughtSignatureEntry).key)
		c.order.Remove(oldest)
	}
}

func (c *thoughtSignatureCache) Get(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*thoughtSignatureEntry).val, true
	}
	return "", false
}

func (c *thoughtSignatureCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

var (
	thoughtSignatures = newThoughtSignatureCache(maxThoughtSignatures)
	agyCallIDSeq      atomic.Uint64
)

func rememberThoughtSignature(part map[string]any, callID string) {
	if sig, ok := part["thoughtSignature"].(string); ok && sig != "" && callID != "" {
		thoughtSignatures.Set(callID, sig)
	}
}

func thoughtSignatureFor(callID string) string {
	if sig, ok := thoughtSignatures.Get(callID); ok {
		return sig
	}
	return skipThoughtSignature
}

const (
	DefaultAgyEndpoint = "https://daily-cloudcode-pa.googleapis.com"
	agyCLIUserAgent    = "antigravity/cli/1.4.5 (quotaswitch/0.3.0; os_type=darwin; arch=arm64; auth_method=consumer)"
)

const maxVertexSchemaDepth = 64

func sanitizeVertexSchema(v any) any {
	return sanitizeVertexSchemaNode(v, v, map[string]bool{}, 0)
}

func sanitizeVertexSchemaNode(v, root any, visiting map[string]bool, depth int) any {
	switch val := v.(type) {
	case map[string]any:
		if refStr, ok := val["$ref"].(string); ok && strings.TrimSpace(refStr) != "" {
			return sanitizeVertexSchemaRef(val, strings.TrimSpace(refStr), root, visiting, depth)
		}
		return sanitizeVertexSchemaMap(val, root, visiting, depth)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = sanitizeVertexSchemaNode(item, root, visiting, depth+1)
		}
		return out
	default:
		return v
	}
}

func sanitizeVertexSchemaRef(val map[string]any, refStr string, root any, visiting map[string]bool, depth int) any {
	siblings := sanitizeVertexSchemaMap(val, root, visiting, depth)
	target, found := resolveJSONPointer(root, refStr)
	if found && !visiting[refStr] && depth < maxVertexSchemaDepth {
		visiting[refStr] = true
		resolved := sanitizeVertexSchemaNode(target, root, visiting, depth+1)
		delete(visiting, refStr)
		if resolvedMap, ok := resolved.(map[string]any); ok {
			merged := make(map[string]any, len(resolvedMap)+len(siblings))
			for k, v := range resolvedMap {
				merged[k] = v
			}
			for k, v := range siblings {
				merged[k] = v
			}
			return merged
		}
		if len(siblings) == 0 {
			return resolved
		}
	}
	if _, hasType := siblings["type"]; !hasType {
		if targetMap, ok := target.(map[string]any); ok {
			if t, ok := targetMap["type"].(string); ok && t != "" {
				siblings["type"] = t
			}
		}
	}
	if len(siblings) == 0 {
		siblings["type"] = "object"
	}
	return siblings
}

func sanitizeVertexSchemaMap(val map[string]any, root any, visiting map[string]bool, depth int) map[string]any {
	out := make(map[string]any, len(val))
	for k, child := range val {
		switch k {
		case "$schema", "additionalProperties", "$id", "definitions", "$defs", "default", "examples", "strict", "$ref":
			continue
		case "properties":
			if props, ok := child.(map[string]any); ok {
				outProps := make(map[string]any, len(props))
				for propName, propSchema := range props {
					outProps[propName] = sanitizeVertexSchemaNode(propSchema, root, visiting, depth+1)
				}
				out["properties"] = outProps
			} else {
				out["properties"] = sanitizeVertexSchemaNode(child, root, visiting, depth+1)
			}
		case "enum", "const":
			out[k] = child
		default:
			out[k] = sanitizeVertexSchemaNode(child, root, visiting, depth+1)
		}
	}
	return out
}

func resolveJSONPointer(root any, ref string) (any, bool) {
	if ref == "#" {
		return root, root != nil
	}
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	cur := root
	for _, rawSeg := range strings.Split(ref[2:], "/") {
		seg := rawSeg
		if strings.Contains(seg, "%") {
			if unescaped, err := url.PathUnescape(seg); err == nil {
				seg = unescaped
			}
		}
		seg = strings.ReplaceAll(seg, "~1", "/")
		seg = strings.ReplaceAll(seg, "~0", "~")
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

func buildAgyGeneratePayload(req ChatCompletionRequest, projectID, upstreamModel string) map[string]any {
	var systemParts []map[string]any
	var contents []map[string]any
	toolNameByCallID := make(map[string]string)

	usedCallIDs := make(map[string]bool)
	for _, msg := range req.Messages {
		for _, tc := range msg.ToolCalls {
			if id := strings.TrimSpace(tc.ID); id != "" {
				usedCallIDs[id] = true
			}
		}
		if id := strings.TrimSpace(msg.ToolCallID); id != "" {
			usedCallIDs[id] = true
		}
	}
	nextSyntheticCallID := func() string {
		for {
			id := fmt.Sprintf("call_qs_%d", agyCallIDSeq.Add(1))
			if !usedCallIDs[id] {
				usedCallIDs[id] = true
				return id
			}
		}
	}
	type pendingToolCall struct {
		id   string
		name string
	}
	var pendingSynthCalls []pendingToolCall

	appendContentParts := func(role string, parts []map[string]any) {
		if len(parts) == 0 {
			return
		}
		if len(contents) > 0 {
			last := contents[len(contents)-1]
			if lastRole, _ := last["role"].(string); lastRole == role {
				if existing, ok := last["parts"].([]map[string]any); ok {
					last["parts"] = append(existing, parts...)
					return
				}
			}
		}
		contents = append(contents, map[string]any{
			"role":  role,
			"parts": parts,
		})
	}

	for _, msg := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			texts, _ := extractMessageParts(msg.Content, false)
			for _, t := range texts {
				if strings.TrimSpace(t) != "" {
					systemParts = append(systemParts, map[string]any{"text": t})
				}
			}
		case "user":
			texts, _ := extractMessageParts(msg.Content, false)
			var parts []map[string]any
			for _, t := range texts {
				if t != "" {
					parts = append(parts, map[string]any{"text": t})
				}
			}
			appendContentParts("user", parts)
		case "assistant":
			var parts []map[string]any
			if strings.TrimSpace(msg.ReasoningContent) != "" {
				parts = append(parts, map[string]any{
					"text":    msg.ReasoningContent,
					"thought": true,
				})
			}
			texts, _ := extractMessageParts(msg.Content, true)
			for _, t := range texts {
				if t != "" {
					parts = append(parts, map[string]any{"text": t})
				}
			}
			for _, tc := range msg.ToolCalls {
				fnName := strings.TrimSpace(tc.Function.Name)
				if fnName == "" {
					continue
				}
				callID := strings.TrimSpace(tc.ID)
				synthetic := callID == ""
				if synthetic {
					callID = nextSyntheticCallID()
					pendingSynthCalls = append(pendingSynthCalls, pendingToolCall{id: callID, name: fnName})
				}
				toolNameByCallID[callID] = fnName
				var argsObj map[string]json.RawMessage
				if strings.TrimSpace(tc.Function.Arguments) != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &argsObj)
				}
				if argsObj == nil {
					argsObj = map[string]json.RawMessage{}
				}
				thoughtSig := skipThoughtSignature
				if !synthetic {
					thoughtSig = thoughtSignatureFor(callID)
				}
				parts = append(parts, map[string]any{
					"functionCall": map[string]any{
						"id":   callID,
						"name": fnName,
						"args": argsObj,
					},
					"thoughtSignature": thoughtSig,
				})
			}
			appendContentParts("model", parts)
		case "tool", "function":
			callID := strings.TrimSpace(msg.ToolCallID)
			fnName := strings.TrimSpace(msg.Name)
			if callID == "" {
				matchedIdx := -1
				if fnName != "" {
					for i, p := range pendingSynthCalls {
						if p.name == fnName {
							matchedIdx = i
							break
						}
					}
				}
				if matchedIdx == -1 && len(pendingSynthCalls) > 0 {
					matchedIdx = 0
				}
				if matchedIdx >= 0 {
					matched := pendingSynthCalls[matchedIdx]
					pendingSynthCalls = append(pendingSynthCalls[:matchedIdx], pendingSynthCalls[matchedIdx+1:]...)
					callID = matched.id
					if fnName == "" {
						fnName = matched.name
					}
				} else {
					callID = nextSyntheticCallID()
				}
			}
			if fnName == "" {
				fnName = toolNameByCallID[callID]
			}
			if fnName == "" {
				fnName = "tool"
			}
			texts, _ := extractMessageParts(msg.Content, false)
			outStr := strings.Join(texts, "\n")
			part := map[string]any{
				"functionResponse": map[string]any{
					"id":   callID,
					"name": fnName,
					"response": map[string]any{
						"output": outStr,
					},
				},
			}
			appendContentParts("user", []map[string]any{part})
		}
	}

	if len(contents) == 0 {
		contents = append(contents, map[string]any{
			"role": "user",
			"parts": []map[string]any{
				{"text": "Hello"},
			},
		})
	}

	innerReq := map[string]any{
		"contents": contents,
	}
	if len(systemParts) > 0 {
		innerReq["systemInstruction"] = map[string]any{
			"parts": systemParts,
		}
	}

	var fnDecls []map[string]any
	for _, t := range req.Tools {
		name := strings.TrimSpace(t.Function.Name)
		desc := t.Function.Description
		params := t.Function.Parameters
		if name == "" {
			name = strings.TrimSpace(t.Name)
			desc = t.Description
			params = t.Parameters
		}
		if name == "" {
			continue
		}
		decl := map[string]any{
			"name":        name,
			"description": desc,
		}
		if params != nil {
			decl["parameters"] = sanitizeVertexSchema(params)
		}
		fnDecls = append(fnDecls, decl)
	}
	if len(fnDecls) > 0 {
		innerReq["tools"] = []map[string]any{
			{"functionDeclarations": fnDecls},
		}
	}

	if len(fnDecls) > 0 && req.ToolChoice != nil {
		cfg := map[string]any{"mode": "AUTO"}
		switch choice := req.ToolChoice.(type) {
		case string:
			switch choice {
			case "none":
				cfg["mode"] = "NONE"
			case "required":
				cfg["mode"] = "ANY"
			}
		case map[string]any:
			if fn, ok := choice["function"].(map[string]any); ok {
				cfg["mode"] = "ANY"
				cfg["allowedFunctionNames"] = []any{fn["name"]}
			}
		}
		innerReq["toolConfig"] = map[string]any{"functionCallingConfig": cfg}
	}
	genCfg := map[string]any{}
	if req.Temperature != nil {
		genCfg["temperature"] = *req.Temperature
	}
	maxOut := req.MaxCompletionTokens
	if maxOut <= 0 {
		maxOut = req.MaxTokens
	}
	if maxOut > 0 {
		genCfg["maxOutputTokens"] = maxOut
	}
	if len(genCfg) > 0 {
		innerReq["generationConfig"] = genCfg
	}

	return map[string]any{
		"project":   projectID,
		"requestId": fmt.Sprintf("qs-%d", time.Now().UnixNano()),
		"model":     upstreamModel,
		"userAgent": "antigravity",
		"request":   innerReq,
	}
}

func (s *Server) tryAgyChatCompletions(
	w *statusCaptureWriter,
	r *http.Request,
	req ChatCompletionRequest,
	decision RouteDecision,
	upstreamModel, acctFilter, tier string,
	promoFallback bool,
) (bool, int, error) {
	ctx := r.Context()
	if s.Pool == nil {
		return false, 0, errors.New("Antigravity account store is not configured")
	}
	candidates, err := s.Pool.AgyCandidatesForTier(acctFilter, tier)
	if err != nil || len(candidates) == 0 {
		return false, 0, err
	}

	var lastStatus int
	var lastErr error
	for i := range candidates {
		if ctx.Err() != nil {
			return true, 0, ctx.Err()
		}
		cand := candidates[i]
		accessToken, projectID, err := s.Pool.ResolveAgySession(ctx, &cand, false)
		if err != nil {
			if requestCanceled(ctx, err) {
				return true, 0, ctx.Err()
			}
			lastErr = err
			s.Pool.MarkCooldown(BackendAgy, cand.ID, defaultCooldown)
			continue
		}

		payload := buildAgyGeneratePayload(req, projectID, upstreamModel)
		rawBody, err := json.Marshal(payload)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return true, http.StatusBadRequest, err
		}

		s.Pool.recordAgySeatUsed(cand.ID)
		resp, status, doErr := s.doAgyStreamRequest(ctx, cand.Alias, accessToken, rawBody)
		if cand.Alias != "" && healthClass(doErr) == "refresh_failed" {
			s.Pool.observeSeat(cand.Alias, BackendAgy, doErr, false)
			lastStatus, lastErr = status, errors.New("OAuth seat refresh failed")
			continue
		}
		if status == http.StatusUnauthorized && !requestCanceled(ctx, doErr) {
			tok2, proj2, refreshErr := s.Pool.ResolveAgySession(ctx, &cand, true)
			if requestCanceled(ctx, refreshErr) {
				return true, 0, ctx.Err()
			}
			if refreshErr == nil {
				payload["project"] = proj2
				if raw2, mErr := json.Marshal(payload); mErr == nil {
					resp, status, doErr = s.doAgyStreamRequest(ctx, cand.Alias, tok2, raw2)
				}
			}
		}
		if doErr != nil {
			if requestCanceled(ctx, doErr) {
				return true, 0, ctx.Err()
			}
			lastStatus = status
			lastErr = doErr
			if status == http.StatusTooManyRequests {
				w.upstream429++
			}
			if w.anthropic && strings.HasPrefix(upstreamModel, "claude-") && (status == http.StatusNotFound || isUnsupportedModelError(status, doErr.Error())) {
				continue
			}
			if status == http.StatusTooManyRequests || strings.Contains(strings.ToLower(doErr.Error()), "resource_exhausted") {
				s.Pool.UpdateSeatHeadroom(BackendAgy, cand.ID, 0)
			}
			if shouldFailoverStatus(status, doErr.Error()) {
				s.Pool.MarkCooldown(BackendAgy, cand.ID, cooldownForStatus(status))
				continue
			}
			writeOpenAIError(w, nonZeroStatus(status, http.StatusBadGateway), "upstream_error", doErr.Error())
			return true, status, doErr
		}

		if ctx.Err() != nil {
			_ = resp.Body.Close()
			return true, 0, ctx.Err()
		}
		respModel := responseModelFor(req.Model, decision, upstreamModel)
		setQuotaswitchRouteHeaders(w, BackendAgy, cand.DisplayName, "", "oauth", tier, upstreamModel)

		var committed bool
		var streamErr error
		if w.anthropic {
			out := messagesResponse{w: w, model: req.Model, stream: req.Stream}
			result := out.agy(resp.Body)
			committed, streamErr = result.committed, result.err
			w.usage = result.usage
		} else if req.Stream {
			committed, streamErr = writeAgyChatCompletionsStream(ctx, w, resp.Body, respModel)
		} else {
			committed, streamErr = writeAgyChatCompletion(ctx, w, resp.Body, respModel)
		}
		_ = resp.Body.Close()
		if streamErr != nil {
			if requestCanceled(ctx, streamErr) || errors.Is(streamErr, errDownstreamWrite) {
				return true, 0, streamErr
			}
			var retryable bool
			lastStatus, retryable = agyStreamFailureStatus(streamErr)
			lastErr = streamErr
			if lastStatus == http.StatusTooManyRequests {
				w.upstream429++
			}
			s.Pool.alertAuth(BackendAgy, cand.Alias, lastStatus, streamErr)
			if cand.Alias != "" && healthClass(streamErr) == "refresh_failed" {
				s.Pool.observeSeat(cand.Alias, BackendAgy, streamErr, false)
			}
			if lastStatus == http.StatusTooManyRequests || strings.Contains(strings.ToLower(streamErr.Error()), "resource_exhausted") {
				s.Pool.UpdateSeatHeadroom(BackendAgy, cand.ID, 0)
			}
			if retryable {
				s.Pool.MarkCooldown(BackendAgy, cand.ID, cooldownForStatus(lastStatus))
			}
			if committed {
				return true, lastStatus, streamErr
			}
			clearQuotaswitchRouteHeaders(w)
			if w.anthropic && strings.HasPrefix(upstreamModel, "claude-") && (lastStatus == http.StatusNotFound || isUnsupportedModelError(lastStatus, streamErr.Error())) {
				continue
			}
			if retryable {
				continue
			}
			writeOpenAIError(w, lastStatus, "upstream_error", streamErr.Error())
			return true, lastStatus, streamErr
		}
		w.complete = true
		s.Pool.markHealthy(BackendAgy, cand.ID, tier != TierBackground)
		s.Stats.Record(tier, "oauth", promoFallback)
		return true, http.StatusOK, nil
	}

	if lastErr == nil {
		lastErr = errors.New("all Antigravity accounts exhausted or unavailable")
	}
	return false, lastStatus, lastErr
}

func (s *Server) doAgyStreamRequest(ctx context.Context, alias, accessToken string, rawBody []byte) (*http.Response, int, error) {
	base := strings.TrimRight(strings.TrimSpace(s.AgyEndpoint), "/")
	if base == "" {
		base = DefaultAgyEndpoint
	}
	endpoint := base + "/v1internal:streamGenerateContent?alt=sse"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", agyCLIUserAgent)

	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		if errors.Is(readErr, context.Canceled) {
			return nil, resp.StatusCode, readErr
		}
		msg := strings.TrimSpace(string(bodyBytes))
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		failure := fmt.Errorf("Antigravity CloudCode HTTP %d: %s", resp.StatusCode, msg)
		s.Pool.alertAuth(BackendAgy, alias, resp.StatusCode, failure)
		return nil, resp.StatusCode, failure
	}
	return resp, resp.StatusCode, nil
}

func consumeAgySSE(
	body io.Reader,
	initialID string,
	onToolCall func(respID, callID, name, args string) error,
	onText func(respID, text string, thought bool) error,
) (respID string, finishReason string, usage *ChatCompletionUsage, err error) {
	respID = initialID
	toolSeq := 0
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		dataStr := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if dataStr == "" {
			continue
		}
		if dataStr == "[DONE]" {
			break
		}
		var outer map[string]any
		dec := json.NewDecoder(strings.NewReader(dataStr))
		dec.UseNumber()
		if err := dec.Decode(&outer); err != nil {
			return respID, finishReason, usage, fmt.Errorf("invalid Antigravity stream event JSON: %w", err)
		}
		if errObj, ok := outer["error"]; ok && errObj != nil {
			return respID, finishReason, usage, agyStreamError(errObj)
		}
		if tid, ok := outer["traceId"].(string); ok && tid != "" {
			respID = "chatcmpl-" + tid
		}
		respObj, ok := outer["response"].(map[string]any)
		if !ok {
			respObj = outer
		}
		if errObj, ok := respObj["error"]; ok && errObj != nil {
			return respID, finishReason, usage, agyStreamError(errObj)
		}
		if u := parseAgyUsage(respObj["usageMetadata"]); u != nil {
			usage = u
		}
		cands, ok := respObj["candidates"].([]any)
		if !ok || len(cands) == 0 {
			continue
		}
		cand0, ok := cands[0].(map[string]any)
		if !ok {
			continue
		}
		if fr, ok := cand0["finishReason"].(string); ok {
			fr = strings.TrimSpace(fr)
			if fr != "" && !strings.EqualFold(fr, "FINISH_REASON_UNSPECIFIED") {
				finishReason = fr
			}
		}
		contentObj, ok := cand0["content"].(map[string]any)
		if !ok {
			continue
		}
		parts, ok := contentObj["parts"].([]any)
		if !ok {
			continue
		}
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if fc, ok := part["functionCall"].(map[string]any); ok {
				toolSeq++
				name, _ := fc["name"].(string)
				callID, _ := fc["id"].(string)
				callID = strings.TrimSpace(callID)
				if callID == "" {
					callID = fmt.Sprintf("call_%s_%d", respID, toolSeq)
				}
				rememberThoughtSignature(part, callID)
				argsStr := "{}"
				if argsObj := fc["args"]; argsObj != nil {
					if b, err := json.Marshal(argsObj); err == nil {
						argsStr = string(b)
					}
				}
				if err := onToolCall(respID, callID, name, argsStr); err != nil {
					return respID, finishReason, usage, err
				}
				continue
			}
			txt, _ := part["text"].(string)
			if txt == "" {
				continue
			}
			thought, _ := part["thought"].(bool)
			if err := onText(respID, txt, thought); err != nil {
				return respID, finishReason, usage, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return respID, finishReason, usage, fmt.Errorf("reading Antigravity stream: %w", err)
	}
	if strings.TrimSpace(finishReason) == "" {
		return respID, finishReason, usage, errors.New("Antigravity stream ended before finishReason")
	}
	return respID, finishReason, usage, nil
}

type agyStreamFailure struct {
	status    int
	retryable bool
	message   string
}

func (e *agyStreamFailure) Error() string { return e.message }

func agyStreamFailureStatus(err error) (int, bool) {
	var failure *agyStreamFailure
	if errors.As(err, &failure) {
		return failure.status, failure.retryable
	}
	return http.StatusBadGateway, true
}

func agyStreamError(raw any) error {
	httpStatus := http.StatusBadGateway
	var message string
	if m, ok := raw.(map[string]any); ok {
		msg, _ := m["message"].(string)
		status, _ := m["status"].(string)
		code := intFromAny(m["code"])
		msg = strings.TrimSpace(msg)
		status = strings.TrimSpace(status)
		switch {
		case status != "" && msg != "":
			message = fmt.Sprintf("Antigravity stream error (%s): %s", status, msg)
		case msg != "":
			message = fmt.Sprintf("Antigravity stream error: %s", msg)
		case status != "":
			message = fmt.Sprintf("Antigravity stream error: %s", status)
		}
		upperStatus := strings.ToUpper(status)
		lowerMsg := strings.ToLower(msg)
		switch {
		case upperStatus == "RESOURCE_EXHAUSTED" || code == http.StatusTooManyRequests ||
			strings.Contains(lowerMsg, "resource_exhausted") || strings.Contains(lowerMsg, "quota") || strings.Contains(lowerMsg, "rate_limit"):
			httpStatus = http.StatusTooManyRequests
		case upperStatus == "UNAUTHENTICATED" || code == http.StatusUnauthorized:
			httpStatus = http.StatusUnauthorized
		case upperStatus == "PERMISSION_DENIED" || code == http.StatusForbidden:
			httpStatus = http.StatusForbidden
		case upperStatus == "INVALID_ARGUMENT" || code == http.StatusBadRequest:
			httpStatus = http.StatusBadRequest
		case upperStatus == "NOT_FOUND" || code == http.StatusNotFound:
			httpStatus = http.StatusNotFound
		}
	}
	if message == "" {
		if b, err := json.Marshal(raw); err == nil {
			message = fmt.Sprintf("Antigravity stream error: %s", string(b))
		} else {
			message = "Antigravity stream error"
		}
	}
	return &agyStreamFailure{
		status:    httpStatus,
		retryable: shouldFailoverStatus(httpStatus, message),
		message:   message,
	}
}

func mapAgyFinishReason(rawFinish string, hasToolCalls bool) string {
	switch strings.ToUpper(strings.TrimSpace(rawFinish)) {
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return "content_filter"
	}
	if hasToolCalls {
		return "tool_calls"
	}
	return "stop"
}

func streamAgyToChatCompletions(w http.ResponseWriter, body io.Reader, model string) {
	committed, err := writeAgyChatCompletionsStream(context.Background(), w, body, model)
	if err != nil && !committed && !errors.Is(err, errDownstreamWrite) {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
	}
}

func writeAgyChatCompletionsStream(ctx context.Context, w http.ResponseWriter, body io.Reader, model string) (bool, error) {
	created := time.Now().Unix()
	chunkID := fmt.Sprintf("chatcmpl-qs-agy-%d-%d", time.Now().UnixNano(), agyCallIDSeq.Add(1))
	sentRole := false
	hasToolCalls := false
	committed := false
	nextToolIdx := 0

	emitDelta := func(id string, delta ChatChunkDelta, finishReason *string, usage *ChatCompletionUsage) error {
		if !sentRole && finishReason == nil && delta.Role == "" {
			delta.Role = "assistant"
			sentRole = true
		}
		chunk := ChatCompletionChunk{
			ID:      id,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   model,
			Choices: []ChatChunkChoice{
				{
					Index:        0,
					Delta:        delta,
					FinishReason: finishReason,
				},
			},
			Usage: usage,
		}
		raw, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		if !committed {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			committed = true
		}
		return writeSSEData(w, raw)
	}

	finalID, rawFinish, lastUsage, err := consumeAgySSE(
		body,
		chunkID,
		func(respID, callID, name, argsStr string) error {
			hasToolCalls = true
			idx := nextToolIdx
			nextToolIdx++
			return emitDelta(respID, ChatChunkDelta{
				ToolCalls: []ChatToolCall{
					{
						Index: &idx,
						ID:    callID,
						Type:  "function",
						Function: ChatFunctionCall{
							Name:      name,
							Arguments: argsStr,
						},
					},
				},
			}, nil, nil)
		},
		func(respID, txt string, thought bool) error {
			if thought {
				return emitDelta(respID, ChatChunkDelta{ReasoningContent: txt}, nil, nil)
			}
			return emitDelta(respID, ChatChunkDelta{Content: txt}, nil, nil)
		},
	)
	if err != nil {
		if requestCanceled(ctx, err) || errors.Is(err, errDownstreamWrite) {
			return committed, err
		}
		if committed {
			writeChatStreamError(w, err)
		}
		return committed, err
	}

	if c, ok := w.(*statusCaptureWriter); ok {
		c.usage = lastUsage
	}
	finish := mapAgyFinishReason(rawFinish, hasToolCalls)
	if err := emitDelta(finalID, ChatChunkDelta{}, &finish, lastUsage); err != nil {
		return committed, err
	}
	return true, writeSSEData(w, []byte("[DONE]"))
}

func collectAgyToChatCompletion(ctx context.Context, w http.ResponseWriter, body io.Reader, model string) {
	committed, err := writeAgyChatCompletion(ctx, w, body, model)
	if err != nil && !committed && !requestCanceled(ctx, err) && !errors.Is(err, errDownstreamWrite) {
		writeOpenAIError(w, http.StatusBadGateway, "upstream_error", err.Error())
	}
}

func writeAgyChatCompletion(ctx context.Context, w http.ResponseWriter, body io.Reader, model string) (bool, error) {
	created := time.Now().Unix()
	initialID := fmt.Sprintf("chatcmpl-qs-agy-%d-%d", time.Now().UnixNano(), agyCallIDSeq.Add(1))
	var contentBuf strings.Builder
	var reasoningBuf strings.Builder
	var toolCalls []ChatToolCall

	respID, rawFinish, lastUsage, err := consumeAgySSE(
		body,
		initialID,
		func(_, callID, name, argsStr string) error {
			toolCalls = append(toolCalls, ChatToolCall{
				ID:   callID,
				Type: "function",
				Function: ChatFunctionCall{
					Name:      name,
					Arguments: argsStr,
				},
			})
			return nil
		},
		func(_, txt string, thought bool) error {
			if thought {
				reasoningBuf.WriteString(txt)
			} else {
				contentBuf.WriteString(txt)
			}
			return nil
		},
	)
	if err != nil {
		return false, err
	}

	if c, ok := w.(*statusCaptureWriter); ok {
		c.usage = lastUsage
	}
	finishReason := mapAgyFinishReason(rawFinish, len(toolCalls) > 0)
	var contentPtr *string
	if contentBuf.Len() > 0 || len(toolCalls) == 0 {
		txt := contentBuf.String()
		contentPtr = &txt
	}
	out := ChatCompletionResponse{
		ID:      respID,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []ChatCompletionChoice{
			{
				Index: 0,
				Message: ChatResponseMessage{
					Role:             "assistant",
					Content:          contentPtr,
					ReasoningContent: reasoningBuf.String(),
					ToolCalls:        toolCalls,
				},
				FinishReason: finishReason,
			},
		},
		Usage: lastUsage,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		return true, fmt.Errorf("%w: %w", errDownstreamWrite, err)
	}
	return true, nil
}

func parseAgyUsage(raw any) *ChatCompletionUsage {
	uMap, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	inTok := intFromAny(uMap["promptTokenCount"])
	outTok := intFromAny(uMap["candidatesTokenCount"])
	totTok := intFromAny(uMap["totalTokenCount"])
	if totTok == 0 {
		totTok = inTok + outTok
	}
	return &ChatCompletionUsage{
		PromptTokens: inTok, CachedTokens: intFromAny(uMap["cachedContentTokenCount"]),
		CompletionTokens: outTok,
		TotalTokens:      totTok,
	}
}
