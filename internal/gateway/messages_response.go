// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// One response per upstream attempt. Delay message_start until there is
// visible content so the pool can still retry an early stream failure.
type messagesResponse struct {
	w           http.ResponseWriter
	model       string
	stream      bool
	started     bool
	sawOutput   bool
	outputBytes int
	index       int
	textOpen    bool
	text        strings.Builder
	blocks      []map[string]any
	calls       []ChatToolCall
}

func (m *messagesResponse) event(name string, data map[string]any) error {
	data["type"] = name
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(m.w, "event: %s\n", name); err != nil {
		return fmt.Errorf("%w: %w", errDownstreamWrite, err)
	}
	return writeSSEData(m.w, raw)
}

func (m *messagesResponse) message(content []map[string]any, reason any, usage map[string]int) map[string]any {
	return map[string]any{"id": fmt.Sprintf("msg_qs_%d", time.Now().UnixNano()), "type": "message", "role": "assistant", "model": m.model, "content": content, "stop_reason": reason, "stop_sequence": nil, "usage": usage}
}

func (m *messagesResponse) start() error {
	if m.started {
		return nil
	}
	m.started = true
	m.w.Header().Set("Content-Type", "text/event-stream")
	m.w.Header().Set("Cache-Control", "no-cache")
	return m.event("message_start", map[string]any{"message": m.message([]map[string]any{}, nil, map[string]int{"input_tokens": 0, "output_tokens": 0})})
}

func (m *messagesResponse) blockEvent(kind, key string, value any) error {
	data := map[string]any{"index": m.index}
	if key != "" {
		data[key] = value
	}
	return m.event("content_block_"+kind, data)
}

func (m *messagesResponse) addText(_ string, text string) error {
	if len(text) > 0 {
		m.sawOutput = true
		m.outputBytes += len(text)
	}
	if !m.stream {
		m.text.WriteString(text)
		return nil
	}
	if !m.textOpen {
		if err := m.start(); err != nil {
			return err
		}
		if err := m.blockEvent("start", "content_block", map[string]string{"type": "text", "text": ""}); err != nil {
			return err
		}
		m.textOpen = true
	}
	return m.blockEvent("delta", "delta", map[string]string{"type": "text_delta", "text": text})
}

func (m *messagesResponse) endText() error {
	if m.textOpen {
		if err := m.blockEvent("stop", "", nil); err != nil {
			return err
		}
		m.index++
		m.textOpen = false
	}
	if m.text.Len() > 0 {
		m.blocks = append(m.blocks, map[string]any{"type": "text", "text": m.text.String()})
		m.text.Reset()
	}
	return nil
}

func (m *messagesResponse) tool(_ string, id, name, args string) error {
	if id == "" || name == "" {
		return errors.New("upstream tool call missing id or name")
	}
	if args == "" {
		args = "{}"
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal([]byte(args), &input); err != nil || input == nil {
		return errors.New("invalid upstream tool input")
	}
	if err := m.endText(); err != nil {
		return err
	}
	block := map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
	if !m.stream {
		m.blocks = append(m.blocks, block)
		return nil
	}
	if err := m.start(); err != nil {
		return err
	}
	block["input"] = struct{}{}
	if err := m.blockEvent("start", "content_block", block); err != nil {
		return err
	}
	if err := m.blockEvent("delta", "delta", map[string]string{"type": "input_json_delta", "partial_json": args}); err != nil {
		return err
	}
	if err := m.blockEvent("stop", "", nil); err != nil {
		return err
	}
	m.index++
	return nil
}

func (m *messagesResponse) finish(reason string, u *ChatCompletionUsage) error {
	// Parallel OpenAI calls can interleave argument fragments. Emit each
	// assembled object as one contiguous Anthropic block.
	for _, c := range m.calls {
		if err := m.tool("", c.ID, c.Function.Name, c.Function.Arguments); err != nil {
			return err
		}
	}
	if err := m.endText(); err != nil {
		return err
	}
	stop := "end_turn"
	switch reason {
	case "length":
		stop = "max_tokens"
	case "tool_calls":
		stop = "tool_use"
	case "content_filter":
		stop = "refusal"
	}
	usage := map[string]int{"input_tokens": 0, "output_tokens": 0}
	if u != nil {
		usage["input_tokens"] = max(0, u.PromptTokens-u.CachedTokens)
		usage["output_tokens"] = u.CompletionTokens
		if u.CachedTokens > 0 {
			usage["cache_read_input_tokens"] = u.CachedTokens
		}
	}
	if !m.stream {
		m.w.Header().Set("Content-Type", "application/json")
		m.started = true
		if m.blocks == nil {
			m.blocks = []map[string]any{}
		}
		if err := json.NewEncoder(m.w).Encode(m.message(m.blocks, stop, usage)); err != nil {
			return fmt.Errorf("%w: %w", errDownstreamWrite, err)
		}
		return nil
	}
	if err := m.start(); err != nil {
		return err
	}
	if err := m.event("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": usage}); err != nil {
		return err
	}
	return m.event("message_stop", map[string]any{})
}

func (m *messagesResponse) result(reason string, u *ChatCompletionUsage, err error) codexResponseOutcome {
	if err == nil {
		err = m.finish(reason, u)
	}
	if err != nil && m.started && m.stream && !errors.Is(err, errDownstreamWrite) {
		_ = m.event("error", messagesError(http.StatusBadGateway, err.Error()))
	}
	return codexResponseOutcome{committed: m.started, complete: err == nil, sawOutput: m.sawOutput, outputBytes: m.outputBytes, usage: u, err: err}
}

func (m *messagesResponse) agy(body io.Reader) codexResponseOutcome {
	tools := false
	_, reason, u, err := consumeAgySSE(body, fmt.Sprintf("qs-%d", time.Now().UnixNano()), func(respID, id, name, args string) error {
		tools = true
		return m.tool(respID, id, name, args)
	}, func(id, text string, thought bool) error {
		if thought {
			return nil
		}
		return m.addText(id, text)
	})
	return m.result(mapAgyFinishReason(reason, tools), u, err)
}

func (m *messagesResponse) codex(body io.Reader, onHeadroom func(int)) codexResponseOutcome {
	_, reason, u, err := consumeCodexSSE(body, "", codexSSECallbacks{
		onHeadroom: onHeadroom,
		onText:     m.addText,
		onReasoning: func(_ string, d string) error {
			if len(d) > 0 {
				m.sawOutput = true
				m.outputBytes += len(d)
			}
			return nil
		},
		onToolAdd: func(_ string, _ int, id, name string) error {
			m.sawOutput = true
			m.outputBytes += max(1, len(name))
			m.calls = append(m.calls, ChatToolCall{ID: id, Function: ChatFunctionCall{Name: name}})
			return nil
		},
		onToolArgs: func(_ string, idx int, d string) error {
			if len(d) > 0 {
				m.sawOutput = true
				m.outputBytes += len(d)
			}
			m.calls[idx].Function.Arguments += d
			return nil
		},
	})
	return m.result(reason, u, err)
}

func (m *messagesResponse) relay(resp *http.Response) codexResponseOutcome {
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var out ChatCompletionResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return m.result("", nil, err)
		}
		if len(out.Choices) == 0 {
			return m.result("", nil, errors.New("missing relay response choice"))
		}
		choice := out.Choices[0]
		if choice.Message.Content != nil {
			if err := m.addText("", *choice.Message.Content); err != nil {
				return m.result("", out.Usage, err)
			}
		}
		m.calls = choice.Message.ToolCalls
		return m.result(choice.FinishReason, out.Usage, nil)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var reason string
	var u *ChatCompletionUsage
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			break
		}
		var chunk struct {
			ChatCompletionChunk
			Error json.RawMessage
		}
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			return m.result("", u, err)
		}
		if chunk.Error != nil {
			return m.result("", u, errors.New("relay stream error"))
		}
		if chunk.Usage != nil {
			u = chunk.Usage
		}
		for _, c := range chunk.Choices {
			if c.FinishReason != nil {
				reason = *c.FinishReason
			}
			if c.Delta.Content != "" {
				if err := m.addText("", c.Delta.Content); err != nil {
					return m.result("", u, err)
				}
			}
			for _, tc := range c.Delta.ToolCalls {
				if tc.Index == nil || *tc.Index < 0 || *tc.Index > len(m.calls) {
					return m.result("", u, errors.New("invalid relay tool index"))
				}
				if *tc.Index == len(m.calls) {
					m.calls = append(m.calls, ChatToolCall{})
				}
				call := &m.calls[*tc.Index]
				call.ID += tc.ID
				call.Function.Name += tc.Function.Name
				call.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return m.result("", u, err)
	}
	if reason == "" {
		return m.result("", u, errors.New("relay stream ended before finish_reason"))
	}
	return m.result(reason, u, nil)
}
