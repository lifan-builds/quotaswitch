// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2027 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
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
					calls.Add(1)
					if transport != "ws" {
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
					if _, _, err := ws.ReadMessage(); err != nil {
						t.Error(err)
						return
					}
					for _, frame := range []string{delta, tc.frame} {
						if err := ws.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
							t.Error(err)
							return
						}
					}
				}))
				defer up.Close()
				s.CodexResponsesURL = up.URL
				if transport == "ws" {
					gw := httptest.NewServer(s)
					defer gw.Close()
					ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
					if err != nil {
						t.Fatal(err)
					}
					defer ws.Close()
					if resp.Header.Get("X-Quotaswitch-Account-ID") != tc.first {
						t.Fatal("wrong initial WS seat")
					}
					ws.SetReadDeadline(time.Now().Add(5 * time.Second))
					if err := ws.WriteJSON(map[string]string{"type": "response.create"}); err != nil {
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
					req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-test","stream":true}`))
					req.RemoteAddr = "127.0.0.1:5000"
					req.Header.Set("Authorization", "Bearer test-token-1")
					if transport == "lite" {
						req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "1")
					}
					rec := httptest.NewRecorder()
					s.ServeHTTP(rec, req)
					if rec.Code != 200 || rec.Body.String() != stream {
						t.Fatalf("SSE %d %q", rec.Code, rec.Body.String())
					}
				}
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
		now = now.Add(20 * time.Minute)
		weekly(pct)
	}
	p.observeCodexStreamHeadroom(buildCodexCandidate(a, true), 86, true)
	check("seat-b")
	now = now.Add(5 * time.Hour)
	weekly(85)
	check(a.ID)
	weekly(74)
	check("seat-b")
	weekly(100)
	check(a.ID)
}
