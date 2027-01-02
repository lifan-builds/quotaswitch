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
	deactivated        bool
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

type sseMessageState struct {
	id          string
	outputIndex int
	parts       map[int]string
}

type sseToolState struct {
	idx         int
	itemID      string
	callID      string
	outputIndex int
	argsEmitted string
}

func optionalNonNegativeInt(m map[string]any, key string) int {
	if v, ok := parseNonNegativeIntField(m, key); ok {
		return v
	}
	return -1
}

// verifiedMissingSuffix returns the missing suffix of snapshot that strictly
// extends emitted. If snapshot does not extend emitted, it returns ("", false)
// so done/terminal reconciliation never replays or produces malformed output.
func verifiedMissingSuffix(emitted, snapshot string) (string, bool) {
	if snapshot == "" {
		return "", false
	}
	if emitted == "" {
		return snapshot, true
	}
	if strings.HasPrefix(snapshot, emitted) {
		suffix := snapshot[len(emitted):]
		return suffix, suffix != ""
	}
	return "", false
}

func canAdoptUnkeyedMessage(u *sseMessageState, item map[string]any) bool {
	if u == nil {
		return false
	}
	contentArr, ok := item["content"].([]any)
	if !ok {
		return len(u.parts) == 0
	}
	for ci, emitted := range u.parts {
		if emitted == "" {
			continue
		}
		if ci < 0 || ci >= len(contentArr) {
			return false
		}
		pMap, ok := contentArr[ci].(map[string]any)
		if !ok {
			return false
		}
		txt, _ := pMap["text"].(string)
		if !strings.HasPrefix(txt, emitted) {
			return false
		}
	}
	return true
}

func canAdoptUnkeyedTool(u *sseToolState, args string) bool {
	if u == nil {
		return false
	}
	if u.argsEmitted == "" {
		return true
	}
	return strings.HasPrefix(args, u.argsEmitted)
}

func consumeCodexSSE(body io.Reader, initialID string, cb codexSSECallbacks) (respID, finishReason string, usage *ChatCompletionUsage, err error) {
	respID = initialID

	msgByID := make(map[string]*sseMessageState)
	msgByOutputIdx := make(map[int]*sseMessageState)
	var currentUnkeyedMsg *sseMessageState
	var unkeyedMsgs []*sseMessageState

	nextToolIdx := 0
	toolByItemID := make(map[string]*sseToolState)
	toolByCallID := make(map[string]*sseToolState)
	toolByOutputIdx := make(map[int]*sseToolState)
	var unkeyedTools []*sseToolState

	bindMessage := func(m *sseMessageState, itemID string, outputIdx int) {
		if itemID != "" {
			if m.id == "" {
				m.id = itemID
			}
			msgByID[itemID] = m
		}
		if outputIdx >= 0 {
			if m.outputIndex < 0 {
				m.outputIndex = outputIdx
			}
			msgByOutputIdx[outputIdx] = m
		}
	}

	findOrCreateMessage := func(itemID string, outputIdx int, adoptItem map[string]any, finalizeUnkeyed bool) *sseMessageState {
		var byID, byOut *sseMessageState
		if itemID != "" {
			byID = msgByID[itemID]
		}
		if outputIdx >= 0 {
			byOut = msgByOutputIdx[outputIdx]
		}
		if byID != nil && byOut != nil && byID != byOut {
			// Merge late-correlated anonymous output_index state into the ID state.
			for ci, txt := range byOut.parts {
				if txt != "" && byID.parts[ci] == "" {
					byID.parts[ci] = txt
				}
			}
			bindMessage(byID, itemID, outputIdx)
			return byID
		}
		if byID != nil {
			bindMessage(byID, itemID, outputIdx)
			return byID
		}
		if byOut != nil {
			bindMessage(byOut, itemID, outputIdx)
			return byOut
		}
		if itemID == "" && outputIdx < 0 {
			if currentUnkeyedMsg == nil {
				currentUnkeyedMsg = &sseMessageState{outputIndex: -1, parts: make(map[int]string)}
			}
			m := currentUnkeyedMsg
			if finalizeUnkeyed {
				unkeyedMsgs = append(unkeyedMsgs, m)
				currentUnkeyedMsg = nil
			}
			return m
		}
		if adoptItem != nil {
			if currentUnkeyedMsg != nil && canAdoptUnkeyedMessage(currentUnkeyedMsg, adoptItem) {
				u := currentUnkeyedMsg
				currentUnkeyedMsg = nil
				bindMessage(u, itemID, outputIdx)
				return u
			}
			for i, u := range unkeyedMsgs {
				if canAdoptUnkeyedMessage(u, adoptItem) {
					unkeyedMsgs = append(unkeyedMsgs[:i], unkeyedMsgs[i+1:]...)
					bindMessage(u, itemID, outputIdx)
					return u
				}
			}
		}
		m := &sseMessageState{id: itemID, outputIndex: outputIdx, parts: make(map[int]string)}
		bindMessage(m, itemID, outputIdx)
		return m
	}

	reconcileMessagePart := func(m *sseMessageState, contentIdx int, snapshot string) error {
		if contentIdx < 0 {
			contentIdx = 0
		}
		if suffix, ok := verifiedMissingSuffix(m.parts[contentIdx], snapshot); ok {
			m.parts[contentIdx] += suffix
			return cb.onText(respID, suffix)
		}
		return nil
	}

	reconcileMessageItem := func(m *sseMessageState, item map[string]any) error {
		contentArr, ok := item["content"].([]any)
		if !ok {
			return nil
		}
		for ci, rawPart := range contentArr {
			pMap, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			txt, _ := pMap["text"].(string)
			if txt == "" {
				continue
			}
			if err := reconcileMessagePart(m, ci, txt); err != nil {
				return err
			}
		}
		return nil
	}

	bindTool := func(t *sseToolState, itemID, callID string, outputIdx int) {
		if itemID != "" {
			if t.itemID == "" {
				t.itemID = itemID
			}
			toolByItemID[itemID] = t
		}
		if callID != "" {
			if t.callID == "" {
				t.callID = callID
			}
			toolByCallID[callID] = t
		}
		if outputIdx >= 0 {
			if t.outputIndex < 0 {
				t.outputIndex = outputIdx
			}
			toolByOutputIdx[outputIdx] = t
		}
	}

	lookupTool := func(itemID, callID string, outputIdx int) *sseToolState {
		if itemID != "" {
			if t := toolByItemID[itemID]; t != nil {
				bindTool(t, itemID, callID, outputIdx)
				return t
			}
		}
		if callID != "" {
			if t := toolByCallID[callID]; t != nil {
				bindTool(t, itemID, callID, outputIdx)
				return t
			}
		}
		if outputIdx >= 0 {
			if t := toolByOutputIdx[outputIdx]; t != nil {
				bindTool(t, itemID, callID, outputIdx)
				return t
			}
		}
		return nil
	}

	reconcileToolArgs := func(t *sseToolState, snapshot string) error {
		if suffix, ok := verifiedMissingSuffix(t.argsEmitted, snapshot); ok {
			t.argsEmitted += suffix
			return cb.onToolArgs(respID, t.idx, suffix)
		}
		return nil
	}

	ensureTool := func(itemID, callID, name string, outputIdx int, argsSnapshot string, allowAdopt bool) (*sseToolState, bool, error) {
		effectiveCallID := callID
		if effectiveCallID == "" {
			effectiveCallID = itemID
		}
		if t := lookupTool(itemID, effectiveCallID, outputIdx); t != nil {
			return t, false, nil
		}
		if allowAdopt {
			for i, u := range unkeyedTools {
				if canAdoptUnkeyedTool(u, argsSnapshot) {
					unkeyedTools = append(unkeyedTools[:i], unkeyedTools[i+1:]...)
					bindTool(u, itemID, effectiveCallID, outputIdx)
					return u, false, nil
				}
			}
		}
		idx := nextToolIdx
		nextToolIdx++
		t := &sseToolState{
			idx:         idx,
			itemID:      itemID,
			callID:      effectiveCallID,
			outputIndex: outputIdx,
		}
		bindTool(t, itemID, effectiveCallID, outputIdx)
		if itemID == "" && effectiveCallID == "" && outputIdx < 0 {
			unkeyedTools = append(unkeyedTools, t)
		}
		if err := cb.onToolAdd(respID, idx, normalizeCallID(effectiveCallID), name); err != nil {
			return nil, false, err
		}
		return t, true, nil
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
				itemID, _ := ev["item_id"].(string)
				outputIdx := optionalNonNegativeInt(ev, "output_index")
				contentIdx := optionalNonNegativeInt(ev, "content_index")
				if contentIdx < 0 {
					contentIdx = 0
				}
				m := findOrCreateMessage(itemID, outputIdx, nil, false)
				m.parts[contentIdx] += d
				if err := cb.onText(respID, d); err != nil {
					return respID, "", nil, err
				}
			}
		case "response.output_text.done":
			if txt, ok := ev["text"].(string); ok && txt != "" {
				itemID, _ := ev["item_id"].(string)
				outputIdx := optionalNonNegativeInt(ev, "output_index")
				contentIdx := optionalNonNegativeInt(ev, "content_index")
				if contentIdx < 0 {
					contentIdx = 0
				}
				if (itemID != "" || outputIdx >= 0) && msgByID[itemID] == nil && msgByOutputIdx[outputIdx] == nil && currentUnkeyedMsg != nil {
					if em := currentUnkeyedMsg.parts[contentIdx]; em != "" && strings.HasPrefix(txt, em) {
						u := currentUnkeyedMsg
						currentUnkeyedMsg = nil
						bindMessage(u, itemID, outputIdx)
					}
				}
				m := findOrCreateMessage(itemID, outputIdx, nil, false)
				if err := reconcileMessagePart(m, contentIdx, txt); err != nil {
					return respID, "", nil, err
				}
			}
		case "response.content_part.done":
			if part, ok := ev["part"].(map[string]any); ok {
				if txt, ok := part["text"].(string); ok && txt != "" {
					itemID, _ := ev["item_id"].(string)
					outputIdx := optionalNonNegativeInt(ev, "output_index")
					contentIdx := optionalNonNegativeInt(ev, "content_index")
					if contentIdx < 0 {
						contentIdx = 0
					}
					if (itemID != "" || outputIdx >= 0) && msgByID[itemID] == nil && msgByOutputIdx[outputIdx] == nil && currentUnkeyedMsg != nil {
						if em := currentUnkeyedMsg.parts[contentIdx]; em != "" && strings.HasPrefix(txt, em) {
							u := currentUnkeyedMsg
							currentUnkeyedMsg = nil
							bindMessage(u, itemID, outputIdx)
						}
					}
					m := findOrCreateMessage(itemID, outputIdx, nil, false)
					if err := reconcileMessagePart(m, contentIdx, txt); err != nil {
						return respID, "", nil, err
					}
				}
			}
		case "response.output_item.added":
			item, ok := ev["item"].(map[string]any)
			if !ok {
				continue
			}
			outputIdx := optionalNonNegativeInt(ev, "output_index")
			switch itemType, _ := item["type"].(string); itemType {
			case "function_call":
				itemID, _ := item["id"].(string)
				callID, _ := item["call_id"].(string)
				name, _ := item["name"].(string)
				if _, _, err := ensureTool(itemID, callID, name, outputIdx, "", false); err != nil {
					return respID, "", nil, err
				}
			case "message":
				itemID, _ := item["id"].(string)
				if itemID != "" || outputIdx >= 0 {
					_ = findOrCreateMessage(itemID, outputIdx, nil, false)
				}
			}
		case "response.function_call_arguments.delta":
			d, _ := ev["delta"].(string)
			if d == "" {
				continue
			}
			itemID, _ := ev["item_id"].(string)
			callID, _ := ev["call_id"].(string)
			outputIdx := optionalNonNegativeInt(ev, "output_index")
			t := lookupTool(itemID, callID, outputIdx)
			if t == nil {
				continue
			}
			t.argsEmitted += d
			if err := cb.onToolArgs(respID, t.idx, d); err != nil {
				return respID, "", nil, err
			}
		case "response.function_call_arguments.done":
			args, _ := ev["arguments"].(string)
			if args == "" {
				continue
			}
			itemID, _ := ev["item_id"].(string)
			callID, _ := ev["call_id"].(string)
			outputIdx := optionalNonNegativeInt(ev, "output_index")
			t := lookupTool(itemID, callID, outputIdx)
			if t == nil {
				continue
			}
			if err := reconcileToolArgs(t, args); err != nil {
				return respID, "", nil, err
			}
		case "response.output_item.done":
			item, ok := ev["item"].(map[string]any)
			if !ok {
				continue
			}
			outputIdx := optionalNonNegativeInt(ev, "output_index")
			switch itemType, _ := item["type"].(string); itemType {
			case "function_call":
				itemID, _ := item["id"].(string)
				callID, _ := item["call_id"].(string)
				name, _ := item["name"].(string)
				args, _ := item["arguments"].(string)
				t, _, err := ensureTool(itemID, callID, name, outputIdx, args, true)
				if err != nil {
					return respID, "", nil, err
				}
				if err := reconcileToolArgs(t, args); err != nil {
					return respID, "", nil, err
				}
			case "message":
				itemID, _ := item["id"].(string)
				var m *sseMessageState
				if itemID == "" && outputIdx < 0 {
					if currentUnkeyedMsg != nil && canAdoptUnkeyedMessage(currentUnkeyedMsg, item) {
						m = currentUnkeyedMsg
						currentUnkeyedMsg = nil
					} else {
						if currentUnkeyedMsg != nil {
							unkeyedMsgs = append(unkeyedMsgs, currentUnkeyedMsg)
							currentUnkeyedMsg = nil
						}
						m = &sseMessageState{outputIndex: -1, parts: make(map[int]string)}
					}
					unkeyedMsgs = append(unkeyedMsgs, m)
				} else {
					m = findOrCreateMessage(itemID, outputIdx, item, false)
				}
				if err := reconcileMessageItem(m, item); err != nil {
					return respID, "", nil, err
				}
			}
		case "response.cancelled", "response.canceled":
			var u *ChatCompletionUsage
			if respObj, ok := ev["response"].(map[string]any); ok {
				u = parseResponsesUsage(respObj["usage"])
			} else if ev["usage"] != nil {
				u = parseResponsesUsage(ev["usage"])
			}
			return respID, "", u, &codexFailure{
				status:    http.StatusRequestTimeout,
				retryable: false,
				benign:    true,
				usage:     u,
				message:   "Codex response cancelled",
			}
		case "response.completed", "response.incomplete":
			if currentUnkeyedMsg != nil {
				unkeyedMsgs = append(unkeyedMsgs, currentUnkeyedMsg)
				currentUnkeyedMsg = nil
			}
			finish := "stop"
			if evType == "response.incomplete" {
				finish = "length"
			} else if nextToolIdx > 0 {
				finish = "tool_calls"
			}
			var u *ChatCompletionUsage
			if respObj, ok := ev["response"].(map[string]any); ok {
				if outputArr, ok := respObj["output"].([]any); ok {
					for oi, rawItem := range outputArr {
						item, ok := rawItem.(map[string]any)
						if !ok {
							continue
						}
						switch itemType, _ := item["type"].(string); itemType {
						case "message":
							itemID, _ := item["id"].(string)
							m := findOrCreateMessage(itemID, oi, item, false)
							if err := reconcileMessageItem(m, item); err != nil {
								return respID, "", nil, err
							}
						case "function_call":
							itemID, _ := item["id"].(string)
							callID, _ := item["call_id"].(string)
							name, _ := item["name"].(string)
							args, _ := item["arguments"].(string)
							t, added, err := ensureTool(itemID, callID, name, oi, args, true)
							if err != nil {
								return respID, "", nil, err
							}
							if added && evType == "response.completed" {
								finish = "tool_calls"
							}
							if err := reconcileToolArgs(t, args); err != nil {
								return respID, "", nil, err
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
