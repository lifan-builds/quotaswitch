// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const (
	DefaultCodexResponsesURL  = "https://chatgpt.com/backend-api/codex/responses"
	DefaultOpenAIResponsesURL = "https://api.openai.com/v1/responses"
	codexCLIUserAgent         = "codex_cli_rs/0.167.0-alpha.3.2 (Mac OS 26.0; arm64)"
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

	effort := strings.TrimSpace(req.ReasoningEffort)
	if effort == "" {
		effort = defaultEffort
	}
	if effort == "xhigh" {
		effort = "high"
	}
	var reasoning *codexReasoning
	if effort != "" && effort != "none" {
		reasoning = &codexReasoning{
			Effort:  effort,
			Summary: "auto",
		}
	}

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
		Model:           upstreamModel,
		Instructions:    instStr,
		Input:           completeInterruptedToolCalls(input),
		Tools:           tools,
		ToolChoice:      toolChoice,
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
	w http.ResponseWriter,
	r *http.Request,
	req ChatCompletionRequest,
	decision RouteDecision,
	upstreamModel, defaultEffort, acctFilter, authPref string,
	promoFallback bool,
) (bool, int, error) {
	if s.Pool == nil {
		return false, 0, errors.New("Codex account store is not configured")
	}
	candidates, err := s.Pool.CodexCandidatesForTier(acctFilter, authPref, decision.Tier)
	if err != nil || len(candidates) == 0 {
		return false, 0, err
	}

	oauthPayload := buildCodexResponsesPayload(req, upstreamModel, defaultEffort)
	if decision.Tier == TierPrimary {
		oauthPayload.ServiceTier = "priority"
	}
	rawOAuthBody, err := json.Marshal(oauthPayload)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return true, http.StatusBadRequest, err
	}
	apiModel := openAIAPIKeyModelFor(decision)
	apiPayload := buildCodexResponsesPayload(req, apiModel, defaultEffort)
	apiPayload.ServiceTier = ""
	rawAPIBody, err := json.Marshal(apiPayload)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return true, http.StatusBadRequest, err
	}

	return s.runCodexCandidateLoop(w, r, codexCandidateLoopConfig{
		candidates:          candidates,
		decision:            decision,
		oauthBody:           rawOAuthBody,
		apiBody:             rawAPIBody,
		oauthModel:          upstreamModel,
		apiModel:            apiModel,
		meterAPIModel:       true,
		promoFallback:       promoFallback,
		hadAPIKeyConfigured: s.Pool.hasMatchingCodexAPIKey(acctFilter, authPref),
		logAttempt:          true,
		handleResponse: func(resp *http.Response, cand CodexCandidate, candModel string, _ bool) codexResponseOutcome {
			respModel := responseModelFor(req.Model, decision, candModel)
			setQuotaswitchRouteHeaders(w, BackendCodex, cand.DisplayName, cand.Account.Name, authHeaderValue(cand.AuthMode), decision.Tier, candModel)
			var onHeadroom func(int)
			if s.Pool != nil && cand.AuthMode != codex.AuthModeAPIKey {
				onHeadroom = func(rem int) { s.Pool.UpdateSeatHeadroom(BackendCodex, cand.ID, rem) }
			}
			var committed bool
			var usage *ChatCompletionUsage
			var streamErr error
			if req.Stream {
				committed, usage, streamErr = streamCodexToChatCompletions(w, resp.Body, respModel, onHeadroom)
				if streamErr != nil && committed && !requestCanceled(r.Context(), streamErr) && !errors.Is(streamErr, errDownstreamWrite) {
					writeChatStreamError(w, streamErr)
				}
			} else {
				committed, usage, streamErr = collectCodexToChatCompletion(w, resp.Body, respModel, onHeadroom)
			}
			return codexResponseOutcome{committed: committed, complete: streamErr == nil, usage: usage, err: streamErr}
		},
	})
}
