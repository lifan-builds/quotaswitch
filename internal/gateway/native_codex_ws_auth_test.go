// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func TestNativeCodexWSForcedRefresh(t *testing.T) {
	for _, outcome := range []string{"canceled", "rejected"} {
		t.Run(outcome, func(t *testing.T) {
			store := codex.NewStore(t.TempDir(), t.TempDir())
			acct := codex.StoredAccount{ID: "seat", Name: "seat", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "test-access", RefreshToken: "test-refresh"}}
			if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}}); err != nil {
				t.Fatal(err)
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(401)
				io.WriteString(w, `{"error":"invalid_token"}`)
			}))
			defer up.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p := NewPool(store, nil, nil, nil)
			p.CodexRunning = func() bool { return false }
			p.CircuitBreaker = codex.NewOAuthCircuitBreaker(codex.OAuthCircuitBreakerConfig{Threshold401: 2})
			p.CodexOAuth.Issuer = up.URL
			refreshes := 0
			p.CodexOAuth.HTTPClient = &http.Client{Transport: codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				refreshes++
				if outcome == "canceled" {
					cancel()
					return nil, context.Canceled
				}
				return &http.Response{StatusCode: 401, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
			})}
			s := NewServer(p, store.CodexHome, "")
			s.CodexResponsesURL = up.URL + "/responses"
			rec := httptest.NewRecorder()
			s.serveNativeCodexWebSocket(&statusCaptureWriter{ResponseWriter: rec}, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil))
			if refreshes != 1 || p.CodexOAuthDisabled() {
				t.Errorf("refreshes=%d circuit disabled=%v", refreshes, p.CodexOAuthDisabled())
			}
			if outcome == "canceled" && (p.isCoolingDown(BackendCodex, acct.ID, p.now()) || rec.Body.Len() != 0) {
				t.Error("canceled refresh cooled seat or wrote response")
			}
			// One more event must hit the threshold only after a genuine rejection.
			if tripped, _ := p.recordCodexOAuthCircuitEvent(codex.OAuthCircuitEvent401, acct.ID, 401, "probe"); tripped != (outcome == "rejected") {
				t.Errorf("unexpected breaker count, tripped=%v", tripped)
			}
		})
	}
}

func TestNativeCodexWSAuthEvidence(t *testing.T) {
	deactivated := codex.AuthEvidence{Status: 401, RequestID: "Req.A-1", BodyRequestID: "body-401", Code: "account_deactivated"}
	forbidden := codex.AuthEvidence{Status: 403, RequestID: "Body_403", Code: "permission_denied"}
	expired := codex.AuthEvidence{Status: 401, RequestID: "Req.Expired", BodyRequestID: "Body_Expired", Code: "invalid_token"}
	disabled403 := codex.AuthEvidence{Status: 403, RequestID: "Req.403", BodyRequestID: "body-403", Code: "account_deactivated"}
	for _, tc := range []struct {
		name    string
		status  int
		refresh bool
		want    []codex.AuthEvidence
	}{
		{"deactivated", 401, false, []codex.AuthEvidence{deactivated}},
		{"deactivated forbidden", 403, false, []codex.AuthEvidence{disabled403}},
		{"ambiguous forbidden", 403, false, []codex.AuthEvidence{forbidden}},
		{"log unavailable", 500, false, []codex.AuthEvidence{expired}},
		{"refresh succeeds", 101, true, []codex.AuthEvidence{expired}},
		{"retry deactivated", 401, true, []codex.AuthEvidence{expired, deactivated}},
		{"retry forbidden", 403, true, []codex.AuthEvidence{expired, forbidden}},
		{"long deactivated", 401, false, []codex.AuthEvidence{deactivated}},
		{"long forbidden", 403, false, []codex.AuthEvidence{disabled403}},
		{"long ambiguous forbidden", 403, false, []codex.AuthEvidence{forbidden}},
		{"long refresh succeeds", 101, true, []codex.AuthEvidence{expired}},
		{"long retry deactivated", 401, true, []codex.AuthEvidence{expired, deactivated}},
		{"long retry forbidden", 403, true, []codex.AuthEvidence{expired, disabled403}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := codex.NewStore(t.TempDir(), t.TempDir())
			workspace := "ws-a"
			acct := codex.StoredAccount{ID: "seat-a", Name: "alpha", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{
				AccessToken: "test-access", RefreshToken: "test-refresh", AccountID: &workspace,
			}}
			if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{acct}, ActiveAccountID: &acct.ID}); err != nil {
				t.Fatal(err)
			}
			if err := store.WriteLiveAuth(acct, time.Now()); err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(store.SwitcherDir, "auth_events.jsonl")
			if tc.status == 500 {
				if err := os.Mkdir(logPath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var calls, refreshes atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/token":
					refreshes.Add(1)
					events, err := store.LatestAuthEvents()
					if err != nil || events[acct.ID].AuthEvidence != expired {
						t.Error("refresh before original handshake evidence was saved")
					}
					if !tc.refresh {
						w.WriteHeader(401)
						_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
						return
					}
					_, _ = io.WriteString(w, `{"access_token":"test-new-access","refresh_token":"test-new-refresh"}`)
				case "/responses":
					i := int(calls.Add(1)) - 1
					if i == 1 && r.Header.Get("Authorization") != "Bearer test-new-access" {
						t.Error("retry did not use renewed token")
					}
					if i == 1 && tc.status == 101 {
						upgrader := websocket.Upgrader{}
						conn, err := upgrader.Upgrade(w, r, nil)
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
						return
					}
					if i >= len(tc.want) {
						t.Error("unexpected handshake")
						w.WriteHeader(500)
						return
					}
					e := tc.want[i]
					bodyID := e.BodyRequestID
					if bodyID != "" {
						w.Header().Set("X-Request-ID", e.RequestID)
					} else {
						bodyID = e.RequestID
					}
					if strings.HasPrefix(tc.name, "long ") {
						body := fmt.Sprintf(`{"message":"private test-access test-refresh account_deactivated %s","error_code":%q,"request_id":%q}`, strings.Repeat("x", 24<<10), e.Code, bodyID)
						if e.Status == 401 {
							w.Header().Set("Content-Length", fmt.Sprint(len(body)))
						}
						w.WriteHeader(e.Status)
						_, _ = io.WriteString(w, body)
						return
					}
					w.WriteHeader(e.Status)
					_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"request_id":%q,"message":"private account_deactivated test-access test-refresh test-new-access test-new-refresh"}}`, e.Code, bodyID)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			pool := NewPool(store, nil, nil, nil)
			pool.CodexOAuth.Issuer = upstream.URL
			pool.CodexRunning = func() bool { return false }
			s := NewServer(pool, store.CodexHome, "")
			s.CodexResponsesURL = upstream.URL + "/responses"
			gw := httptest.NewServer(s)
			defer gw.Close()
			conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http")+nativeCodexPath+"/responses", http.Header{"Authorization": {"Bearer test-access"}})
			if conn != nil {
				_ = conn.Close()
			}
			if resp == nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tc.status || (err == nil) != (tc.status == 101) {
				t.Errorf("status %d, err %v", resp.StatusCode, err)
			}
			wantRefresh := int32(0)
			if tc.refresh {
				wantRefresh = 1
			}
			if refreshes.Load() != wantRefresh || calls.Load() != 1+wantRefresh {
				t.Errorf("handshakes %d, refreshes %d", calls.Load(), refreshes.Load())
			}
			if tc.status == 500 {
				if pool.isCoolingDown(BackendCodex, acct.ID, pool.now()) || !bytes.Contains(raw, []byte("auth_evidence_error")) {
					t.Fatal("failed evidence write must stop before seat cooldown")
				}
				return
			}
			log, err := os.ReadFile(logPath)
			for _, secret := range []string{"private", "test-access", "test-refresh", "test-new-access", "test-new-refresh"} {
				if bytes.Contains(raw, []byte(secret)) || bytes.Contains(log, []byte(secret)) {
					t.Error("provider secret or raw message leaked")
					break
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(log), []byte("\n"))
			if len(lines) != len(tc.want) {
				t.Fatalf("got %d events, want %d", len(lines), len(tc.want))
			}
			for i, line := range lines {
				var event codex.AuthEvent
				if err := json.Unmarshal(line, &event); err != nil {
					t.Fatal(err)
				}
				if event.AccountID != acct.ID || event.Source != "websocket" || event.AuthEvidence != tc.want[i] {
					t.Errorf("wrong evidence for handshake %d: source=%s code=%s", i, event.Source, event.Code)
				}
				if event.AuthEvidence == forbidden && event.Diagnosis() != "transient_auth_error" {
					t.Error("ambiguous forbidden response treated as deactivation")
				}
			}
		})
	}
}

func TestCodexAuthLogFailureBeforeInferenceOrRetry(t *testing.T) {
	for _, tc := range []struct{ transport, stage string }{
		{"HTTP", "usage"}, {"WS", "usage"},
		{"HTTP", "refresh"}, {"WS", "refresh"},
		{"HTTP", "reset"}, {"SSE", "reset"},
		{"HTTP", "consume"}, {"WS", "consume"},
	} {
		t.Run(tc.transport+"/"+tc.stage, func(t *testing.T) {
			transport, stage := tc.transport, tc.stage
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			p := s.Pool
			if err := p.EnableHealth(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			p.CodexRunning = func() bool { return false }
			p.CircuitBreaker = codex.NewOAuthCircuitBreaker(codex.OAuthCircuitBreakerConfig{Threshold401: 1})
			p.MarkCodexBenched("acc-2", time.Hour)
			store := p.CodexStore
			data, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			data.ByID("acc-1").AuthData.RefreshToken = "test-refresh"
			if err := store.Save(data); err != nil {
				t.Fatal(err)
			}
			seats, err := p.codexCandidates("", nativePoolAuth, TierPrimary)
			if err != nil || len(seats) < 2 || seats[0].ID != "acc-1" || seats[1].AuthMode != codex.AuthModeAPIKey {
				t.Fatal("expected OAuth with eligible credit fallback", err)
			}
			before, err := store.LoadCreditLedger()
			if err != nil {
				t.Fatal(err)
			}
			var calls, paid, consumes, refreshes atomic.Int32
			path := filepath.Join(store.SwitcherDir, "auth_events.jsonl")
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer fixture-") {
					paid.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, completedCodexTestStream)
					return
				}
				if stage == "consume" {
					switch r.Method + " " + r.URL.Path {
					case "GET /usage":
						io.WriteString(w, `{"rate_limit":{"secondary_window":{"used_percent":100,"limit_window_seconds":604800}}}`)
					case "GET /reset-credits":
						io.WriteString(w, `{"available_count":1,"credits":[{"id":"banked","status":"available","is_supported_by_plan":true}]}`)
					case "POST /reset-credits/consume":
						consumes.Add(1)
						if err := os.Mkdir(path, 0700); err != nil {
							t.Error(err)
						}
						w.WriteHeader(401)
					case "POST /oauth/token":
						refreshes.Add(1)
						w.WriteHeader(401)
						io.WriteString(w, `{"error":"invalid_grant","error_description":"private"}`)
					default:
						t.Error("unexpected upstream request", r.URL.Path)
						w.WriteHeader(500)
					}
					return
				}
				if stage == "refresh" && r.URL.Path == "/responses" {
					w.WriteHeader(401)
					io.WriteString(w, `{"error":"invalid_token"}`)
					return
				}
				if stage == "reset" && r.URL.Path == "/responses" {
					if transport == "SSE" {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, "data: "+`{"type":"response.failed","response":{"error":{"code":"usage_limit_exceeded"}}}`+"\n\n")
					} else {
						w.WriteHeader(429)
						io.WriteString(w, `{"error":{"code":"usage_limit_exceeded"}}`)
					}
					return
				}
				if stage == "refresh" {
					if r.URL.Path != "/oauth/token" {
						t.Error("unexpected upstream call")
					}
					if err := os.Rename(path, path+".first"); err != nil {
						t.Error(err)
					}
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Error(err)
				}
				w.WriteHeader(403)
				io.WriteString(w, `{"error":"account_deactivated","message":"private"}`)
			}))
			defer up.Close()
			p.CodexOAuth.Issuer, s.CodexResponsesURL = up.URL, up.URL+"/responses"
			wantCalls := int32(2)
			if stage != "refresh" {
				s.CodexUsage.UsageURL = up.URL + "/usage"
			}
			if stage == "usage" {
				wantCalls = 1
			} else if stage == "consume" {
				s.CodexUsage.ResetCreditsURL = up.URL + "/reset-credits"
				s.CodexUsage.OAuth.Issuer = up.URL
				wantCalls = 5 // Two usage checks, inventory, consume, refresh.
			}
			var rec *httptest.ResponseRecorder
			if stage == "reset" {
				req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","stream":true}`))
				req.Header.Set("Authorization", "Bearer "+s.APIKey)
				rec = httptest.NewRecorder()
				s.ServeHTTP(rec, req)
			} else if transport == "HTTP" {
				rec = nativeResetTestRequest(s)
			} else {
				rec = httptest.NewRecorder()
				s.serveNativeCodexWebSocket(&statusCaptureWriter{ResponseWriter: rec}, httptest.NewRequest(http.MethodGet, "/", nil))
			}
			if rec.Code != 500 || !strings.Contains(rec.Body.String(), "auth_evidence_error") || strings.Contains(rec.Body.String(), "auth_events") || strings.Contains(rec.Body.String(), "private") || calls.Load() != wantCalls || paid.Load() != 0 {
				t.Errorf("status=%d calls=%d consumes=%d refreshes=%d paid=%d", rec.Code, calls.Load(), consumes.Load(), refreshes.Load(), paid.Load())
			}
			if stage == "consume" && (consumes.Load() != 1 || refreshes.Load() != 1) {
				t.Errorf("consumes=%d refreshes=%d", consumes.Load(), refreshes.Load())
			}
			ledger, err := store.LoadCreditLedger()
			if err != nil || !reflect.DeepEqual(before, ledger) {
				t.Error("credit ledger changed", err)
			}
			alias := registry.SafeAlias(seats[0].Account.Name, seats[0].ID)
			if p.CodexOAuthDisabled() || p.isCoolingDown(BackendCodex, "acc-1", p.now()) || p.health.auth(alias, BackendCodex).State != "" {
				t.Error("logging failure changed seat health")
			}
			after, err := store.Load()
			if err != nil || after.ByID("acc-1") == nil {
				t.Fatal("failed to reload seat", err)
			}
			seat := after.ByID("acc-1")
			wantStatus := map[string]string{"consume": codex.AuthStatusQuotaExhausted, "refresh": codex.AuthStatusValid}[stage]
			if seat.IsAuthInvalid() || seat.AuthStatus != wantStatus {
				t.Errorf("seat auth status = %q, want %q", seat.AuthStatus, wantStatus)
			}
		})
	}
}

func TestCodexAuthCreditBoundary(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		ws, oauthOnly, short bool
		wantStatus           int
	}{
		{"HTTP OAuth only", false, true, false, 401},
		{"WS OAuth only", true, true, false, 401},
		{"HTTP short read", false, false, true, 502},
		{"WS short read", true, false, true, 502},
		{"WS logging failure", true, false, false, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nativeCreditServer(t, 7, availableWeeklyQuota)
			p := s.Pool
			p.CodexRunning = func() bool { return false }
			p.MarkCodexBenched("acc-2", time.Hour)
			seats, err := p.codexCandidates("", nativePoolAuth, TierPrimary)
			if err != nil || len(seats) < 2 || seats[0].ID != "acc-1" || seats[1].AuthMode != codex.AuthModeAPIKey {
				t.Fatal("expected OAuth with credit fallback", err)
			}
			if tc.wantStatus == 500 {
				if err := os.Mkdir(filepath.Join(p.CodexStore.SwitcherDir, "auth_events.jsonl"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 || r.Header.Get("Authorization") != "Bearer test-token-1" || r.URL.Path != "/responses" {
					t.Error("unexpected refresh or fallback attempt")
				}
				const body = `{"error_code":"account_deactivated","request_id":"Body.ID"}`
				if tc.short {
					w.Header().Set("Content-Length", fmt.Sprint(len(body)+1))
				}
				w.Header().Set("X-Request-ID", "Header.ID")
				w.WriteHeader(401)
				io.WriteString(w, body)
			}))
			defer up.Close()
			s.CodexResponsesURL, p.CodexOAuth.Issuer = up.URL+"/responses", up.URL
			req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-test","stream":true}`))
			req.RemoteAddr = "127.0.0.1:5000"
			req.Header.Set("Authorization", "Bearer test-token-1")
			if tc.oauthOnly {
				req.Header.Set(HeaderAuth, "oauth")
			}
			rec := httptest.NewRecorder()
			if tc.ws {
				req.Method = http.MethodGet
				s.serveNativeCodexWebSocket(&statusCaptureWriter{ResponseWriter: rec}, req)
			} else {
				s.ServeHTTP(rec, req)
			}
			if rec.Code != tc.wantStatus || calls.Load() != 1 {
				t.Fatalf("status=%d calls=%d", rec.Code, calls.Load())
			}
			if !tc.oauthOnly && p.isCoolingDown(BackendCodex, "acc-1", p.now()) {
				t.Error("local failure cooled seat")
			}
			if tc.wantStatus == 500 {
				return
			}
			want := codex.AuthEvidence{Status: 401, RequestID: "Header.ID"}
			if !tc.short {
				want.BodyRequestID, want.Code = "Body.ID", codex.AccountDeactivated
			}
			events, err := p.CodexStore.LatestAuthEvents()
			if err != nil || events["acc-1"].AuthEvidence != want {
				t.Error("unexpected evidence", events["acc-1"], err)
			}
		})
	}
}

// A syntactically complete JSON prefix is not proof when the HTTP message
// is truncated or exceeds the limit. Keep the independent header ID.
func TestCodexWSAuthBodyBounds(t *testing.T) {
	const doc = `{"request_id":"Body.Id","error_code":"account_deactivated"}`
	exact := strings.Repeat(" ", wsAuthBodyLimit-len(doc)) + doc
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		missing  int
		wantCode string
	}{
		{"exact", 401, exact, 0, codex.AccountDeactivated},
		{"over limit", 403, exact + " ", 0, ""},
		{"short content length read", 401, exact, 17, ""},
		{"malformed", 403, exact[:len(exact)-1], 0, ""},
		{"secret identifiers", 401, strings.Repeat(" ", 4096) + `{"request_id":"test-refresh","error_code":"test-access"}`, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("X-Request-ID", "Header.ID-Auth")
				w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)+tc.missing))
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer up.Close()
			store := codex.NewStore(t.TempDir(), t.TempDir())
			s := NewServer(NewPool(store, nil, nil, nil), store.CodexHome, "")
			s.HTTPClient = up.Client()
			cand := CodexCandidate{ID: "seat-bound", AuthMode: codex.AuthModeChatGPT, AccessToken: "test-access", Account: codex.StoredAccount{AuthData: codex.AuthData{RefreshToken: "test-refresh"}}}
			_, resp, dialErr := s.dialCodexWebSocket(t.Context(), "wss"+strings.TrimPrefix(up.URL, "https"), nil, nil)
			if dialErr != websocket.ErrBadHandshake || resp == nil {
				t.Fatal(dialErr)
			}
			failure, err := s.Pool.readCodexFailure(cand, resp, "websocket")
			if (err != nil) != (tc.missing != 0) || failure.deactivated != (tc.wantCode == codex.AccountDeactivated) || strings.Contains(failure.message, "test-") {
				t.Fatal("unsafe handshake classification", err)
			}
			events, err := store.LatestAuthEvents()
			want := codex.AuthEvidence{RequestID: "Header.ID-Auth", Status: tc.status, Code: tc.wantCode}
			if want.Code != "" {
				want.BodyRequestID = "Body.Id"
			}
			if err != nil || events[cand.ID].AuthEvidence != want || calls.Load() != 1 {
				t.Fatalf("incorrect evidence or repeated dial, calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}
