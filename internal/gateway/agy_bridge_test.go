// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestBuildAgyGeneratePayloadToolRoundTrip(t *testing.T) {
	req := ChatCompletionRequest{
		Model: "gemini-3-flash",
		Messages: []ChatMessage{
			{Role: "system", Content: "Be brief"},
			{Role: "user", Content: "list files"},
			{Role: "assistant", ToolCalls: []ChatToolCall{{ID: "call_1", Type: "function", Function: ChatFunctionCall{Name: "run_cmd", Arguments: `{"cmd":"ls"}`}}}},
			{Role: "tool", ToolCallID: "call_1", Content: "a.txt"},
		},
		Tools: []ChatTool{{Type: "function", Function: ChatToolFunction{
			Name: "run_cmd",
			Parameters: map[string]any{
				"$schema":              "http://json-schema.org/draft-07/schema#",
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"cmd": map[string]any{"type": "string"}},
			},
		}}},
	}
	payload := buildAgyGeneratePayload(req, "proj-1", "gemini-3-flash")
	raw, _ := json.Marshal(payload)
	s := string(raw)
	for _, want := range []string{`"project":"proj-1"`, `"functionResponse"`, `"name":"run_cmd"`, `"systemInstruction"`, `"functionDeclarations"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("payload missing %s: %s", want, s)
		}
	}
	if strings.Contains(s, "additionalProperties") || strings.Contains(s, "$schema") {
		t.Fatalf("schema not sanitized: %s", s)
	}
}

func TestStreamAgyToChatCompletions(t *testing.T) {
	body := strings.Join([]string{
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hmm","thought":true}]}}]},"traceId":"t1"}`,
		`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"},{"functionCall":{"id":"c1","name":"run_cmd","args":{"cmd":"ls"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":4,"totalTokenCount":7}}}`,
		"",
	}, "\n")
	rec := httptest.NewRecorder()
	streamAgyToChatCompletions(rec, strings.NewReader(body), "gemini-3-flash")
	out := rec.Body.String()
	for _, want := range []string{`"reasoning_content":"hmm"`, `"content":"Hi"`, `"name":"run_cmd"`, `"finish_reason":"tool_calls"`, `"total_tokens":7`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream missing %s:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "data: {") && !strings.Contains(line, `"choices":[{`) {
			t.Fatalf("chunk without choices: %s", line)
		}
	}
}

func TestThoughtSignatureCacheBoundedEviction(t *testing.T) {
	cache := newThoughtSignatureCache(3)
	cache.Set("c1", "sig-1")
	cache.Set("c2", "sig-2")
	cache.Set("c3", "sig-3")
	// Touch c1 so c2 becomes the least-recently-used entry.
	if got, ok := cache.Get("c1"); !ok || got != "sig-1" {
		t.Fatalf("Get(c1) = (%q, %t), want (sig-1, true)", got, ok)
	}
	cache.Set("c4", "sig-4")
	if cache.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", cache.Len())
	}
	if _, ok := cache.Get("c2"); ok {
		t.Fatal("expected least-recently-used c2 to be evicted")
	}
	for _, k := range []string{"c1", "c3", "c4"} {
		if _, ok := cache.Get(k); !ok {
			t.Fatalf("expected %s to remain in cache", k)
		}
	}

	// Verify concurrent safety and hard capacity bound.
	conc := newThoughtSignatureCache(16)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 64 {
				k := fmt.Sprintf("w%d-k%d", worker, i)
				conc.Set(k, "sig-"+k)
				_, _ = conc.Get(k)
			}
		}(g)
	}
	wg.Wait()
	if conc.Len() > 16 {
		t.Fatalf("concurrent cache Len() = %d, exceeds bound 16", conc.Len())
	}
}

func TestBuildAgyGeneratePayloadNoCall1Collisions(t *testing.T) {
	rememberThoughtSignature(map[string]any{"thoughtSignature": "cached-sig-for-call-1"}, "call_1")

	req := ChatCompletionRequest{
		Model: "gemini-3-flash",
		Messages: []ChatMessage{
			{Role: "user", Content: "run three tools"},
			{
				Role: "assistant",
				ToolCalls: []ChatToolCall{
					{ID: "call_1", Type: "function", Function: ChatFunctionCall{Name: "run_cmd", Arguments: `{"cmd":"ls"}`}},
					{ID: "", Type: "function", Function: ChatFunctionCall{Name: "read_file", Arguments: `{"path":"a.txt"}`}},
					{ID: "", Type: "function", Function: ChatFunctionCall{Name: "write_file", Arguments: `{"path":"b.txt"}`}},
				},
			},
			{Role: "tool", ToolCallID: "call_1", Content: "out1"},
			{Role: "tool", ToolCallID: "", Content: "out2"},
			{Role: "function", Name: "write_file", ToolCallID: "", Content: "out3"},
		},
	}

	payload := buildAgyGeneratePayload(req, "proj-1", "gemini-3-flash")
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	var decoded struct {
		Request struct {
			Contents []struct {
				Role  string `json:"role"`
				Parts []struct {
					ThoughtSignature string `json:"thoughtSignature"`
					FunctionCall     *struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"functionCall"`
					FunctionResponse *struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"functionResponse"`
				} `json:"parts"`
			} `json:"contents"`
		} `json:"request"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	type callInfo struct {
		id, name, sig string
	}
	var calls []callInfo
	var resps []struct{ id, name string }
	for _, c := range decoded.Request.Contents {
		for _, p := range c.Parts {
			if p.FunctionCall != nil {
				calls = append(calls, callInfo{id: p.FunctionCall.ID, name: p.FunctionCall.Name, sig: p.ThoughtSignature})
			}
			if p.FunctionResponse != nil {
				resps = append(resps, struct{ id, name string }{id: p.FunctionResponse.ID, name: p.FunctionResponse.Name})
			}
		}
	}
	if len(calls) != 3 || len(resps) != 3 {
		t.Fatalf("got %d calls and %d responses, want 3 each: %s", len(calls), len(resps), string(raw))
	}
	seenIDs := make(map[string]bool)
	for i, c := range calls {
		if seenIDs[c.id] {
			t.Fatalf("duplicate tool call ID %q in %+v", c.id, calls)
		}
		seenIDs[c.id] = true
		if i == 0 {
			if c.id != "call_1" || c.sig != "cached-sig-for-call-1" {
				t.Fatalf("explicit call_1 changed: %+v", c)
			}
		} else {
			if c.id == "call_1" || c.sig != skipThoughtSignature {
				t.Fatalf("synthetic call %d collided or leaked thoughtSignature: %+v", i, c)
			}
		}
		if resps[i].id != c.id || resps[i].name != c.name {
			t.Fatalf("response %d = %+v, want matching call %+v", i, resps[i], c)
		}
	}
}

func TestAgyBridgePreservesToolArgNumericPrecision(t *testing.T) {
	// 1. Outgoing buildAgyGeneratePayload tool args
	req := ChatCompletionRequest{
		Model: "gemini-3-flash",
		Messages: []ChatMessage{
			{
				Role: "assistant",
				ToolCalls: []ChatToolCall{{
					ID:   "call_num_1",
					Type: "function",
					Function: ChatFunctionCall{
						Name:      "lookup",
						Arguments: `{"id":9007199254740993,"max":9223372036854775807,"nested":{"min":-9223372036854775808}}`,
					},
				}},
			},
		},
	}
	payload := buildAgyGeneratePayload(req, "proj-1", "gemini-3-flash")
	rawOut, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"9007199254740993", "9223372036854775807", "-9223372036854775808"} {
		if !strings.Contains(string(rawOut), want) {
			t.Fatalf("outgoing payload lost numeric precision for %s:\n%s", want, string(rawOut))
		}
	}

	// 2. Incoming Gemini SSE tool args (streaming + non-streaming)
	sse := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"c_num","name":"lookup","args":{"id":9007199254740993,"max":9223372036854775807}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":9,"totalTokenCount":14}}}` + "\n\n"

	recStream := httptest.NewRecorder()
	streamAgyToChatCompletions(recStream, strings.NewReader(sse), "gemini-3-flash")
	streamOut := recStream.Body.String()
	for _, want := range []string{"9007199254740993", "9223372036854775807", `"total_tokens":14`} {
		if !strings.Contains(streamOut, want) {
			t.Fatalf("streaming output lost %s:\n%s", want, streamOut)
		}
	}

	recCollect := httptest.NewRecorder()
	collectAgyToChatCompletion(context.Background(), recCollect, strings.NewReader(sse), "gemini-3-flash")
	var resp ChatCompletionResponse
	if err := json.Unmarshal(recCollect.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal collect response: %v", err)
	}
	if len(resp.Choices) != 1 || len(resp.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("unexpected tool calls: %+v", resp.Choices)
	}
	gotArgs := resp.Choices[0].Message.ToolCalls[0].Function.Arguments
	for _, want := range []string{"9007199254740993", "9223372036854775807"} {
		if !strings.Contains(gotArgs, want) {
			t.Fatalf("collected tool args lost precision for %s: %s", want, gotArgs)
		}
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 5 || resp.Usage.CompletionTokens != 9 || resp.Usage.TotalTokens != 14 {
		t.Fatalf("unexpected usage with UseNumber: %+v", resp.Usage)
	}
}

func TestAgyFinishReasonMaxTokensMapsToLength(t *testing.T) {
	cases := []struct {
		name string
		sse  string
	}{
		{
			name: "inline finishReason",
			sse:  `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":10,"totalTokenCount":14}}}` + "\n\n",
		},
		{
			name: "metadata-only trailing finishReason chunk",
			sse: strings.Join([]string{
				`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}}`,
				`data: {"response":{"candidates":[{"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":10,"totalTokenCount":14}}}`,
				"",
			}, "\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recStream := httptest.NewRecorder()
			streamAgyToChatCompletions(recStream, strings.NewReader(tc.sse), "gemini-3-flash")
			if !strings.Contains(recStream.Body.String(), `"finish_reason":"length"`) {
				t.Fatalf("streaming expected finish_reason length:\n%s", recStream.Body.String())
			}

			recCollect := httptest.NewRecorder()
			collectAgyToChatCompletion(context.Background(), recCollect, strings.NewReader(tc.sse), "gemini-3-flash")
			var resp ChatCompletionResponse
			if err := json.Unmarshal(recCollect.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal collect response: %v", err)
			}
			if len(resp.Choices) != 1 || resp.Choices[0].FinishReason != "length" {
				t.Fatalf("collect finish_reason = %+v, want length", resp.Choices)
			}
		})
	}
}

func TestPoolAgyLiveProjectCacheDoesNotCollideAcrossAccounts(t *testing.T) {
	var loadCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loadCalls.Add(1)
		switch r.Header.Get("Authorization") {
		case "Bearer tok-alpha":
			_ = json.NewEncoder(w).Encode(map[string]any{"cloudaicompanionProject": "proj-alpha"})
		case "Bearer tok-beta":
			_ = json.NewEncoder(w).Encode(map[string]any{"cloudaicompanionProject": "proj-beta"})
		default:
			http.Error(w, "unknown token", http.StatusUnauthorized)
		}
	}))
	defer up.Close()

	client := usage.NewClient("test")
	client.Endpoint = up.URL + "/v1internal"
	client.HTTPClient = up.Client()

	tokenPath := filepath.Join(t.TempDir(), "agy-live.json")
	pool := NewPool(nil, nil, &agy.Storage{NoKeyring: true, FilePath: tokenPath}, client)

	// Account A in live storage
	if err := os.WriteFile(tokenPath, []byte(`{"token":{"access_token":"tok-alpha","refresh_token":"rt-alpha"},"id_token_email":"alpha@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	candsA, err := pool.AgyCandidates()
	if err != nil || len(candsA) != 1 {
		t.Fatalf("AgyCandidates(alpha) = (%+v, %v)", candsA, err)
	}
	if candsA[0].ID == "live" {
		t.Fatalf("expected non-static candidate ID, got %q", candsA[0].ID)
	}
	_, projA1, err := pool.ResolveAgySession(context.Background(), &candsA[0], false)
	if err != nil || projA1 != "proj-alpha" {
		t.Fatalf("ResolveAgySession(alpha #1) = (%q, %v), want proj-alpha", projA1, err)
	}
	// Repeat for account A should hit projectCache (no second upstream call).
	_, projA2, err := pool.ResolveAgySession(context.Background(), &candsA[0], false)
	if err != nil || projA2 != "proj-alpha" {
		t.Fatalf("ResolveAgySession(alpha #2) = (%q, %v), want proj-alpha", projA2, err)
	}
	if got := loadCalls.Load(); got != 1 {
		t.Fatalf("loadCodeAssist calls after alpha cache hit = %d, want 1", got)
	}

	// Switch live storage to Account B
	if err := os.WriteFile(tokenPath, []byte(`{"token":{"access_token":"tok-beta","refresh_token":"rt-beta"},"id_token_email":"beta@example.com"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	candsB, err := pool.AgyCandidates()
	if err != nil || len(candsB) != 1 {
		t.Fatalf("AgyCandidates(beta) = (%+v, %v)", candsB, err)
	}
	if candsB[0].ID == candsA[0].ID {
		t.Fatalf("distinct live accounts collided on candidate ID %q", candsB[0].ID)
	}
	_, projB, err := pool.ResolveAgySession(context.Background(), &candsB[0], false)
	if err != nil || projB != "proj-beta" {
		t.Fatalf("ResolveAgySession(beta) = (%q, %v), want proj-beta", projB, err)
	}
	if got := loadCalls.Load(); got != 2 {
		t.Fatalf("loadCodeAssist calls after switching to beta = %d, want 2", got)
	}

	// Direct ResolveAgySession calls with legacy static ID "live" must also remain distinct by credential fingerprint.
	directA := AgyCandidate{ID: "live", Token: candsA[0].Token}
	directB := AgyCandidate{ID: "live", Token: candsB[0].Token}
	if _, proj, err := pool.ResolveAgySession(context.Background(), &directA, false); err != nil || proj != "proj-alpha" {
		t.Fatalf("direct live alpha = (%q, %v), want proj-alpha", proj, err)
	}
	if _, proj, err := pool.ResolveAgySession(context.Background(), &directB, false); err != nil || proj != "proj-beta" {
		t.Fatalf("direct live beta = (%q, %v), want proj-beta", proj, err)
	}
	if got := loadCalls.Load(); got != 2 {
		t.Fatalf("direct calls with cached fingerprints unexpectedly hit upstream: calls=%d, want 2", got)
	}
}
