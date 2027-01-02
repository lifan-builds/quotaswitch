// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

type codexFailure struct {
	benign             bool
	exhausted          bool
	transient          bool
	status             int
	retryable          bool
	message            string
	retryAfter         string
	resetsAt, resetsIn float64
	usage              *ChatCompletionUsage
}

func (e *codexFailure) Error() string { return e.message }

func incompleteReason(ev map[string]any) string {
	details := ev
	if response, ok := ev["response"].(map[string]any); ok {
		details = response
	}
	if incomplete, ok := details["incomplete_details"].(map[string]any); ok {
		if reason, ok := incomplete["reason"].(string); ok {
			return strings.TrimSpace(reason)
		}
	}
	return ""
}

// nextCodexEvent requires an explicit response.completed or max_output_tokens
// response.incomplete terminal event. A [DONE] marker or EOF by itself must
// never turn a failed or truncated response into success.
func nextCodexEvent(scanner *bufio.Scanner) (map[string]any, error) {
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			return nil, fmt.Errorf("invalid Codex stream event JSON: %w", err)
		}
		evType, _ := ev["type"].(string)
		if codexFailureEvent(ev, evType) && (evType != "response.incomplete" || incompleteReason(ev) != "max_output_tokens") {
			return nil, codexEventFailure(ev, evType)
		}
		if evType == "" {
			return nil, errors.New("invalid Codex stream event: missing type")
		}
		return ev, nil
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading Codex stream: %w", err)
	}
	return nil, errors.New("Codex stream ended before response.completed")
}

func codexFailureEvent(event map[string]any, kind string) bool {
	switch kind {
	case "error", "response.failed", "response.incomplete":
		return true
	case "":
		response, _ := event["response"].(map[string]any)
		return event["error"] != nil || response["error"] != nil
	}
	return false
}

func isBenignCodexWSLimitError(code, msg string) bool {
	for _, s := range []string{code, msg} {
		lower := strings.ToLower(strings.TrimSpace(s))
		if lower == "" {
			continue
		}
		if strings.Contains(lower, "websocket_connection_limit_reached") ||
			strings.Contains(lower, "websocket connection limit") {
			return true
		}
	}
	return false
}

func codexStreamQuotaCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "usage_limit_exceeded", "usage_limit_reached", "usagelimitexceeded", "quota_exceeded", "quota_exhausted":
		return true
	}
	return isQuotaHardExhausted(code)
}

func isCodexExplicitTransientCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "rate_limit_exceeded", "too_many_requests", "overloaded", "server_overloaded",
		"capacity_exceeded", "insufficient_capacity", "tokens_per_minute", "requests_per_minute":
		return true
	}
	return false
}

func codexEventFailure(ev map[string]any, evType string) *codexFailure {
	details := ev
	var rawUsage any
	if response, ok := ev["response"].(map[string]any); ok {
		details = response
		rawUsage = response["usage"]
	} else {
		rawUsage = ev["usage"]
	}
	// Follow only error envelopes. Output items, deltas and tool arguments
	// can contain arbitrary copies of upstream errors.
	for {
		nested, ok := details["error"].(map[string]any)
		if !ok {
			break
		}
		details = nested
	}
	if incomplete, ok := details["incomplete_details"].(map[string]any); ok {
		details = incomplete
	}
	code, _ := details["code"].(string)
	message, _ := details["message"].(string)
	if code == "" {
		code, _ = details["reason"].(string)
	}
	if kind, _ := details["type"].(string); codexStreamQuotaCode(kind) || isBenignCodexWSLimitError(kind, "") || (code == "" && isCodexQuotaLimitError(0, kind)) {
		code = kind
	}
	if message == "" {
		message = "Codex upstream " + evType
	}
	if code != "" {
		message = code + ": " + message
	}
	if isBenignCodexWSLimitError(code, message) {
		return &codexFailure{
			benign:  true,
			status:  0,
			message: message,
			usage:   parseResponsesUsage(rawUsage),
		}
	}
	explicitTransient := isCodexExplicitTransientCode(code) && !codexStreamQuotaCode(code)
	exhausted := codexStreamQuotaCode(code) || (!explicitTransient && (codexStreamQuotaCode(message) ||
		strings.HasPrefix(strings.ToLower(message), "quota exceeded") ||
		strings.HasPrefix(strings.ToLower(message), "usage limit reached")))
	status := http.StatusBadGateway
	lower := strings.ToLower(code)
	lowerMessage := strings.ToLower(message)
	historyError := strings.HasPrefix(lowerMessage, "no tool output found for function call") ||
		strings.HasPrefix(lowerMessage, "no tool call found for function call output")
	switch {
	case historyError:
		status = http.StatusBadRequest
	case exhausted, strings.Contains(lowerMessage, "rate_limit"), strings.Contains(lower, "quota"), strings.Contains(lower, "usage_limit"), strings.Contains(lower, "usage_unavailable"), strings.Contains(lower, "too_many_requests"):
		status = http.StatusTooManyRequests
	case strings.Contains(lower, "overloaded"), strings.Contains(lower, "capacity"), strings.Contains(lowerMessage, "overloaded"), strings.Contains(lowerMessage, "at capacity"):
		status = http.StatusServiceUnavailable
	case strings.Contains(lower, "unauthorized"), strings.Contains(lower, "authentication"), strings.Contains(lower, "invalid_api_key"):
		status = http.StatusUnauthorized
	case strings.Contains(lower, "forbidden"), strings.Contains(lower, "permission"):
		status = http.StatusForbidden
	case strings.Contains(lower, "invalid_request"), strings.Contains(lower, "model_not_found"), strings.Contains(lower, "unsupported"):
		status = http.StatusBadRequest
	}
	resetsAt, _ := floatFromAny(details["resets_at"])
	resetsIn, _ := floatFromAny(details["resets_in_seconds"])
	var retryAfter string
	if ra, ok := details["retry_after"].(string); ok {
		retryAfter = strings.TrimSpace(ra)
	} else if raNum, ok := floatFromAny(details["retry_after"]); ok && raNum > 0 && resetsIn == 0 {
		resetsIn = raNum
	} else if raNum, ok := floatFromAny(details["retry_after_seconds"]); ok && raNum > 0 && resetsIn == 0 {
		resetsIn = raNum
	}
	return &codexFailure{
		exhausted:  exhausted,
		transient:  explicitTransient,
		retryAfter: retryAfter,
		resetsAt:   resetsAt,
		resetsIn:   resetsIn,
		status:     status,
		retryable:  !historyError && evType != "response.incomplete" && (shouldFailoverStatus(status, message) || isUnsupportedModelError(status, message)),
		message:    message,
		usage:      parseResponsesUsage(rawUsage),
	}
}

func parseCodexHTTPFailure(status int, retryAfter string, bodyBytes []byte, prefix, apiKey string) *codexFailure {
	msg := strings.TrimSpace(string(bodyBytes))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", status)
	}
	msg = codex.RedactSecret(msg, apiKey)
	failure := &codexFailure{
		status:     status,
		message:    fmt.Sprintf("%s %d: %s", prefix, status, msg),
		retryAfter: retryAfter,
	}
	dec := json.NewDecoder(bytes.NewReader(bodyBytes))
	dec.UseNumber()
	var payload map[string]any
	if dec.Decode(&payload) == nil && payload != nil {
		if errObj, ok := payload["error"].(map[string]any); ok && errObj != nil {
			code, _ := errObj["code"].(string)
			errType, _ := errObj["type"].(string)
			errMsg, _ := errObj["message"].(string)
			failure.resetsAt, _ = floatFromAny(errObj["resets_at"])
			failure.resetsIn, _ = floatFromAny(errObj["resets_in_seconds"])
			if failure.resetsIn == 0 {
				if raNum, ok := floatFromAny(errObj["retry_after_seconds"]); ok && raNum > 0 {
					failure.resetsIn = raNum
				} else if raNum, ok := floatFromAny(errObj["retry_after"]); ok && raNum > 0 {
					failure.resetsIn = raNum
				}
			}
			if failure.retryAfter == "" {
				if raStr, ok := errObj["retry_after"].(string); ok {
					failure.retryAfter = strings.TrimSpace(raStr)
				}
			}
			if isBenignCodexWSLimitError(code, errMsg) || isBenignCodexWSLimitError(errType, "") {
				failure.benign = true
			} else if isCodexExplicitTransientCode(code) && !codexStreamQuotaCode(code) && !codexStreamQuotaCode(errType) {
				failure.transient = true
			} else if codexStreamQuotaCode(code) || codexStreamQuotaCode(errType) || codexStreamQuotaCode(errMsg) {
				failure.exhausted = true
			}
		}
	}
	if !failure.benign && isBenignCodexWSLimitError("", msg) {
		failure.benign = true
	}
	if !failure.benign && !failure.transient && !failure.exhausted && isQuotaHardExhausted(msg) {
		failure.exhausted = true
	}
	return failure
}

func writeChatStreamError(w http.ResponseWriter, err error) {
	raw, _ := json.Marshal(map[string]any{"error": map[string]string{
		"type": "upstream_error", "code": "upstream_error", "message": err.Error(),
	}})
	_ = writeSSEData(w, raw)
}

type codexSSECallbacks struct {
	onReasoning func(respID, delta string) error
	onText      func(respID, delta string) error
	onToolAdd   func(respID string, idx int, callID, name string) error
	onToolArgs  func(respID string, idx int, delta string) error
	onHeadroom  func(remainingPct int)
}

func consumeCodexSSE(body io.Reader, initialID string, cb codexSSECallbacks) (respID, finishReason string, usage *ChatCompletionUsage, err error) {
	respID = initialID
	sawAnyTextDelta := false
	sawAnonymousTextDelta := false
	sawAnonymousDoneMessage := false
	textEmittedByItemID := make(map[string]bool)
	nextToolIdx := 0
	toolIdxByItemID := make(map[string]int)
	toolIdxByCallID := make(map[string]int)
	argsEmittedByIdx := make(map[int]bool)

	emitMessageContent := func(item map[string]any) (bool, error) {
		emitted := false
		contentArr, ok := item["content"].([]any)
		if !ok {
			return false, nil
		}
		for _, rawPart := range contentArr {
			if pMap, ok := rawPart.(map[string]any); ok {
				if txt, ok := pMap["text"].(string); ok && txt != "" {
					emitted = true
					if err := cb.onText(respID, txt); err != nil {
						return emitted, err
					}
				}
			}
		}
		return emitted, nil
	}

	lookupToolIdx := func(itemID, callID string) (int, bool) {
		if itemID != "" {
			if idx, ok := toolIdxByItemID[itemID]; ok {
				return idx, true
			}
		}
		if callID != "" {
			if idx, ok := toolIdxByCallID[callID]; ok {
				return idx, true
			}
		}
		return 0, false
	}

	recordToolIdx := func(itemID, callID string, idx int) {
		if itemID != "" {
			toolIdxByItemID[itemID] = idx
		}
		if callID != "" {
			toolIdxByCallID[callID] = idx
		}
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for {
		ev, err := nextCodexEvent(scanner)
		if err != nil {
			var failure *codexFailure
			if errors.As(err, &failure) {
				return respID, "", failure.usage, err
			}
			return respID, "", nil, err
		}
		evType, _ := ev["type"].(string)
		switch evType {
		case "response.created":
			if respObj, ok := ev["response"].(map[string]any); ok {
				if id, ok := respObj["id"].(string); ok && id != "" {
					respID = id
				}
			}
		case "codex.rate_limits":
			if cb.onHeadroom != nil {
				if rem, ok := extractCodexStreamHeadroom(ev); ok {
					cb.onHeadroom(rem)
				}
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if d, ok := ev["delta"].(string); ok && d != "" {
				if err := cb.onReasoning(respID, d); err != nil {
					return respID, "", nil, err
				}
			}
		case "response.output_text.delta":
			if d, ok := ev["delta"].(string); ok && d != "" {
				sawAnyTextDelta = true
				if itemID, _ := ev["item_id"].(string); itemID != "" {
					textEmittedByItemID[itemID] = true
				} else {
					sawAnonymousTextDelta = true
				}
				if err := cb.onText(respID, d); err != nil {
					return respID, "", nil, err
				}
			}
		case "response.output_item.added":
			item, ok := ev["item"].(map[string]any)
			if !ok {
				continue
			}
			if itemType, _ := item["type"].(string); itemType == "function_call" {
				itemID, _ := item["id"].(string)
				callID, _ := item["call_id"].(string)
				if callID == "" {
					callID = itemID
				}
				name, _ := item["name"].(string)
				idx := nextToolIdx
				nextToolIdx++
				recordToolIdx(itemID, callID, idx)
				if err := cb.onToolAdd(respID, idx, normalizeCallID(callID), name); err != nil {
					return respID, "", nil, err
				}
			}
		case "response.function_call_arguments.delta":
			d, _ := ev["delta"].(string)
			if d == "" {
				continue
			}
			itemID, _ := ev["item_id"].(string)
			idx, ok := toolIdxByItemID[itemID]
			if !ok {
				continue
			}
			argsEmittedByIdx[idx] = true
			if err := cb.onToolArgs(respID, idx, d); err != nil {
				return respID, "", nil, err
			}
		case "response.output_item.done":
			item, ok := ev["item"].(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := item["type"].(string)
			if itemType == "function_call" {
				itemID, _ := item["id"].(string)
				callID, _ := item["call_id"].(string)
				if callID == "" {
					callID = itemID
				}
				args, _ := item["arguments"].(string)
				if idx, ok := lookupToolIdx(itemID, callID); ok {
					if args != "" && !argsEmittedByIdx[idx] {
						argsEmittedByIdx[idx] = true
						if err := cb.onToolArgs(respID, idx, args); err != nil {
							return respID, "", nil, err
						}
					}
				} else {
					name, _ := item["name"].(string)
					idx := nextToolIdx
					nextToolIdx++
					recordToolIdx(itemID, callID, idx)
					if err := cb.onToolAdd(respID, idx, normalizeCallID(callID), name); err != nil {
						return respID, "", nil, err
					}
					if args != "" {
						argsEmittedByIdx[idx] = true
						if err := cb.onToolArgs(respID, idx, args); err != nil {
							return respID, "", nil, err
						}
					}
				}
			} else if itemType == "message" {
				itemID, _ := item["id"].(string)
				if itemID != "" {
					if !textEmittedByItemID[itemID] && !sawAnonymousTextDelta {
						emitted, err := emitMessageContent(item)
						if err != nil {
							return respID, "", nil, err
						}
						if emitted {
							textEmittedByItemID[itemID] = true
						}
					}
				} else if !sawAnyTextDelta {
					emitted, err := emitMessageContent(item)
					if err != nil {
						return respID, "", nil, err
					}
					if emitted {
						sawAnonymousDoneMessage = true
					}
				}
			}
		case "response.completed", "response.incomplete":
			finish := "stop"
			if evType == "response.incomplete" {
				finish = "length"
			} else if nextToolIdx > 0 {
				finish = "tool_calls"
			}
			hadPreTerminalAnonymousText := sawAnyTextDelta || sawAnonymousDoneMessage
			hadPreTerminalTools := nextToolIdx > 0
			var u *ChatCompletionUsage
			if respObj, ok := ev["response"].(map[string]any); ok {
				if outputArr, ok := respObj["output"].([]any); ok {
					for _, rawItem := range outputArr {
						item, ok := rawItem.(map[string]any)
						if !ok {
							continue
						}
						itemType, _ := item["type"].(string)
						switch itemType {
						case "message":
							itemID, _ := item["id"].(string)
							if itemID != "" {
								if textEmittedByItemID[itemID] || sawAnonymousTextDelta {
									continue
								}
								emitted, err := emitMessageContent(item)
								if err != nil {
									return respID, "", nil, err
								}
								if emitted {
									textEmittedByItemID[itemID] = true
								}
							} else if !hadPreTerminalAnonymousText {
								if _, err := emitMessageContent(item); err != nil {
									return respID, "", nil, err
								}
							}
						case "function_call":
							itemID, _ := item["id"].(string)
							callID, _ := item["call_id"].(string)
							effectiveCallID := callID
							if effectiveCallID == "" {
								effectiveCallID = itemID
							}
							args, _ := item["arguments"].(string)
							if idx, ok := lookupToolIdx(itemID, effectiveCallID); ok {
								if args != "" && !argsEmittedByIdx[idx] {
									argsEmittedByIdx[idx] = true
									if err := cb.onToolArgs(respID, idx, args); err != nil {
										return respID, "", nil, err
									}
								}
								continue
							}
							if itemID == "" && callID == "" && hadPreTerminalTools {
								continue
							}
							name, _ := item["name"].(string)
							idx := nextToolIdx
							nextToolIdx++
							recordToolIdx(itemID, effectiveCallID, idx)
							if err := cb.onToolAdd(respID, idx, normalizeCallID(effectiveCallID), name); err != nil {
								return respID, "", nil, err
							}
							if args != "" {
								argsEmittedByIdx[idx] = true
								if err := cb.onToolArgs(respID, idx, args); err != nil {
									return respID, "", nil, err
								}
							}
							if evType == "response.completed" {
								finish = "tool_calls"
							}
						}
					}
				}
				u = parseResponsesUsage(respObj["usage"])
			}
			return respID, finish, u, nil
		}
	}
}

func streamCodexToChatCompletions(w http.ResponseWriter, body io.Reader, model string, onHeadroom func(int)) (bool, *ChatCompletionUsage, error) {
	committed, _, _, usage, err := streamCodexToChatCompletionsOutcome(w, body, model, onHeadroom)
	return committed, usage, err
}

func streamCodexToChatCompletionsOutcome(w http.ResponseWriter, body io.Reader, model string, onHeadroom func(int)) (bool, bool, int, *ChatCompletionUsage, error) {
	created := time.Now().Unix()
	initialID := fmt.Sprintf("chatcmpl-qs-%d", time.Now().UnixNano())
	sentRole := false
	committed := false
	sawOutput := false
	outputBytes := 0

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

	finalID, finish, usage, err := consumeCodexSSE(body, initialID, codexSSECallbacks{
		onHeadroom: onHeadroom,
		onReasoning: func(id, d string) error {
			if len(d) > 0 {
				sawOutput = true
				outputBytes += len(d)
			}
			return emitDelta(id, ChatChunkDelta{ReasoningContent: d}, nil, nil)
		},
		onText: func(id, d string) error {
			if len(d) > 0 {
				sawOutput = true
				outputBytes += len(d)
			}
			return emitDelta(id, ChatChunkDelta{Content: d}, nil, nil)
		},
		onToolAdd: func(id string, idx int, callID, name string) error {
			sawOutput = true
			outputBytes += max(1, len(name))
			return emitDelta(id, ChatChunkDelta{
				ToolCalls: []ChatToolCall{{
					Index:    &idx,
					ID:       callID,
					Type:     "function",
					Function: ChatFunctionCall{Name: name},
				}},
			}, nil, nil)
		},
		onToolArgs: func(id string, idx int, d string) error {
			if len(d) > 0 {
				sawOutput = true
				outputBytes += len(d)
			}
			return emitDelta(id, ChatChunkDelta{
				ToolCalls: []ChatToolCall{{
					Index:    &idx,
					Function: ChatFunctionCall{Arguments: d},
				}},
			}, nil, nil)
		},
	})
	if err != nil {
		return committed, sawOutput, outputBytes, usage, err
	}
	if err := emitDelta(finalID, ChatChunkDelta{}, &finish, usage); err != nil {
		return committed, sawOutput, outputBytes, usage, err
	}
	return true, sawOutput, outputBytes, usage, writeSSEData(w, []byte("[DONE]"))
}

func collectCodexToChatCompletion(w http.ResponseWriter, body io.Reader, model string, onHeadroom func(int)) (bool, *ChatCompletionUsage, error) {
	committed, _, _, usage, err := collectCodexToChatCompletionOutcome(w, body, model, onHeadroom)
	return committed, usage, err
}

func collectCodexToChatCompletionOutcome(w http.ResponseWriter, body io.Reader, model string, onHeadroom func(int)) (bool, bool, int, *ChatCompletionUsage, error) {
	created := time.Now().Unix()
	initialID := fmt.Sprintf("chatcmpl-qs-%d", time.Now().UnixNano())
	var contentBuf strings.Builder
	var reasoningBuf strings.Builder
	var toolCalls []ChatToolCall
	sawOutput := false
	outputBytes := 0

	respID, finishReason, usage, err := consumeCodexSSE(body, initialID, codexSSECallbacks{
		onHeadroom: onHeadroom,
		onReasoning: func(_, d string) error {
			if len(d) > 0 {
				sawOutput = true
				outputBytes += len(d)
			}
			reasoningBuf.WriteString(d)
			return nil
		},
		onText: func(_, d string) error {
			if len(d) > 0 {
				sawOutput = true
				outputBytes += len(d)
			}
			contentBuf.WriteString(d)
			return nil
		},
		onToolAdd: func(_ string, _ int, callID, name string) error {
			sawOutput = true
			outputBytes += max(1, len(name))
			toolCalls = append(toolCalls, ChatToolCall{
				ID:       callID,
				Type:     "function",
				Function: ChatFunctionCall{Name: name},
			})
			return nil
		},
		onToolArgs: func(_ string, idx int, d string) error {
			if len(d) > 0 {
				sawOutput = true
				outputBytes += len(d)
			}
			if idx >= 0 && idx < len(toolCalls) {
				toolCalls[idx].Function.Arguments += d
			}
			return nil
		},
	})
	if err != nil {
		return false, sawOutput, outputBytes, usage, err
	}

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
		Usage: usage,
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		return true, sawOutput, outputBytes, usage, fmt.Errorf("%w: %w", errDownstreamWrite, err)
	}
	return true, sawOutput, outputBytes, usage, nil
}

func parseResponsesUsage(raw any) *ChatCompletionUsage {
	uMap, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	inTok, hasIn := parseNonNegativeIntField(uMap, "input_tokens", "prompt_tokens")
	outTok, hasOut := parseNonNegativeIntField(uMap, "output_tokens", "completion_tokens")
	totTok, hasTot := parseNonNegativeIntField(uMap, "total_tokens")
	if !hasTot {
		totTok = inTok + outTok
	}
	var cachedTok int
	if details, ok := uMap["input_tokens_details"].(map[string]any); ok {
		cachedTok, _ = parseNonNegativeIntField(details, "cached_tokens")
	} else if details, ok := uMap["prompt_tokens_details"].(map[string]any); ok {
		cachedTok, _ = parseNonNegativeIntField(details, "cached_tokens")
	}
	return &ChatCompletionUsage{
		PromptTokens:        inTok,
		CompletionTokens:    outTok,
		TotalTokens:         totTok,
		CachedTokens:        cachedTok,
		HasPromptTokens:     hasIn,
		HasCompletionTokens: hasOut,
		HasTotalTokens:      hasTot,
	}
}

func parseNonNegativeIntField(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		raw, exists := m[k]
		if !exists || raw == nil {
			continue
		}
		if v, ok := intFromAnyOK(raw); ok && v >= 0 {
			return v, true
		}
	}
	return 0, false
}

func intFromAnyOK(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i), true
		}
		if f, err := n.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) {
			return int(f), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func floatFromAny(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return int(i)
		}
		if f, err := n.Float64(); err == nil {
			return int(f)
		}
		return 0
	default:
		return 0
	}
}
