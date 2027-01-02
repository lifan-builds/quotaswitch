// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

// TestLead745NoCardGuardAllDirectRoutes verifies fail-closed enforcement across every
// direct official OpenAI API route (HTTP /v1/responses, /native/codex/responses, WS,
// /v1/chat/completions, /v1/embeddings, pinned account/auth, and /v1/routing) when an
// official org has missing proof, stale proof (>7d), or card_on_file=true, while
// preserving explicit third-party relay routing and verified-free official orgs.
func TestLead745NoCardGuardAllDirectRoutes(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name           string
		cardOnFile     bool
		noCardVerified bool
		proofAge       time.Duration
		wantAllowed    bool
	}{
		{name: "missing_proof_fails_closed", wantAllowed: false},
		{name: "stale_proof_fails_closed", noCardVerified: true, proofAge: codex.CreditNoCardProofTTL + time.Minute, wantAllowed: false},
		{name: "card_on_file_fails_closed", cardOnFile: true, wantAllowed: false},
		{name: "fresh_verified_no_card_allowed", noCardVerified: true, proofAge: time.Hour, wantAllowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var officialCalls atomic.Int32
			var relayCalls atomic.Int32
			wsUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

			officialUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				officialCalls.Add(1)
				if websocket.IsWebSocketUpgrade(r) {
					conn, err := wsUpgrader.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer conn.Close()
					_, _, _ = conn.ReadMessage()
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"ws-ok","usage":{"input_tokens":10,"output_tokens":5}}}`))
					return
				}
				if strings.HasSuffix(r.URL.Path, "/embeddings") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"object":"list","data":[{"embedding":[0.1]}],"usage":{"prompt_tokens":5,"total_tokens":5}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedCodexTestStream)
			}))
			defer officialUp.Close()

			relayUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				relayCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, completedCodexTestStream)
			}))
			defer relayUp.Close()

			tmp := t.TempDir()
			store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
			apiKey := "sk-official-guard"
			relayKey := "sk-relay-guard"
			exp := now.Add(10 * 24 * time.Hour)
			official := codex.StoredAccount{
				ID:                    "official-org",
				Name:                  "official-org",
				AuthMode:              codex.AuthModeAPIKey,
				AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
				SubscriptionExpiresAt: &exp,
				CreatedAt:             now.Add(-24 * time.Hour),
			}
			relay := codex.StoredAccount{
				ID:       "relay-org",
				Name:     "relay-org",
				AuthMode: codex.AuthModeAPIKey,
				AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &relayKey, BaseURL: relayUp.URL + "/v1", WireAPI: codex.WireAPIResponses, Models: []string{DefaultCodexModel}},
			}
			if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{official, relay}}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(official, now); err != nil {
				t.Fatal(err)
			}

			grant, used := 40.0, 0.0
			cal := codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &used}
			if tc.cardOnFile {
				v := true
				cal.CardOnFile = &v
			}
			if tc.noCardVerified {
				v := true
				cal.NoCardVerified = &v
			}
			if _, err := store.CalibrateCredit(official, cal, now.Add(-tc.proofAge)); err != nil {
				t.Fatal(err)
			}

			pool := NewPool(store, nil, nil, nil)
			pool.Now = func() time.Time { return now }
			srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
			srv.OpenAIBaseURL = officialUp.URL
			srv.CodexResponsesURL = officialUp.URL + "/v1/responses"
			gw := httptest.NewServer(srv)
			defer gw.Close()

			// 1. /v1/routing summary
			rt, _, err := pool.RoutingSummary(srv.CodexHome, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantAllowed && rt.CodexCredit == nil {
				t.Fatalf("expected CodexCredit present when verified no-card")
			}
			if !tc.wantAllowed && rt.CodexCredit != nil {
				t.Fatalf("unverified/card official org leaked into RoutingSummary: %+v", rt.CodexCredit)
			}

			// 2. Direct HTTP routes (including pinned HeaderAccount, api_key, credits_first, native HTTP, chat, embeddings)
			routes := []struct {
				path    string
				headers map[string]string
				body    string
			}{
				{"/v1/responses", map[string]string{HeaderAuth: "api_key"}, `{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`},
				{"/v1/responses", map[string]string{HeaderAuth: "credits_first", HeaderAccount: "official-org"}, `{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`},
				{nativeCodexPath + "/responses", map[string]string{"Authorization": "Bearer " + apiKey}, `{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`},
				{"/v1/chat/completions", map[string]string{HeaderAccount: "official-org"}, `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]}`},
				{"/v1/embeddings", map[string]string{HeaderAccount: "official-org"}, `{"model":"text-embedding-3-small","input":"hi"}`},
			}
			for _, rtCase := range routes {
				req := httptest.NewRequest(http.MethodPost, rtCase.path, strings.NewReader(rtCase.body))
				req.RemoteAddr = "127.0.0.1:5000"
				req.Header.Set("Authorization", "Bearer gw-secret")
				for k, v := range rtCase.headers {
					req.Header.Set(k, v)
				}
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				if tc.wantAllowed {
					if rec.Code != http.StatusOK {
						t.Fatalf("%s failed for verified org: %d %s", rtCase.path, rec.Code, rec.Body.String())
					}
				} else {
					if rec.Code == http.StatusOK && rec.Header().Get(HeaderAccount) == "official-org" {
						t.Fatalf("%s routed to blocked official-org!", rtCase.path)
					}
				}
			}

			// 3. Direct native WebSocket route
			wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
			wsHdr := http.Header{"Authorization": []string{"Bearer " + apiKey}}
			conn, resp, wsErr := websocket.DefaultDialer.Dial(wsURL, wsHdr)
			if tc.wantAllowed {
				if wsErr != nil {
					t.Fatalf("WS dial failed for verified org: %v (resp=%v)", wsErr, resp)
				}
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra"}`))
				_, _, _ = conn.ReadMessage()
				_ = conn.Close()
			} else {
				if wsErr == nil {
					_ = conn.Close()
					t.Fatalf("WS dial unexpectedly succeeded for blocked official-org")
				}
			}

			if !tc.wantAllowed && officialCalls.Load() != 0 {
				t.Fatalf("blocked official-org received %d upstream calls, want 0", officialCalls.Load())
			}

			// 4. Third-party relay remains explicitly allowed when pinned!
			relayReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`))
			relayReq.Header.Set("Authorization", "Bearer gw-secret")
			relayReq.Header.Set(HeaderAccount, "relay-org")
			relayRec := httptest.NewRecorder()
			srv.ServeHTTP(relayRec, relayReq)
			if relayRec.Code != http.StatusOK || relayCalls.Load() == 0 {
				t.Fatalf("relay-org should remain explicitly allowed: status=%d relayCalls=%d body=%s", relayRec.Code, relayCalls.Load(), relayRec.Body.String())
			}
		})
	}
}

// TestLead745WSAPIKeyMeteringReservationAndLiveFloorStop proves:
// 1. Exact-once WS API-key token & cost metering on response.completed (no double count on close).
// 2. Live mid-tunnel floor enforcement (raising floor to grant blocks Turn 2 BEFORE upstream forward & closes tunnel).
// 3. Per-turn concurrent reservation prevents overspending across simultaneous WS connections and releases cleanly on disconnect.
// 4. Partial usage on response.failed meters once and WS credit_balance_exhausted marks API org exhausted.
func TestLead745WSAPIKeyMeteringReservationAndLiveFloorStop(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	wsUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	t.Run("exact_once_metering_and_live_mid_tunnel_floor_stop", func(t *testing.T) {
		var upstreamCreates atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(payload), "response.create") {
					upstreamCreates.Add(1)
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-ws-1","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":200},"output_tokens":500}}}`))
				}
			}
		}))
		defer up.Close()

		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		apiKey := "sk-ws-meter"
		exp := now.Add(10 * 24 * time.Hour)
		acct := codex.StoredAccount{
			ID:                    "api-ws-1",
			Name:                  "api-ws-1",
			AuthMode:              codex.AuthModeAPIKey,
			AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
			SubscriptionExpiresAt: &exp,
			CreatedAt:             now.Add(-24 * time.Hour),
		}
		if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteLiveAuth(acct, now); err != nil {
			t.Fatal(err)
		}
		grant, used, floor := 10.0, 0.0, 5.0
		noCard := true
		if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{
			GrantUSD: &grant, UsedUSD: &used, SafetyFloorUSD: &floor, NoCardVerified: &noCard,
		}, now); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = nowFn
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		srv.OpenAIBaseURL = up.URL
		srv.CodexResponsesURL = up.URL + "/v1/responses"
		gw := httptest.NewServer(srv)
		defer gw.Close()

		wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + apiKey}})
		if err != nil {
			t.Fatalf("WS dial failed: %v", err)
		}
		defer conn.Close()

		// Turn 1 succeeds and meters exactly once.
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"turn 1"}`)); err != nil {
			t.Fatal(err)
		}
		_, msg, err := conn.ReadMessage()
		if err != nil || !strings.Contains(string(msg), "response.completed") {
			t.Fatalf("turn 1 read = (%q, %v)", string(msg), err)
		}
		if upstreamCreates.Load() != 1 {
			t.Fatalf("upstream creates after turn 1 = %d, want 1", upstreamCreates.Load())
		}

		ledger, err := store.LoadCreditLedger()
		if err != nil {
			t.Fatal(err)
		}
		entry, _ := ledger.Lookup(acct)
		if entry.Requests != 1 || entry.InputTokens != 1000 || entry.CachedTokens != 200 || entry.OutputTokens != 500 || entry.MeteredUSD <= 0 {
			t.Fatalf("turn 1 WS metering mismatch: %+v", entry)
		}
		pool.creditMu.Lock()
		inFlight := pool.inFlightCredit[acct.ID]
		pool.creditMu.Unlock()
		if inFlight != 0 {
			t.Fatalf("inFlightCredit after turn 1 completion = %v, want 0", inFlight)
		}

		// Operator floors the account to $10 ($0 usable) while the WS tunnel is STILL OPEN!
		floor10 := 10.0
		if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{SafetyFloorUSD: &floor10, ResetMetered: false}, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}

		// Turn 2 on the SAME open WS tunnel MUST be blocked BEFORE upstream forward and close tunnel immediately.
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"turn 2 blocked"}`)); err != nil {
			t.Fatal(err)
		}
		_, errFrame, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("expected error frame before close, got read err %v", err)
		}
		if !strings.Contains(string(errFrame), "credit_balance_exhausted") {
			t.Fatalf("expected credit_balance_exhausted frame, got %s", string(errFrame))
		}
		if _, _, closeErr := conn.ReadMessage(); closeErr == nil {
			t.Fatal("expected WS tunnel to close immediately after floor block")
		}
		if upstreamCreates.Load() != 1 {
			t.Fatalf("Turn 2 bypassed live floor enforcement! upstream creates = %d, want 1", upstreamCreates.Load())
		}

		// Closing socket MUST NOT double-count Turn 1.
		ledger2, err := store.LoadCreditLedger()
		if err != nil {
			t.Fatal(err)
		}
		entry2, _ := ledger2.Lookup(acct)
		if entry2.Requests != 1 || entry2.MeteredUSD != entry.MeteredUSD {
			t.Fatalf("double-counted WS turn on close: before=%+v after=%+v", entry, entry2)
		}
	})

	t.Run("concurrent_reservation_blocks_second_ws_and_releases_on_disconnect", func(t *testing.T) {
		turn1Arrived := make(chan struct{}, 1)
		releaseTurn1 := make(chan struct{})
		var upstreamCreates atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(payload), "response.create") {
					upstreamCreates.Add(1)
					select {
					case turn1Arrived <- struct{}{}:
					default:
					}
					select {
					case <-releaseTurn1:
					case <-time.After(2 * time.Second):
					}
					return
				}
			}
		}))
		defer up.Close()

		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		apiKey := "sk-ws-conc"
		exp := now.Add(10 * 24 * time.Hour)
		acct := codex.StoredAccount{
			ID:                    "api-ws-conc",
			Name:                  "api-ws-conc",
			AuthMode:              codex.AuthModeAPIKey,
			AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
			SubscriptionExpiresAt: &exp,
			CreatedAt:             now.Add(-24 * time.Hour),
		}
		if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteLiveAuth(acct, now); err != nil {
			t.Fatal(err)
		}
		// $0.50 usable: enough for ONE $0.35 primary reservation, NOT two concurrent ones!
		grant, used, floor := 10.0, 0.0, 9.50
		noCard := true
		if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{
			GrantUSD: &grant, UsedUSD: &used, SafetyFloorUSD: &floor, NoCardVerified: &noCard,
		}, now); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = nowFn
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		srv.OpenAIBaseURL = up.URL
		srv.CodexResponsesURL = up.URL + "/v1/responses"
		gw := httptest.NewServer(srv)
		defer gw.Close()

		wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
		wsHdr := http.Header{"Authorization": []string{"Bearer " + apiKey}}
		conn1, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if err != nil {
			t.Fatalf("conn1 dial: %v", err)
		}
		conn2, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if err != nil {
			t.Fatalf("conn2 dial: %v", err)
		}
		defer conn2.Close()

		// Conn 1 begins Turn 1 and holds the $0.35 reservation in flight.
		if err := conn1.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"c1"}`)); err != nil {
			t.Fatal(err)
		}
		<-turn1Arrived

		// Conn 2 tries to start Turn 2 concurrently -> MUST be blocked BEFORE upstream forward!
		if err := conn2.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"c2"}`)); err != nil {
			t.Fatal(err)
		}
		_, errFrame, err := conn2.ReadMessage()
		if err != nil || !strings.Contains(string(errFrame), "credit_balance_exhausted") {
			t.Fatalf("conn2 expected credit_balance_exhausted frame, got (%q, %v)", string(errFrame), err)
		}
		if upstreamCreates.Load() != 1 {
			t.Fatalf("concurrent WS bypassed reservation! upstreamCreates=%d, want 1", upstreamCreates.Load())
		}

		// Abruptly disconnect Conn 1 -> reservation MUST release cleanly to 0!
		_ = conn1.Close()
		close(releaseTurn1)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			pool.creditMu.Lock()
			inFlight := pool.inFlightCredit[acct.ID]
			pool.creditMu.Unlock()
			if inFlight == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		pool.creditMu.Lock()
		leaked := pool.inFlightCredit[acct.ID]
		pool.creditMu.Unlock()
		t.Fatalf("inFlightCredit leaked after WS disconnect: %v", leaked)
	})

	t.Run("ws_partial_usage_on_failure_and_exhaustion_marks_org", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_, _, err = conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","response":{"error":{"code":"credit_balance_exhausted","message":"Credit balance exhausted"},"usage":{"input_tokens":400,"output_tokens":100}}}`))
		}))
		defer up.Close()

		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		apiKey := "sk-ws-fail-usage"
		exp := now.Add(10 * 24 * time.Hour)
		acct := codex.StoredAccount{
			ID:                    "api-ws-fail",
			Name:                  "api-ws-fail",
			AuthMode:              codex.AuthModeAPIKey,
			AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
			SubscriptionExpiresAt: &exp,
			CreatedAt:             now.Add(-24 * time.Hour),
		}
		if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteLiveAuth(acct, now); err != nil {
			t.Fatal(err)
		}
		grant, used, floor := 10.0, 0.0, 5.0
		noCard := true
		if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{
			GrantUSD: &grant, UsedUSD: &used, SafetyFloorUSD: &floor, NoCardVerified: &noCard,
		}, now); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = nowFn
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		srv.OpenAIBaseURL = up.URL
		srv.CodexResponsesURL = up.URL + "/v1/responses"
		gw := httptest.NewServer(srv)
		defer gw.Close()

		wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + apiKey}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()

		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra"}`)); err != nil {
			t.Fatal(err)
		}
		_, _, _ = conn.ReadMessage()
		_, _, _ = conn.ReadMessage() // wait for close

		ledger, err := store.LoadCreditLedger()
		if err != nil {
			t.Fatal(err)
		}
		entry, _ := ledger.Lookup(acct)
		if !entry.Exhausted {
			t.Fatalf("expected credit_balance_exhausted WS frame to mark org exhausted: %+v", entry)
		}
		if entry.Requests != 1 || entry.InputTokens != 400 || entry.OutputTokens != 100 {
			t.Fatalf("expected partial failure usage metered once: %+v", entry)
		}
	})

	t.Run("live_mid_tunnel_proof_expiry_stops_turn_2", func(t *testing.T) {
		var upstreamCreates atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if strings.Contains(string(payload), "response.create") {
					upstreamCreates.Add(1)
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp-exp-1","usage":{"input_tokens":50,"output_tokens":20}}}`))
				}
			}
		}))
		defer up.Close()

		localNow := now
		var localClockMu sync.Mutex
		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		apiKey := "sk-ws-proof-exp"
		exp := localNow.Add(30 * 24 * time.Hour)
		acct := codex.StoredAccount{
			ID:                    "api-ws-exp",
			Name:                  "api-ws-exp",
			AuthMode:              codex.AuthModeAPIKey,
			AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
			SubscriptionExpiresAt: &exp,
			CreatedAt:             localNow.Add(-24 * time.Hour),
		}
		if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteLiveAuth(acct, localNow); err != nil {
			t.Fatal(err)
		}
		grant, used := 40.0, 0.0
		noCard := true
		if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{
			GrantUSD: &grant, UsedUSD: &used, NoCardVerified: &noCard,
		}, localNow); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = func() time.Time {
			localClockMu.Lock()
			defer localClockMu.Unlock()
			return localNow
		}
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		srv.OpenAIBaseURL = up.URL
		srv.CodexResponsesURL = up.URL + "/v1/responses"
		gw := httptest.NewServer(srv)
		defer gw.Close()

		wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
		conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": []string{"Bearer " + apiKey}})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer conn.Close()

		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra"}`)); err != nil {
			t.Fatal(err)
		}
		_, msg, err := conn.ReadMessage()
		if err != nil || !strings.Contains(string(msg), "response.completed") {
			t.Fatalf("turn 1 = (%q, %v)", string(msg), err)
		}

		// Advance clock past 7-day proof TTL while tunnel is still open!
		localClockMu.Lock()
		localNow = localNow.Add(codex.CreditNoCardProofTTL + time.Minute)
		localClockMu.Unlock()

		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra"}`)); err != nil {
			t.Fatal(err)
		}
		_, errFrame, err := conn.ReadMessage()
		if err != nil || !strings.Contains(string(errFrame), "credit_balance_exhausted") {
			t.Fatalf("expected stale-proof block on turn 2, got (%q, %v)", string(errFrame), err)
		}
		if upstreamCreates.Load() != 1 {
			t.Fatalf("stale proof bypassed live tunnel stop! upstreamCreates=%d, want 1", upstreamCreates.Load())
		}
	})
}

// TestLead745LiteTerminalUsageMetering verifies native Responses Lite (SSE body without
// text/event-stream Content-Type) meters API-key usage on response.completed and honors
// transient vs true exhaustion error classification.
func TestLead745LiteTerminalUsageMetering(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	var mode atomic.Int32 // 0=completed, 1=transient rate_limit_exceeded, 2=credit_balance_exhausted

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Deliberately omit Content-Type: text/event-stream (Lite mode).
		w.Header().Set("Content-Type", "application/octet-stream")
		switch mode.Load() {
		case 0:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"lite-1\",\"usage\":{\"input_tokens\":800,\"output_tokens\":200}}}\n\n")
		case 1:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"TPM limit reached\",\"retry_after_seconds\":25}}}\n\n")
		case 2:
			_, _ = io.WriteString(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"credit_balance_exhausted\",\"message\":\"No credits left\"}}}\n\n")
		}
	}))
	defer up.Close()

	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	apiKey := "sk-lite-api"
	exp := now.Add(10 * 24 * time.Hour)
	acct := codex.StoredAccount{
		ID:                    "api-lite",
		Name:                  "api-lite",
		AuthMode:              codex.AuthModeAPIKey,
		AuthData:              codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey},
		SubscriptionExpiresAt: &exp,
		CreatedAt:             now.Add(-24 * time.Hour),
	}
	if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(acct, now); err != nil {
		t.Fatal(err)
	}
	grant, used := 40.0, 0.0
	noCard := true
	if _, err := store.CalibrateCredit(acct, codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &used, NoCardVerified: &noCard}, now); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
	srv.OpenAIBaseURL = up.URL
	srv.CodexResponsesURL = up.URL + "/v1/responses"

	sendLite := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"hi"}`))
		req.RemoteAddr = "127.0.0.1:5000"
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "1")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Lite response.completed meters API-key usage.
	mode.Store(0)
	if rec := sendLite(); rec.Code != http.StatusOK {
		t.Fatalf("lite completed failed: %d %s", rec.Code, rec.Body.String())
	}
	ledger, _ := store.LoadCreditLedger()
	entry, _ := ledger.Lookup(acct)
	if entry.Requests != 1 || entry.InputTokens != 800 || entry.OutputTokens != 200 || entry.MeteredUSD <= 0 {
		t.Fatalf("lite terminal usage not metered: %+v", entry)
	}

	// 2. Lite transient rate_limit_exceeded applies short cooldown (25s) and NEVER exhausts API org.
	mode.Store(1)
	_ = sendLite()
	ledger, _ = store.LoadCreditLedger()
	entry, _ = ledger.Lookup(acct)
	if entry.Exhausted {
		t.Fatalf("transient Lite rate_limit_exceeded exhausted API org: %+v", entry)
	}
	if !pool.isCoolingDown(BackendCodex, acct.ID, now.Add(20*time.Second)) {
		t.Fatal("expected 25s Retry-After cooldown at +20s")
	}
	if pool.isCoolingDown(BackendCodex, acct.ID, now.Add(30*time.Second)) {
		t.Fatal("expected 25s Retry-After cooldown expired by +30s")
	}

	// 3. Lite credit_balance_exhausted marks API org exhausted.
	now = now.Add(35 * time.Second)
	mode.Store(2)
	_ = sendLite()
	ledger, _ = store.LoadCreditLedger()
	entry, _ = ledger.Lookup(acct)
	if !entry.Exhausted {
		t.Fatalf("expected Lite credit_balance_exhausted to mark API org exhausted: %+v", entry)
	}
}

// TestLead745ErrorClassificationMatrixHTTPWSSSELite covers the Lead 745 e16355 directive:
//   - Transient rate_limit_exceeded / TPM / RPM / generic 429: short cooldown only (Retry-After
//     seconds & HTTP-date or progressive 15-60s), rotates healthy peer, never long-benches,
//     disables pool, or exhausts API org.
//   - Benign WS 60m websocket_connection_limit_reached & normal close: zero penalty, immediate
//     reconnect on same healthy seat without replaying committed output.
//   - True exhaustion (usage_limit_reached/exceeded, insufficient_quota, credit_balance_exhausted):
//     distinguished from throttling even with HTTP 429; OAuth bench capped to observed resets_at,
//     unknown reset uses bounded 30m bench + 5m recheck auto-recovery; admin gates never relaxed.
func TestLead745ErrorClassificationMatrixHTTPWSSSELite(t *testing.T) {
	t.Run("transient_retry_after_seconds_date_and_progressive_15_to_60s", func(t *testing.T) {
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		wsA := "ws-ra-a"
		apiKey := "sk-ra-api"
		exp := now.Add(10 * 24 * time.Hour)
		oauthAcct := codex.StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA}}
		apiAcct := codex.StoredAccount{ID: "api-a", Name: "api-a", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &apiKey}, SubscriptionExpiresAt: &exp, CreatedAt: now.Add(-time.Hour)}
		if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{oauthAcct, apiAcct}}); err != nil {
			t.Fatal(err)
		}
		grant, used := 40.0, 0.0
		noCard := true
		if _, err := store.CalibrateCredit(apiAcct, codex.CreditCalibration{GrantUSD: &grant, UsedUSD: &used, NoCardVerified: &noCard}, now); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = func() time.Time { return now }
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")

		// 1. Numeric Retry-After: 42s
		srv.coolCodexCandidate(CodexCandidate{ID: "seat-a", AuthMode: codex.AuthModeChatGPT, Account: oauthAcct}, 429, &codexFailure{
			status: 429, retryAfter: "42", message: "HTTP 429: rate_limit_exceeded",
		})
		if _, benched := pool.CodexBenchedUntil("seat-a"); benched {
			t.Fatal("transient Retry-After 42s must not bench OAuth seat")
		}
		if !pool.isCodexTransientRateLimited("seat-a", now.Add(40*time.Second)) || pool.isCodexTransientRateLimited("seat-a", now.Add(43*time.Second)) {
			t.Fatal("did not honor numeric Retry-After=42s")
		}

		// 2. HTTP-date Retry-After: +90s on verified-free API org -> never exhausts org!
		httpDate := now.Add(90 * time.Second).UTC().Format(http.TimeFormat)
		srv.coolCodexCandidate(CodexCandidate{ID: "api-a", AuthMode: codex.AuthModeAPIKey, Account: apiAcct}, 429, &codexFailure{
			status: 429, retryAfter: httpDate, message: "HTTP 429: TPM limit exceeded",
		})
		ledger, _ := store.LoadCreditLedger()
		if entry, _ := ledger.Lookup(apiAcct); entry.Exhausted {
			t.Fatal("transient TPM 429 must never mark verified-free API org exhausted")
		}
		if !pool.isCoolingDown(BackendCodex, "api-a", now.Add(85*time.Second)) || pool.isCoolingDown(BackendCodex, "api-a", now.Add(95*time.Second)) {
			t.Fatal("did not honor HTTP-date Retry-After=+90s on API org")
		}

		// 3. Progressive 15s -> 30s -> 60s when Retry-After is absent (generic 429).
		now = now.Add(5 * time.Minute)
		for i, want := range []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second, 60 * time.Second} {
			srv.coolCodexCandidate(CodexCandidate{ID: "seat-a", AuthMode: codex.AuthModeChatGPT, Account: oauthAcct}, 429, &codexFailure{
				status: 429, message: "HTTP 429",
			})
			if !pool.isCodexTransientRateLimited("seat-a", now.Add(want-time.Second)) {
				t.Fatalf("burst %d: expected cooldown active at %v", i+1, want-time.Second)
			}
			if pool.isCodexTransientRateLimited("seat-a", now.Add(want+time.Second)) {
				t.Fatalf("burst %d: expected cooldown expired at %v", i+1, want+time.Second)
			}
			now = now.Add(want + 2*time.Second)
		}
		if _, status := store.OAuthGate(now); status != codex.OAuthPoolStatusFull {
			t.Fatalf("progressive generic 429 disabled OAuth pool: %q", status)
		}
	})

	t.Run("benign_ws_60m_limit_zero_penalty_and_no_replay_after_committed_output", func(t *testing.T) {
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		wsUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var connCount atomic.Int32
		var turnsReceived atomic.Int32

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			c := connCount.Add(1)
			_, _, err = conn.ReadMessage()
			if err != nil {
				return
			}
			turnsReceived.Add(1)
			if c == 1 {
				// Emit committed output delta, then 60m benign WS connection limit close.
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"partial-output"}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"code":"websocket_connection_limit_reached","message":"Sessions are limited to 60 minutes. Please reconnect."}}`))
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"reconnect-ok"}}`))
		}))
		defer up.Close()

		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		wsA := "ws-benign-a"
		activeID := "seat-a"
		acct := codex.StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA}}
		if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: []codex.StoredAccount{acct}}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteLiveAuth(acct, now); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = func() time.Time { return now }
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		srv.CodexResponsesURL = up.URL + "/responses"
		gw := httptest.NewServer(srv)
		defer gw.Close()

		wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
		wsHdr := http.Header{"Authorization": []string{"Bearer tok-a"}}
		conn1, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn1.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"turn 1"}`))
		_, f1, _ := conn1.ReadMessage()
		_, f2, _ := conn1.ReadMessage()
		_, _, closeErr := conn1.ReadMessage()
		_ = conn1.Close()

		if !strings.Contains(string(f1), "partial-output") || !strings.Contains(string(f2), "websocket_connection_limit_reached") || closeErr == nil {
			t.Fatalf("unexpected WS frames: f1=%q f2=%q closeErr=%v", string(f1), string(f2), closeErr)
		}
		// Zero penalty: not benched, not rate-limited, not cooled down, pool stays full, NO replay!
		if until, benched := pool.CodexBenchedUntil("seat-a"); benched {
			t.Fatalf("60m WS limit falsely benched seat-a until %v", until)
		}
		if pool.isCodexTransientRateLimited("seat-a", now) || pool.isCoolingDown(BackendCodex, "seat-a", now) {
			t.Fatal("60m WS limit applied unexpected cooldown")
		}
		if turnsReceived.Load() != 1 {
			t.Fatalf("gateway replayed committed turn on 60m close! turnsReceived=%d, want 1", turnsReceived.Load())
		}

		// Immediate reconnect on the SAME healthy seat succeeds immediately.
		conn2, _, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if err != nil {
			t.Fatalf("immediate reconnect failed: %v", err)
		}
		defer conn2.Close()
		_ = conn2.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"turn 2"}`))
		_, okFrame, err := conn2.ReadMessage()
		if err != nil || !strings.Contains(string(okFrame), "reconnect-ok") {
			t.Fatalf("reconnect turn failed: (%q, %v)", string(okFrame), err)
		}
	})

	t.Run("unknown_reset_bounded_recheck_auto_recovers_and_admin_gate_never_relaxed", func(t *testing.T) {
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		var usageCalls atomic.Int32
		usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			usageCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// Fresh /wham/usage confirms reset occurred (remaining 92%).
			_, _ = io.WriteString(w, `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":8,"limit_window_seconds":18000,"reset_at":1798910000},"secondary_window":{"used_percent":20,"limit_window_seconds":604800,"reset_at":1799400000}}}`)
		}))
		defer usageSrv.Close()

		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		wsA := "ws-unk-a"
		acct := codex.StoredAccount{ID: "seat-a", Name: "seat-a", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA}}
		if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = func() time.Time { return now }
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		usageClient := codex.NewUsageClient()
		usageClient.UsageURL = usageSrv.URL + "/wham/usage"
		usageClient.Now = func() time.Time { return now }

		// Explicit usage_limit_exceeded with NO resets_at -> bounded 30m bench (NOT 6h!).
		srv.coolCodexCandidate(CodexCandidate{ID: "seat-a", AuthMode: codex.AuthModeChatGPT, Account: acct}, 429, &codexFailure{
			status: 429, exhausted: true, message: "HTTP 429: usage_limit_exceeded",
		})
		until, benched := pool.CodexBenchedUntil("seat-a")
		if !benched || until.Sub(now) != unknownResetBenchDuration {
			t.Fatalf("unknown reset bench = (%v, %t), want bounded %v (never 6h)", until.Sub(now), benched, unknownResetBenchDuration)
		}

		// After 5m recheck interval, sampler probes fresh /wham/usage and auto-recovers!
		now = now.Add(unknownResetRecheckInterval + time.Second)
		pool.recheckCodexBench(t.Context(), usageClient, acct)
		if _, stillBenched := pool.CodexBenchedUntil("seat-a"); stillBenched {
			t.Fatal("seat-a remained benched after verified /wham/usage recovery")
		}

		// Admin gate (downgrade / ban_wave) MUST NEVER be relaxed or probed!
		srv.coolCodexCandidate(CodexCandidate{ID: "seat-a", AuthMode: codex.AuthModeChatGPT, Account: acct}, 429, &codexFailure{
			status: 429, exhausted: true, message: "HTTP 429: usage_limit_exceeded",
		})
		adminGate := &codex.OAuthPoolGate{}
		adminGate.Disable(now, now.Add(72*time.Hour), "ban_wave_admin_hold", "admin")
		if err := store.SaveOAuthPoolGate(adminGate); err != nil {
			t.Fatal(err)
		}
		beforeCalls := usageCalls.Load()
		now = now.Add(unknownResetRecheckInterval + time.Second)
		pool.recheckCodexBench(t.Context(), usageClient, acct)
		if _, stillBenched := pool.CodexBenchedUntil("seat-a"); !stillBenched {
			t.Fatal("admin-disabled gate must NEVER auto-unbench")
		}
		if usageCalls.Load() != beforeCalls {
			t.Fatalf("recheckCodexBench probed upstream while admin gate disabled! calls=%d->%d", beforeCalls, usageCalls.Load())
		}
	})

	t.Run("ws_handshake_transient_429_rotates_without_benching_and_explicit_exhaustion_benches_to_reset", func(t *testing.T) {
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
		wsUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		var mode atomic.Int32 // 0=seat-a transient 429 with Retry-After:30, 1=seat-a explicit usage_limit_reached resets_in=1500
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer tok-a" {
				if mode.Load() == 0 {
					w.Header().Set("Retry-After", "30")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"RPM limit exceeded"}}`)
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"code":"usage_limit_reached","message":"Usage limit reached","resets_in_seconds":1500}}`)
				return
			}
			conn, err := wsUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			_, _, _ = conn.ReadMessage()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"ws-b-ok"}}`))
		}))
		defer up.Close()

		tmp := t.TempDir()
		store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
		wsA, wsB := "ws-hs-a", "ws-hs-b"
		activeID := "seat-a"
		accounts := []codex.StoredAccount{
			{ID: "seat-a", Name: "seat-a", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-a", RefreshToken: "ref-a", AccountID: &wsA}},
			{ID: "seat-b", Name: "seat-b", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-b", RefreshToken: "ref-b", AccountID: &wsB}},
		}
		if err := store.Save(&codex.AccountsStore{ActiveAccountID: &activeID, Accounts: accounts}); err != nil {
			t.Fatal(err)
		}
		if err := store.WriteLiveAuth(accounts[0], now); err != nil {
			t.Fatal(err)
		}

		pool := NewPool(store, nil, nil, nil)
		pool.Now = func() time.Time { return now }
		pool.UpdateCodexSeatHeadroom("seat-a", 90, true)
		pool.UpdateCodexSeatHeadroom("seat-b", 70, true)
		srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")
		srv.CodexResponsesURL = up.URL + "/responses"
		gw := httptest.NewServer(srv)
		defer gw.Close()

		wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
		wsHdr := http.Header{"Authorization": []string{"Bearer tok-a"}}

		// 1. Transient WS handshake 429 rotates to seat-b with 30s short cooldown and NO bench.
		mode.Store(0)
		conn1, resp1, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if err != nil {
			t.Fatalf("ws failover dial failed: %v", err)
		}
		if resp1.Header.Get("X-Quotaswitch-Account-ID") != "seat-b" {
			t.Fatalf("expected failover to seat-b, got %q", resp1.Header.Get("X-Quotaswitch-Account-ID"))
		}
		_ = conn1.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"gpt-6.3-astra"}`))
		_, _, _ = conn1.ReadMessage()
		_ = conn1.Close()

		if until, benched := pool.CodexBenchedUntil("seat-a"); benched {
			t.Fatalf("WS handshake transient 429 falsely benched seat-a until %v", until)
		}
		if !pool.isCodexTransientRateLimited("seat-a", now.Add(25*time.Second)) || pool.isCodexTransientRateLimited("seat-a", now.Add(35*time.Second)) {
			t.Fatal("WS handshake transient 429 did not honor Retry-After: 30")
		}

		// 2. Explicit WS handshake usage_limit_reached benches seat-a strictly to observed 1500s (25m), NOT 6h.
		now = now.Add(40 * time.Second)
		pool.mu.Lock()
		pool.preferredCodex = "seat-a"
		pool.mu.Unlock()
		mode.Store(1)
		conn2, resp2, err := websocket.DefaultDialer.Dial(wsURL, wsHdr)
		if err != nil {
			t.Fatalf("ws exhaustion failover dial failed: %v", err)
		}
		if resp2.Header.Get("X-Quotaswitch-Account-ID") != "seat-b" {
			t.Fatalf("expected exhaustion failover to seat-b, got %q", resp2.Header.Get("X-Quotaswitch-Account-ID"))
		}
		_ = conn2.Close()

		until, benched := pool.CodexBenchedUntil("seat-a")
		if !benched || until.Sub(now) != 25*time.Minute {
			t.Fatalf("WS handshake explicit exhaustion bench = (%v, %t), want exact 25m", until.Sub(now), benched)
		}
	})
}

// TestLead745WeeklyOnlySeatMissingFiveHourClassification verifies a weekly-only seat
// (missing five_hour window, e.g. prolite/business) stays tier 1 behind known-5h tier 2
// seats, drops to tier 0 on weekly-drop pressure, never infers unlimited 5h quota on
// explicit exhaustion, and takes zero penalty on benign 60m WS limit closes.
func TestLead745WeeklyOnlySeatMissingFiveHourClassification(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	tmp := t.TempDir()
	store := codex.NewStore(filepath.Join(tmp, "switcher"), filepath.Join(tmp, "codex"))
	ws1, ws2 := "ws-known-5h", "ws-weekly-only"
	known5h := codex.StoredAccount{ID: "seat-5h", Name: "seat-5h", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-5h", RefreshToken: "ref-5h", AccountID: &ws1}}
	weeklyOnly := codex.StoredAccount{ID: "seat-weekly", Name: "seat-weekly", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-wk", RefreshToken: "ref-wk", AccountID: &ws2}}
	if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{weeklyOnly, known5h}}); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	srv := NewServer(pool, filepath.Join(tmp, "codex"), "gw-secret")

	// Weekly-only seat has 85% weekly (missing 5h window), known-5h seat has 70%.
	// Known-5h seat (tier 2) MUST rank ahead of weekly-only seat (tier 1).
	pool.UpdateCodexSeatHeadroom("seat-5h", 70, true)
	pool.UpdateCodexSeatHeadroom("seat-weekly", 85, false)

	cands, err := pool.CodexCandidatesForTier("", "oauth", TierPrimary)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 2 || cands[0].ID != "seat-5h" || cands[1].ID != "seat-weekly" {
		t.Fatalf("ranking = %v, want [seat-5h, seat-weekly]", []string{cands[0].ID, cands[1].ID})
	}

	// Explicit usage_limit_reached on weekly-only seat MUST bench (never infer unlimited 5h quota from missing field!).
	srv.coolCodexCandidate(CodexCandidate{ID: "seat-weekly", AuthMode: codex.AuthModeChatGPT, Account: weeklyOnly}, 429, &codexFailure{
		status: 429, exhausted: true, resetsIn: 1800, message: "HTTP 429: usage_limit_reached",
	})
	until, benched := pool.CodexBenchedUntil("seat-weekly")
	if !benched || until.Sub(now) != 30*time.Minute {
		t.Fatalf("weekly-only explicit exhaustion bench = (%v, %t), want 30m", until.Sub(now), benched)
	}

	// After unbenching, weekly-drop pressure (>=10% drop) demotes weekly-only seat to tier 0,
	// and benign 60m WS connection limit close inflicts ZERO penalty.
	now = now.Add(31 * time.Minute)
	if _, still := pool.CodexBenchedUntil("seat-weekly"); still {
		t.Fatal("seat-weekly should have unbenched after 30m")
	}
	pool.UpdateCodexSeatHeadroom("seat-weekly", 85, false)
	now = now.Add(time.Minute)
	pool.UpdateCodexSeatHeadroom("seat-weekly", 74, false)
	e, ok := pool.seatHeadroomEntry(BackendCodex, "seat-weekly")
	if !ok || e.codexTier() != 0 {
		t.Fatalf("weekly-only seat under >=10%% weekly drop = (ok=%t tier=%d), want (true, 0)", ok, e.codexTier())
	}
	srv.observeCodexStreamFailure(CodexCandidate{ID: "seat-weekly", AuthMode: codex.AuthModeChatGPT, Account: weeklyOnly}, &codexFailure{
		benign: true, message: "websocket_connection_limit_reached: Sessions are limited to 60 minutes",
	})
	if _, still := pool.CodexBenchedUntil("seat-weekly"); still {
		t.Fatal("benign 60m WS close falsely benched weekly-only seat")
	}
	if pool.isCodexTransientRateLimited("seat-weekly", now) || pool.isCoolingDown(BackendCodex, "seat-weekly", now) {
		t.Fatal("benign 60m WS close applied cooldown to weekly-only seat")
	}
}

func TestReview741NoCardIdentityRelayAndPlatformGuards(t *testing.T) {
	t.Run("identity_binding_and_stale_ws_credential", func(t *testing.T) {
		for _, mode := range []string{"key", "org", "removed", "reverified_new_key_blocks_old_ws", "alias"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				p := s.Pool
				d, err := p.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := d.ByID("first")
				old := *a
				v := "synthetic-replacement"
				switch mode {
				case "key", "reverified_new_key_blocks_old_ws":
					a.AuthData.Key = &v
				case "org":
					a.AuthData.AccountID = &v
				case "alias":
					a.Name = v
				case "removed":
					var kept []codex.StoredAccount
					for _, row := range d.Accounts {
						if row.ID != old.ID {
							kept = append(kept, row)
						}
					}
					d.Accounts = kept
				}
				if err := p.CodexStore.Save(d); err != nil {
					t.Fatal(err)
				}
				if mode == "reverified_new_key_blocks_old_ws" {
					noCard := true
					if _, err := p.CodexStore.CalibrateCredit(*a, codex.CreditCalibration{NoCardVerified: &noCard}, p.now()); err != nil {
						t.Fatal(err)
					}
				}
				candidates, _ := p.OpenAIAPIKeyCandidatesWithReserve("first", 0.5)
				r, allowed := p.reserveAPIKeyCredit(old, 0.5, true)
				defer r.Release()
				wantOldAllowed := mode == "alias"
				if allowed != wantOldAllowed {
					t.Fatalf("mode=%s old WS credential allowed=%v, want %v", mode, allowed, wantOldAllowed)
				}
				if (mode == "key" || mode == "org" || mode == "removed") && len(candidates) != 0 {
					t.Fatalf("mode=%s pinned candidates=%d, want 0", mode, len(candidates))
				}
				if mode == "reverified_new_key_blocks_old_ws" && len(candidates) != 1 {
					t.Fatalf("reverified replacement key should be selectable as fresh candidate, got %d", len(candidates))
				}
			})
		}
	})

	t.Run("official_hosts_never_exempted_as_relay", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			base      string
			wantAllow bool
		}{
			{"stored_official", "https://api.openai.com/v1", false},
			{"qualified_official_dot", "https://api.openai.com./v1", false},
			{"real_relay", "https://relay.invalid/v1", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				p := s.Pool
				d, err := p.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := d.ByID("unknown")
				a.AuthData.BaseURL = tc.base
				if err := p.CodexStore.Save(d); err != nil {
					t.Fatal(err)
				}
				cands, _ := p.OpenAIAPIKeyCandidatesWithReserve(a.ID, 0.05)
				r, ok := p.reserveAPIKeyCredit(*a, 0.05, false)
				defer r.Release()
				if (ok && len(cands) > 0) != tc.wantAllow {
					t.Fatalf("%s: allowed=%t cands=%d, wantAllow=%t", tc.name, ok, len(cands), tc.wantAllow)
				}
			})
		}
	})

	t.Run("platform_transport_no_failover_org_stripped_retry_after_honored", func(t *testing.T) {
		for _, mode := range []string{"transport", "orgHeader", "rateLimit"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				calls := 0
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if mode == "transport" {
						return nil, io.ErrClosedPipe
					}
					if mode == "orgHeader" && (r.Header.Get("OpenAI-Organization") != "" || r.Header.Get("OpenAI-Project") != "") {
						t.Errorf("forwarded billing override headers org=%q proj=%q", r.Header.Get("OpenAI-Organization"), r.Header.Get("OpenAI-Project"))
					}
					if mode == "rateLimit" {
						return &http.Response{
							StatusCode: http.StatusTooManyRequests,
							Header:     http.Header{"Retry-After": {"38"}},
							Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"rate_limit_exceeded"}}`)),
						}, nil
					}
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":10}}`))}, nil
				})
				run := func() *httptest.ResponseRecorder {
					req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`))
					req.Header.Set("Authorization", "Bearer "+s.APIKey)
					req.Header.Set("OpenAI-Organization", "org-caller")
					req.Header.Set("OpenAI-Project", "proj-caller")
					if mode != "transport" {
						req.Header.Set(HeaderAccount, "first")
					}
					rec := httptest.NewRecorder()
					s.ServeHTTP(rec, req)
					return rec
				}
				rec1 := run()
				if mode == "rateLimit" {
					rec2 := run()
					if rec2.Code != http.StatusTooManyRequests || rec2.Header().Get("Retry-After") == "" {
						t.Fatalf("second pinned call during Retry-After: status=%d retry-after=%q", rec2.Code, rec2.Header().Get("Retry-After"))
					}
				}
				if mode == "transport" && rec1.Code != http.StatusBadGateway {
					t.Fatalf("transport error status=%d, want 502", rec1.Code)
				}
				if calls != 1 {
					t.Fatalf("mode=%s upstream calls=%d, want 1", mode, calls)
				}
			})
		}
	})
}

func TestReview741WSOverlappingBinaryDisconnectAndOAuthGuards(t *testing.T) {
	t.Run("overlapping_out_of_order_duplicate_and_partial_error", func(t *testing.T) {
		s := nativeCreditServer(t, 7, availableWeeklyQuota)
		p := s.Pool
		p.UpdateCodexSeatHeadroom("acc-1", 0, true)
		p.UpdateCodexSeatHeadroom("acc-2", 0, true)
		d, err := p.CodexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		a := *d.ByID("first")
		floor := 8.55 // 9.55 grant -> exactly $1.00 usable = 2 independent $0.50 reserves
		if _, err := p.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, p.now()); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		bothArrived := make(chan struct{})
		releaseReplies := make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			_ = ws.SetReadDeadline(time.Now().Add(4 * time.Second))
			for i := 0; i < 2; i++ {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
				calls.Add(1)
			}
			close(bothArrived)
			<-releaseReplies
			// Bind resp_1 and resp_2, complete resp_2 FIRST, send duplicate resp_2, then fail resp_1 with partial usage.
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_1"}}`))
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_2"}}`))
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":100,"output_tokens":50}}}`))
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":100,"output_tokens":50}}}`))
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.failed","response":{"id":"resp_1","error":{"code":"server_error"},"usage":{"input_tokens":40,"output_tokens":10}}}`))
			// Now accept sequential Turn 3 after Turn 1 & 2 settled.
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
			calls.Add(1)
			_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_3","usage":{"input_tokens":20,"output_tokens":5}}}`))
		}))
		defer up.Close()
		s.CodexResponsesURL = up.URL
		gw := httptest.NewServer(s)
		defer gw.Close()

		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))

		// Send 3 overlapping creates: first 2 admitted, 3rd denied without releasing 1 or 2!
		for i := 0; i < 3; i++ {
			if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"turn"}`)); err != nil {
				t.Fatal(err)
			}
		}
		<-bothArrived
		_, errFrame, err := c.ReadMessage()
		if err != nil || !strings.Contains(string(errFrame), "credit_balance_exhausted") {
			t.Fatalf("3rd overlapping create expected credit_balance_exhausted, got (%q, %v)", string(errFrame), err)
		}
		if calls.Load() != 2 {
			t.Fatalf("upstream calls during overlap = %d, want 2", calls.Load())
		}
		close(releaseReplies)
		// Drain the 5 server events (2 created, 2 completed for resp_2, 1 failed for resp_1).
		for i := 0; i < 5; i++ {
			if _, _, err := c.ReadMessage(); err != nil {
				t.Fatalf("read event %d: %v", i, err)
			}
		}
		// Sequential Turn 3 must now succeed on the same tunnel.
		if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"turn3"}`)); err != nil {
			t.Fatal(err)
		}
		_, msg3, err := c.ReadMessage()
		if err != nil || !strings.Contains(string(msg3), "resp_3") {
			t.Fatalf("turn 3 read = (%q, %v)", string(msg3), err)
		}
		_ = c.Close()

		ledger, err := p.CodexStore.LoadCreditLedger()
		if err != nil {
			t.Fatal(err)
		}
		e, _ := ledger.Lookup(a)
		if calls.Load() != 3 || e.Requests != 3 || e.InputTokens != 160 || e.OutputTokens != 65 {
			t.Fatalf("exact-once metering mismatch: calls=%d entry=%+v", calls.Load(), e)
		}
	})

	t.Run("binary_non_json_and_floor_and_disconnect_after_output", func(t *testing.T) {
		for _, mode := range []string{"binaryFloor", "binaryOpaque", "disconnectedAfterOutput"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				p := s.Pool
				p.UpdateCodexSeatHeadroom("acc-1", 0, true)
				p.UpdateCodexSeatHeadroom("acc-2", 0, true)
				d, err := p.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				f := 9.05
				if _, err := p.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &f}, p.now()); err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ws, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer ws.Close()
					_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
					if _, _, err := ws.ReadMessage(); err != nil {
						return
					}
					calls.Add(1)
					if mode == "disconnectedAfterOutput" {
						_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","delta":"hello world"}`))
						return
					}
				}))
				defer up.Close()
				s.CodexResponsesURL = up.URL
				gw := httptest.NewServer(s)
				defer gw.Close()
				c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
				switch mode {
				case "binaryFloor":
					fHigh := 9.55
					if _, err := p.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &fHigh}, p.now()); err != nil {
						t.Fatal(err)
					}
					_ = c.WriteMessage(websocket.BinaryMessage, []byte(`{"type":"response.create","input":"hello"}`))
				case "binaryOpaque":
					_ = c.WriteMessage(websocket.BinaryMessage, []byte{0x00, 0xff, 0x01, 0x02})
				case "disconnectedAfterOutput":
					_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"hello"}`))
				}
				for {
					if _, _, err := c.ReadMessage(); err != nil {
						break
					}
				}
				ledger, err := p.CodexStore.LoadCreditLedger()
				if err != nil {
					t.Fatal(err)
				}
				e, _ := ledger.Lookup(a)
				if mode == "disconnectedAfterOutput" {
					if calls.Load() != 1 || e.Requests != 1 || e.OutputTokens == 0 || e.MeteredUSD <= 0 {
						t.Fatalf("disconnectedAfterOutput: calls=%d entry=%+v", calls.Load(), e)
					}
				} else if calls.Load() != 0 || e.Requests != 0 {
					t.Fatalf("%s: calls=%d requests=%d, want 0", mode, calls.Load(), e.Requests)
				}
			})
		}
	})

	t.Run("oauth_throttled_benched_mid_tunnel_and_mixed_reset_precedence", func(t *testing.T) {
		for _, mode := range []string{"throttled", "benchDuringTunnel", "mixedReset"} {
			t.Run(mode, func(t *testing.T) {
				now := time.Now().UTC()
				var calls atomic.Int32
				s, p, _ := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, func(w http.ResponseWriter, r *http.Request) {
					c, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer c.Close()
					if _, _, err := c.ReadMessage(); err == nil {
						calls.Add(1)
						_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"a"}}`))
					}
				})
				p.MarkCodexBenched("seat-b", time.Hour)
				cand, err := p.CodexCandidatesWithMode("seat-a", "oauth")
				if err != nil {
					t.Fatal(err)
				}
				fail := &codexFailure{message: "usage_limit_reached", status: 429, exhausted: true, resetsIn: 1500, retryAfter: "10"}
				if mode == "mixedReset" {
					s.coolCodexCandidate(cand[0], 429, fail)
					until, _ := p.CodexBenchedUntil("seat-a")
					if until.Sub(now) != 1500*time.Second {
						t.Fatalf("mixedReset bench=%s, want 1500s", until.Sub(now))
					}
					return
				}
				if mode == "throttled" {
					s.coolCodexCandidate(cand[0], 429, &codexFailure{message: "rate_limit_exceeded", status: 429, retryAfter: "38"})
				}
				gw := httptest.NewServer(s)
				defer gw.Close()
				c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer tok-a"}, HeaderAuth: {"oauth"}})
				if err != nil {
					if mode == "throttled" {
						return
					}
					t.Fatal(err)
				}
				defer c.Close()
				if mode == "benchDuringTunnel" {
					s.coolCodexCandidate(cand[0], 429, fail)
				}
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"test"}`))
				_, _, _ = c.ReadMessage()
				if calls.Load() != 0 {
					t.Fatalf("mode=%s upstream creates=%d, want 0", mode, calls.Load())
				}
			})
		}
	})
}

func TestReview741HTTPBoundingExhaustionReservationAndStreamPressure(t *testing.T) {
	t.Run("uncapped_turn_injects_budget_bound_max_output_tokens", func(t *testing.T) {
		s := nativeCreditServer(t, 7, availableWeeklyQuota)
		p := s.Pool
		d, err := p.CodexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		a := *d.ByID("first")
		f := 9.05 // $0.50 usable
		if _, err := p.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &f}, p.now()); err != nil {
			t.Fatal(err)
		}
		var gotMaxOut int
		s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
			var body struct {
				MaxOutputTokens int `json:"max_output_tokens"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			gotMaxOut = body.MaxOutputTokens
			// Cap-honoring upstream stops at gotMaxOut tokens.
			outTok := min(16000, gotMaxOut)
			sse := "data: " + `{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":` + strconvItoa(outTok) + `}}}` + "\n\n"
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"hello"}`))
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
		req.Header.Set(HeaderAccount, a.Name)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		if gotMaxOut <= 0 || gotMaxOut > 12500 {
			t.Fatalf("injected max_output_tokens=%d, want in (0, 12500]", gotMaxOut)
		}
		ledger, err := p.CodexStore.LoadCreditLedger()
		if err != nil {
			t.Fatal(err)
		}
		e, _ := ledger.Lookup(a)
		if e.MeteredUSD <= 0 || e.MeteredUSD > 0.50 {
			t.Fatalf("MeteredUSD=%f, want in (0, 0.50]", e.MeteredUSD)
		}
	})

	t.Run("http_message429_failedJSON_noUsageFailure_and_tpm_precedence", func(t *testing.T) {
		e := codexEventFailure(map[string]any{"error": map[string]any{
			"code":                "rate_limit_exceeded",
			"message":             "Tokens per minute exceeded. See your usage limits.",
			"retry_after_seconds": float64(15),
		}}, "error")
		if isCodexTrueExhaustion(e) {
			t.Fatal("explicit TPM rate_limit_exceeded must not be treated as hard exhaustion")
		}
		for _, mode := range []string{"message429", "failedJSON", "noUsageFailure"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				p := s.Pool
				d, err := p.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				f := 9.05
				if _, err := p.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &f}, p.now()); err != nil {
					t.Fatal(err)
				}
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					switch mode {
					case "message429":
						return &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"Quota exceeded. Check your plan and billing details."}}`))}, nil
					case "failedJSON":
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"status":"failed","error":{"code":"insufficient_quota"},"usage":{"input_tokens":100,"output_tokens":50}}`))}, nil
					default:
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\"}}}\n\n"))}, nil
					}
				})
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"hello"}`))
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				req.Header.Set(HeaderAccount, a.Name)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				ledger, err := p.CodexStore.LoadCreditLedger()
				if err != nil {
					t.Fatal(err)
				}
				entry, _ := ledger.Lookup(a)
				if mode == "noUsageFailure" {
					if entry.MeteredUSD <= 0 {
						t.Fatalf("noUsageFailure MeteredUSD=%f, want > 0", entry.MeteredUSD)
					}
				} else if !entry.Exhausted {
					t.Fatalf("%s did not mark account exhausted", mode)
				}
			})
		}
	})

	t.Run("reservation_twoPools_writeFailure_and_doubleComplete", func(t *testing.T) {
		for _, mode := range []string{"twoPools", "writeFailure", "doubleComplete"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				p := s.Pool
				d, err := p.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				f := 9.05
				if _, err := p.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &f}, p.now()); err != nil {
					t.Fatal(err)
				}
				r, ok := p.reserveAPIKeyCredit(a, 0.50, true)
				if !ok {
					t.Fatal("initial reserve failed")
				}
				defer r.Release()
				p2 := p
				if mode == "twoPools" {
					p2 = NewPool(p.CodexStore, nil, nil, nil)
					p2.Now = p.Now
				}
				delta := codex.CreditCallDelta{Requests: 1, CostUSD: 0.20}
				if mode == "writeFailure" {
					lock := filepath.Join(p.CodexStore.SwitcherDir, "credit_ledger.lock")
					if err := os.Rename(lock, lock+".saved"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(lock, 0700); err != nil {
						t.Fatal(err)
					}
					r.Complete(delta)
				}
				if mode == "doubleComplete" {
					r.Complete(delta)
					r.Complete(delta)
					ledger, err := p.CodexStore.LoadCreditLedger()
					if err != nil {
						t.Fatal(err)
					}
					e, _ := ledger.Lookup(a)
					if e.Requests != 1 {
						t.Fatalf("doubleComplete requests=%d, want 1", e.Requests)
					}
					return
				}
				r2, ok := p2.reserveAPIKeyCredit(a, 0.50, true)
				defer r2.Release()
				if ok {
					t.Fatalf("%s: admitted second reservation against same $0.50 headroom", mode)
				}
			})
		}
	})

	t.Run("weekly_only_stream_pressure_preserved", func(t *testing.T) {
		now := time.Now().UTC()
		_, p, store := setupTwoSeatAntiClusteringServer(t, func() time.Time { return now }, nil)
		d, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		a := *d.ByID("seat-a")
		p.observeCodexQuota(a.ID, a.SeatDigest(), codex.QuotaSnapshot{Weekly: &codex.Window{RemainingPercent: 97}}, false)
		now = now.Add(5 * time.Minute)
		p.observeCodexStreamHeadroom(buildCodexCandidate(a, true), 85, true)
		e, ok := p.codexHeadroom(a)
		if !ok || !e.pressure {
			t.Fatalf("weekly-only 97->85 stream update: ok=%v pressure=%v", ok, e.pressure)
		}
	})
}

func strconvItoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// TestPostReview741CapBoundsAndLongContext verifies dense input estimation,
// feasible output room on large prompts, opaque history (previous_response_id)
// conservative reserves, long-context output pricing (>272k tokens), and both
// enforcing and non-enforcing upstream mocks for the outbound max_output_tokens cap.
func TestPostReview741CapBoundsAndLongContext(t *testing.T) {
	setup := func(t *testing.T, floor float64) (*Server, codex.StoredAccount) {
		t.Helper()
		s := nativeCreditServer(t, 7, availableWeeklyQuota)
		d, err := s.Pool.CodexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		a := *d.ByID("first")
		if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
			t.Fatal(err)
		}
		return s, a
	}

	for _, mode := range []string{"enforce", "ignore", "denser", "large", "continuation", "longTier"} {
		t.Run(mode, func(t *testing.T) {
			floor := 9.05
			raw := `{"model":"gpt-6.3-astra","input":"hello"}`
			inputTok := 10
			switch mode {
			case "denser":
				raw = `{"model":"gpt-6.3-astra","input":"` + strings.Repeat(" a", 6000) + `"}`
				inputTok = 6000
			case "large":
				floor = 3.00
				raw = `{"model":"gpt-6.3-astra","input":"` + strings.Repeat(" a", 100000) + `"}`
				inputTok = 100000
			case "continuation":
				raw = `{"model":"gpt-6.3-astra","input":"hello","previous_response_id":"resp_hist"}`
				inputTok = 40000
			case "longTier":
				floor = 5.00
				raw = `{"model":"gpt-6.3-astra","input":"hello","previous_response_id":"resp_long"}`
				inputTok = 272001
			}
			s, a := setup(t, floor)
			calls, wireCap, outTok, preEst := 0, 0, 0, 0
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				payload, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				var obj map[string]any
				if err := json.Unmarshal(payload, &obj); err != nil {
					t.Fatal(err)
				}
				if v, ok := obj["max_output_tokens"].(float64); ok {
					wireCap = int(v)
				}
				delete(obj, "max_output_tokens")
				pre, _ := json.Marshal(obj)
				preEst = (len(pre) + 2) / 3
				outTok = 16000
				if mode != "ignore" && wireCap > 0 {
					outTok = min(wireCap, outTok)
				}
				body := `data: {"type":"response.completed","response":{"usage":{"input_tokens":` + strconvItoa(inputTok) + `,"output_tokens":` + strconvItoa(outTok) + `}}}` + "\n\n"
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			send := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				req.Header.Set(HeaderAccount, a.Name)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				return rec
			}
			rec := send()
			if mode == "continuation" || mode == "longTier" {
				if calls != 0 || rec.Code != http.StatusTooManyRequests {
					t.Fatalf("%s: status=%d calls=%d, want 429 and calls=0", mode, rec.Code, calls)
				}
				return
			}
			if calls != 1 || rec.Code != http.StatusOK {
				t.Fatalf("%s: status=%d calls=%d, want 200 and calls=1", mode, rec.Code, calls)
			}
			ledger, err := s.Pool.CodexStore.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			e, _ := ledger.Lookup(a)
			left := 9.55 - e.MeteredUSD
			if mode == "enforce" || mode == "ignore" {
				wantCap := (500000 - 8*preEst) / 40
				if wireCap != wantCap {
					t.Fatalf("%s: wireCap=%d, want %d", mode, wireCap, wantCap)
				}
				if rec2 := send(); rec2.Code != http.StatusTooManyRequests || calls != 1 {
					t.Fatalf("%s: second turn status=%d calls=%d, want 429 and calls=1", mode, rec2.Code, calls)
				}
			}
			if mode != "ignore" && left+1e-9 < floor {
				t.Fatalf("%s: remaining=%.6f crossed floor=%.2f (cap=%d out=%d)", mode, left, floor, wireCap, outTok)
			}
		})
	}

	t.Run("direct_long_context_output_rate", func(t *testing.T) {
		longBody := []byte(`{"model":"gpt-6.3-astra","input":"` + strings.Repeat(" a", 275000) + `"}`)
		res := creditReserveForRequest("gpt-6.3-astra", TierPrimary, longBody)
		if res < 4.60 {
			t.Fatalf("long-context reserve=%.6f, want >= 4.60", res)
		}
		bounded, ok := boundAPIKeyOutputTokens(longBody, "gpt-6.3-astra", res)
		if !ok {
			t.Fatal("expected long-context request to fit within its own reserve")
		}
		var obj struct {
			MaxOutputTokens int `json:"max_output_tokens"`
		}
		if err := json.Unmarshal(bounded, &obj); err != nil {
			t.Fatal(err)
		}
		// At $60/M output with $0.25 output room, cap must be <= 4167 (never $40/M 6250).
		if obj.MaxOutputTokens < 1 || obj.MaxOutputTokens > 4200 {
			t.Fatalf("long-context cap=%d, want in [1, 4200] at $60/M output rate", obj.MaxOutputTokens)
		}
	})
}

// TestPostReview741ThrottleAndNumericReset verifies Retry-After enforcement on
// pinned /v1/responses, non-exhaustion of TPM rate_limit_exceeded across
// platform passthrough and WS handshake, and json.Number parsing of resets_in_seconds.
func TestPostReview741ThrottleAndNumericReset(t *testing.T) {
	s := nativeCreditServer(t, 7, availableWeeklyQuota)
	d, err := s.Pool.CodexStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	a := *d.ByID("first")
	tpmBody := `{"error":{"code":"rate_limit_exceeded","message":"Tokens per minute exceeded. See your usage limits."}}`

	t.Run("ws_handshake_tpm_not_exhaustion", func(t *testing.T) {
		f, err := s.Pool.readCodexFailure(CodexCandidate{AuthMode: codex.AuthModeAPIKey}, &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"38"}},
			Body:       io.NopCloser(strings.NewReader(tpmBody)),
		}, "websocket")
		if err != nil || !f.transient || f.retryAfter != "38" {
			t.Fatalf("WS handshake TPM classification: %+v, %v", f, err)
		}
		if isCodexTrueExhaustion(f) {
			t.Fatalf("WS handshake TPM misclassified as exhaustion: %+v", f)
		}
	})

	t.Run("json_number_resets_in_seconds", func(t *testing.T) {
		_, _, _, failure := streamResponsesJSONOutcome(io.Discard, strings.NewReader(`{"status":"failed","error":{"code":"usage_limit_reached","resets_in_seconds":1500}}`))
		wait, known := codexExplicitRetryWait(s.Pool.now(), failure)
		if !known || wait != 1500*time.Second {
			t.Fatalf("codexExplicitRetryWait = (%s, %v), want (1500s, true)", wait, known)
		}
	})

	t.Run("platform_tpm_and_pinned_responses_cooldown", func(t *testing.T) {
		calls := 0
		s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"38"}},
				Body:       io.NopCloser(strings.NewReader(tpmBody)),
			}, nil
		})
		reqPlat := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hi"}`))
		reqPlat.Header.Set("Authorization", "Bearer "+s.APIKey)
		reqPlat.Header.Set(HeaderAccount, a.Name)
		recPlat := httptest.NewRecorder()
		s.ServeHTTP(recPlat, reqPlat)
		ledger, _ := s.Pool.CodexStore.LoadCreditLedger()
		if e, _ := ledger.Lookup(a); e.Exhausted {
			t.Fatal("platform TPM marked account permanently exhausted")
		}
		// Second pinned /v1/responses call during Retry-After 38s must not hit upstream.
		reqResp := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"hi"}`))
		reqResp.Header.Set("Authorization", "Bearer "+s.APIKey)
		reqResp.Header.Set(HeaderAccount, a.Name)
		recResp := httptest.NewRecorder()
		s.ServeHTTP(recResp, reqResp)
		if calls != 1 || recResp.Code != http.StatusTooManyRequests {
			t.Fatalf("pinned responses during Retry-After: calls=%d status=%d, want calls=1 status=429", calls, recResp.Code)
		}
	})
}

// TestPostReview741MissingUsageQuarantineAllTransports ensures every transport
// (failed SSE, completed SSE, Lite, chat stream/JSON, messages stream/JSON, failed JSON)
// retains the reserve hold when output is delivered without upstream token usage.
func TestPostReview741MissingUsageQuarantineAllTransports(t *testing.T) {
	cases := []struct {
		name string
		path string
		raw  string
		typ  string
		body string
		lite bool
	}{
		{
			name: "completedSSE",
			path: "/v1/responses",
			raw:  `{"model":"gpt-6.3-astra","input":"hello"}`,
			typ:  "text/event-stream",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
		},
		{
			name: "lite",
			path: nativeCodexPath + "/responses",
			raw:  `{"model":"gpt-6.3-astra","input":"hello"}`,
			typ:  "application/octet-stream",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\"}}}\n\n",
			lite: true,
		},
		{
			name: "chat_stream",
			path: "/v1/chat/completions",
			raw:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`,
			typ:  "text/event-stream",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\"}}}\n\n",
		},
		{
			name: "chat_nonstream",
			path: "/v1/chat/completions",
			raw:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			typ:  "text/event-stream",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
		},
		{
			name: "messages_stream",
			path: "/v1/messages",
			raw:  `{"model":"gpt-6.3-astra","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"stream":true}`,
			typ:  "text/event-stream",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\"}}}\n\n",
		},
		{
			name: "messages_nonstream",
			path: "/v1/messages",
			raw:  `{"model":"gpt-6.3-astra","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"stream":false}`,
			typ:  "text/event-stream",
			body: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n",
		},
		{
			name: "failedJSON",
			path: "/v1/responses",
			raw:  `{"model":"gpt-6.3-astra","input":"hello"}`,
			typ:  "application/json",
			body: `{"status":"failed","error":{"code":"server_error"},"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			d, err := s.Pool.CodexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			a := *d.ByID("first")
			floor := 9.05
			if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
				t.Fatal(err)
			}
			if tc.lite {
				s.Pool.UpdateCodexSeatHeadroom("acc-1", 0, true)
				s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
			}
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tc.typ}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.raw))
			req.Header.Set("Authorization", "Bearer "+s.APIKey)
			req.Header.Set(HeaderAccount, a.Name)
			if tc.lite {
				req.RemoteAddr = "127.0.0.1:12345"
				req.Header.Set("Authorization", "Bearer test-token-1")
				req.Header.Set("X-OpenAI-Internal-Codex-Responses-Lite", "1")
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if !strings.Contains(rec.Body.String(), "hello") {
				t.Fatalf("%s: expected delivered output, got %q", tc.name, rec.Body.String())
			}
			ledger, inflight, err := s.Pool.snapshotCreditState()
			if err != nil {
				t.Fatal(err)
			}
			e, _ := ledger.Lookup(a)
			if e.MeteredUSD+inflight[a.ID] < 0.49999 {
				t.Fatalf("%s: reserve released after output without usage (metered=%.6f held=%.6f)", tc.name, e.MeteredUSD, inflight[a.ID])
			}
		})
	}
}

// TestPostReview741WSRejectionAndOAuthBurst verifies that a WS error carrying
// event_id settles only the rejected turn (preserving active resp_A metering)
// and that OAuth WebSocket creates enforce per-seat concurrency limits.
func TestPostReview741WSRejectionAndOAuthBurst(t *testing.T) {
	for _, mode := range []string{"rejectedSecond", "oauthBurst"} {
		t.Run(mode, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			d, err := s.Pool.CodexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			a := *d.ByID("first")
			floor := 8.55
			if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
				t.Fatal(err)
			}
			count := 2
			if mode == "rejectedSecond" {
				s.Pool.UpdateCodexSeatHeadroom("acc-1", 0, true)
				s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
			} else {
				count = 4
			}
			admitted := make(chan int, 1)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
				if err != nil {
					admitted <- 0
					return
				}
				defer ws.Close()
				_ = ws.SetReadDeadline(time.Now().Add(600 * time.Millisecond))
				sent := 0
				for i := 0; i < count; i++ {
					if _, _, err := ws.ReadMessage(); err != nil {
						break
					}
					sent++
					if i == 0 {
						_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_A"}}`))
					}
				}
				admitted <- sent
				if mode == "rejectedSecond" {
					_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","error":{"code":"invalid_request_error","message":"Another response is active","event_id":"event_B"}}`))
				}
				_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_A","usage":{"input_tokens":10,"output_tokens":1000}}}`))
			}))
			defer up.Close()
			s.CodexResponsesURL = up.URL
			gw := httptest.NewServer(s)
			defer gw.Close()
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			for i := 0; i < count; i++ {
				frame := `{"type":"response.create","event_id":"event_` + string(rune('A'+i)) + `","input":"hi"}`
				if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
					t.Fatal(err)
				}
			}
			completed := 0
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					break
				}
				if strings.Contains(string(raw), "response.completed") {
					completed++
				}
			}
			sent := <-admitted
			if mode == "oauthBurst" {
				if sent > s.Pool.codexSeatConcurrencyLimit() {
					t.Fatalf("oauthBurst admitted %d concurrent creates, limit is %d", sent, s.Pool.codexSeatConcurrencyLimit())
				}
				return
			}
			ledger, err := s.Pool.CodexStore.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			entry, _ := ledger.Lookup(a)
			if completed != 1 || entry.Requests != 1 || entry.OutputTokens != 1000 {
				t.Fatalf("rejectedSecond: completed=%d req=%d out=%d, want 1/1/1000", completed, entry.Requests, entry.OutputTokens)
			}
		})
	}
}

// TestFinalReview741WSUnmatchedEventEchoAndPartialUsage covers:
//   - unmatched explicit error.event_id (cancel_B) leaving active resp_A intact and metered;
//   - OAuth response.create echo without terminal event never releasing concurrency slots;
//   - terminal-only response.output and total_tokens/input-only usage retaining holds on WS & HTTP;
//   - dense billable fields (tools descriptions, alternating letter/digit/case input) staying within floor.
func TestFinalReview741WSUnmatchedEventEchoAndPartialUsage(t *testing.T) {
	t.Run("ws_cancelError_echo_terminalOnly_totalOnly_inputOnly", func(t *testing.T) {
		for _, mode := range []string{"cancelError", "echo", "terminalOnly", "totalOnly", "inputOnly", "itemizedControl"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				s.Pool.CodexSeatMinDispatchInterval = -1
				d, err := s.Pool.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				floor := 9.05
				if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
					t.Fatal(err)
				}
				if mode != "echo" {
					s.Pool.UpdateCodexSeatHeadroom("acc-1", 0, true)
					s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
				}
				got := make(chan int, 1)
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ws, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
					if err != nil {
						got <- 0
						return
					}
					defer ws.Close()
					_ = ws.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
					write := func(v string) { _ = ws.WriteMessage(websocket.TextMessage, []byte(v)) }
					if mode == "echo" {
						sent := 0
						for i := 0; i < 4; i++ {
							_, raw, err := ws.ReadMessage()
							if err != nil {
								break
							}
							sent++
							write(string(raw))
						}
						got <- sent
						return
					}
					if _, _, err := ws.ReadMessage(); err != nil {
						got <- 0
						return
					}
					write(`{"type":"response.created","response":{"id":"resp_A"}}`)
					switch mode {
					case "cancelError":
						if _, raw, err := ws.ReadMessage(); err != nil || !strings.Contains(string(raw), "cancel_B") {
							got <- 0
							return
						}
						write(`{"type":"error","error":{"code":"invalid_request_error","message":"Response not found","event_id":"cancel_B"}}`)
						write(`{"type":"response.completed","response":{"id":"resp_A","usage":{"input_tokens":10,"output_tokens":1000}}}`)
					case "terminalOnly":
						write(`{"type":"response.completed","response":{"id":"resp_A","output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}`)
					case "totalOnly":
						write(`{"type":"response.output_text.delta","response_id":"resp_A","delta":"hello"}`)
						write(`{"type":"response.completed","response":{"id":"resp_A","usage":{"total_tokens":1010}}}`)
					case "inputOnly":
						write(`{"type":"response.output_text.delta","response_id":"resp_A","delta":"hello"}`)
						write(`{"type":"response.completed","response":{"id":"resp_A","usage":{"input_tokens":10}}}`)
					case "itemizedControl":
						write(`{"type":"response.output_text.delta","response_id":"resp_A","delta":"hello"}`)
						write(`{"type":"response.completed","response":{"id":"resp_A","usage":{"input_tokens":10,"output_tokens":100}}}`)
					}
					got <- 1
				}))
				defer up.Close()
				s.CodexResponsesURL = up.URL
				gw := httptest.NewServer(s)
				defer gw.Close()
				c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
				count := 1
				if mode == "echo" {
					count = 4
				}
				for i := 0; i < count; i++ {
					frame := `{"type":"response.create","event_id":"event_` + string(rune('A'+i)) + `","input":"hi"}`
					if err := c.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
						t.Fatal(err)
					}
					if mode == "echo" {
						if _, _, err := c.ReadMessage(); err != nil {
							break
						}
					}
				}
				if mode == "cancelError" {
					if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","event_id":"cancel_B","response_id":"resp_B"}`)); err != nil {
						t.Fatal(err)
					}
				}
				completed := 0
				for {
					_, raw, err := c.ReadMessage()
					if err != nil {
						break
					}
					if strings.Contains(string(raw), "response.completed") {
						completed++
					}
				}
				sent := <-got
				ledger, held, err := s.Pool.snapshotCreditState()
				if err != nil {
					t.Fatal(err)
				}
				entry, _ := ledger.Lookup(a)
				switch mode {
				case "echo":
					if sent > s.Pool.codexSeatConcurrencyLimit() {
						t.Fatalf("echo released active slot before terminal event: sent=%d limit=%d", sent, s.Pool.codexSeatConcurrencyLimit())
					}
				case "cancelError":
					if completed != 1 || entry.Requests != 1 || entry.OutputTokens != 1000 {
						t.Fatalf("cancelError erased active turn: completed=%d req=%d out=%d", completed, entry.Requests, entry.OutputTokens)
					}
				case "itemizedControl":
					if entry.OutputTokens != 100 || held[a.ID] != 0 {
						t.Fatalf("itemizedControl mismatch: out=%d held=%.6f", entry.OutputTokens, held[a.ID])
					}
				default:
					if entry.MeteredUSD+held[a.ID] < 0.49999 {
						t.Fatalf("%s released reserve without itemized output usage: metered=%.6f held=%.6f", mode, entry.MeteredUSD, held[a.ID])
					}
				}
			})
		}
	})

	t.Run("http_tools_alternate_camel_terminalOnly_totalOnly_inputOnly", func(t *testing.T) {
		for _, mode := range []string{"tools", "alternate", "camelCase", "terminalOnly", "totalOnly", "inputOnly", "terminalChat", "terminalMessages"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				d, err := s.Pool.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				floor := 9.05
				if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
					t.Fatal(err)
				}
				path := "/v1/responses"
				raw := `{"model":"gpt-6.3-astra","input":"hello"}`
				switch mode {
				case "tools":
					raw = `{"model":"gpt-6.3-astra","input":"hello","tools":[{"type":"function","name":"demo","description":"` + strings.Repeat(" a", 6000) + `","parameters":{"type":"object","properties":{}}}]}`
				case "alternate":
					raw = `{"model":"gpt-6.3-astra","input":"` + strings.Repeat("a1", 3000) + `"}`
				case "camelCase":
					raw = `{"model":"gpt-6.3-astra","input":"` + strings.Repeat("aA", 3000) + `"}`
				case "terminalChat":
					path = "/v1/chat/completions"
					raw = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`
				case "terminalMessages":
					path = "/v1/messages"
					raw = `{"model":"gpt-6.3-astra","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"stream":true}`
				}
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					var m map[string]any
					if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
						t.Fatal(err)
					}
					wireCap := int(m["max_output_tokens"].(float64))
					var body string
					switch mode {
					case "tools", "alternate", "camelCase":
						body = `data: {"type":"response.completed","response":{"usage":{"input_tokens":6000,"output_tokens":` + strconvItoa(wireCap) + `}}}` + "\n\n"
					case "terminalOnly", "terminalChat", "terminalMessages":
						body = `data: {"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}` + "\n\n"
					case "totalOnly":
						body = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"total_tokens\":1010}}}\n\n"
					case "inputOnly":
						body = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10}}}\n\n"
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				req.Header.Set(HeaderAccount, a.Name)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				ledger, held, err := s.Pool.snapshotCreditState()
				if err != nil {
					t.Fatal(err)
				}
				entry, _ := ledger.Lookup(a)
				if mode == "tools" || mode == "alternate" || mode == "camelCase" {
					if entry.MeteredUSD > 0.5000001 {
						t.Fatalf("%s crossed floor: metered=%.6f", mode, entry.MeteredUSD)
					}
					return
				}
				if !strings.Contains(rec.Body.String(), "hello") {
					t.Fatalf("%s lost output: %q", mode, rec.Body.String())
				}
				if entry.MeteredUSD+held[a.ID] < 0.49999 {
					t.Fatalf("%s released reserve without itemized output usage: metered=%.6f held=%.6f", mode, entry.MeteredUSD, held[a.ID])
				}
			})
		}
	})
}

func TestDeltaReview741PartialUsageHTTPAndWS(t *testing.T) {
	t.Run("resolveMatrix", func(t *testing.T) {
		parse := func(raw string) *ChatCompletionUsage {
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatal(err)
			}
			return parseResponsesUsage(m)
		}
		cases := []struct {
			name       string
			usageJSON  string
			sawOutput  bool
			inputBytes int
			outBytes   int
			wantIn     int
			wantOut    int
			wantRec    bool
			wantCost   float64 // >0 checks exact cost on gpt-6.3-astra
		}{
			{
				name:      "explicitZeroInput",
				usageJSON: `{"input_tokens":0,"output_tokens":100,"total_tokens":100}`,
				sawOutput: true, inputBytes: 100, outBytes: 20,
				wantIn: 0, wantOut: 100, wantRec: true, wantCost: 0.004,
			},
			{
				name:      "explicitZeroOutputNoDelivery",
				usageJSON: `{"input_tokens":30000,"output_tokens":0}`,
				sawOutput: false, inputBytes: 60000, outBytes: 0,
				wantIn: 30000, wantOut: 0, wantRec: true, wantCost: 0.240,
			},
			{
				name:      "explicitZeroOutputWithDeliveryUnreconciled",
				usageJSON: `{"input_tokens":30000,"output_tokens":0}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 30000, wantOut: 50, wantRec: false,
			},
			{
				name:      "outputWithTotalDerived",
				usageJSON: `{"output_tokens":100,"total_tokens":30100}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 30000, wantOut: 100, wantRec: true, wantCost: 0.244,
			},
			{
				name:      "outputWithTotalLongContextTier",
				usageJSON: `{"output_tokens":100,"total_tokens":280100}`,
				sawOutput: true, inputBytes: 600000, outBytes: 200,
				wantIn: 280000, wantOut: 100, wantRec: true, wantCost: 4.486,
			},
			{
				name:      "inputWithTotalDerived",
				usageJSON: `{"input_tokens":30000,"total_tokens":30100}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 30000, wantOut: 100, wantRec: true, wantCost: 0.244,
			},
			{
				name:      "inputWithTotalLongContextTier",
				usageJSON: `{"input_tokens":280000,"total_tokens":280100}`,
				sawOutput: true, inputBytes: 600000, outBytes: 200,
				wantIn: 280000, wantOut: 100, wantRec: true, wantCost: 4.486,
			},
			{
				name:      "outputWithEqualTotalUntrustworthyWhenInputPresent",
				usageJSON: `{"output_tokens":100,"total_tokens":100}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 15000, wantOut: 100, wantRec: false,
			},
			{
				name:      "inputWithEqualTotalUntrustworthyWhenOutputDelivered",
				usageJSON: `{"input_tokens":30000,"total_tokens":30000}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 30000, wantOut: 50, wantRec: false,
			},
			{
				name:      "outputOnlyQuarantined",
				usageJSON: `{"output_tokens":100}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 15000, wantOut: 100, wantRec: false,
			},
			{
				name:      "inputOnlyPreservesInputAndQuarantines",
				usageJSON: `{"input_tokens":30000}`,
				sawOutput: true, inputBytes: 60000, outBytes: 200,
				wantIn: 30000, wantOut: 50, wantRec: false,
			},
			{
				name:      "unaccountedTotalQuarantined",
				usageJSON: `{"input_tokens":100,"output_tokens":50,"total_tokens":30150}`,
				sawOutput: true, inputBytes: 200, outBytes: 100,
				wantIn: 100, wantOut: 50, wantRec: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := resolveAPIKeyUsage(parse(tc.usageJSON), tc.sawOutput, tc.inputBytes, tc.outBytes)
				if got.inputTokens != tc.wantIn || got.outputTokens != tc.wantOut || got.reconciled != tc.wantRec {
					t.Fatalf("got=(in=%d out=%d rec=%v), want=(in=%d out=%d rec=%v)",
						got.inputTokens, got.outputTokens, got.reconciled, tc.wantIn, tc.wantOut, tc.wantRec)
				}
				if tc.wantCost > 0 {
					cost := codex.EstimateTokenCostUSD("gpt-6.3-astra", got.inputTokens, got.cachedTokens, got.outputTokens, false)
					if math.Abs(cost-tc.wantCost) > 1e-9 {
						t.Fatalf("cost=%.6f, want %.6f", cost, tc.wantCost)
					}
				}
			})
		}
	})

	usagePayloadForMode := func(mode string) string {
		switch mode {
		case "itemized":
			return `{"input_tokens":30000,"output_tokens":100,"total_tokens":30100}`
		case "outputWithTotal":
			return `{"output_tokens":100,"total_tokens":30100}`
		case "outputOnly":
			return `{"output_tokens":100}`
		case "inputWithTotal":
			return `{"input_tokens":30000,"total_tokens":30100}`
		case "inconsistentOutputTotal":
			return `{"output_tokens":100,"total_tokens":100}`
		case "inconsistentInputTotal":
			return `{"input_tokens":30000,"total_tokens":30000}`
		default:
			panic("unknown mode: " + mode)
		}
	}

	t.Run("httpTwoRequestAdmission", func(t *testing.T) {
		for _, mode := range []string{"itemized", "outputWithTotal", "outputOnly", "inputWithTotal", "inconsistentOutputTotal", "inconsistentInputTotal"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				d, err := s.Pool.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				floor := 9.00
				if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
					t.Fatal(err)
				}
				denseInput := `{"model":"gpt-6.3-astra","input":"` + strings.Repeat(" a", 30000) + `"}`
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					var m map[string]any
					if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
						t.Fatal(err)
					}
					if int(m["max_output_tokens"].(float64)) < 100 {
						t.Fatalf("unexpectedly small wire cap: %v", m["max_output_tokens"])
					}
					body := "data: " + `{"type":"response.output_text.delta","delta":"` + strings.Repeat(" a", 100) + `"}` +
						"\n\ndata: " + `{"type":"response.completed","response":{"usage":` + usagePayloadForMode(mode) + `}}` + "\n\n"
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
				})
				req1 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(denseInput))
				req1.Header.Set("Authorization", "Bearer "+s.APIKey)
				req1.Header.Set(HeaderAccount, a.Name)
				rec1 := httptest.NewRecorder()
				s.ServeHTTP(rec1, req1)
				if rec1.Code != http.StatusOK {
					t.Fatalf("first request status=%d, want 200", rec1.Code)
				}
				ledger, held, err := s.Pool.snapshotCreditState()
				if err != nil {
					t.Fatal(err)
				}
				e, _ := ledger.Lookup(a)
				switch mode {
				case "itemized", "outputWithTotal", "inputWithTotal":
					if math.Abs(e.MeteredUSD-0.244) > 1e-6 || held[a.ID] != 0 || e.InputTokens != 30000 || e.OutputTokens != 100 {
						t.Fatalf("%s mismatch: metered=%.6f held=%.6f in=%d out=%d", mode, e.MeteredUSD, held[a.ID], e.InputTokens, e.OutputTokens)
					}
				case "outputOnly", "inconsistentOutputTotal":
					if e.OutputTokens != 100 || math.Abs((e.MeteredUSD+held[a.ID])-0.50) > 1e-6 {
						t.Fatalf("%s mismatch: metered=%.6f held=%.6f in=%d out=%d", mode, e.MeteredUSD, held[a.ID], e.InputTokens, e.OutputTokens)
					}
				case "inconsistentInputTotal":
					if e.InputTokens != 30000 || math.Abs((e.MeteredUSD+held[a.ID])-0.50) > 1e-6 {
						t.Fatalf("%s mismatch: metered=%.6f held=%.6f in=%d out=%d", mode, e.MeteredUSD, held[a.ID], e.InputTokens, e.OutputTokens)
					}
				}

				followCalls := 0
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					followCalls++
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":100}}}\n\n"))}, nil
				})
				req2 := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"hello"}`))
				req2.Header.Set("Authorization", "Bearer "+s.APIKey)
				req2.Header.Set(HeaderAccount, a.Name)
				rec2 := httptest.NewRecorder()
				s.ServeHTTP(rec2, req2)
				if rec2.Code != http.StatusTooManyRequests || followCalls != 0 {
					t.Fatalf("%s admitted second request despite floor headroom: status=%d calls=%d", mode, rec2.Code, followCalls)
				}
			})
		}
	})

	t.Run("wsTwoRequestAdmission", func(t *testing.T) {
		for _, mode := range []string{"itemized", "outputWithTotal", "outputOnly", "inputWithTotal"} {
			t.Run(mode, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				s.Pool.CodexSeatMinDispatchInterval = -1
				s.Pool.UpdateCodexSeatHeadroom("acc-1", 0, true)
				s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
				d, err := s.Pool.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				floor := 9.00
				if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
					t.Fatal(err)
				}
				var upCreates atomic.Int32
				upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer func() { _ = ws.Close() }()
					for {
						_, msg, err := ws.ReadMessage()
						if err != nil {
							return
						}
						var ev map[string]any
						if json.Unmarshal(msg, &ev) != nil || ev["type"] != "response.create" {
							continue
						}
						n := upCreates.Add(1)
						if n == 1 {
							_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_ws_1"}}`))
							_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.output_text.delta","response_id":"resp_ws_1","delta":"`+strings.Repeat(" a", 100)+`"}`))
							_ = ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"resp_ws_1","usage":`+usagePayloadForMode(mode)+`}}`))
						}
					}
				}))
				defer upSrv.Close()
				s.CodexResponsesURL = upSrv.URL
				gw := httptest.NewServer(s)
				defer gw.Close()
				wsURL := "ws" + strings.TrimPrefix(gw.URL, "http") + nativeCodexPath + "/responses"
				c, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Authorization": {"Bearer test-token-1"}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.Close() }()
				_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
				create1 := `{"type":"response.create","event_id":"ev_1","model":"gpt-6.3-astra","input":"` + strings.Repeat(" a", 30000) + `"}`
				if err := c.WriteMessage(websocket.TextMessage, []byte(create1)); err != nil {
					t.Fatal(err)
				}
				for {
					_, raw, err := c.ReadMessage()
					if err != nil {
						t.Fatal(err)
					}
					if strings.Contains(string(raw), "response.completed") {
						break
					}
				}
				// Second create on same open WS tunnel must be denied without reaching upstream.
				if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"ev_2","model":"gpt-6.3-astra","input":"hello"}`)); err != nil {
					t.Fatal(err)
				}
				_, errRaw, err := c.ReadMessage()
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(errRaw), "credit_balance_exhausted") {
					t.Fatalf("%s expected credit_balance_exhausted on second WS create, got %s", mode, string(errRaw))
				}
				if upCreates.Load() != 1 {
					t.Fatalf("%s upstream saw %d creates, want 1", mode, upCreates.Load())
				}
				ledger, held, err := s.Pool.snapshotCreditState()
				if err != nil {
					t.Fatal(err)
				}
				e, _ := ledger.Lookup(a)
				switch mode {
				case "itemized", "outputWithTotal", "inputWithTotal":
					if math.Abs(e.MeteredUSD-0.244) > 1e-6 || held[a.ID] != 0 || e.InputTokens != 30000 || e.OutputTokens != 100 {
						t.Fatalf("ws %s mismatch: metered=%.6f held=%.6f in=%d out=%d", mode, e.MeteredUSD, held[a.ID], e.InputTokens, e.OutputTokens)
					}
				case "outputOnly":
					if e.OutputTokens != 100 || math.Abs((e.MeteredUSD+held[a.ID])-0.50) > 1e-6 {
						t.Fatalf("ws %s mismatch: metered=%.6f held=%.6f in=%d out=%d", mode, e.MeteredUSD, held[a.ID], e.InputTokens, e.OutputTokens)
					}
				}
			})
		}
	})
}

func TestDeltaReview741MultiItemTerminalAndMixedFallback(t *testing.T) {
	firstTool := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"toolOne","arguments":"{}"}`
	secondTool := `{"type":"function_call","id":"fc_2","call_id":"call_2","name":"toolTwo","arguments":"{}"}`
	firstMsgAnon := `{"type":"message","content":[{"type":"output_text","text":"msgOne"}]}`
	secondMsgAnon := `{"type":"message","content":[{"type":"output_text","text":"msgTwo"}]}`
	firstMsgID := `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"msgOne"}]}`
	secondMsgID := `{"type":"message","id":"msg_2","content":[{"type":"output_text","text":"msgTwo"}]}`

	cases := []struct {
		name     string
		path     string
		reqBody  string
		sseBody  string
		wantOne  string
		wantTwo  string
		wantBoth bool
	}{
		{
			name:     "twoTerminalToolsChatStream",
			path:     "/v1/chat/completions",
			reqBody:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`,
			sseBody:  `data: {"type":"response.completed","response":{"output":[` + firstTool + `,` + secondTool + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n",
			wantOne:  "toolOne",
			wantTwo:  "toolTwo",
			wantBoth: true,
		},
		{
			name:     "twoTerminalMessagesChatStream",
			path:     "/v1/chat/completions",
			reqBody:  `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`,
			sseBody:  `data: {"type":"response.completed","response":{"output":[` + firstMsgAnon + `,` + secondMsgAnon + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n",
			wantOne:  "msgOne",
			wantTwo:  "msgTwo",
			wantBoth: true,
		},
		{
			name:    "streamedThenTerminalToolsNoDuplicate",
			path:    "/v1/chat/completions",
			reqBody: `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`,
			sseBody: `data: {"type":"response.output_item.added","item":` + firstTool + `}` + "\n\n" +
				`data: {"type":"response.output_item.added","item":` + secondTool + `}` + "\n\n" +
				`data: {"type":"response.completed","response":{"output":[` + firstTool + `,` + secondTool + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n",
			wantOne:  "toolOne",
			wantTwo:  "toolTwo",
			wantBoth: true,
		},
		{
			name:    "mixedStreamedAndTerminalTool",
			path:    "/v1/chat/completions",
			reqBody: `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`,
			sseBody: `data: {"type":"response.output_item.added","item":` + firstTool + `}` + "\n\n" +
				`data: {"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{}"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"output":[` + firstTool + `,` + secondTool + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n",
			wantOne:  "toolOne",
			wantTwo:  "toolTwo",
			wantBoth: true,
		},
		{
			name:    "mixedStreamedAndTerminalMessageByID",
			path:    "/v1/chat/completions",
			reqBody: `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`,
			sseBody: `data: {"type":"response.output_text.delta","item_id":"msg_1","delta":"msgOne"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"output":[` + firstMsgID + `,` + secondMsgID + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n",
			wantOne:  "msgOne",
			wantTwo:  "msgTwo",
			wantBoth: true,
		},
		{
			name:    "mixedStreamedTextAndTerminalToolMessagesAPI",
			path:    "/v1/messages",
			reqBody: `{"model":"gpt-6.3-astra","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"stream":true}`,
			sseBody: `data: {"type":"response.output_text.delta","delta":"msgOne"}` + "\n\n" +
				`data: {"type":"response.completed","response":{"output":[` + firstMsgAnon + `,` + firstTool + `],"usage":{"input_tokens":10,"output_tokens":20}}}` + "\n\n",
			wantOne:  "msgOne",
			wantTwo:  "toolOne",
			wantBoth: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			d, err := s.Pool.CodexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			a := *d.ByID("first")
			floor := 9.00
			if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
				t.Fatal(err)
			}
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.sseBody))}, nil
			})
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.reqBody))
			req.Header.Set("Authorization", "Bearer "+s.APIKey)
			req.Header.Set(HeaderAccount, a.Name)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			got := rec.Body.String()
			if strings.Count(got, tc.wantOne) != 1 {
				t.Fatalf("count(%q)=%d, want 1 in %s", tc.wantOne, strings.Count(got, tc.wantOne), got)
			}
			if tc.wantBoth && strings.Count(got, tc.wantTwo) != 1 {
				t.Fatalf("count(%q)=%d, want 1 in %s", tc.wantTwo, strings.Count(got, tc.wantTwo), got)
			}
		})
	}
}

func TestEdgeReview741SSEStreamReconciliation(t *testing.T) {
	first := `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"alpha"}]}`
	second := `{"type":"message","id":"msg_2","content":[{"type":"output_text","text":"beta"}]}`
	anonFirst := `{"type":"message","content":[{"type":"output_text","text":"alpha"}]}`
	anonSecond := `{"type":"message","content":[{"type":"output_text","text":"beta"}]}`
	same1 := `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"same"}]}`
	same2 := `{"type":"message","id":"msg_2","content":[{"type":"output_text","text":"same"}]}`

	cases := []struct {
		name      string
		preFrames []string
		terminal  string
		wantText  string
	}{
		{
			name:      "identified",
			preFrames: []string{`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"alpha"}`},
			terminal:  first + "," + second,
			wantText:  "alphabeta",
		},
		{
			name:      "indexedLateID",
			preFrames: []string{`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"alpha"}`},
			terminal:  first + "," + second,
			wantText:  "alphabeta",
		},
		{
			name:      "anonymousIndexed",
			preFrames: []string{`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"alpha"}`},
			terminal:  anonFirst + "," + anonSecond,
			wantText:  "alphabeta",
		},
		{
			name:      "multiPartMessage",
			preFrames: []string{`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"alpha"}`},
			terminal:  `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"alpha"},{"type":"output_text","text":"beta"}]}`,
			wantText:  "alphabeta",
		},
		{
			name:      "doneAnonThenTerminalIDs",
			preFrames: []string{`{"type":"response.output_item.done","output_index":0,"item":` + anonFirst + `}`},
			terminal:  first + "," + second,
			wantText:  "alphabeta",
		},
		{
			name:      "identicalDistinctItems",
			preFrames: []string{`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"same"}`},
			terminal:  same1 + "," + same2,
			wantText:  "samesame",
		},
		{
			name:      "identicalDistinctParts",
			preFrames: []string{`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"same"}`},
			terminal:  `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"same"},{"type":"output_text","text":"same"}]}`,
			wantText:  "samesame",
		},
		{
			name: "partialTextSuffixNoReplay",
			preFrames: []string{
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hel"}`,
				`{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"hello"}`,
			},
			terminal: `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"hello"}]}`,
			wantText: "hello",
		},
		{
			name:      "divergentSnapshotNoReplay",
			preFrames: []string{`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hel"}`},
			terminal:  `{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"world"}]}`,
			wantText:  "hel",
		},
	}

	for _, stream := range []bool{true, false} {
		modeName := "collected"
		if stream {
			modeName = "stream"
		}
		for _, tc := range cases {
			t.Run(modeName+"/"+tc.name, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				d, err := s.Pool.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				floor := 9.00
				if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
					t.Fatal(err)
				}
				frames := append(append([]string{}, tc.preFrames...),
					`{"type":"response.completed","response":{"output":[`+tc.terminal+`],"usage":{"input_tokens":10,"output_tokens":5}}}`)
				sse := "data: " + strings.Join(frames, "\n\ndata: ") + "\n\n"
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
				})
				reqBody := `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":false}`
				if stream {
					reqBody = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				req.Header.Set(HeaderAccount, a.Name)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var gotText string
				if !stream {
					var resp ChatCompletionResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
						t.Fatalf("decode collected response: %v body=%s", err, rec.Body.String())
					}
					if len(resp.Choices) > 0 && resp.Choices[0].Message.Content != nil {
						gotText = *resp.Choices[0].Message.Content
					}
				} else {
					var sb strings.Builder
					for _, line := range strings.Split(rec.Body.String(), "\n") {
						line = strings.TrimSpace(line)
						if !strings.HasPrefix(line, "data:") || strings.HasSuffix(line, "[DONE]") {
							continue
						}
						var ch ChatCompletionChunk
						if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ch); err != nil {
							t.Fatalf("decode chunk: %v", err)
						}
						for _, c := range ch.Choices {
							sb.WriteString(c.Delta.Content)
						}
					}
					gotText = sb.String()
				}
				if gotText != tc.wantText {
					t.Fatalf("gotText=%q, want %q", gotText, tc.wantText)
				}
			})
		}
	}
}

func TestEdgeReview741ToolArgumentSuffixReconciliation(t *testing.T) {
	added := `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","name":"one","call_id":"call_1","arguments":""}}`
	part1 := `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"x\":"}`
	part2 := `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"123}"}`
	argsDone := `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"x\":123}"}`
	divergentDone := `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"{\"y\":999}"}`
	terminal := `{"type":"response.completed","response":{"output":[{"type":"function_call","id":"fc_1","name":"one","call_id":"call_1","arguments":"{\"x\":123}"},{"type":"function_call","id":"fc_2","name":"two","call_id":"call_2","arguments":"{}"}],"usage":{"input_tokens":10,"output_tokens":20}}}`

	cases := []struct {
		name      string
		frames    []string
		wantArgs1 string
		wantJSON1 bool
	}{
		{"complete", []string{added, part1, part2, argsDone, terminal}, `{"x":123}`, true},
		{"partialViaDone", []string{added, part1, argsDone, terminal}, `{"x":123}`, true},
		{"partialViaTerminalOnly", []string{added, part1, terminal}, `{"x":123}`, true},
		{"terminalOnly", []string{added, argsDone, terminal}, `{"x":123}`, true},
		{"divergentNoReplay", []string{added, part1, divergentDone, terminal}, `{"x":123}`, true},
	}

	for _, stream := range []bool{true, false} {
		modeName := "collected"
		if stream {
			modeName = "stream"
		}
		for _, tc := range cases {
			t.Run(modeName+"/"+tc.name, func(t *testing.T) {
				s := nativeCreditServer(t, 7, availableWeeklyQuota)
				d, err := s.Pool.CodexStore.Load()
				if err != nil {
					t.Fatal(err)
				}
				a := *d.ByID("first")
				floor := 9.00
				if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
					t.Fatal(err)
				}
				sse := "data: " + strings.Join(tc.frames, "\n\ndata: ") + "\n\n"
				s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
				})
				reqBody := `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":false}`
				if stream {
					reqBody = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`
				}
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				req.Header.Set(HeaderAccount, a.Name)
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var args1, args2 string
				var id1, id2 string
				if !stream {
					var resp ChatCompletionResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
						t.Fatal(err)
					}
					if len(resp.Choices) == 0 || len(resp.Choices[0].Message.ToolCalls) != 2 {
						t.Fatalf("unexpected tool calls: %s", rec.Body.String())
					}
					id1 = resp.Choices[0].Message.ToolCalls[0].ID
					args1 = resp.Choices[0].Message.ToolCalls[0].Function.Arguments
					id2 = resp.Choices[0].Message.ToolCalls[1].ID
					args2 = resp.Choices[0].Message.ToolCalls[1].Function.Arguments
				} else {
					byIdx := map[int]*ChatToolCall{}
					for _, line := range strings.Split(rec.Body.String(), "\n") {
						line = strings.TrimSpace(line)
						if !strings.HasPrefix(line, "data:") || strings.HasSuffix(line, "[DONE]") {
							continue
						}
						var ch ChatCompletionChunk
						if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ch); err != nil {
							t.Fatal(err)
						}
						for _, c := range ch.Choices {
							for _, tc := range c.Delta.ToolCalls {
								idx := 0
								if tc.Index != nil {
									idx = *tc.Index
								}
								acc := byIdx[idx]
								if acc == nil {
									acc = &ChatToolCall{}
									byIdx[idx] = acc
								}
								acc.ID += tc.ID
								acc.Function.Arguments += tc.Function.Arguments
							}
						}
					}
					if len(byIdx) != 2 {
						t.Fatalf("expected 2 streamed tool calls, got %d: %s", len(byIdx), rec.Body.String())
					}
					id1, args1 = byIdx[0].ID, byIdx[0].Function.Arguments
					id2, args2 = byIdx[1].ID, byIdx[1].Function.Arguments
				}
				if id1 != "call_1" || id2 != "call_2" || args1 != tc.wantArgs1 || args2 != "{}" {
					t.Fatalf("got (id1=%q args1=%q, id2=%q args2=%q), want (call_1 %q, call_2 {})", id1, args1, id2, args2, tc.wantArgs1)
				}
				if tc.wantJSON1 {
					var parsed map[string]any
					if err := json.Unmarshal([]byte(args1), &parsed); err != nil {
						t.Fatalf("invalid tool JSON %q: %v", args1, err)
					}
				}
			})
		}
	}
}

func TestEdgeReview741HTTPCancelledSettlement(t *testing.T) {
	cases := []struct {
		name     string
		output   bool
		usage    string
		wantReq  int64
		wantCost float64
		wantHold bool
	}{
		{"cancelNoOutput", false, `{"input_tokens":30000,"output_tokens":0,"total_tokens":30000}`, 1, 0.24, false},
		{"deriveCancel", true, `{"output_tokens":100,"total_tokens":30100}`, 1, 0.244, false},
		{"partialCancelHold", true, `{"output_tokens":100}`, 1, 0, true},
		{"emptyCancelRelease", false, `null`, 0, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			s.Pool.UpdateCodexSeatHeadroom("acc-1", 0, true)
			s.Pool.UpdateCodexSeatHeadroom("acc-2", 0, true)
			d, err := s.Pool.CodexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			a := *d.ByID("first")
			floor := 9.00
			if _, err := s.Pool.CodexStore.CalibrateCredit(a, codex.CreditCalibration{SafetyFloorUSD: &floor}, s.Pool.now()); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				var frames []string
				if tc.output {
					frames = append(frames, `{"type":"response.output_text.delta","response_id":"resp_1","delta":"hello"}`)
				}
				frames = append(frames, `{"type":"response.cancelled","response":{"id":"resp_1","status":"cancelled","usage":`+tc.usage+`}}`)
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: " + strings.Join(frames, "\n\ndata: ") + "\n\n"))}, nil
			})
			body := `{"model":"gpt-6.3-astra","input":"` + strings.Repeat(" a", 30000) + `"}`
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+s.APIKey)
			req.Header.Set(HeaderAccount, a.Name)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "response.cancelled") {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if calls.Load() != 1 {
				t.Fatalf("cancelled turn retried: calls=%d, want 1", calls.Load())
			}
			ledger, held, err := s.Pool.snapshotCreditState()
			if err != nil {
				t.Fatal(err)
			}
			e, _ := ledger.Lookup(a)
			if e.Requests != tc.wantReq {
				t.Fatalf("requests=%d, want %d", e.Requests, tc.wantReq)
			}
			if tc.wantHold {
				if math.Abs((e.MeteredUSD+held[a.ID])-0.50) > 1e-6 {
					t.Fatalf("expected hold totaling 0.50, got metered=%.6f held=%.6f", e.MeteredUSD, held[a.ID])
				}
			} else if math.Abs(e.MeteredUSD-tc.wantCost) > 1e-6 || held[a.ID] != 0 {
				t.Fatalf("got metered=%.6f held=%.6f, want cost=%.6f held=0", e.MeteredUSD, held[a.ID], tc.wantCost)
			}
		})
	}
}
