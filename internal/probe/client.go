// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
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

// Client sends OpenAI-compatible chat_completions or responses probe calls.
type Client struct {
	BaseURL      string
	APIKey       string
	ExtraHeaders map[string]string
	WireAPI      string
	HTTPClient   *http.Client
}

// CompletionResult holds the parsed response text and input-token usage.
type CompletionResult struct {
	Text          string
	ResponseModel string
	PromptTokens  int
	HasUsage      bool
	StatusCode    int
	LatencyMS     int64
}

func NewClient(cfg Config) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("probe base_url is required")
	}
	wire := strings.ToLower(strings.TrimSpace(cfg.WireAPI))
	switch wire {
	case "", WireAPIChatCompletions, "chat":
		wire = WireAPIChatCompletions
	case WireAPIResponses:
		wire = WireAPIResponses
	default:
		return nil, fmt.Errorf("invalid wire_api %q (expected chat_completions or responses)", cfg.WireAPI)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = DefaultTimeout
		}
		hc = &http.Client{Timeout: timeout}
	}
	return &Client{
		BaseURL:      base,
		APIKey:       strings.TrimSpace(cfg.APIKey),
		ExtraHeaders: cfg.ExtraHeaders,
		WireAPI:      wire,
		HTTPClient:   hc,
	}, nil
}

// EndpointURL returns the concrete POST URL for the configured wire API.
func (c *Client) EndpointURL() string {
	if c.WireAPI == WireAPIResponses {
		return c.BaseURL + "/responses"
	}
	return c.BaseURL + "/chat/completions"
}

// Complete sends a single non-streaming prompt and extracts reply text + input token usage.
func (c *Client) Complete(ctx context.Context, model, prompt string, maxTokens int) (CompletionResult, error) {
	var body map[string]any
	if c.WireAPI == WireAPIResponses {
		body = map[string]any{
			"model": model,
			"input": prompt,
			"store": false,
		}
		if maxTokens > 0 {
			body["max_output_tokens"] = maxTokens
		}
	} else {
		body = map[string]any{
			"model": model,
			"messages": []map[string]string{
				{"role": "user", "content": prompt},
			},
			"stream": false,
		}
		if maxTokens > 0 {
			body["max_tokens"] = maxTokens
		}
	}

	if codex.IsGPT(model) {
		body["model"] = codex.GPTModel
		if c.WireAPI == WireAPIResponses {
			body["reasoning"] = map[string]string{"effort": codex.GPTEffort}
		} else {
			body["reasoning_effort"] = codex.GPTEffort
		}
	}
	rawReq, err := json.Marshal(body)
	if err != nil {
		return CompletionResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.EndpointURL(), bytes.NewReader(rawReq))
	if err != nil {
		return CompletionResult{}, codex.RedactError(err, c.APIKey)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if host := req.URL.Hostname(); host == "localhost" || host == "127.0.0.1" || host == "::1" {
		req.Header.Set("X-Quotaswitch-Probe", "fingerprint")
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	for k, v := range c.ExtraHeaders {
		req.Header.Set(k, v)
	}

	started := time.Now()
	resp, err := c.HTTPClient.Do(req)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		return CompletionResult{LatencyMS: elapsed}, codex.RedactError(err, c.APIKey)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return CompletionResult{StatusCode: resp.StatusCode, LatencyMS: elapsed}, codex.RedactError(err, c.APIKey)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(rawResp))
		if len(snippet) > 240 {
			snippet = snippet[:240] + "..."
		}
		return CompletionResult{StatusCode: resp.StatusCode, LatencyMS: elapsed},
			fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, c.EndpointURL(), codex.RedactSecret(snippet, c.APIKey))
	}

	res, err := parseCompletionBody(c.WireAPI, rawResp)
	if err != nil {
		return CompletionResult{StatusCode: resp.StatusCode, LatencyMS: elapsed}, err
	}
	res.StatusCode = resp.StatusCode
	res.LatencyMS = elapsed
	return res, nil
}

func parseCompletionBody(wireAPI string, raw []byte) (CompletionResult, error) {
	if wireAPI == WireAPIResponses {
		return parseResponsesBody(raw)
	}
	return parseChatCompletionsBody(raw)
}

func parseChatCompletionsBody(raw []byte) (CompletionResult, error) {
	var env struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Text string `json:"text"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens *int `json:"prompt_tokens"`
			InputTokens  *int `json:"input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return CompletionResult{}, fmt.Errorf("decode chat completions response: %w", err)
	}
	var text string
	if len(env.Choices) > 0 {
		text = extractContentText(env.Choices[0].Message.Content)
		if text == "" {
			text = env.Choices[0].Text
		}
	}
	res := CompletionResult{
		Text:          text,
		ResponseModel: strings.TrimSpace(env.Model),
	}
	if env.Usage != nil {
		switch {
		case env.Usage.PromptTokens != nil:
			res.PromptTokens = *env.Usage.PromptTokens
			res.HasUsage = true
		case env.Usage.InputTokens != nil:
			res.PromptTokens = *env.Usage.InputTokens
			res.HasUsage = true
		}
	}
	return res, nil
}

func parseResponsesBody(raw []byte) (CompletionResult, error) {
	var env struct {
		Model      string `json:"model"`
		OutputText string `json:"output_text"`
		Output     []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage *struct {
			InputTokens  *int `json:"input_tokens"`
			PromptTokens *int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return CompletionResult{}, fmt.Errorf("decode responses API response: %w", err)
	}
	text := env.OutputText
	if strings.TrimSpace(text) == "" {
		var b strings.Builder
		for _, item := range env.Output {
			for _, part := range item.Content {
				if part.Text != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(part.Text)
				}
			}
		}
		text = b.String()
	}
	res := CompletionResult{
		Text:          text,
		ResponseModel: strings.TrimSpace(env.Model),
	}
	if env.Usage != nil {
		switch {
		case env.Usage.InputTokens != nil:
			res.PromptTokens = *env.Usage.InputTokens
			res.HasUsage = true
		case env.Usage.PromptTokens != nil:
			res.PromptTokens = *env.Usage.PromptTokens
			res.HasUsage = true
		}
	}
	return res, nil
}

func extractContentText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return s
		}
	}
	if trimmed[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(trimmed, &parts) == nil {
			var b strings.Builder
			for _, p := range parts {
				if p.Text != "" {
					if b.Len() > 0 {
						b.WriteByte('\n')
					}
					b.WriteString(p.Text)
				}
			}
			return b.String()
		}
	}
	return ""
}
