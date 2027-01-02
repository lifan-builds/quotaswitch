// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const completedCodexTestStream = `data: {"type":"response.output_text.delta","delta":"healthy reply"}

data: {"type":"response.completed","response":{"usage":{"input_tokens":2,"output_tokens":3}}}

`

func TestCodexToolHistoryErrorIsNotMaskedByQuota(t *testing.T) {
	for _, stream := range []bool{false, true} {
		failed := "data: " + `{"type":"error","message":"No tool output found for function call call_history."}` + "\n\n"
		quota := "data: " + `{"type":"error","code":"usage_limit_reached","message":"usage limit reached"}` + "\n\n"
		srv, calls := codexErrorTestServer(t, failed, quota)
		rec := codexErrorTestRequest(srv, stream)
		if calls.Load() != 1 || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "No tool output found") {
			t.Fatalf("history error masked: stream=%t calls=%d status=%d body=%s", stream, calls.Load(), rec.Code, rec.Body.String())
		}
	}
}

func codexErrorTestServer(t *testing.T, first, second string) (*Server, *atomic.Int32) {
	t.Helper()
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	active := "acc-1"
	if err := store.Save(&codex.AccountsStore{
		ActiveAccountID: &active,
		Accounts: []codex.StoredAccount{
			{ID: active, Name: "account 1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "test-token-1"}},
			{ID: "acc-2", Name: "account 2", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "test-token-2"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	calls := &atomic.Int32{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		body := second
		if calls.Add(1) == 1 {
			body = first
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(upstream.Close)
	srv := NewServer(NewPool(store, nil, nil, nil), tmp, "test")
	srv.CodexResponsesURL = upstream.URL
	return srv, calls
}

func codexErrorTestRequest(srv *Server, stream bool) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":%t,"messages":[{"role":"user","content":"hello"}]}`, stream)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test")
	srv.ServeHTTP(rec, req)
	return rec
}

func TestCodexStreamFailureBeforeOutputFailsOver(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			failed := `data: {"type":"response.created","response":{"id":"failed_response"}}

data: {"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"quota unavailable"}}}

`
			srv, calls := codexErrorTestServer(t, failed, completedCodexTestStream)
			rec := codexErrorTestRequest(srv, stream)
			if calls.Load() != 2 || rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "healthy reply") {
				t.Fatalf("expected healthy failover: calls=%d status=%d body=%s", calls.Load(), rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Quotaswitch-Account") != "account 2" || strings.Contains(rec.Body.String(), "failed_response") {
				t.Fatalf("failed account leaked into success: headers=%v body=%s", rec.Header(), rec.Body.String())
			}
		})
	}
}

func TestResponsesQuotaFailoverStopsAtFirstOutput(t *testing.T) {
	const prelude = "event: response.created\ndata: {\"type\":\"response.created\"}\n\nevent: response.in_progress\ndata: {\"type\":\"response.in_progress\"}\n\n"
	const quota = "event: error\ndata: {\"code\":\"usage_limit_reached\",\"message\":\"out of quota\"}\n\n"
	for _, tc := range []struct {
		name, output string
	}{
		{"before output", ""},
		{"after text", `{"type":"response.output_text.delta","delta":"hello"}`},
		{"after a tool call", `{"type":"response.output_item.added","item":{"type":"function_call","name":"shell","call_id":"call-1"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := prelude
			if tc.output != "" {
				stream += "data: " + tc.output + "\n\n"
			}
			stream += quota
			srv, calls := codexErrorTestServer(t, stream, completedCodexTestStream)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-test","stream":true}`))
			req.Header.Set("Authorization", "Bearer test")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			wantCalls, wantBody, wantAccount := int32(1), stream, "account 1"
			if tc.output == "" {
				wantCalls, wantBody, wantAccount = 2, completedCodexTestStream, "account 2"
			}
			if calls.Load() != wantCalls || rec.Code != http.StatusOK || rec.Body.String() != wantBody || rec.Header().Get("X-Quotaswitch-Account") != wantAccount {
				t.Fatalf("upstream calls=%d status=%d account=%q stream=%q", calls.Load(), rec.Code, rec.Header().Get("X-Quotaswitch-Account"), rec.Body.String())
			}
			if !srv.Pool.isCoolingDown(BackendCodex, "acc-1", srv.Pool.now()) {
				t.Fatal("did not cool down the exhausted subscription")
			}
		})
	}
}

func TestNativeResponsesPinsPolicyAndPreservesHeaders(t *testing.T) {
	compressed, err := hex.DecodeString("28b52ffd04581101007b226d6f64656c223a226770742d74657374222c2273747265616d223a747275657d04dd8210")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range [][]byte{compressed, []byte(`{ "model":"gpt-test", "stream": true }`)} {
		srv, _ := codexErrorTestServer(t, "", "")
		req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer current-login")
		req.Header.Set("ChatGPT-Account-Id", "current-workspace")
		req.Header.Set("X-Api-Key", "gateway-key")
		req.Header.Set("Cookie", "prohibited=1")
		req.Header.Set("X-Quotaswitch-Auth", "oauth")
		for _, name := range []string{"session-id", "thread-id", "version", "User-Agent", "Originator", "x-client-request-id",
			"x-codex-beta-features", "x-codex-window-id", "x-codex-routing-hint", "x-codex-turn-metadata",
			"x-codex-turn-state", "x-openai-internal-codex-responses-lite"} {
			req.Header.Set(name, "client-"+name)
		}
		if bytes.Equal(compressed, body) {
			req.Header.Set("Content-Encoding", "zstd")
		}
		calls := 0
		srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer test-token-1": availableWeeklyQuota, "Bearer test-token-2": availableWeeklyQuota})
		srv.HTTPClient.Transport = codexEndpointTransport(func(up *http.Request) (*http.Response, error) {
			calls++
			got, err := io.ReadAll(up.Body)
			if err != nil || string(got) != `{"model":"gpt-6.3-astra","reasoning":{"effort":"high"},"stream":true}` || up.Header.Get("Content-Encoding") != "" {
				t.Fatalf("request body changed on candidate %d", calls)
			}
			if up.Header.Get("Authorization") != fmt.Sprintf("Bearer test-token-%d", calls) {
				t.Fatalf("wrong credential on candidate %d", calls)
			}
			for name := range req.Header {
				want := req.Header.Get(name)
				switch name {
				case "Authorization":
					continue
				case "Chatgpt-Account-Id", "X-Api-Key", "Cookie", "X-Quotaswitch-Auth":
					want = ""
				}
				if calls > 1 {
					switch name {
					case "Session-Id", "Thread-Id", "X-Client-Request-Id":
						if got := up.Header.Get(name); got == "" || got == want {
							t.Fatalf("failover candidate %d did not rotate %s: got %q (orig %q)", calls, name, got, want)
						}
						continue
					case "X-Codex-Turn-State", "X-Codex-Window-Id", "X-Codex-Turn-Metadata":
						want = ""
					}
				}
				if up.Header.Get(name) != want {
					t.Fatalf("unexpected upstream header %s on candidate %d: got %q want %q", name, calls, up.Header.Get(name), want)
				}
			}
			return &http.Response{StatusCode: http.StatusTooManyRequests, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"usage_limit_reached"}}`))}, nil
		})
		rec := httptest.NewRecorder()
		srv.handleCodexResponsesPassthrough(rec, req)
		if rec.Code != http.StatusTooManyRequests || calls != 2 {
			t.Fatalf("status=%d calls=%d", rec.Code, calls)
		}
	}
}

const availableWeeklyQuota = `{"rate_limit":{"primary_window":{"used_percent":10,"limit_window_seconds":604800}}}`

func nativeTestUsageClient(t *testing.T, usageByToken map[string]string) *codex.UsageClient {
	t.Helper()
	client := codex.NewUsageClient()
	client.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
		body, ok := usageByToken[r.Header.Get("Authorization")]
		if !ok {
			t.Error("checked quota using an unexpected credential")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.String() == codex.DefaultResetCreditsURL:
			body = `{"available_count":0,"credits":[]}`
		case r.Method != http.MethodGet || r.URL.String() != codex.DefaultUsageURL:
			t.Errorf("unexpected subscription quota service request: %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return client
}

func TestNativeResponsesRequiresLiveIncludedQuota(t *testing.T) {
	const exhaustedWithCredit = `{"rate_limit":{"primary_window":{"used_percent":100},"secondary_window":{"used_percent":20}},"credits":{"has_credits":true,"balance":1000,"unlimited":true}}`
	const onePercentWeekly = `{"rate_limit":{"secondary_window":{"used_percent":99}}}`
	const onePercentFiveHour = `{"rate_limit":{"primary_window":{"used_percent":99},"secondary_window":{"used_percent":10}}}`
	const noWindows = `{"credits":{"has_credits":true,"balance":1000}}`
	for _, tc := range []struct {
		name, first, second string
		wantCalls, status   int
	}{
		{"exhausted with credits", exhaustedWithCredit, availableWeeklyQuota, 1, http.StatusOK},
		{"signed-in five-hour reserve", onePercentFiveHour, availableWeeklyQuota, 1, http.StatusOK},
		{"signed-in weekly reserve only", onePercentWeekly, onePercentWeekly, 1, http.StatusOK},
		{"reserve with no eligible alternate", onePercentWeekly, exhaustedWithCredit, 0, http.StatusTooManyRequests},
		{"no included windows", noWindows, availableWeeklyQuota, 1, http.StatusOK},
		{"unreported usage", `{"rate_limit":{"primary_window":{},"secondary_window":{"used_percent":0}}}`, availableWeeklyQuota, 1, http.StatusOK},
		{"usage service failure", `invalid response`, availableWeeklyQuota, 1, http.StatusOK},
		{"denied despite positive balance", `{"rate_limit":{"allowed":false,"primary_window":{"used_percent":70}}}`, availableWeeklyQuota, 1, http.StatusOK},
		{"reported limit", `{"rate_limit":{"limit_reached":true,"primary_window":{"used_percent":70}}}`, availableWeeklyQuota, 1, http.StatusOK},
		{"both seats ineligible", exhaustedWithCredit, noWindows, 0, http.StatusTooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := codexErrorTestServer(t, completedCodexTestStream, completedCodexTestStream)
			srv.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer test-token-1": tc.first, "Bearer test-token-2": tc.second})
			req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-test"}`))
			rec := httptest.NewRecorder()
			srv.handleCodexResponsesPassthrough(rec, req)
			if rec.Code != tc.status || int(calls.Load()) != tc.wantCalls {
				t.Fatalf("got status %d after %d inference requests, want %d after %d", rec.Code, calls.Load(), tc.status, tc.wantCalls)
			}
			if tc.wantCalls == 1 && rec.Header().Get("X-Quotaswitch-Account") != "account 2" {
				t.Fatalf("used seat %q", rec.Header().Get("X-Quotaswitch-Account"))
			}
		})
	}
}

func TestCodexFailureAfterOutputIsNotReplayed(t *testing.T) {
	for name, partial := range map[string]string{
		"text":      `{"type":"response.output_text.delta","delta":"partial reply"}`,
		"reasoning": `{"type":"response.reasoning_summary_text.delta","delta":"partial reasoning"}`,
		"tool":      `{"type":"response.output_item.added","item":{"id":"fc_1","call_id":"call_1","type":"function_call","name":"run_cmd"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			failed := "data: " + partial + "\n\ndata: " + `{"type":"response.failed","response":{"error":{"code":"server_error","message":"upstream crashed"}}}` + "\n\n"
			srv, calls := codexErrorTestServer(t, failed, completedCodexTestStream)
			rec := codexErrorTestRequest(srv, true)
			out := rec.Body.String()
			if calls.Load() != 1 || !strings.Contains(out, `"error":`) || !strings.Contains(out, "upstream crashed") {
				t.Fatalf("expected unreplayed visible error: calls=%d body=%s", calls.Load(), out)
			}
			if strings.Contains(out, "[DONE]") || strings.Contains(out, `"finish_reason":"stop"`) || strings.Contains(out, `"finish_reason":"tool_calls"`) || strings.Contains(out, "healthy reply") {
				t.Fatalf("failed stream advertised successful completion: %s", out)
			}
		})
	}
}

func TestCodexFailedStreamsNeverBecomeEmptySuccess(t *testing.T) {
	for name, body := range map[string]string{
		"empty":        "",
		"done only":    "data: [DONE]\n\n",
		"malformed":    "data: {broken JSON}\n\n",
		"missing type": "data: {}\n\n",
		"error":        "data: " + `{"type":"error","code":"server_error","message":"upstream crashed"}` + "\n\n",
		"nested error": "data: " + `{"error":{"code":"server_error","message":"upstream crashed"}}` + "\n\n",
		"failed":       "data: " + `{"type":"response.failed","response":{"error":{"code":"server_error","message":"upstream crashed"}}}` + "\n\n",
		"incomplete":   "data: " + `{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}` + "\n\n",
		"truncated":    "data: " + `{"type":"response.output_text.delta","delta":"partial reply"}` + "\n\n",
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				srv, _ := codexErrorTestServer(t, body, body)
				rec := codexErrorTestRequest(srv, stream)
				out := rec.Body.String()
				if !strings.Contains(out, `"error":`) {
					t.Fatalf("missing visible failure: status=%d body=%s", rec.Code, out)
				}
				if strings.Contains(out, "[DONE]") || strings.Contains(out, `"finish_reason":"stop"`) {
					t.Fatalf("failed stream advertised success: %s", out)
				}
				if !(stream && name == "truncated") && rec.Code != http.StatusBadGateway {
					t.Fatalf("expected 502 before response output, got %d: %s", rec.Code, out)
				}
			})
		}
	}
}

func TestCodexNonRetryableStreamFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			body := "data: " + `{"type":"error","code":"invalid_request_error","message":"bad tool schema"}` + "\n\n"
			srv, calls := codexErrorTestServer(t, body, completedCodexTestStream)
			rec := codexErrorTestRequest(srv, stream)
			if calls.Load() != 1 || rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "bad tool schema") {
				t.Fatalf("invalid request was retried or hidden: calls=%d status=%d body=%s", calls.Load(), rec.Code, rec.Body.String())
			}
		})
	}
}

type brokenCodexReader struct{}

func (brokenCodexReader) Read([]byte) (int, error) { return 0, errors.New("broken transport") }

func TestCodexScannerErrorIsReported(t *testing.T) {
	for _, stream := range []bool{false, true} {
		rec := httptest.NewRecorder()
		var committed bool
		var err error
		if stream {
			committed, _, err = streamCodexToChatCompletions(rec, brokenCodexReader{}, "gpt-test", nil)
		} else {
			committed, _, err = collectCodexToChatCompletion(rec, brokenCodexReader{}, "gpt-test", nil)
		}
		if committed || err == nil || !strings.Contains(err.Error(), "broken transport") || rec.Body.Len() != 0 {
			t.Fatalf("transport error hidden: stream=%t committed=%t err=%v body=%s", stream, committed, err, rec.Body.String())
		}
	}
}

type codexEndpointTransport func(*http.Request) (*http.Response, error)

func (f codexEndpointTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCodexOAuthUnsupportedModel(t *testing.T) {
	for _, tc := range []struct {
		path, code string
		status     int
	}{
		{"/v1/chat/completions", "model_not_found", http.StatusNotFound},
		{"/v1/responses", "model_not_in_accessible_catalog", http.StatusBadRequest},
	} {
		t.Run(tc.code, func(t *testing.T) {
			srv, _ := codexErrorTestServer(t, "", "")
			calls := 0
			srv.HTTPClient.Transport = codexEndpointTransport(func(*http.Request) (*http.Response, error) {
				calls++
				body := fmt.Sprintf(`{"error":{"code":%q,"message":"Model unavailable for this account"}}`, tc.code)
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hello"}],"input":"hello"}`))
			req.Header.Set("Authorization", "Bearer test")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			var result struct {
				Error struct{ Type, Code, Message string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || rec.Code != tc.status || result.Error.Type != "invalid_request_error" || result.Error.Code != "model_not_found" ||
				!strings.Contains(result.Error.Message, "Model unavailable") || strings.Contains(result.Error.Message, "pool exhausted") {
				t.Fatalf("calls = %d, status = %d, error = %+v", calls, rec.Code, result.Error)
			}
		})
	}
}

func TestCodexDefaultEndpointDependsOnAccountAuth(t *testing.T) {
	for _, tc := range []struct {
		name, authMode, endpoint, override string
	}{
		{"oauth", codex.AuthModeChatGPT, DefaultCodexResponsesURL, ""},
		{"api key", codex.AuthModeAPIKey, DefaultOpenAIResponsesURL, ""},
		{"api key override", codex.AuthModeAPIKey, "http://127.0.0.1/test", "http://127.0.0.1/test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(nil, t.TempDir(), "test")
			if tc.override != "" {
				srv.CodexResponsesURL = tc.override
			}
			srv.HTTPClient = &http.Client{Transport: codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != tc.endpoint {
					t.Errorf("wrong endpoint for %s: got %s want %s", tc.name, r.URL, tc.endpoint)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
			})}
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			resp, _, err := srv.doCodexResponsesRequest(req, CodexCandidate{AuthMode: tc.authMode, AccessToken: "oauth-test", APIKey: "api-test"}, []byte(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
		})
	}
}

func TestCodexForwardsMaxOutputTokens(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reqBody   string
		wantField bool
		wantVal   int
	}{
		{
			name:      "max_tokens forwarded",
			reqBody:   `{"model":"gpt-6.3-astra","max_tokens":256,"messages":[{"role":"user","content":"hi"}]}`,
			wantField: true,
			wantVal:   256,
		},
		{
			name:      "max_completion_tokens takes precedence over max_tokens",
			reqBody:   `{"model":"gpt-6.3-astra","max_tokens":128,"max_completion_tokens":512,"messages":[{"role":"user","content":"hi"}]}`,
			wantField: true,
			wantVal:   512,
		},
		{
			name:      "omitted when unset",
			reqBody:   `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]}`,
			wantField: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody map[string]any
			srv, _ := codexErrorTestServer(t, completedCodexTestStream, completedCodexTestStream)
			srv.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Errorf("decode upstream payload: %v", err)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(completedCodexTestStream)),
				}, nil
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.reqBody))
			req.Header.Set("Authorization", "Bearer test")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			rawVal, exists := gotBody["max_output_tokens"]
			if exists != tc.wantField {
				t.Fatalf("max_output_tokens present=%t (%#v), want present=%t", exists, rawVal, tc.wantField)
			}
			if tc.wantField && intFromAny(rawVal) != tc.wantVal {
				t.Fatalf("max_output_tokens = %#v, want %d", rawVal, tc.wantVal)
			}
		})
	}
}

func TestCodexIncompleteMaxOutputTokensMapsToLength(t *testing.T) {
	incompleteStream := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_len_1"}}`,
		`data: {"type":"response.output_text.delta","delta":"truncated reply"}`,
		`data: {"type":"response.incomplete","response":{"id":"resp_len_1","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":7,"output_tokens":16,"total_tokens":23}}}`,
		"",
	}, "\n")

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			srv, calls := codexErrorTestServer(t, incompleteStream, completedCodexTestStream)
			rec := codexErrorTestRequest(srv, stream)
			out := rec.Body.String()
			if calls.Load() != 1 || rec.Code != http.StatusOK {
				t.Fatalf("expected HTTP 200 without failover: calls=%d status=%d body=%s", calls.Load(), rec.Code, out)
			}
			if !strings.Contains(out, `"finish_reason":"length"`) {
				t.Fatalf("expected finish_reason length, got:\n%s", out)
			}
			if !strings.Contains(out, "truncated reply") || !strings.Contains(out, `"total_tokens":23`) {
				t.Fatalf("expected partial text and usage, got:\n%s", out)
			}
			if stream && !strings.Contains(out, "data: [DONE]") {
				t.Fatalf("streaming response missing [DONE]:\n%s", out)
			}
			if !stream {
				var resp ChatCompletionResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("unmarshal response: %v", err)
				}
				if len(resp.Choices) != 1 || resp.Choices[0].FinishReason != "length" {
					t.Fatalf("unexpected choices: %+v", resp.Choices)
				}
				if resp.Usage == nil || resp.Usage.CompletionTokens != 16 {
					t.Fatalf("unexpected usage: %+v", resp.Usage)
				}
			}
		})
	}
}
