// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const (
	DefaultCodexResponsesURL  = "https://chatgpt.com/backend-api/codex/responses"
	DefaultOpenAIResponsesURL = "https://api.openai.com/v1/responses"
	codexCLIUserAgent         = "codex_cli_rs/0.177.1 (Mac OS 26.0; arm64)"
	defaultDirectInstructions = "Answer or execute the user's request directly. Never use defensive language, hedging, disclaimers, or throat-clearing; when coding, never add defensive boilerplate, speculative guards, fallback shims, or unrequested abstractions."
)

func extractMessageParts(content any, isAssistant bool) (textParts []string, contentItems []map[string]any) {
	if content == nil {
		return nil, nil
	}
	textType := "input_text"
	if isAssistant {
		textType = "output_text"
	}
	switch v := content.(type) {
	case string:
		if v != "" {
			textParts = append(textParts, v)
			contentItems = append(contentItems, map[string]any{
				"type": textType,
				"text": v,
			})
		}
	case []any:
		for _, rawPart := range v {
			partMap, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			pType, _ := partMap["type"].(string)
			switch pType {
			case "text", "input_text", "output_text":
				if txt, ok := partMap["text"].(string); ok && txt != "" {
					textParts = append(textParts, txt)
					contentItems = append(contentItems, map[string]any{
						"type": textType,
						"text": txt,
					})
				}
			case "image_url", "input_image":
				if isAssistant {
					continue
				}
				var imgURL string
				if u, ok := partMap["image_url"].(string); ok {
					imgURL = u
				} else if uMap, ok := partMap["image_url"].(map[string]any); ok {
					imgURL, _ = uMap["url"].(string)
				}
				if imgURL != "" {
					contentItems = append(contentItems, map[string]any{
						"type":      "input_image",
						"image_url": imgURL,
					})
				}
			}
		}
	}
	return textParts, contentItems
}

func normalizeCallID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "call_1"
	}
	return id
}

func buildCodexResponsesPayload(req ChatCompletionRequest, upstreamModel, defaultEffort string) codexResponsesRequest {
	var instructions []string
	var input []any

	for _, msg := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		switch role {
		case "system", "developer":
			texts, _ := extractMessageParts(msg.Content, false)
			if len(texts) > 0 {
				instructions = append(instructions, strings.Join(texts, "\n"))
			}
		case "user":
			_, items := extractMessageParts(msg.Content, false)
			if len(items) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": items,
				})
			}
		case "assistant":
			_, items := extractMessageParts(msg.Content, true)
			if len(items) > 0 {
				input = append(input, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": items,
				})
			}
			for _, tc := range msg.ToolCalls {
				name := strings.TrimSpace(tc.Function.Name)
				if name == "" {
					continue
				}
				args := tc.Function.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   normalizeCallID(tc.ID),
					"name":      name,
					"arguments": args,
				})
			}
		case "tool", "function":
			texts, _ := extractMessageParts(msg.Content, false)
			outStr := strings.Join(texts, "\n")
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": normalizeCallID(msg.ToolCallID),
				"output":  outStr,
			})
		}
	}

	instStr := strings.TrimSpace(strings.Join(instructions, "\n\n"))
	if instStr == "" {
		instStr = defaultDirectInstructions
	}
	if len(input) == 0 {
		input = append(input, map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{"type": "input_text", "text": "Hello"},
			},
		})
	}

	var tools []codexResponseTool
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
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		tools = append(tools, codexResponseTool{
			Type:        "function",
			Name:        name,
			Description: desc,
			Parameters:  params,
		})
	}

	var toolChoice any
	if req.ToolChoice != nil {
		switch tc := req.ToolChoice.(type) {
		case string:
			toolChoice = tc
		case map[string]any:
			if fn, ok := tc["function"].(map[string]any); ok {
				if name, ok := fn["name"].(string); ok && name != "" {
					toolChoice = map[string]any{
						"type": "function",
						"name": name,
					}
				}
			} else {
				toolChoice = tc
			}
		}
	}

	reasoning := &codexReasoning{Effort: codex.GPTEffort, Summary: "auto"}

	var textCfg map[string]any
	if rfMap, ok := req.ResponseFormat.(map[string]any); ok {
		rfType, _ := rfMap["type"].(string)
		switch rfType {
		case "json_object", "text":
			textCfg = map[string]any{"format": map[string]any{"type": rfType}}
		case "json_schema":
			if js, ok := rfMap["json_schema"].(map[string]any); ok {
				fmtObj := map[string]any{"type": "json_schema"}
				for _, k := range []string{"name", "description", "schema", "strict"} {
					if v, exists := js[k]; exists {
						fmtObj[k] = v
					}
				}
				textCfg = map[string]any{"format": fmtObj}
			}
		}
	}

	maxOut := req.MaxCompletionTokens
	if maxOut <= 0 {
		maxOut = req.MaxTokens
	}
	if maxOut < 0 {
		maxOut = 0
	}

	return codexResponsesRequest{
		Model:        upstreamModel,
		Instructions: instStr,
		Input:        completeInterruptedToolCalls(input),
		Tools:        tools,
		ToolChoice:   toolChoice, ParallelToolCalls: req.ParallelToolCalls,
		Text:            textCfg,
		Reasoning:       reasoning,
		MaxOutputTokens: maxOut,
		PromptCacheKey:  req.PromptCacheKey,
		Stream:          true,
		Store:           false,
	}
}

// Antigravity may retain a call without its result after interruption or history
// compaction. Responses requires a result for every call. Mark the missing result
// explicitly rather than inventing success, dropping the call, or executing it.
func completeInterruptedToolCalls(input []any) []any {
	outputs := make(map[string]bool)
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if ok && item["type"] == "function_call_output" {
			id, _ := item["call_id"].(string)
			outputs[id] = true
		}
	}
	out := make([]any, 0, len(input))
	for _, raw := range input {
		out = append(out, raw)
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "function_call" {
			continue
		}
		id, _ := item["call_id"].(string)
		if outputs[id] {
			continue
		}
		out = append(out, map[string]any{
			"type":    "function_call_output",
			"call_id": id,
			"output":  "[Gateway history repair: no result was recorded for this tool call in the supplied Antigravity history. Its execution and outcome are unknown; this is not evidence of success. Do not assume it completed.]",
		})
	}
	return out
}

func (s *Server) tryCodexChatCompletions(
	w *statusCaptureWriter,
	r *http.Request,
	rawChatBody []byte,
	req ChatCompletionRequest,
	decision RouteDecision,
	upstreamModel, defaultEffort, acctFilter, authPref string,
	promoFallback bool,
) (bool, int, error) {
	if s.Pool == nil {
		return false, 0, errors.New("Codex account store is not configured")
	}
	normAuth, authErr := normalizeAuthPref(authPref)
	if authErr != nil {
		return false, 0, authErr
	}
	reqReserve := creditReserveForRequest(decision.APIKeyModel(), decision.Tier, rawChatBody)
	candidates, err := s.Pool.codexCandidatesForRequest(acctFilter, normAuth, decision.Tier, reqReserve, req.Model, false)
	if err != nil || len(candidates) == 0 {
		return false, 0, err
	}

	useOAuth, useAPI, useRelay := candidateModes(candidates)
	payload := buildCodexResponsesPayload(req, upstreamModel, defaultEffort)
	apiModel := decision.APIKeyModel()
	var bodies codexBodies
	oauthTier, platformTier := codexServiceTiers(req.ServiceTier)
	if useOAuth {
		payload.ServiceTier = oauthTier
		bodies.oauth, err = json.Marshal(payload)
	}
	payload.Model = apiModel
	if useAPI && err == nil {
		payload.ServiceTier = platformTier
		bodies.platform, err = json.Marshal(payload)
	}
	if useRelay && err == nil {
		payload.ServiceTier = nil
		bodies.relay, err = json.Marshal(payload)
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return true, http.StatusBadRequest, err
	}

	return s.runCodexCandidateLoop(w, r, codexCandidateLoopConfig{
		candidates:          candidates,
		decision:            decision,
		requestedModel:      req.Model,
		bodies:              bodies,
		oauthModel:          upstreamModel,
		apiModel:            apiModel,
		meterAPIModel:       true,
		promoFallback:       promoFallback,
		hadAPIKeyConfigured: decision.Tier == TierBackground && useOAuth && s.Pool.hasMatchingCodexAPIKey(acctFilter, authPref),
		logAttempt:          true,
		handleResponse: func(resp *http.Response, cand CodexCandidate, candModel string, _ bool) codexResponseOutcome {
			respModel := responseModelFor(req.Model, decision, candModel)
			setQuotaswitchRouteHeaders(w, BackendCodex, cand.DisplayName, cand.Account.Name, authHeaderValueForAccount(cand.Account), decision.Tier, candModel)
			var onHeadroom func(int)
			if s.Pool != nil && cand.AuthMode != codex.AuthModeAPIKey {
				onHeadroom = func(rem int) {
					s.Pool.observeCodexStreamHeadroom(cand, rem, decision.Tier != TierBackground)
				}
			}
			if w.anthropic {
				out := messagesResponse{w: w, model: candModel, stream: req.Stream}
				return out.codex(resp.Body, onHeadroom)
			}
			var committed, sawOutput bool
			var outputBytes int
			var usage *ChatCompletionUsage
			var streamErr error
			if req.Stream {
				committed, sawOutput, outputBytes, usage, streamErr = streamCodexToChatCompletionsOutcome(w, resp.Body, respModel, onHeadroom)
				if streamErr != nil && committed && !requestCanceled(r.Context(), streamErr) && !errors.Is(streamErr, errDownstreamWrite) {
					writeChatStreamError(w, streamErr)
				}
			} else {
				committed, sawOutput, outputBytes, usage, streamErr = collectCodexToChatCompletionOutcome(w, resp.Body, respModel, onHeadroom)
			}
			return codexResponseOutcome{committed: committed, complete: streamErr == nil, sawOutput: sawOutput, outputBytes: outputBytes, usage: usage, err: streamErr}
		},
		relayChatRequest: func(incoming *http.Request, cand CodexCandidate, candModel string, sessionOv codexSessionOverrides) (*http.Response, int, error) {
			var body []byte
			if w.anthropic {
				relayReq := req
				relayReq.Model = candModel
				relayReq.ReasoningEffort = codex.GPTEffort
				var err error
				body, err = json.Marshal(relayReq)
				if err != nil {
					return nil, 0, err
				}
			} else {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(rawChatBody, &fields); err != nil {
					return nil, 0, err
				}
				fields["model"], _ = json.Marshal(candModel)
				fields["reasoning_effort"], _ = json.Marshal(codex.GPTEffort)
				delete(fields, "reasoning")
				var err error
				body, err = json.Marshal(fields)
				if err != nil {
					return nil, 0, err
				}
			}
			rotSID := ""
			rotPCK := ""
			if sessionOv.rotated {
				rotSID = sessionOv.sessionID
				rotPCK = sessionOv.promptCacheKey
			}
			if rotPCK != "" || rotSID != "" || sessionOv.installationID != "" {
				body, _ = rewriteCodexSessionBody(body, "", rotPCK, sessionOv.installationID, rotSID)
			}
			return s.doRelayChatCompletionsRequest(incoming, cand, body, sessionOv)
		},
		handleRelayChatResponse: func(resp *http.Response, cand CodexCandidate, candModel string) codexResponseOutcome {
			if w.anthropic {
				setQuotaswitchRouteHeaders(w, BackendCodex, cand.DisplayName, cand.Account.Name, "relay", decision.Tier, candModel)
				out := messagesResponse{w: w, model: candModel, stream: req.Stream}
				return out.relay(resp)
			}
			return forwardRelayChatCompletionsResponse(r.Context(), w, resp, cand, decision.Tier, candModel)
		},
	})
}

func (s *Server) doRelayChatCompletionsRequest(incoming *http.Request, cand CodexCandidate, rawBody []byte, sessionOv codexSessionOverrides) (*http.Response, int, error) {
	endpoint := cand.Account.RelayEndpoint("/chat/completions")
	req, err := http.NewRequestWithContext(incoming.Context(), http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, 0, err
	}
	applyRelayHeaders(req, incoming, cand, "application/json, text/event-stream")
	applyCodexSessionHeaderOverrides(req, sessionOv)
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, codex.RedactError(err, cand.APIKey)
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
		msg = codex.RedactSecret(msg, cand.APIKey)
		failure := &codexFailure{status: resp.StatusCode, message: fmt.Sprintf("Relay upstream HTTP %d: %s", resp.StatusCode, msg), retryAfter: resp.Header.Get("Retry-After")}
		s.Pool.alertCodex(cand, resp.StatusCode, failure)
		return nil, resp.StatusCode, failure
	}
	return resp, resp.StatusCode, nil
}

func forwardRelayChatCompletionsResponse(ctx context.Context, w http.ResponseWriter, resp *http.Response, cand CodexCandidate, tier, model string) codexResponseOutcome {
	writeCodexResponsesHeaders(w, resp, cand, tier, model)
	if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		reader := bufio.NewReader(resp.Body)
		var usage *ChatCompletionUsage
		for {
			line, readErr := reader.ReadBytes('\n')
			if requestCanceled(ctx, readErr) {
				return codexResponseOutcome{committed: true, usage: usage, err: context.Canceled}
			}
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				data := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
				if len(data) > 0 && !bytes.Equal(data, []byte("[DONE]")) {
					var chunk map[string]any
					if json.Unmarshal(data, &chunk) == nil && chunk["usage"] != nil {
						usage = parseResponsesUsage(chunk["usage"])
					}
				}
			}
			if len(line) > 0 {
				if _, err := w.Write(line); err != nil {
					return codexResponseOutcome{committed: true, usage: usage, err: errDownstreamWrite}
				}
				if err := flushResponse(w); err != nil {
					return codexResponseOutcome{committed: true, usage: usage, err: errDownstreamWrite}
				}
			}
			if readErr != nil {
				if readErr == io.EOF {
					return codexResponseOutcome{committed: true, complete: true, usage: usage}
				}
				return codexResponseOutcome{committed: true, usage: usage, err: readErr}
			}
		}
	}
	var buf bytes.Buffer
	_, copyErr := io.Copy(w, io.TeeReader(resp.Body, &buf))
	var doc map[string]any
	var usage *ChatCompletionUsage
	if json.Unmarshal(buf.Bytes(), &doc) == nil && doc["usage"] != nil {
		usage = parseResponsesUsage(doc["usage"])
	}
	if copyErr != nil {
		return codexResponseOutcome{committed: true, usage: usage, err: copyErr}
	}
	return codexResponseOutcome{committed: true, complete: true, usage: usage}
}
