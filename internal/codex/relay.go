// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	WireAPIResponses       = "responses"
	WireAPIChatCompletions = "chat_completions"
	CodexCLIUserAgent      = codexCLIUserAgent
)

func (a StoredAccount) IsRelay() bool {
	if a.AuthMode != AuthModeAPIKey {
		return false
	}
	raw := strings.TrimSpace(a.AuthData.BaseURL)
	if raw == "" {
		return false
	}
	_, err := NormalizeRelayBaseURL(raw)
	return err == nil
}

func (a StoredAccount) RelayBaseURL() string {
	return strings.TrimRight(strings.TrimSpace(a.AuthData.BaseURL), "/")
}

func (a StoredAccount) RelayWireAPI() string {
	if strings.EqualFold(strings.TrimSpace(a.AuthData.WireAPI), WireAPIChatCompletions) {
		return WireAPIChatCompletions
	}
	return WireAPIResponses
}

func (a StoredAccount) RelayEndpoint(suffix string) string {
	base := a.RelayBaseURL()
	if base == "" {
		return ""
	}
	trimmed := strings.TrimLeft(strings.TrimSpace(suffix), "/")
	if trimmed == "" {
		return base
	}
	return base + "/" + trimmed
}

func (a StoredAccount) HasModelAllowlist() bool {
	return len(a.AuthData.Models) > 0
}

func (a StoredAccount) SupportsModel(model string) bool {
	if len(a.AuthData.Models) == 0 {
		return true
	}
	cleaned := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if cleaned == "" {
		return true
	}
	for _, allowed := range a.AuthData.Models {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(allowed), "models/"), cleaned) {
			return true
		}
	}
	return false
}

func (a StoredAccount) ExtraHeaderNames() []string {
	if len(a.AuthData.ExtraHeaders) == 0 {
		return nil
	}
	names := make([]string, 0, len(a.AuthData.ExtraHeaders))
	for k := range a.AuthData.ExtraHeaders {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func NormalizeRelayBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("relay base_url is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid relay base_url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("relay base_url must use http or https (got %q)", u.Scheme)
	}
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" || strings.TrimSpace(u.Host) == "" {
		return "", errors.New("relay base_url must include a host")
	}
	if u.User != nil {
		return "", errors.New("relay base_url must not contain embedded credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("relay base_url must not contain query parameters or fragments")
	}
	if host == "api.openai.com" || host == "chatgpt.com" ||
		strings.HasSuffix(host, ".openai.com") || strings.HasSuffix(host, ".chatgpt.com") {
		return "", fmt.Errorf("official OpenAI host %q must use a standard api_key account, not a relay", host)
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return strings.TrimRight(u.String(), "/"), nil
}

func isValidHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func isValidHeaderValue(val string) bool {
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c == '\r' || c == '\n' || c == 0 {
			return false
		}
	}
	return true
}

func ParseRelayHeaderFlag(raw string) (string, string, error) {
	name, value, ok := strings.Cut(raw, ":")
	if !ok {
		return "", "", fmt.Errorf("invalid header %q (expected Name: Value)", raw)
	}
	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if !isValidHeaderName(name) {
		return "", "", fmt.Errorf("invalid HTTP header name %q", name)
	}
	if !isValidHeaderValue(value) {
		return "", "", fmt.Errorf("invalid HTTP header value for %q", name)
	}
	switch strings.ToLower(name) {
	case "authorization", "host", "content-length":
		return "", "", fmt.Errorf("header %q is managed by quotaswitch and cannot be set in extra_headers", name)
	}
	return name, value, nil
}

func ValidateRelayHeaders(headers map[string]string) (map[string]string, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		name := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if !isValidHeaderName(name) {
			return nil, fmt.Errorf("invalid HTTP header name %q", name)
		}
		if !isValidHeaderValue(val) {
			return nil, fmt.Errorf("invalid HTTP header value for %q", name)
		}
		switch strings.ToLower(name) {
		case "authorization", "host", "content-length":
			return nil, fmt.Errorf("header %q is managed by quotaswitch and cannot be set in extra_headers", name)
		}
		out[name] = val
	}
	return out, nil
}

func NormalizeRelayWireAPI(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", WireAPIResponses:
		return WireAPIResponses, nil
	case WireAPIChatCompletions, "chat":
		return WireAPIChatCompletions, nil
	default:
		return "", fmt.Errorf("invalid wire_api %q (expected responses or chat_completions)", raw)
	}
}

func NormalizeRelayModels(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			m := strings.TrimSpace(part)
			if m == "" {
				continue
			}
			for i := 0; i < len(m); i++ {
				c := m[i]
				if c <= 0x20 || c == 0x7f {
					return nil, fmt.Errorf("invalid model name %q", m)
				}
			}
			key := strings.ToLower(m)
			if !seen[key] {
				seen[key] = true
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func RedactSecret(text string, secrets ...string) string {
	out := text
	for _, secret := range secrets {
		s := strings.TrimSpace(secret)
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	return out
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

func RedactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	orig := err.Error()
	redacted := RedactSecret(orig, secrets...)
	if redacted == orig {
		return err
	}
	return &redactedError{msg: redacted, err: err}
}

type RelayConfig struct {
	Alias        string
	BaseURL      string
	APIKey       *string
	ExtraHeaders map[string]string
	WireAPI      string
	Models       []string
	ExpiresAt    *time.Time
}

// UpsertRelay creates or updates a custom OpenAI/Codex-compatible relay account
// in accounts.json without altering the active OAuth seat or live auth.json.
func (s *Store) UpsertRelay(cfg RelayConfig, now time.Time) (*StoredAccount, bool, error) {
	alias := strings.TrimSpace(cfg.Alias)
	if alias == "" {
		return nil, false, errors.New("relay alias is required")
	}
	baseURL, err := NormalizeRelayBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, false, err
	}
	wireAPI, err := NormalizeRelayWireAPI(cfg.WireAPI)
	if err != nil {
		return nil, false, err
	}
	headers, err := ValidateRelayHeaders(cfg.ExtraHeaders)
	if err != nil {
		return nil, false, err
	}
	models, err := NormalizeRelayModels(cfg.Models)
	if err != nil {
		return nil, false, err
	}

	unlock, err := s.lockAccounts()
	if err != nil {
		return nil, false, err
	}
	defer unlock()

	data, err := s.Load()
	if err != nil {
		return nil, false, err
	}

	idx := -1
	for i := range data.Accounts {
		if strings.EqualFold(strings.TrimSpace(data.Accounts[i].Name), alias) {
			if !data.Accounts[i].IsRelay() {
				return nil, false, fmt.Errorf("alias %q is already in use by a non-relay Codex account", alias)
			}
			idx = i
			break
		}
	}

	plan := "relay"
	ts := now.UTC()
	if idx >= 0 {
		acct := &data.Accounts[idx]
		acct.Name = alias
		acct.PlanType = &plan
		acct.AuthMode = AuthModeAPIKey
		acct.AuthData.Type = AuthModeAPIKey
		acct.AuthData.BaseURL = baseURL
		acct.AuthData.WireAPI = wireAPI
		if cfg.APIKey != nil {
			k := strings.TrimSpace(*cfg.APIKey)
			if k == "" {
				return nil, false, errors.New("relay API key must not be empty")
			}
			acct.AuthData.Key = &k
		}
		if cfg.ExtraHeaders != nil {
			acct.AuthData.ExtraHeaders = headers
		}
		if cfg.Models != nil {
			acct.AuthData.Models = models
		}
		if cfg.ExpiresAt != nil {
			exp := cfg.ExpiresAt.UTC()
			acct.SubscriptionExpiresAt = &exp
		}
		if err := s.saveAccounts(data); err != nil {
			return nil, false, err
		}
		cp := *acct
		return &cp, false, nil
	}

	if cfg.APIKey == nil || strings.TrimSpace(*cfg.APIKey) == "" {
		return nil, false, errors.New("relay API key is required (use --api-key-stdin, --api-key-env, or --api-key)")
	}
	key := strings.TrimSpace(*cfg.APIKey)
	var expPtr *time.Time
	if cfg.ExpiresAt != nil {
		exp := cfg.ExpiresAt.UTC()
		expPtr = &exp
	}
	newAcct := StoredAccount{
		ID:                    newUUID(),
		Name:                  alias,
		PlanType:              &plan,
		SubscriptionExpiresAt: expPtr,
		AuthMode:              AuthModeAPIKey,
		AuthData: AuthData{
			Type:         AuthModeAPIKey,
			Key:          &key,
			BaseURL:      baseURL,
			ExtraHeaders: headers,
			WireAPI:      wireAPI,
			Models:       models,
		},
		CreatedAt: ts,
	}
	data.Accounts = append(data.Accounts, newAcct)
	if err := s.saveAccounts(data); err != nil {
		return nil, false, err
	}
	return &newAcct, true, nil
}

type RelayProbeStep struct {
	URL        string `json:"url"`
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	ModelCount int    `json:"model_count,omitempty"`
	Model      string `json:"model,omitempty"`
	Error      string `json:"error,omitempty"`
}

type RelayTestResult struct {
	OK             bool           `json:"ok"`
	Provider       string         `json:"provider"`
	Alias          string         `json:"alias"`
	ID             string         `json:"id"`
	BaseURL        string         `json:"base_url"`
	WireAPI        string         `json:"wire_api"`
	Model          string         `json:"model"`
	ModelsProbe    RelayProbeStep `json:"models_probe"`
	ResponsesProbe RelayProbeStep `json:"responses_probe"`
}

func applyRelayProbeHeaders(req *http.Request, acct StoredAccount, apiKey, accept string) {
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", CodexCLIUserAgent)
	req.Header.Set("originator", "codex_cli_rs")
	for k, v := range acct.AuthData.ExtraHeaders {
		req.Header.Set(k, v)
	}
}

// TestRelay probes <base_url>/models and <base_url>/responses for latency and
// response status, redacting the relay API key from any returned error text.
func TestRelay(ctx context.Context, client *http.Client, acct StoredAccount, model string) (RelayTestResult, error) {
	if !acct.IsRelay() {
		return RelayTestResult{}, fmt.Errorf("account %s is not a configured relay", acct.DisplayName())
	}
	if acct.AuthData.Key == nil || strings.TrimSpace(*acct.AuthData.Key) == "" {
		return RelayTestResult{}, errors.New("relay account has an empty API key")
	}
	apiKey := strings.TrimSpace(*acct.AuthData.Key)
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	probeModel := strings.TrimSpace(model)
	if probeModel == "" || IsGPT(probeModel) {
		probeModel = GPTModel
	}
	if !acct.SupportsModel(probeModel) {
		return RelayTestResult{}, fmt.Errorf("relay does not allow %s", probeModel)
	}

	res := RelayTestResult{
		Provider: "codex",
		Alias:    acct.Name,
		ID:       acct.ID,
		BaseURL:  acct.RelayBaseURL(),
		WireAPI:  acct.RelayWireAPI(),
		Model:    probeModel,
	}

	// 1. Probe GET <base_url>/models
	modelsURL := acct.RelayEndpoint("/models")
	res.ModelsProbe = RelayProbeStep{URL: modelsURL}
	t0 := time.Now()
	mReq, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if err != nil {
		res.ModelsProbe.Error = RedactSecret(err.Error(), apiKey)
	} else {
		applyRelayProbeHeaders(mReq, acct, apiKey, "application/json")
		mResp, mErr := client.Do(mReq)
		res.ModelsProbe.LatencyMS = time.Since(t0).Milliseconds()
		if mErr != nil {
			res.ModelsProbe.Error = RedactSecret(mErr.Error(), apiKey)
		} else {
			body, _ := io.ReadAll(io.LimitReader(mResp.Body, 512<<10))
			_ = mResp.Body.Close()
			res.ModelsProbe.StatusCode = mResp.StatusCode
			if mResp.StatusCode >= 200 && mResp.StatusCode < 300 {
				var doc struct {
					Data []json.RawMessage `json:"data"`
				}
				if json.Unmarshal(body, &doc) == nil {
					res.ModelsProbe.ModelCount = len(doc.Data)
				}
				res.ModelsProbe.OK = true
			} else {
				res.ModelsProbe.Error = formatProbeHTTPError(mResp.StatusCode, body, apiKey)
			}
		}
	}

	// 2. Probe POST <base_url>/responses
	responsesURL := acct.RelayEndpoint("/responses")
	res.ResponsesProbe = RelayProbeStep{URL: responsesURL, Model: probeModel}
	bodyMap := map[string]any{
		"model":        probeModel,
		"instructions": "Reply with ok.",
		"input": []map[string]any{
			{
				"type": "message",
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": "hi"},
				},
			},
		},
		"max_output_tokens": 16,
		"stream":            true,
		"store":             false,
	}
	if probeModel == GPTModel {
		bodyMap["reasoning"] = map[string]string{"effort": GPTEffort}
	}
	payload, _ := json.Marshal(bodyMap)
	t1 := time.Now()
	rReq, err := http.NewRequestWithContext(ctx, http.MethodPost, responsesURL, bytes.NewReader(payload))
	if err != nil {
		res.ResponsesProbe.Error = RedactSecret(err.Error(), apiKey)
	} else {
		applyRelayProbeHeaders(rReq, acct, apiKey, "text/event-stream, application/json")
		rReq.Header.Set("Content-Type", "application/json")
		rResp, rErr := client.Do(rReq)
		res.ResponsesProbe.LatencyMS = time.Since(t1).Milliseconds()
		if rErr != nil {
			res.ResponsesProbe.Error = RedactSecret(rErr.Error(), apiKey)
		} else {
			body, _ := io.ReadAll(io.LimitReader(rResp.Body, 256<<10))
			_ = rResp.Body.Close()
			res.ResponsesProbe.StatusCode = rResp.StatusCode
			if rResp.StatusCode >= 200 && rResp.StatusCode < 300 {
				if streamErr := warmupStreamError(body); streamErr != "" {
					res.ResponsesProbe.Error = RedactSecret(streamErr, apiKey)
				} else if jsonErr := responseJSONError(body); jsonErr != "" {
					res.ResponsesProbe.Error = RedactSecret(jsonErr, apiKey)
				} else {
					res.ResponsesProbe.OK = true
				}
			} else {
				res.ResponsesProbe.Error = formatProbeHTTPError(rResp.StatusCode, body, apiKey)
			}
		}
	}

	res.OK = res.ModelsProbe.OK && res.ResponsesProbe.OK
	return res, nil
}

func formatProbeHTTPError(status int, body []byte, secret string) string {
	msg := strings.TrimSpace(string(body))
	if len(msg) > 240 {
		msg = msg[:240]
	}
	msg = RedactSecret(msg, secret)
	if msg == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	return fmt.Sprintf("HTTP %d: %s", status, msg)
}

func responseJSONError(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var doc map[string]any
	if json.Unmarshal(trimmed, &doc) != nil {
		return ""
	}
	if errVal, ok := doc["error"]; ok && errVal != nil {
		if errMap, ok := errVal.(map[string]any); ok {
			if msg, ok := errMap["message"].(string); ok && strings.TrimSpace(msg) != "" {
				return strings.TrimSpace(msg)
			}
		}
		return fmt.Sprintf("%v", errVal)
	}
	if status, _ := doc["status"].(string); status == "failed" {
		return "response status failed"
	}
	return ""
}
