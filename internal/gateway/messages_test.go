// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const messagesRequest = `{"model":"claude-sonnet-5-5-high","max_tokens":600,"system":[{"type":"text","text":"be brief"},{"type":"text","text":"use tools"}],
 "tools":[{"name":"lookup","description":"look it up","input_schema":{"type":"object","properties":{"id":{"type":"integer"}}}}],
 "tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true},
 "messages":[{"role":"user","content":"go"},
 {"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"toolu_prev","name":"lookup","input":{"id":9007199254740993}}]},
 {"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_prev","content":[{"type":"text","text":"missing"}],"is_error":true},{"type":"text","text":"retry"}]}]}`

const agyTools = `data: {"response":{"candidates":[{"content":{"parts":[{"text":"hidden","thought":true},{"text":"hello"},{"text":" world"}]}}]}}

data: {"response":{"candidates":[{"finishReason":"STOP","content":{"parts":[{"functionCall":{"name":"lookup","id":"toolu_1","args":{"id":9007199254740993}}}]}}],"usageMetadata":{"promptTokenCount":20,"cachedContentTokenCount":5,"candidatesTokenCount":8}}}

`

func messagesServer(t *testing.T, handler http.HandlerFunc) *Server {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	srv := NewServer(NewPool(nil, nil, nil, nil), t.TempDir(), "test-local")
	srv.AgyEndpoint = upstream.URL
	srv.CodexResponsesURL = upstream.URL + "/v1/responses"
	addGatewayTestAgyAccount(t, srv)
	return srv
}

func postMessages(s *Server, raw string, stream bool) *httptest.ResponseRecorder {
	if stream {
		raw = `{"stream":true,` + raw[1:]
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", strings.NewReader(raw))
	req.Header.Set("X-API-Key", s.APIKey)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestMessagesToolRoundTrip(t *testing.T) {
	srv := messagesServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.Header.Get("X-API-Key") != "" || r.Header.Get("Authorization") != "Bearer test-agy" {
			t.Error("wrong credentials")
		}
		for _, part := range []string{`"systemInstruction"`, `be brief\nuse tools`, `"maxOutputTokens":600`, `"functionCall":{"args":{"id":9007199254740993},"id":"toolu_prev","name":"lookup"}`, `"functionResponse":{"id":"toolu_prev","name":"lookup","response":{"output":"Tool error: missing"}}`, `"text":"retry"`, `"functionDeclarations"`, `"allowedFunctionNames":["lookup"],"mode":"ANY"`} {
			if !strings.Contains(string(raw), part) {
				t.Errorf("missing %q in %s", part, raw)
			}
		}
		fmt.Fprint(w, agyTools)
	})
	rec := postMessages(srv, messagesRequest, false)
	var out struct {
		ID, Type, Role, Model string
		Content               messageContent
		Stop                  string `json:"stop_reason"`
		Usage                 map[string]int
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || out.Type != "message" || !strings.HasPrefix(out.ID, "msg_") || out.Role != "assistant" || out.Model != "claude-sonnet-5-5-high" || out.Stop != "tool_use" || len(out.Content) != 2 || out.Content[0].Text != "hello world" || out.Content[1].ID != "toolu_1" || out.Content[1].Name != "lookup" || string(out.Content[1].Input["id"]) != "9007199254740993" || out.Usage["input_tokens"] != 15 || out.Usage["cache_read_input_tokens"] != 5 || out.Usage["output_tokens"] != 8 {
		t.Fatal(rec.Body.String())
	}
	if srv.Stats.PrimaryRequests.Load() != 1 || srv.Metrics.Snapshot(nil).Routes[0].Route != "messages" {
		t.Fatal("missing route telemetry")
	}
}

func TestMessagesStreamEvents(t *testing.T) {
	srv := messagesServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, agyTools) })
	rec := postMessages(srv, messagesRequest, true)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/event-stream" || !rec.Flushed {
		t.Fatal(rec.Body.String())
	}
	events := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	want := strings.Fields("message_start content_block_start content_block_delta content_block_delta content_block_stop content_block_start content_block_delta content_block_stop message_delta message_stop")
	if len(events) != len(want) {
		t.Fatal(rec.Body.String())
	}
	for i, event := range events {
		name, data, ok := strings.Cut(event, "\ndata: ")
		var obj map[string]any
		if !ok || name != "event: "+want[i] || json.Unmarshal([]byte(data), &obj) != nil || obj["type"] != want[i] {
			t.Fatal(event)
		}
		if i >= 1 && i <= 4 && obj["index"] != 0.0 || i >= 5 && i <= 7 && obj["index"] != 1.0 {
			t.Fatal(event)
		}
	}
	if !strings.Contains(events[2], "text_delta") || !strings.Contains(events[5], `"input":{}`) || !strings.Contains(events[6], `"partial_json":"{\"id\":9007199254740993}"`) || !strings.Contains(events[8], `"stop_reason":"tool_use"`) || !strings.Contains(events[8], `"output_tokens":8`) || strings.Contains(rec.Body.String(), "hidden") {
		t.Fatal(rec.Body.String())
	}
}

func TestMessagesGeminiFallbackAndWeeklyMetrics(t *testing.T) {
	dir := t.TempDir()
	srv := messagesServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model == "claude-sonnet-5-5-high" {
			http.Error(w, "rate limited", 429)
			return
		}
		if body.Model != DefaultAgyPrimaryModel {
			t.Error(body.Model)
		}
		fmt.Fprint(w, agyTools)
	})
	if err := srv.EnableMetrics(dir); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		rec := postMessages(srv, messagesRequest, true)
		if rec.Code != 200 || rec.Header().Get(HeaderModel) != DefaultAgyPrimaryModel || strings.Count(rec.Body.String(), "event: message_start") != 1 {
			t.Fatal(rec.Body.String())
		}
		report, err := LoadSavings(dir, nil, time.Now())
		if err != nil || report.Avoided != int64(i) || report.Input != int64(i*20) || report.Cached != int64(i*5) || report.SubscriptionUSD != 0 || report.RateLimited != 0 {
			t.Fatalf("%+v %v", report, err)
		}
		if err := srv.EnableMetrics(dir); err != nil {
			t.Fatal(err)
		}
	}
	next, err := LoadSavings(dir, nil, time.Now().AddDate(0, 0, 7))
	if err != nil || next.Input != 0 || next.Avoided != 0 || next.Requests != 2 {
		t.Fatalf("%+v %v", next, err)
	}
}

func TestMessagesErrorsAndTruncation(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"terminal429", `data: {"error":{"code":429}}`, 429, "rate_limit_error"},
		{"invalid", `data: not-json`, 502, "api_error"},
		{"truncated", `data: {"candidates":[{"content":{"parts":[{"text":"partial"}]}}]}`, 200, "event: error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := messagesServer(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, tc.body) })
			dir := t.TempDir()
			if err := srv.EnableMetrics(dir); err != nil {
				t.Fatal(err)
			}
			rec := postMessages(srv, messagesRequest, true)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.want) || strings.Contains(rec.Body.String(), "message_stop") {
				t.Fatal(rec.Code, rec.Body.String())
			}
			report, err := LoadSavings(dir, nil, time.Now())
			if err != nil || report.Avoided != 0 || srv.Metrics.Snapshot(nil).TotalFailed != 1 {
				t.Fatal(report, err)
			}
		})
	}
}

func TestMessagesInputAndAuth(t *testing.T) {
	s := NewServer(nil, t.TempDir(), "local")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", nil))
	if w.Code != 401 || !strings.Contains(w.Body.String(), "authentication_error") {
		t.Fatal(w.Body.String())
	}
	for _, raw := range []string{`{`, `{}`, strings.Replace(messagesRequest, "tool_use_id", "missing", 1), strings.Replace(messagesRequest, `"type":"tool"`, `"type":"bad"`, 1), strings.Replace(messagesRequest, `"role":"user"`, `"role":"system"`, 1), strings.Replace(messagesRequest, `"type":"text"`, `"type":"video"`, 1)} {
		rec := postMessages(s, raw, false)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_request_error") {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
	for k, v := range map[string]string{"any": "required", "auto": "auto", "none": "none"} {
		req, err := parseMessages([]byte(strings.Replace(messagesRequest, `"type":"tool"`, `"type":"`+k+`"`, 1)))
		if err != nil || req.ToolChoice != v {
			t.Fatal(req.ToolChoice, err)
		}
	}
}

func TestMessagesCreditsPriorityAndCodexTools(t *testing.T) {
	dir := t.TempDir()
	store := codex.NewStore(t.TempDir(), t.TempDir())
	now := time.Now()
	var accounts []codex.StoredAccount
	for i, name := range []string{"later", "sooner"} {
		expiry := now.Add(time.Duration(2-i) * 24 * time.Hour)
		accounts = append(accounts, codex.StoredAccount{ID: name, Name: name, SubscriptionExpiresAt: &expiry, CreatedAt: now, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &name}})
	}
	if err := store.Save(&codex.AccountsStore{Version: 1, Accounts: accounts}); err != nil {
		t.Fatal(err)
	}
	for _, acct := range accounts {
		if _, err := store.CalibrateCredit(acct, CreditCalibrationHelper(50, 0, nil), now); err != nil {
			t.Fatal(err)
		}
	}
	auth := make(chan string, 2)
	srv := messagesServer(t, func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Authorization")
		auth <- key
		if key == "Bearer sooner" {
			http.Error(w, "rate limited", 429)
			return
		}
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"instructions":"instruct"`, `"type":"function_call_output"`, `"call_id":"toolu_prev"`, `"tool_choice":{"name":"lookup","type":"function"}`, `"parallel_tool_calls":false`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s in %s", want, body)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.output_item.added","item":{"type":"function_call","id":"item","call_id":"toolu_call","name":"lookup"}}

data: {"type":"response.function_call_arguments.delta","item_id":"item","delta":"{\"x\":"}

data: {"type":"response.function_call_arguments.delta","item_id":"item","delta":"1}"}

data: {"type":"response.completed","response":{"usage":{"input_tokens":200000,"input_tokens_details":{"cached_tokens":100000},"output_tokens":100}}}

`)
	})
	srv.Pool.CodexStore = store
	if err := srv.EnableMetrics(dir); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(messagesRequest, `[{"type":"text","text":"be brief"},{"type":"text","text":"use tools"}]`, `"instruct"`, 1)
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+srv.APIKey)
	req.Header.Set(HeaderTier, "background")
	req.Header.Set(HeaderAuth, "credits_first")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"input":{"x":1}`) || !strings.Contains(rec.Body.String(), "toolu_call") || len(auth) != 2 || <-auth != "Bearer sooner" || <-auth != "Bearer later" {
		t.Fatal(rec.Code, rec.Body.String())
	}
	report, err := LoadSavings(dir, store, time.Now())
	if err != nil || report.Avoided != 1 || report.LedgerInput != 200000 || report.LedgerCached != 100000 || report.SubscriptionUSD != 0 || report.CacheDiscountUSD < 0.7599 || report.CacheDiscountUSD > 0.7601 || report.MeteredUSD <= 0 {
		t.Fatalf("%+v %v", report, err)
	}
}

func TestMessagesFinishClampsNegativeInputTokens(t *testing.T) {
	rec := httptest.NewRecorder()
	m := &messagesResponse{w: rec, model: "claude-opus-4-6"}
	if err := m.finish("stop", &ChatCompletionUsage{PromptTokens: 10, CachedTokens: 25, CompletionTokens: 7}); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Usage struct {
			InputTokens          int `json:"input_tokens"`
			OutputTokens         int `json:"output_tokens"`
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response: %v (body=%s)", err, rec.Body.String())
	}
	if payload.Usage.InputTokens != 0 || payload.Usage.OutputTokens != 7 || payload.Usage.CacheReadInputTokens != 25 {
		t.Fatalf("unexpected usage: %+v", payload.Usage)
	}
}
