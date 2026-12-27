// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

type messageBlock struct {
	Type      string
	Text      string
	ID        string
	Name      string
	Input     map[string]json.RawMessage
	ToolUseID string `json:"tool_use_id"`
	Content   json.RawMessage
	IsError   bool `json:"is_error"`
}

type messageContent []messageBlock

func (c *messageContent) UnmarshalJSON(raw []byte) error {
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		*c = messageContent{{Type: "text", Text: text}}
		return nil
	}
	return json.Unmarshal(raw, (*[]messageBlock)(c))
}

func (c messageContent) text() (string, error) {
	var parts []string
	for _, b := range c {
		if b.Type != "text" {
			return "", fmt.Errorf("expected text, got %q", b.Type)
		}
		parts = append(parts, b.Text)
	}
	return strings.Join(parts, "\n"), nil
}

func parseMessages(raw []byte) (ChatCompletionRequest, error) {
	var in struct {
		Model       string
		Stream      bool
		MaxTokens   int `json:"max_tokens"`
		Temperature *float64
		System      messageContent
		Messages    []struct {
			Role    string
			Content messageContent
		}
		Tools []struct {
			Name        string
			Description string
			InputSchema map[string]any `json:"input_schema"`
		}
		ToolChoice *struct {
			Type            string
			Name            string
			DisableParallel bool `json:"disable_parallel_tool_use"`
		} `json:"tool_choice"`
	}
	var req ChatCompletionRequest
	if err := json.Unmarshal(raw, &in); err != nil {
		return req, err
	}
	if strings.TrimSpace(in.Model) == "" || in.MaxTokens <= 0 || len(in.Messages) == 0 {
		return req, errors.New("model, positive max_tokens and messages are required")
	}
	req = ChatCompletionRequest{Model: in.Model, Stream: in.Stream, MaxTokens: in.MaxTokens, Temperature: in.Temperature}
	if len(in.System) > 0 {
		system, err := in.System.text()
		if err != nil {
			return req, err
		}
		req.Messages = append(req.Messages, ChatMessage{Role: "system", Content: system})
	}
	for _, m := range in.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return req, errors.New("messages require user or assistant role")
		}
		start := len(req.Messages)
		for _, b := range m.Content {
			var msg ChatMessage
			switch {
			case b.Type == "text":
				if b.Text == "" {
					continue
				}
				msg = ChatMessage{Role: m.Role, Content: b.Text}
			case b.Type == "tool_use" && m.Role == "assistant":
				if b.ID == "" || b.Name == "" || b.Input == nil {
					return req, errors.New("tool_use requires id, name and input")
				}
				args, err := json.Marshal(b.Input)
				if err != nil {
					return req, err
				}
				call := ChatToolCall{ID: b.ID, Type: "function", Function: ChatFunctionCall{Name: b.Name, Arguments: string(args)}}
				if len(req.Messages) > start {
					last := &req.Messages[len(req.Messages)-1]
					last.ToolCalls = append(last.ToolCalls, call)
					continue
				}
				msg = ChatMessage{Role: "assistant", ToolCalls: []ChatToolCall{call}}
			case b.Type == "tool_result" && m.Role == "user":
				if b.ToolUseID == "" {
					return req, errors.New("tool_result requires tool_use_id")
				}
				var result messageContent
				if len(b.Content) > 0 {
					if err := json.Unmarshal(b.Content, &result); err != nil {
						return req, err
					}
				}
				text, err := result.text()
				if err != nil {
					return req, err
				}
				if b.IsError {
					text = "Tool error: " + text
				}
				msg = ChatMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: text}
			case m.Role == "assistant" && (b.Type == "thinking" || b.Type == "redacted_thinking"):
				continue // Provider-specific reasoning cannot be replayed as assistant text.
			default:
				return req, fmt.Errorf("unsupported %s block %q", m.Role, b.Type)
			}
			req.Messages = append(req.Messages, msg)
		}
		if len(req.Messages) == start {
			return req, errors.New("message has no usable content")
		}
	}
	for _, t := range in.Tools {
		if t.Name == "" || t.InputSchema == nil {
			return req, errors.New("tools require name and input_schema")
		}
		req.Tools = append(req.Tools, ChatTool{Type: "function", Function: ChatToolFunction{Name: t.Name, Description: t.Description, Parameters: t.InputSchema}})
	}
	if choice := in.ToolChoice; choice != nil {
		switch choice.Type {
		case "auto", "none":
			req.ToolChoice = choice.Type
		case "any":
			req.ToolChoice = "required"
		case "tool":
			if choice.Name == "" {
				return req, errors.New("tool_choice requires name")
			}
			req.ToolChoice = map[string]any{"type": "function", "function": map[string]any{"name": choice.Name}}
		default:
			return req, errors.New("unknown tool_choice type")
		}
		if choice.DisableParallel {
			parallel := false
			req.ParallelToolCalls = &parallel
		}
	}
	return req, nil
}

func messagesError(status int, message string) map[string]any {
	kind := "api_error"
	switch status {
	case 400:
		kind = "invalid_request_error"
	case 401:
		kind = "authentication_error"
	case 403:
		kind = "permission_error"
	case 404:
		kind = "not_found_error"
	case 413:
		kind = "request_too_large"
	case 429:
		kind = "rate_limit_error"
	case 503, 529:
		kind = "overloaded_error"
	}
	return map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}}
}

func writeMessagesError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(messagesError(status, message))
}
