// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2027 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestCommittedCodexQuota(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","delta":"hello"}`
	for _, tc := range []struct {
		name, frame, first, next string
	}{
		{"credit", `{"type":"error","error":{"code":"credit_balance_exhausted"}}`, "first", "later"},
		{"nested", `{"type":"response.failed","response":{"error":{"error":{"type":"insufficient_quota"}}}}`, "first", "later"},
		{"message", `{"type":"error","error":{"message":"Quota exceeded. Check your plan and billing details."}}`, "first", "later"},
		{"usage", `{"type":"error","code":"usage_limit_exceeded"}`, "first", "later"},
		{"oauth", `{"type":"response.failed","response":{"error":{"type":"usage_limit_reached"}}}`, "acc-1", "acc-2"},
		{"output", `{"type":"response.completed","response":{"output":[{"error":{"code":"insufficient_quota"}}]}}`, "first", "first"},
		{"tool", `{"type":"response.function_call_arguments.delta","delta":"usage_limit_exceeded"}`, "acc-1", "acc-1"},
		{"unrelated", `{"type":"error","error":{"code":"invalid_request_error","message":"missing parameter"}}`, "acc-1", "acc-1"},
	} {
		for _, transport := range []string{"ws", "sse", "lite"} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				p := s.Pool
				if tc.first == "first" {
					p.UpdateCodexSeatHeadroom("acc-1", 0, true)
					p.UpdateCodexSeatHeadroom("acc-2", 0, true)
				}
				var calls atomic.Int32
				stream := "data: " + delta + "\n\ndata: " + tc.frame + "\n\n"
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					call := calls.Add(1)
					checkIdentity := func(raw []byte) {
						if tc.name != "oauth" {
							return
						}
						var body struct {
							Key string `json:"prompt_cache_key"`
						}
						sid := r.Header.Get("session_id")
						if json.Unmarshal(raw, &body) != nil || sid == "" || body.Key == "" || (sid == "original") != (call == 1) || (body.Key == "cache") != (call == 1) {
							t.Errorf("turn %d did not preserve then rotate session and cache identity", call)
						}
					}
					if transport != "ws" {
						raw, _ := io.ReadAll(r.Body)
						checkIdentity(raw)
						if transport == "sse" {
							w.Header().Set("Content-Type", "text/event-stream")
						} else {
							w.Header()["Content-Type"] = nil
						}
						io.WriteString(w, stream)
						return
					}
					ws, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.Close()
					_, raw, err := ws.ReadMessage()
					if err != nil {
						t.Error(err)
						return
					}
					checkIdentity(raw)
					for _, frame := range []string{delta, tc.frame} {
						if err := ws.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
							t.Error(err)
							return
						}
					}
				}))
				defer up.Close()
				s.CodexResponsesURL = up.URL
				gw := httptest.NewServer(s)
				defer gw.Close()
				turn := func(want string) {
					if transport == "ws" {
						ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}, "Session_id": {"original"}})
						if err != nil {
							t.Fatal(err)
						}
						defer ws.Close()
						if resp.Header.Get("X-Quotaswitch-Account-ID") != want {
							t.Fatal("wrong initial WS seat")
						}
						ws.SetReadDeadline(time.Now().Add(5 * time.Second))
						if err := ws.WriteJSON(map[string]string{"type": "response.create", "prompt_cache_key": "cache"}); err != nil {
							t.Fatal(err)
						}
						for _, want := range []string{delta, tc.frame} {
							_, got, err := ws.ReadMessage()
							if err != nil || string(got) != want {
								t.Fatalf("forwarded frame %q, err %v", got, err)
							}
						}
						if tc.first != tc.next {
							if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
								t.Fatalf("denied socket did not retire cleanly: %v", err)
							}
						}
					} else {
						req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-test","stream":true,"prompt_cache_key":"cache"}`))
						req.RemoteAddr = "127.0.0.1:5000"
						req.Header.Set("session_id", "original")
						req.Header.Set("Authorization", "Bearer test-token-1")
						if transport == "lite" {
							req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "1")
						}
						rec := httptest.NewRecorder()
						s.ServeHTTP(rec, req)
						if tc.name == "oauth" && rec.Header().Get(HeaderAccount) != "account "+strings.TrimPrefix(want, "acc-") {
							t.Fatal("wrong SSE account")
						}
						if rec.Code != 200 || rec.Body.String() != stream {
							t.Fatalf("SSE %d %q", rec.Code, rec.Body.String())
						}
					}
				}
				turn(tc.first)
				cands, err := p.CodexCandidatesForTier("", "auto", TierPrimary)
				if err != nil || len(cands) == 0 || cands[0].ID != tc.next || calls.Load() != 1 {
					t.Fatalf("next seat want %s, err %v, upstream calls %d", tc.next, err, calls.Load())
				}
				if p.isCoolingDown(BackendCodex, tc.first, p.now()) != (tc.first != tc.next) {
					t.Fatal("wrong cooldown")
				}
				if tc.first == "first" {
					ledger, err := p.CodexStore.LoadCreditLedger()
					if err != nil {
						t.Fatal(err)
					}
					data, err := p.CodexStore.Load()
					if err != nil {
						t.Fatal(err)
					}
					entry, _ := ledger.Lookup(*data.ByID(tc.first))
					if entry.Exhausted != (tc.next != tc.first) {
						t.Fatal("wrong exhaustion state")
					}
				} else if _, benched := p.CodexBenchedUntil(tc.first); benched != (tc.next != tc.first) {
					t.Fatal("wrong bench")
				}
				if tc.name == "oauth" {
					turn(tc.next)
					if calls.Load() != 2 {
						t.Fatal("replayed committed turn")
					}
				}
			})
		}
	}
}

func TestWeeklyDropBreaksAffinity(t *testing.T) {
	now := time.Now()
	_, p, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, nil)
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	a := *data.ByID("seat-a")
	p.recordCodexSessionBinding([]string{"session"}, sessionAffinityBinding{seatID: a.ID, expiresAt: now.Add(24 * time.Hour)})
	weekly := func(pct int) {
		p.observeCodexQuota(a.ID, a.SeatDigest(), codex.QuotaSnapshot{Weekly: &codex.Window{RemainingPercent: pct}}, false)
	}
	check := func(want string) {
		t.Helper()
		p.UpdateCodexSeatHeadroom("seat-b", 50, false)
		cands, err := p.CodexCandidatesForTier("", "oauth", TierPrimary)
		if err != nil || len(cands) != 2 {
			t.Fatalf("fallback lost: %v", err)
		}
		cands, _ = p.applyCodexSessionAffinity(cands, requestSessionInfo{keys: []string{"session"}})
		if cands[0].ID != want {
			t.Fatalf("got %s want %s", cands[0].ID, want)
		}
	}
	weekly(97)
	check(a.ID)
	for _, pct := range []int{93, 90, 86} {
		now = now.Add(10 * time.Minute)
		check(a.ID) // expire the short-lived reading between samples
		now = now.Add(10 * time.Minute)
		weekly(pct)
	}
	p.observeCodexStreamHeadroom(buildCodexCandidate(a, true), 86, true)
	check("seat-b")
	now = now.Add(10 * time.Minute)
	check("seat-b")
	now = now.Add(5 * time.Hour)
	p.observeCodexStreamHeadroom(buildCodexCandidate(a, true), 86, true)
	check(a.ID)
	weekly(85)
	check(a.ID)
	weekly(74)
	check("seat-b")
	weekly(100)
	check(a.ID)
}

func TestCodexLiteFailureBoundaries(t *testing.T) {
	const quota = `data: {"code":"credit_balance_exhausted"}`
	for _, tc := range []struct {
		name, wire string
		want       int
	}{
		{"named", "event: error\r\n" + quota + "\r\n\r\n", 1},
		{"unterminated", "event: error\n" + quota, 1},
		{"oversized", "data: " + strings.Repeat("x", maxResponseCaptureBytes+1) + quota + "\n\nevent: error\n" + quota + "\n", 1},
		{"reset name", "event: error\n\n" + quota + "\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			m := liteMeter{onFailure: func(err *codexFailure) {
				if isQuotaHardExhausted(err.Error()) {
					calls++
				}
			}}
			for wire := tc.wire; len(wire) > 0; {
				n := min(len(wire), 4093)
				m.Write([]byte(wire[:n]))
				wire = wire[n:]
			}
			m.Flush()
			if calls != tc.want || m.completed {
				t.Fatalf("denials=%d completed=%t", calls, m.completed)
			}
		})
	}
}

func TestCodexLocalFailureNoCreditRetry(t *testing.T) {
	for _, stage := range []string{"request", "read", "error-body", "parse", "write", "prelude-eof"} {
		t.Run(stage, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			p := s.Pool
			p.MarkCodexBenched("acc-2", time.Hour)
			calls := 0
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Authorization") != "Bearer test-token-1" {
					t.Error("unexpected credit request")
				}
				status := http.StatusOK
				var body io.Reader = strings.NewReader(completedCodexTestStream)
				switch stage {
				case "request":
					return nil, io.ErrClosedPipe
				case "error-body":
					status = http.StatusTooManyRequests
					fallthrough
				case "read":
					body = brokenCodexReader{}
				case "parse":
					body = strings.NewReader("data: {broken\n\n")
				case "prelude-eof":
					body = strings.NewReader("data: {\"type\":\"response.created\"}\n\n")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(body)}, nil
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
			req.Header.Set("Authorization", "Bearer "+s.APIKey)
			var w http.ResponseWriter = httptest.NewRecorder()
			if stage == "write" {
				w = &disconnectedGatewayWriter{ResponseRecorder: httptest.NewRecorder()}
			}
			s.ServeHTTP(w, req)
			if calls != 1 || p.isCoolingDown(BackendCodex, "acc-1", p.now()) || p.isCoolingDown(BackendCodex, "first", p.now()) {
				t.Fatalf("retried or cooled on %s: calls=%d", stage, calls)
			}
		})
	}
}
