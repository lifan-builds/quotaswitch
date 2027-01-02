// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const exhaustedCodexQuota = `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`

func nativeCreditServer(t *testing.T, days int, quota string) *Server {
	t.Helper()
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer test-token-") {
			t.Error("key sent to subscription usage")
		}
		io.WriteString(w, quota)
	})
	s.CodexResponsesURL = ""
	now := time.Now().UTC() // Freeze the pool at the same clock as the reset CLI.
	s.Pool.Now = func() time.Time { return now }
	store := s.Pool.CodexStore
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	first := now.Add(time.Duration(days) * 24 * time.Hour)
	for _, item := range []struct {
		name        string
		expiry      time.Time
		grant, used float64
	}{
		{"later", first.Add(23 * time.Hour), 90.82, 0},
		{"unknown", now.Add(time.Hour), 0, 0},
		{"expired", now, 100, 0},
		{"spent", now.Add(2 * time.Hour), 10, 10},
		{"at-floor", now.Add(90 * time.Minute), 40, 37.50},
		{"missing-key", now.Add(3 * time.Hour), 10, 0},
		{"first", first, 9.55, 0},
	} {
		key := "fixture-" + item.name
		if item.name == "missing-key" {
			key = " "
		}
		acct := codex.StoredAccount{ID: item.name, Name: item.name, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &key}, SubscriptionExpiresAt: &item.expiry, CreatedAt: now.Add(-24 * time.Hour)}
		data.Accounts = append(data.Accounts, acct)
		if item.grant > 0 {
			cal := CreditCalibrationHelper(item.grant, item.used, nil)
			if item.name == "missing-key" {
				cal.NoCardVerified = nil
			}
			if _, err := store.CalibrateCredit(acct, cal, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNativeCreditOrder(t *testing.T) {
	for _, tc := range []struct {
		name           string
		days, headroom int
		want           []string
	}{
		// Strict subscription-first: even 2-day expiring credits never pre-empt healthy OAuth.
		{"expiring soon stays OAuth first", 2, 90, []string{"acc-1", "acc-2", "first", "later"}},
		{"normal", 21, 90, []string{"acc-1", "acc-2", "first", "later"}},
		{"exhausted falls back soonest-expiring first", 21, 0, []string{"first", "later"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, tc.days, availableWeeklyQuota)
			p := s.Pool
			for _, id := range []string{"acc-1", "acc-2"} {
				p.UpdateCodexSeatHeadroom(id, tc.headroom, true)
			}
			for range 3 {
				candidates, err := p.codexCandidates("", nativePoolAuth, TierPrimary)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, c := range candidates {
					got = append(got, c.ID)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("order %v, want %v", got, tc.want)
				}
			}
			for _, alias := range []string{"first", "later", ""} {
				rt, _, err := p.RoutingSummary(s.CodexHome, nil)
				if err != nil {
					t.Fatal(err)
				}
				if alias == "" {
					if rt.CodexCredit != nil {
						t.Fatalf("cooling grant %+v", rt.CodexCredit)
					}
					break
				}
				if rt.CodexCredit == nil || rt.CodexCredit.Account != alias || rt.CodexCredit.Mode != CreditFallback || rt.CodexCredit.Model != "gpt-6.3-astra" {
					t.Fatalf("credit target %+v", rt.CodexCredit)
				}
				p.MarkCooldown(BackendCodex, alias, time.Hour)
			}
			candidates, _ := p.codexCandidates("", nativePoolAuth, TierPrimary)
			if _, hasAPI, hasRelay := candidateModes(candidates); hasAPI || hasRelay {
				t.Fatal("all grants cooling, at safety floor, unavailable or spent")
			}
		})
	}
}

func TestCodexServiceTiers(t *testing.T) {
	for _, mode := range []string{"oauth", "api_key"} {
		t.Run(mode, func(t *testing.T) {
			s := nativeCreditServer(t, 21, availableWeeklyQuota)
			s.Pool.CodexSeatMinDispatchInterval = -1
			if mode == "api_key" {
				for _, id := range []string{"acc-1", "acc-2"} {
					s.Pool.UpdateCodexSeatHeadroom(id, 0, true)
				}
			}

			// Echo the upstream frame and emit response.completed so consecutive
			// turns on the same socket settle their slots and reservations cleanly.
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := nativeCodexWSUpgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				seq := 0
				for {
					kind, data, err := c.ReadMessage()
					if err != nil || c.WriteMessage(kind, data) != nil {
						return
					}
					seq++
					term := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_echo_%d","usage":{"input_tokens":10,"output_tokens":10}}}`, seq)
					if c.WriteMessage(websocket.TextMessage, []byte(term)) != nil {
						return
					}
				}
			}))
			defer upstream.Close()
			s.CodexResponsesURL = upstream.URL
			gw := httptest.NewServer(s)
			defer gw.Close()
			ws, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-token-1"}})
			if err != nil || resp.Header.Get(HeaderAuth) != mode {
				t.Fatalf("WS route: %v %v", resp, err)
			}
			defer ws.Close()
			ws.SetReadDeadline(time.Now().Add(5 * time.Second))
			for _, tc := range []struct{ input, oauth, platform string }{
				{"", "", `"default"`},
				{`"priority"`, `"priority"`, `"priority"`},
				{`"auto"`, "", `"default"`},
				{`"fast"`, `"priority"`, `"fast"`},
				{`"default"`, "", `"default"`},
				{`null`, "", `"default"`},
			} {
				want := tc.oauth
				if mode == "api_key" {
					want = tc.platform
				}
				field := ""
				if tc.input != "" {
					field = `,"service_tier":` + tc.input
				}
				if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"`+field+`}`)); err != nil {
					t.Fatal(err)
				}
				var frame map[string]json.RawMessage
				if err := ws.ReadJSON(&frame); err != nil || string(frame["service_tier"]) != want {
					t.Fatalf("WS input=%s got=%s want=%s err=%v", tc.input, frame["service_tier"], want, err)
				}
				var done map[string]json.RawMessage
				if err := ws.ReadJSON(&done); err != nil || string(done["type"]) != `"response.completed"` {
					t.Fatalf("WS input=%s terminal=%v err=%v", tc.input, done, err)
				}
				for _, path := range []string{nativeCodexPath + "/responses", "/v1/responses", "/v1/chat/completions"} {
					var got map[string]json.RawMessage
					s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
						if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
							t.Fatal(err)
						}
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(completedCodexTestStream))}, nil
					})
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"input":"hi"`+field+`}`))
					req.Header.Set("Authorization", "Bearer test")
					if strings.HasPrefix(path, nativeCodexPath) {
						req.RemoteAddr = "127.0.0.1:5000"
						req.Header.Set("Authorization", "Bearer test-token-1")
					}
					rec := httptest.NewRecorder()
					s.ServeHTTP(rec, req)
					if rec.Code != 200 || rec.Header().Get(HeaderAuth) != mode || string(got["service_tier"]) != want {
						t.Fatalf("%s input=%s got=%s want=%s route=%s status=%d", path, tc.input, got["service_tier"], want, rec.Header().Get(HeaderAuth), rec.Code)
					}
				}
			}
		})
	}
}

func TestNativeCreditRequests(t *testing.T) {
	for _, tc := range []struct {
		name         string
		days         int
		quota, model string
		fail         int
		want         []string
		wantModel    string
	}{
		{"expiring credits never preempt healthy OAuth", 2, availableWeeklyQuota, "gpt-6.3-astra", 0, []string{"test-token-1"}, "gpt-6.3-astra"},
		{"reserve fallback zstd", 2, nearWeeklyLimit, "gpt-6.3-astra", 0, []string{"fixture-first"}, "gpt-6.3-astra"},
		{"live exhaustion fallback", 21, exhaustedCodexQuota, "gpt-fixture", 0, []string{"fixture-first"}, "gpt-6.3-astra"},
		{"exhausted key failover", 2, exhaustedCodexQuota, "gpt-6.3-astra", 429, []string{"fixture-first", "fixture-later"}, "gpt-6.3-astra"},
		{"unhealthy key failover", 2, exhaustedCodexQuota, "gpt-6.3-astra", 401, []string{"fixture-first", "fixture-later"}, "gpt-6.3-astra"},
		{"OAuth first normal", 21, availableWeeklyQuota, "gpt-6.3-astra", 0, []string{"test-token-1"}, "gpt-6.3-astra"},
		{"OAuth 429 falls back to API credits", 21, availableWeeklyQuota, "gpt-fixture", 429, []string{"test-token-1", "test-token-2", "fixture-first"}, "gpt-6.3-astra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, tc.days, tc.quota)
			raw := []byte(`{"model":"` + tc.model + `","stream":true,"input":[{"type":"additional_tools","tools":[]},{"type":"message","role":"user","content":"test"},{"type":"configuration_update","reasoning":{"effort":"xhigh"}}],"service_tier":"priority","client_metadata":{"session_id":"private"},"store":false,"reasoning":{"effort":"xhigh"},"seed":9007199254740993}`)
			enc, err := zstd.NewWriter(nil)
			if err != nil {
				t.Fatal(err)
			}
			wire := enc.EncodeAll(raw, nil)
			enc.Close()
			var got []string
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				got = append(got, token)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(body, []byte(`"model":"gpt-6.3-astra"`)) || bytes.Count(body, []byte(`"effort":"high"`)) != 2 || bytes.Contains(body, []byte("xhigh")) {
					t.Fatalf("unlocked wire payload: %s", body)
				}
				if strings.HasPrefix(token, "fixture-") {
					if r.URL.String() != DefaultOpenAIResponsesURL || r.Header.Get("Content-Encoding") != "" || r.Header.Get("ChatGPT-Account-Id") != "" || r.Header.Get("X-Codex-Turn-State") != "" {
						t.Error("platform used Codex transport")
					}
					var fields map[string]json.RawMessage
					if json.Unmarshal(body, &fields) != nil || string(fields["model"]) != "\""+tc.wantModel+"\"" || string(fields["service_tier"]) != `"priority"` || fields["client_metadata"] != nil || string(fields["seed"]) != "9007199254740993" || !bytes.Contains(fields["input"], []byte("additional_tools")) || string(fields["reasoning"]) != `{"effort":"high"}` {
						t.Fatalf("platform body %s", body)
					}
					if bytes.Contains(fields["input"], []byte("configuration_update")) != (tc.wantModel == "gpt-6.3-astra") {
						t.Fatalf("incorrect configuration for %s: %s", tc.wantModel, fields["input"])
					}
				} else {
					wantTurnState := "private"
					if len(got) > 1 {
						// Cross-seat failover strips Seat A's turn state so it never leaks to Seat B.
						wantTurnState = ""
					}
					if r.URL.String() != DefaultCodexResponsesURL || !bytes.Contains(body, []byte(`"client_metadata"`)) || r.Header.Get("Content-Encoding") != "" || r.Header.Get("X-Codex-Turn-State") != wantTurnState {
						t.Errorf("OAuth request changed on attempt %d: turn_state=%q want %q", len(got), r.Header.Get("X-Codex-Turn-State"), wantTurnState)
					}
				}
				if len(got) < len(tc.want) {
					msg := "unavailable"
					if tc.fail == 429 {
						msg = `{"error":{"code":"insufficient_quota"}}`
					}
					return &http.Response{StatusCode: tc.fail, Body: io.NopCloser(strings.NewReader(msg))}, nil
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(completedCodexTestStream))}, nil
			})
			r := httptest.NewRequest("POST", nativeCodexPath+"/responses", bytes.NewReader(wire))
			r.RemoteAddr = "127.0.0.1:5000"
			r.Header.Set("Authorization", "Bearer test-token-1")
			r.Header.Set(HeaderAccount, "unknown")
			r.Header.Set(HeaderTier, TierBackground)
			r.Header.Set(HeaderAuth, "credits_first")
			r.Header.Set("Content-Encoding", "zstd")
			r.Header.Set("X-Codex-Turn-State", "private")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			if rec.Code != 200 || !slices.Equal(got, tc.want) || rec.Header().Get(HeaderModel) != tc.wantModel || rec.Header().Get(HeaderTier) != TierPrimary || rec.Body.String() != completedCodexTestStream {
				t.Fatalf("got %v, want %v, response %d %v %s", got, tc.want, rec.Code, rec.Header(), rec.Body)
			}
			if strings.HasPrefix(got[len(got)-1], "fixture-") {
				alias := strings.TrimPrefix(got[len(got)-1], "fixture-")
				if rec.Header().Get(HeaderAuth) != "api_key" || rec.Header().Get(HeaderAccount) != alias || s.Stats.PromoCreditRequests.Load() != 1 {
					t.Fatalf("API route %v", rec.Header())
				}
				report, err := s.Pool.CreditsSummary()
				if err != nil {
					t.Fatal(err)
				}
				for _, acct := range report.Accounts {
					if acct.ID == alias {
						if acct.Requests != 1 || acct.LastModel != tc.wantModel || acct.InputTokens != 2 || acct.OutputTokens != 3 || acct.MeteredUSD <= 0 {
							t.Fatalf("metering %+v", acct)
						}
					} else if acct.Requests != 0 {
						t.Fatalf("charged %s", acct.ID)
					}
					if acct.ID == "first" && alias == "later" && (!acct.CoolingDown || acct.Exhausted != (tc.fail == 429)) {
						t.Fatalf("failure state %+v", acct)
					}
				}
			} else if rec.Header().Get(HeaderAuth) != "oauth" || s.Stats.PromoCreditRequests.Load() != 0 {
				t.Fatalf("OAuth route %v", rec.Header())
			}
		})
	}
}

func TestNativeCreditFailoverRegressions(t *testing.T) {
	for _, tc := range []struct {
		name           string
		firstStatus    int
		firstBody      string
		mutate         func(s *Server, data *codex.AccountsStore)
		wantStatus     int
		wantCalls      []string
		wantServed     string
		wantFirstExh   bool
		wantFirstCool  bool
		wantFirstReqs  int64
		wantFirstInTok int64
		wantLaterInTok int64
	}{
		{
			name:        "midflight exhausted grant skipped",
			firstStatus: 503,
			firstBody:   "unavailable",
			mutate: func(s *Server, data *codex.AccountsStore) {
				s.Pool.MarkAPIKeyExhausted(*data.ByID("later"))
			},
			wantStatus:    503,
			wantCalls:     []string{"fixture-first"},
			wantFirstCool: true,
		},
		{
			name:        "midflight grant at safety floor skipped",
			firstStatus: 503,
			firstBody:   "unavailable",
			mutate: func(s *Server, data *codex.AccountsStore) {
				// Leave exactly $3.00 (at the safety floor) on later ($90.82 grant).
				s.Pool.RecordAPIKeyUsage(*data.ByID("later"), codex.CreditCallDelta{CostUSD: 87.82})
			},
			wantStatus:    503,
			wantCalls:     []string{"fixture-first"},
			wantFirstCool: true,
		},
		{
			name:        "midflight expired grant skipped",
			firstStatus: 503,
			firstBody:   "unavailable",
			mutate: func(s *Server, data *codex.AccountsStore) {
				exp := data.ByID("later").SubscriptionExpiresAt.Add(time.Second)
				s.Pool.Now = func() time.Time { return exp }
			},
			wantStatus:    503,
			wantCalls:     []string{"fixture-first"},
			wantFirstCool: true,
		},
		{
			name:           "http 400 billing hard limit fails over and marks exhausted",
			firstStatus:    400,
			firstBody:      `{"error":{"code":"billing_hard_limit_reached","message":"Billing hard limit has been reached."}}`,
			wantStatus:     200,
			wantCalls:      []string{"fixture-first", "fixture-later"},
			wantServed:     "later",
			wantFirstExh:   true,
			wantFirstCool:  true,
			wantLaterInTok: 2,
		},
		{
			name:           "http 429 insufficient quota fails over and marks exhausted",
			firstStatus:    429,
			firstBody:      `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota."}}`,
			wantStatus:     200,
			wantCalls:      []string{"fixture-first", "fixture-later"},
			wantServed:     "later",
			wantFirstExh:   true,
			wantFirstCool:  true,
			wantLaterInTok: 2,
		},
		{
			name:           "sse billing hard limit fails over and marks exhausted",
			firstStatus:    200,
			firstBody:      "data: " + `{"type":"response.failed","response":{"error":{"code":"billing_hard_limit_reached","message":"Billing hard limit has been reached."}}}` + "\n\n",
			wantStatus:     200,
			wantCalls:      []string{"fixture-first", "fixture-later"},
			wantServed:     "later",
			wantFirstExh:   true,
			wantFirstCool:  true,
			wantLaterInTok: 2,
		},
		{
			name:           "sse insufficient quota fails over and marks exhausted",
			firstStatus:    200,
			firstBody:      "data: " + `{"type":"response.failed","response":{"error":{"code":"insufficient_quota","message":"You exceeded your current quota."}}}` + "\n\n",
			wantStatus:     200,
			wantCalls:      []string{"fixture-first", "fixture-later"},
			wantServed:     "later",
			wantFirstExh:   true,
			wantFirstCool:  true,
			wantLaterInTok: 2,
		},
		{
			name:           "sse model_not_found fails over without cooling or metering",
			firstStatus:    200,
			firstBody:      "data: " + `{"type":"response.failed","response":{"error":{"code":"model_not_found","message":"model does not exist"}}}` + "\n\n",
			wantStatus:     200,
			wantCalls:      []string{"fixture-first", "fixture-later"},
			wantServed:     "later",
			wantFirstCool:  false,
			wantLaterInTok: 2,
		},
		{
			name:           "sse retryable failure meters reported usage once",
			firstStatus:    200,
			firstBody:      "data: " + `{"type":"response.failed","response":{"error":{"code":"server_error","message":"unavailable"},"usage":{"input_tokens":1000,"output_tokens":10}}}` + "\n\n",
			wantStatus:     200,
			wantCalls:      []string{"fixture-first", "fixture-later"},
			wantServed:     "later",
			wantFirstCool:  true,
			wantFirstReqs:  1,
			wantFirstInTok: 1000,
			wantLaterInTok: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, 7, exhaustedCodexQuota)
			data, err := s.Pool.CodexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			var calls []string
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				calls = append(calls, token)
				if len(calls) == 1 {
					if tc.mutate != nil {
						tc.mutate(s, data)
					}
					return &http.Response{
						StatusCode: tc.firstStatus,
						Header:     http.Header{"Content-Type": {"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader(tc.firstBody)),
					}, nil
				}
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(completedCodexTestStream)),
				}, nil
			})
			r := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"test","store":false}`))
			r.RemoteAddr = "127.0.0.1:5000"
			r.Header.Set("Authorization", "Bearer test-token-1")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			if rec.Code != tc.wantStatus || !slices.Equal(calls, tc.wantCalls) {
				t.Fatalf("status=%d (want %d) calls=%v (want %v) body=%q", rec.Code, tc.wantStatus, calls, tc.wantCalls, rec.Body.String())
			}
			if tc.wantStatus == 200 && (rec.Header().Get(HeaderAccount) != tc.wantServed || rec.Body.String() != completedCodexTestStream) {
				t.Fatalf("served=%q body=%q", rec.Header().Get(HeaderAccount), rec.Body.String())
			}
			ledger, err := s.Pool.CodexStore.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			first, _ := ledger.Lookup(*data.ByID("first"))
			later, _ := ledger.Lookup(*data.ByID("later"))
			if first.Exhausted != tc.wantFirstExh || first.Requests != tc.wantFirstReqs || first.InputTokens != tc.wantFirstInTok {
				t.Fatalf("first ledger=%+v", first)
			}
			if tc.wantFirstInTok > 0 && first.MeteredUSD <= 0 {
				t.Fatalf("expected metered cost on first: %+v", first)
			}
			if s.Pool.isCoolingDown(BackendCodex, "first", s.Pool.now()) != tc.wantFirstCool {
				t.Fatalf("first cooling=%t, want %t", s.Pool.isCoolingDown(BackendCodex, "first", s.Pool.now()), tc.wantFirstCool)
			}
			if later.InputTokens != tc.wantLaterInTok {
				t.Fatalf("later ledger=%+v, want input_tokens=%d", later, tc.wantLaterInTok)
			}
		})
	}
}

func TestConcurrentInFlightCreditSafetyFloor(t *testing.T) {
	t.Run("concurrent requests near floor cannot exceed usable headroom and fail over cleanly", func(t *testing.T) {
		s := nativeCreditServer(t, 2, exhaustedCodexQuota)
		now := s.Pool.now()
		data, err := s.Pool.CodexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		// Seed first org at $5.00 remaining ($2.00 usable above $3.00 floor -> max 4 concurrent $0.50 primary reservations).
		if _, err := s.Pool.CodexStore.CalibrateCredit(*data.ByID("first"), CreditCalibrationHelper(40.0, 35.0, nil), now); err != nil {
			t.Fatal(err)
		}
		// Exhaust both OAuth seats in pool headroom cache so all 10 goroutines race straight into API credits.
		for _, id := range []string{"acc-1", "acc-2"} {
			s.Pool.UpdateCodexSeatHeadroom(id, 0, true)
		}

		const workers = 10
		const maxFirstConcurrent = 4 // floor($2.00 / $0.50)
		var firstInFlight, firstPeak, firstTotal, laterTotal atomic.Int32
		firstFilled := make(chan struct{})
		releaseFirst := make(chan struct{})
		var closeFilled sync.Once

		// Heavy usage stream (~$0.48 per gpt-6.3-astra call: 60k uncached input * $8/M = $0.48).
		heavyStream := "data: " + `{"type":"response.completed","response":{"id":"resp_heavy","usage":{"input_tokens":60000,"output_tokens":0}}}` + "\n\ndata: [DONE]\n\n"

		s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			switch tok {
			case "fixture-first":
				cur := firstInFlight.Add(1)
				for {
					prev := firstPeak.Load()
					if cur <= prev || firstPeak.CompareAndSwap(prev, cur) {
						break
					}
				}
				firstTotal.Add(1)
				if cur == maxFirstConcurrent {
					closeFilled.Do(func() { close(firstFilled) })
				}
				<-releaseFirst
				firstInFlight.Add(-1)
			case "fixture-later":
				laterTotal.Add(1)
			default:
				t.Errorf("unexpected token %q", tok)
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(heavyStream)),
			}, nil
		})

		start := make(chan struct{})
		codes := make([]int, workers)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				r := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"test","store":false}`))
				r.RemoteAddr = "127.0.0.1:5000"
				r.Header.Set("Authorization", "Bearer test-token-1")
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, r)
				codes[idx] = rec.Code
			}(i)
		}
		close(start)

		select {
		case <-firstFilled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first org in-flight slots to fill")
		}
		// Give the remaining 6 workers time to hit the reservation gate and fail over to later while first is held full.
		deadline := time.Now().Add(5 * time.Second)
		for laterTotal.Load() < workers-maxFirstConcurrent && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(releaseFirst)
		wg.Wait()

		for i, code := range codes {
			if code != 200 {
				t.Fatalf("worker %d status=%d, want 200", i, code)
			}
		}
		if peak := firstPeak.Load(); peak > maxFirstConcurrent {
			t.Fatalf("first org concurrent peak=%d, exceeded budget cap %d", peak, maxFirstConcurrent)
		}
		if got := firstTotal.Load(); got != maxFirstConcurrent {
			t.Fatalf("first org total calls=%d, want %d (overflow must fail over to later)", got, maxFirstConcurrent)
		}
		if got := laterTotal.Load(); got != workers-maxFirstConcurrent {
			t.Fatalf("later org total calls=%d, want %d", got, workers-maxFirstConcurrent)
		}
		report, err := s.Pool.CreditsSummary()
		if err != nil {
			t.Fatal(err)
		}
		if report.TotalInFlightUSD != 0 {
			t.Fatalf("leaked in-flight reservation: $%.2f", report.TotalInFlightUSD)
		}
		for _, acct := range report.Accounts {
			if acct.ID == "first" {
				// 4 calls * $0.48 = $1.92 spent -> $3.08 remaining ($0.08 usable < $0.50 primary reserve).
				if acct.RemainingUSD < codex.CreditSafetyFloorUSD || acct.RemainingUSD <= 0 {
					t.Fatalf("first org crossed safety floor: %+v", acct)
				}
			}
		}
	})

	t.Run("single org near floor refuses overflow with 429 and never crosses zero", func(t *testing.T) {
		s := nativeCreditServer(t, 2, exhaustedCodexQuota)
		now := s.Pool.now()
		data, err := s.Pool.CodexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		// Keep only OAuth seats (exhausted) and first org with $4.00 remaining ($1.00 usable -> max 2 concurrent $0.50 calls).
		data.Accounts = []codex.StoredAccount{*data.ByID("acc-1"), *data.ByID("first")}
		if err := s.Pool.CodexStore.Save(data); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Pool.CodexStore.CalibrateCredit(*data.ByID("first"), CreditCalibrationHelper(40.0, 36.0, nil), now); err != nil {
			t.Fatal(err)
		}
		s.Pool.UpdateCodexSeatHeadroom("acc-1", 0, true)

		const workers = 10
		const maxAdmitted = 2
		var admitted atomic.Int32
		filled := make(chan struct{})
		release := make(chan struct{})
		var closeFilled sync.Once
		// Each admitted call costs $0.56 (70k uncached input on gpt-6.3-astra * $8/M = $0.56) -> 2 calls = $1.12 -> remaining $2.88 (> $0.00, below $3.00 floor).
		heavyStream := "data: " + `{"type":"response.completed","response":{"id":"resp_heavy2","usage":{"input_tokens":70000,"output_tokens":0}}}` + "\n\ndata: [DONE]\n\n"

		s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
			if admitted.Add(1) == maxAdmitted {
				closeFilled.Do(func() { close(filled) })
			}
			<-release
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(heavyStream)),
			}, nil
		})

		start := make(chan struct{})
		codes := make([]int, workers)
		bodies := make([]string, workers)
		var rejected atomic.Int32
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				r := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"test","store":false}`))
				r.RemoteAddr = "127.0.0.1:5000"
				r.Header.Set("Authorization", "Bearer test-token-1")
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, r)
				codes[idx] = rec.Code
				bodies[idx] = rec.Body.String()
				if rec.Code == http.StatusTooManyRequests {
					rejected.Add(1)
				}
			}(i)
		}
		close(start)

		select {
		case <-filled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for admitted workers")
		}
		deadline := time.Now().Add(5 * time.Second)
		for rejected.Load() < workers-maxAdmitted && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
		wg.Wait()

		okCount, rejCount := 0, 0
		for i, code := range codes {
			switch code {
			case 200:
				okCount++
			case http.StatusTooManyRequests:
				rejCount++
				if !strings.Contains(bodies[i], "credit_balance_exhausted") && !strings.Contains(bodies[i], "quota_exhausted") {
					t.Fatalf("worker %d 429 body=%q, want credit_balance_exhausted or quota_exhausted", i, bodies[i])
				}
			default:
				t.Fatalf("worker %d unexpected status=%d body=%q", i, code, bodies[i])
			}
		}
		if okCount != maxAdmitted || rejCount != workers-maxAdmitted || admitted.Load() != maxAdmitted {
			t.Fatalf("ok=%d rejected=%d upstream_hits=%d, want %d/%d/%d", okCount, rejCount, admitted.Load(), maxAdmitted, workers-maxAdmitted, maxAdmitted)
		}

		// Org is now at $2.88 remaining (below $3.00 safety floor, well above $0.00 overage).
		report, err := s.Pool.CreditsSummary()
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Accounts) != 1 || report.Accounts[0].RemainingUSD <= 0 || report.Accounts[0].UsableUSD != 0 || !report.Accounts[0].AtSafetyFloor || report.ActivePoolAccounts != 0 {
			t.Fatalf("unexpected post-burst credit state: %+v", report)
		}
		rt, _, err := s.Pool.RoutingSummary(s.CodexHome, nil)
		if err != nil || rt.CodexCredit != nil {
			t.Fatalf("expected CodexCredit=nil at safety floor, got %+v err=%v", rt.CodexCredit, err)
		}
		// Subsequent request fails closed immediately without hitting upstream.
		rNext := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true,"input":"test","store":false}`))
		rNext.RemoteAddr = "127.0.0.1:5000"
		rNext.Header.Set("Authorization", "Bearer test-token-1")
		recNext := httptest.NewRecorder()
		s.ServeHTTP(recNext, rNext)
		if recNext.Code != http.StatusTooManyRequests || admitted.Load() != maxAdmitted {
			t.Fatalf("post-floor request status=%d hits=%d, want 429 and no extra upstream hit", recNext.Code, admitted.Load())
		}
	})

	t.Run("concurrent platform image calls near floor cannot race past reserve", func(t *testing.T) {
		s := nativeCreditServer(t, 2, exhaustedCodexQuota)
		now := s.Pool.now()
		data, err := s.Pool.CodexStore.Load()
		if err != nil {
			t.Fatal(err)
		}
		data.Accounts = []codex.StoredAccount{*data.ByID("first")}
		if err := s.Pool.CodexStore.Save(data); err != nil {
			t.Fatal(err)
		}
		// $3.60 remaining -> $0.60 usable above $3.00 floor; each n=2 high image call costs $0.34 -> max 1 concurrent!
		if _, err := s.Pool.CodexStore.CalibrateCredit(*data.ByID("first"), CreditCalibrationHelper(40.0, 36.40, nil), now); err != nil {
			t.Fatal(err)
		}

		const workers = 8
		var hits atomic.Int32
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			once.Do(func() { close(entered) })
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"created":1,"data":[{"b64_json":"AA=="}]}`))
		}))
		defer upstream.Close()
		s.OpenAIBaseURL = upstream.URL
		s.HTTPClient = upstream.Client()

		start := make(chan struct{})
		codes := make([]int, workers)
		var rejected atomic.Int32
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"gpt-image-1","quality":"high","n":2}`))
				req.Header.Set("Authorization", "Bearer test")
				if idx%2 == 0 {
					req.Header.Set(HeaderAccount, "first")
				}
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, req)
				codes[idx] = rec.Code
				if rec.Code == http.StatusTooManyRequests {
					rejected.Add(1)
				}
			}(i)
		}
		close(start)
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for admitted image worker")
		}
		deadline := time.Now().Add(5 * time.Second)
		for rejected.Load() < workers-1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		close(release)
		wg.Wait()

		if hits.Load() != 1 || rejected.Load() != workers-1 {
			t.Fatalf("hits=%d rejected=%d codes=%v, want 1/%d", hits.Load(), rejected.Load(), codes, workers-1)
		}
		report, err := s.Pool.CreditsSummary()
		if err != nil {
			t.Fatal(err)
		}
		if report.TotalInFlightUSD != 0 || report.Accounts[0].RemainingUSD < codex.CreditSafetyFloorUSD {
			t.Fatalf("unexpected image post-burst credit state: %+v", report)
		}
	})
}

func TestChatCompletionsRetryMetering(t *testing.T) {
	for _, stream := range []string{"true", "false"} {
		t.Run("stream="+stream, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			data, err := s.Pool.CodexStore.Load()
			if err != nil {
				t.Fatal(err)
			}
			data.Accounts = []codex.StoredAccount{*data.ByID("first"), *data.ByID("later")}
			data.ActiveAccountID = nil
			if err := s.Pool.CodexStore.Save(data); err != nil {
				t.Fatal(err)
			}
			var calls []string
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				calls = append(calls, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				body := completedCodexTestStream
				if len(calls) == 1 {
					body = "data: " + `{"type":"response.failed","response":{"error":{"code":"server_error","message":"unavailable"},"usage":{"input_tokens":1000,"output_tokens":10}}}` + "\n\n"
				}
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": {"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","stream":`+stream+`,"messages":[{"role":"user","content":"test"}]}`))
			r.Header.Set("Authorization", "Bearer test")
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, r)
			if rec.Code != 200 || !slices.Equal(calls, []string{"fixture-first", "fixture-later"}) || !strings.Contains(rec.Body.String(), "healthy reply") {
				t.Fatalf("status=%d calls=%v body=%s", rec.Code, calls, rec.Body.String())
			}
			ledger, err := s.Pool.CodexStore.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			first, _ := ledger.Lookup(*data.ByID("first"))
			later, _ := ledger.Lookup(*data.ByID("later"))
			if first.Requests != 1 || first.InputTokens != 1000 || first.OutputTokens != 10 || first.MeteredUSD <= 0 {
				t.Fatalf("first ledger=%+v", first)
			}
			if later.Requests != 1 || later.InputTokens != 2 || later.OutputTokens != 3 || later.MeteredUSD <= 0 {
				t.Fatalf("later ledger=%+v", later)
			}
		})
	}
}

func TestCreditAdmissionAcrossRoutes(t *testing.T) {
	p := nativeCreditServer(t, 2, exhaustedCodexQuota).Pool
	store := p.CodexStore
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"acc-1", "acc-2"} {
		p.UpdateCodexSeatHeadroom(id, 0, true)
	}
	for _, mode := range []string{"auto", "api_key", nativePoolAuth} {
		for range 3 {
			got, err := p.codexCandidates("", mode, TierPrimary)
			if err != nil || len(got) != 2 || got[0].ID != "first" || got[1].ID != "later" {
				t.Errorf("%s must admit funded routes in exact expiry order, count=%d err=%v", mode, len(got), err)
				break
			}
		}
	}
	for _, id := range []string{"unknown", "at-floor", "spent"} {
		if got, _ := p.OpenAIAPIKeyCandidates(id); len(got) > 0 {
			t.Errorf("pin bypassed budget for %s", id)
		}
		if res, ok := p.reserveAPIKeyCredit(*data.ByID(id), creditReservePrimaryUSD, false); ok {
			res.Release()
			t.Errorf("reserved %s", id)
		}
	}

	// Duplicate organization ID quarantines both routes.
	org := "org-fixture"
	data.ByID("first").AuthData.AccountID = &org
	data.ByID("later").AuthData.AccountID = &org
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	for _, filter := range []string{"", "first", "later"} {
		if got, _ := p.OpenAIAPIKeyCandidates(filter); len(got) != 0 {
			t.Errorf("duplicate organization admitted by filter %q", filter)
		}
	}
	if res, ok := p.reserveAPIKeyCredit(*data.ByID("first"), creditReservePrimaryUSD, false); ok {
		res.Release()
		t.Errorf("reserved duplicate organization account")
	}
	report, err := p.CreditsSummary()
	if err != nil {
		t.Fatal(err)
	}
	if report.ActivePoolAccounts != 0 || report.TotalUsableUSD != 0 {
		t.Errorf("ambiguous org balance counted: active=%d usable=%v", report.ActivePoolAccounts, report.TotalUsableUSD)
	}

	// Distinct org IDs but duplicate API key also quarantines both routes.
	org1, org2 := "org-one", "org-two"
	sharedKey := "sk-shared-fixture"
	data.ByID("first").AuthData.AccountID = &org1
	data.ByID("later").AuthData.AccountID = &org2
	data.ByID("first").AuthData.Key = &sharedKey
	data.ByID("later").AuthData.Key = &sharedKey
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	for _, filter := range []string{"", "first", "later"} {
		if got, _ := p.OpenAIAPIKeyCandidates(filter); len(got) != 0 {
			t.Errorf("duplicate key admitted by filter %q", filter)
		}
	}
	report, err = p.CreditsSummary()
	if err != nil {
		t.Fatal(err)
	}
	if report.ActivePoolAccounts != 0 || report.TotalUsableUSD != 0 {
		t.Errorf("ambiguous key balance counted: active=%d usable=%v", report.ActivePoolAccounts, report.TotalUsableUSD)
	}
}

func TestRequestSizedCreditReservationPreventsFloorCrossing(t *testing.T) {
	s := nativeCreditServer(t, 2, exhaustedCodexQuota)
	store := s.Pool.CodexStore
	now := s.Pool.now()
	data, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Keep only OAuth seats (exhausted) and a single API-key org with $4.00 remaining ($1.00 usable above $3.00 floor).
	data.Accounts = []codex.StoredAccount{*data.ByID("acc-1"), *data.ByID("acc-2"), *data.ByID("first")}
	if err := store.Save(data); err != nil {
		t.Fatal(err)
	}
	first := *data.ByID("first")
	if _, err := store.CalibrateCredit(first, CreditCalibrationHelper(40, 36, nil), now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"acc-1", "acc-2"} {
		s.Pool.UpdateCodexSeatHeadroom(id, 0, true)
	}

	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","status":"completed","data":[],"usage":{"input_tokens":10,"output_tokens":5}}`))
	}))
	defer upstream.Close()
	s.OpenAIBaseURL = upstream.URL
	s.CodexResponsesURL = upstream.URL
	s.HTTPClient = upstream.Client()

	// 1. Responses request with max_output_tokens=100000 on gpt-6.3-astra ($4.00 output reserve > $1.00 usable) must fail closed even when pinned.
	for _, pinned := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","max_output_tokens":100000,"input":"hi"}`))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set(HeaderAuth, "api_key")
		if pinned {
			req.Header.Set(HeaderAccount, "first")
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("large max_output_tokens (pinned=%t): status=%d body=%s, want 429", pinned, rec.Code, rec.Body.String())
		}
	}

	// 2. Chat completions request with large prompt (~450KB -> ~150k tokens -> ~$1.20 input > $1.00 usable) must fail closed.
	largePrompt := strings.Repeat("a", 450*1024)
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"`+largePrompt+`"}]}`))
	chatReq.Header.Set("Authorization", "Bearer test")
	chatReq.Header.Set(HeaderAuth, "api_key")
	chatRec := httptest.NewRecorder()
	s.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusTooManyRequests {
		t.Fatalf("large prompt chat: status=%d body=%s, want 429", chatRec.Code, chatRec.Body.String())
	}

	// 3. Batch and video job creation require creditReserveJobUSD ($2.00 > $1.00 usable) and must fail closed.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/batches", `{"input_file_id":"file-1","endpoint":"/v1/embeddings","completion_window":"24h"}`},
		{"/v1/videos", `{"model":"sora-2","prompt":"sunset"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set(HeaderAccount, "first")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s with $1.00 usable: status=%d body=%s, want 429", tc.path, rec.Code, rec.Body.String())
		}
	}

	if upstreamHits.Load() != 0 {
		t.Fatalf("rejected floor-crossing requests hit upstream %d times", upstreamHits.Load())
	}

	// 4. Small responses request ($0.50 reserve <= $1.00 usable) succeeds, and after topping up to $6.00 ($3.00 usable) /v1/videos succeeds.
	smallReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","max_output_tokens":200,"input":"hi"}`))
	smallReq.Header.Set("Authorization", "Bearer test")
	smallReq.Header.Set(HeaderAuth, "api_key")
	smallRec := httptest.NewRecorder()
	s.ServeHTTP(smallRec, smallReq)
	if smallRec.Code != http.StatusOK || upstreamHits.Load() != 1 {
		t.Fatalf("small responses: status=%d hits=%d body=%s", smallRec.Code, upstreamHits.Load(), smallRec.Body.String())
	}

	if _, err := store.CalibrateCredit(first, CreditCalibrationHelper(40, 34, nil), now); err != nil {
		t.Fatal(err)
	}
	videoReq := httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"model":"sora-2","prompt":"sunset"}`))
	videoReq.Header.Set("Authorization", "Bearer test")
	videoRec := httptest.NewRecorder()
	s.ServeHTTP(videoRec, videoReq)
	if videoRec.Code != http.StatusOK || upstreamHits.Load() != 2 {
		t.Fatalf("videos with $3.00 usable: status=%d hits=%d body=%s", videoRec.Code, upstreamHits.Load(), videoRec.Body.String())
	}
}

func TestZeroFloorOfficialCreditsAndSubscriptionFirstAutoFallback(t *testing.T) {
	store := codex.NewStore(t.TempDir(), t.TempDir())
	now := time.Date(2027, 1, 1, 23, 50, 0, 0, time.UTC)
	exp29 := time.Date(2027, 1, 29, 0, 0, 0, 0, time.UTC)
	exp30 := time.Date(2027, 1, 30, 0, 0, 0, 0, time.UTC)

	ws1, ws2 := "ws-oauth-1", "ws-oauth-2"
	tok1 := makeGatewayTestJWT(t, now.Add(time.Hour))
	tok2 := makeGatewayTestJWT(t, now.Add(time.Hour))
	k1, k2, k3 := "sk-org1", "sk-org2", "sk-org3"
	org1, org2, org3 := "org-1", "org-2", "org-3"
	active := "oauth-1"

	accounts := []codex.StoredAccount{
		{ID: "oauth-1", Name: "oauth-1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: tok1, AccountID: &ws1}, CreatedAt: now},
		{ID: "oauth-2", Name: "oauth-2", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{Type: codex.AuthModeChatGPT, AccessToken: tok2, AccountID: &ws2}, CreatedAt: now},
		{ID: "api-1", Name: "api-clfgpt3-exp0129", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k1, AccountID: &org1}, SubscriptionExpiresAt: &exp29, CreatedAt: now},
		{ID: "api-2", Name: "api-gameoflifan-exp0129", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k2, AccountID: &org2}, SubscriptionExpiresAt: &exp29, CreatedAt: now},
		{ID: "api-3", Name: "api-lifanbuilds-exp0130", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Type: codex.AuthModeAPIKey, Key: &k3, AccountID: &org3}, SubscriptionExpiresAt: &exp30, CreatedAt: now},
	}
	if err := store.Save(&codex.AccountsStore{Version: 1, ActiveAccountID: &active, Accounts: accounts}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	noCard := true
	for _, tc := range []struct {
		acct       codex.StoredAccount
		grant, rem float64
	}{
		{accounts[2], 40, 33.78},
		{accounts[3], 40, 39.33},
		{accounts[4], 120, 119.57},
	} {
		g, r := tc.grant, tc.rem
		if _, err := store.CalibrateCredit(tc.acct, codex.CreditCalibration{
			GrantUSD:       &g,
			RemainingUSD:   &r,
			SafetyFloorUSD: &zero,
			NoCardVerified: &noCard,
			ResetMetered:   true,
		}, now); err != nil {
			t.Fatal(err)
		}
	}

	pool := NewPool(store, nil, nil, nil)
	pool.Now = func() time.Time { return now }
	pool.UpdateCodexSeatHeadroom("oauth-1", 0, true)
	pool.UpdateCodexSeatHeadroom("oauth-2", 28, true)

	// 1. Credits summary reflects $0.00 safety floor and full $192.68 usable across all 3 orgs.
	report, err := pool.CreditsSummary()
	if err != nil {
		t.Fatal(err)
	}
	if report.SafetyFloorUSD != 0 || report.TotalRemainingUSD != 192.68 || report.TotalUsableUSD != 192.68 || report.ActivePoolAccounts != 3 {
		t.Fatalf("unexpected zero-floor summary: %+v", report)
	}

	// 2. While oauth-2 has headroom, routing stays strictly subscription-first (OAuth first, API fallback standby).
	rt, _, _ := pool.RoutingSummary("", nil)
	if rt.Primary.Account != "oauth-2" || rt.AutopilotState != "oauth_first_credit_fallback" ||
		rt.CodexCredit == nil || rt.CodexCredit.Account != "api-clfgpt3-exp0129" ||
		rt.CodexCredit.UsableUSD != 33.78 || rt.CodexCredit.SafetyFloorUSD != 0 {
		t.Fatalf("unexpected subscription-first routing summary: %+v", rt)
	}

	var seenAuth []string
	var seenModels []string
	var mu sync.Mutex
	srv := NewServer(pool, store.CodexHome, "test")
	srv.HTTPClient = &http.Client{Transport: codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		seenAuth = append(seenAuth, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if m, _ := body["model"].(string); m != "" {
			seenModels = append(seenModels, m)
		}
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(completedCodexTestStream)),
		}, nil
	})}

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"ping","stream":true}`))
		req.Header.Set("Authorization", "Bearer test")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// Request with healthy oauth-2 MUST hit OAuth only, never API credits.
	if rec := send(); rec.Code != http.StatusOK {
		t.Fatalf("oauth request failed: %d %s", rec.Code, rec.Body.String())
	}
	if len(seenAuth) != 1 || seenAuth[0] != tok2 {
		t.Fatalf("expected OAuth seat oauth-2 first, got auth=%v", seenAuth)
	}

	// 3. Once ALL OAuth seats are exhausted, API credits automatically activate in strict expiry-first order on gpt-6.3-astra.
	pool.UpdateCodexSeatHeadroom("oauth-2", 0, true)
	cands, err := pool.CodexCandidatesWithMode("", "auto")
	if err != nil {
		t.Fatal(err)
	}
	var candNames []string
	for _, c := range cands {
		candNames = append(candNames, c.Account.Name)
	}
	wantOrder := []string{"api-clfgpt3-exp0129", "api-gameoflifan-exp0129", "api-lifanbuilds-exp0130"}
	if !slices.Equal(candNames, wantOrder) {
		t.Fatalf("fallback candidate order = %v, want %v", candNames, wantOrder)
	}
	if rec := send(); rec.Code != http.StatusOK {
		t.Fatalf("auto credit fallback failed: %d %s", rec.Code, rec.Body.String())
	}
	if len(seenAuth) != 2 || seenAuth[1] != k1 || seenModels[1] != DefaultCodexModel {
		t.Fatalf("expected automatic fallback to %s on %s, got auth=%v models=%v", k1, DefaultCodexModel, seenAuth, seenModels)
	}

	// 4. With $0 floor, balance below $3.00 (e.g. $1.50) remains spendable until $0.00.
	remLow := 1.50
	if _, err := store.CalibrateCredit(accounts[2], codex.CreditCalibration{RemainingUSD: &remLow, SafetyFloorUSD: &zero, ResetMetered: true}, now); err != nil {
		t.Fatal(err)
	}
	if rec := send(); rec.Code != http.StatusOK || len(seenAuth) != 3 || seenAuth[2] != k1 {
		t.Fatalf("expected $1.50 balance with $0 floor to stay spendable on api-1, status=%d auth=%v", rec.Code, seenAuth)
	}

	// 5. When an OAuth seat recovers headroom, routing automatically returns to OAuth first.
	pool.UpdateCodexSeatHeadroom("oauth-1", 50, true)
	if rec := send(); rec.Code != http.StatusOK || len(seenAuth) != 4 || seenAuth[3] != tok1 {
		t.Fatalf("expected automatic return to OAuth after recovery, status=%d auth=%v", rec.Code, seenAuth)
	}
}
