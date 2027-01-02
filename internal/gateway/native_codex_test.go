// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func TestCodexPoolSettings(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "config.toml")
	const original = "# existing\nmodel_provider = 'openai'\n[projects.example]\nopenai_base_url = 'unrelated'\n"
	if err := os.WriteFile(file, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := codex.EnableCodexPool(home, DefaultGatewayURL); err != nil {
			t.Fatal(err)
		}
	}
	if !codex.CodexPoolEnabled(home) {
		t.Fatal("built-in provider should be pooled")
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("# later edit\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := codex.DisableCodexPool(home); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil || string(raw) != original+"# later edit\n" || codex.CodexPoolEnabled(home) {
		t.Fatalf("disable changed unrelated settings: %q (%v)", raw, err)
	}
	for _, config := range []string{"model_provider='another'", "openai_base_url='https://existing.example'", "openai_base_url=''", "malformed=!"} {
		if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		if codex.EnableCodexPool(home, DefaultGatewayURL) == nil {
			t.Fatalf("overwrote config %q", config)
		}
		raw, err := os.ReadFile(file)
		if err != nil || string(raw) != config {
			t.Fatalf("changed %q: %v", config, err)
		}
	}
	if codex.EnableCodexPool(home, "http://other.example:18455") == nil {
		t.Fatal("allowed external address")
	}
}

func TestNativeCodexAuthAndRoutes(t *testing.T) {
	home := t.TempDir()
	store := codex.NewStore(filepath.Join(home, "accounts"), home)
	if err := store.WriteLiveAuth(codex.StoredAccount{AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "local-access", RefreshToken: "local-refresh"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s := NewServer(NewPool(store, nil, nil, nil), home, DefaultAPIKey)
	for _, tc := range []struct {
		method, path, token, remote string
		status                      int
	}{
		{"GET", "/responses", DefaultAPIKey, "127.0.0.1:12", 401},
		{"GET", "/responses", "", "127.0.0.1:12", 401},
		{"GET", "/responses", "local-access", "[::1]:12", 426},
		{"GET", "/responses", "local-access", "198.51.100.43:12", 403},
		{"POST", "/images/generations", "local-access", "127.0.0.1:12", 404},
		{"POST", "/responses", "local-access", "127.0.0.1:12", 400},
	} {
		r := httptest.NewRequest(tc.method, nativeCodexPath+tc.path, nil)
		r.RemoteAddr = tc.remote
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s %s from %s: got %d, want %d", tc.method, tc.path, tc.remote, w.Code, tc.status)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader("{}"))
	r.Header.Set("Authorization", "Bearer local-access")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("native login accepted on platform route: %d", w.Code)
	}
}

func TestNativeExhaustionStopsAfterSubscriptions(t *testing.T) {
	home := t.TempDir()
	store := codex.NewStore(filepath.Join(home, "accounts"), home)
	paidKey := "paid-key"
	subscriptions := []codex.StoredAccount{
		{ID: "seat1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "seat-one", RefreshToken: "refresh-one"}},
		{ID: "seat2", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "seat-two", RefreshToken: "refresh-two"}},
		{ID: "paid", AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Key: &paidKey}},
	}
	if err := store.Save(&codex.AccountsStore{Accounts: subscriptions, ActiveAccountID: &subscriptions[0].ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(subscriptions[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	var attempted []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempted = append(attempted, r.Header.Get("Authorization"))
		http.Error(w, `{"error":{"code":"usage_limit_reached"}}`, http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	s := NewServer(NewPool(store, nil, nil, nil), home, DefaultAPIKey)
	s.CodexResponsesURL = upstream.URL
	s.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer seat-one": availableWeeklyQuota, "Bearer seat-two": availableWeeklyQuota})
	r := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra"}`))
	r.RemoteAddr = "127.0.0.1:45000"
	r.Header.Set("Authorization", "Bearer seat-one")
	r.Header.Set("X-Quotaswitch-Auth", "api_key")
	r.Header.Set("X-Quotaswitch-Account", "paid")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests || strings.Join(attempted, ",") != "Bearer seat-one,Bearer seat-two" {
		t.Fatalf("status %d after attempts %v", w.Code, attempted)
	}
	auth, err := store.ReadLiveAuth()
	if err != nil || auth.Tokens.AccessToken != "seat-one" {
		t.Fatal("pool exhaustion changed the live login")
	}
}

const (
	nearWeeklyLimit = `{"rate_limit":{"secondary_window":{"used_percent":99,"reset_at":1900000000}}}`
	bankedResets    = `{"available_count":2,"credits":[{"id":"later","status":"available","is_supported_by_plan":true,"expires_at":"2099-10-01T00:00:00Z"},{"id":"sooner","status":"available","is_supported_by_plan":true,"expires_at":"2099-09-01T00:00:00Z"}]}`
	resetOK         = `{"code":"reset","windows_reset":2}`
)

func TestNativeWeeklyResetBeforeInference(t *testing.T) {
	for _, tc := range []struct {
		name, initial, bank, redemption, fresh, wantAccount string
	}{
		{"weekly zero", `{"rate_limit":{"allowed":false,"limit_reached":true,"primary_window":{"used_percent":100,"limit_window_seconds":604800}}}`, bankedResets, resetOK, availableWeeklyQuota, "account 1"},
		{"weekly one", nearWeeklyLimit, bankedResets, resetOK, availableWeeklyQuota, "account 1"},
		{"weekly rounds to one with 1.4 percent left", `{"rate_limit":{"secondary_window":{"used_percent":98.6}}}`, "", "", "", "account 2"},
		{"weekly above reserve", fmt.Sprintf(`{"rate_limit":{"secondary_window":{"used_percent":%d}}}`, 100-CodexSessionReservePct-1), "", "", "", "account 1"},
		{"five hour only", `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`, "", "", "", "account 2"},
		{"five hour empty weekly healthy", `{"rate_limit":{"primary_window":{"used_percent":100},"secondary_window":{"used_percent":10}}}`, "", "", "", "account 2"},
		{"no banked credit", nearWeeklyLimit, `{"available_count":0,"immediate_reset_purchase_eligible":true,"credits":[]}`, "", "", "account 2"},
		{"credit inventory unavailable", nearWeeklyLimit, "error", "", "", "account 2"},
		{"redemption failed", nearWeeklyLimit, bankedResets, "error", "", "account 2"},
		{"credit lost before redemption", nearWeeklyLimit, bankedResets, `{"code":"no_credit"}`, "", "account 2"},
		{"quota still low after redemption", nearWeeklyLimit, bankedResets, resetOK, nearWeeklyLimit, "account 2"},
		{"quota unavailable after redemption", nearWeeklyLimit, bankedResets, resetOK, "error", "account 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inventory, consumes, freshReads atomic.Int32
			s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				body := ""
				switch {
				case r.Method == "GET" && r.URL.Path == "/usage" && auth == "Bearer test-token-2":
					body = availableWeeklyQuota
				case r.Method == "GET" && r.URL.Path == "/usage" && auth == "Bearer test-token-1":
					body = tc.initial
					if consumes.Load() > 0 && tc.fresh != "" {
						freshReads.Add(1)
						body = tc.fresh
					}
				case r.Method == "GET" && r.URL.Path == "/credits" && auth == "Bearer test-token-1":
					inventory.Add(1)
					body = tc.bank
				case r.Method == "POST" && r.URL.Path == "/credits/consume" && auth == "Bearer test-token-1":
					consumes.Add(1)
					var payload struct {
						CreditID string `json:"credit_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.CreditID != "sooner" {
						t.Errorf("did not redeem the earliest-expiring banked credit: id=%q, err=%v", payload.CreditID, err)
					}
					body = tc.redemption
				default:
					t.Errorf("unexpected request to %s %s", r.Method, r.URL.Path)
				}
				if body == "error" || body == "" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				_, _ = io.WriteString(w, body)
			})
			upstream := s.HTTPClient.Transport
			s.HTTPClient.Transport = codexEndpointTransport(func(r *http.Request) (*http.Response, error) {
				if tc.fresh != "" && freshReads.Load() == 0 {
					t.Error("sent inference before checking quota after redemption")
				}
				return upstream.RoundTrip(r)
			})
			rec := nativeResetTestRequest(s)
			if rec.Code != http.StatusOK || rec.Header().Get("X-Quotaswitch-Account") != tc.wantAccount {
				t.Fatalf("status=%d account=%q body=%s", rec.Code, rec.Header().Get("X-Quotaswitch-Account"), rec.Body.String())
			}
			if (inventory.Load() > 0) != (tc.bank != "") || consumes.Load() > 1 || (consumes.Load() == 1) != (tc.redemption != "") || (tc.fresh != "" && freshReads.Load() == 0) {
				t.Fatalf("inventory=%d redemptions=%d fresh reads=%d", inventory.Load(), consumes.Load(), freshReads.Load())
			}
		})
	}
}

func nativeResetTestServer(t *testing.T, serveQuota http.HandlerFunc) *Server {
	t.Helper()
	s, _ := codexErrorTestServer(t, completedCodexTestStream, completedCodexTestStream)
	auth := codex.StoredAccount{AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "test-token-1", RefreshToken: "test-refresh"}}
	if err := s.Pool.CodexStore.WriteLiveAuth(auth, time.Now()); err != nil {
		t.Fatal(err)
	}
	wham := httptest.NewServer(serveQuota)
	t.Cleanup(wham.Close)
	s.CodexUsage = codex.NewUsageClient()
	s.CodexUsage.UsageURL = wham.URL + "/usage"
	s.CodexUsage.ResetCreditsURL = wham.URL + "/credits"
	return s
}

func nativeResetTestRequest(s *Server) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-test","stream":true}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer test-token-1")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestConcurrentNativeRequestsRedeemOneWeeklyReset(t *testing.T) {
	const workers = 6
	var consumes atomic.Int32
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/usage" && r.Header.Get("Authorization") == "Bearer test-token-1":
			fmt.Fprint(w, `{"rate_limit":{"primary_window":{"used_percent":100,"limit_window_seconds":18000}}}`)
		case r.Method == "GET" && r.URL.Path == "/usage":
			fmt.Fprint(w, nearWeeklyLimit)
		case r.Method == "GET" && r.URL.Path == "/credits":
			if consumes.Load() == 0 {
				fmt.Fprint(w, bankedResets)
			} else {
				fmt.Fprint(w, `{"available_count":1,"credits":[{"id":"later","status":"available","is_supported_by_plan":true}]}`)
			}
		case r.Method == "POST" && r.URL.Path == "/credits/consume":
			consumes.Add(1)
			fmt.Fprint(w, resetOK)
		default:
			t.Errorf("unexpected request to %s %s", r.Method, r.URL.Path)
		}
	})
	var ready sync.WaitGroup
	ready.Add(workers)
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, workers)
	for range workers {
		go func() {
			ready.Done()
			<-start
			results <- nativeResetTestRequest(s)
		}()
	}
	ready.Wait()
	close(start)
	for range workers {
		rec := <-results
		if rec.Code != http.StatusTooManyRequests {
			t.Errorf("expected exhausted subscription after stale usage, got %d", rec.Code)
		}
	}
	if consumes.Load() != 1 {
		t.Fatalf("consumed %d banked credits while the weekly window still reported 1%%", consumes.Load())
	}
}

func TestNativeCodexModelsFallsBackWhenActiveSeatLoggedOut(t *testing.T) {
	home := t.TempDir()
	store := codex.NewStore(filepath.Join(home, "accounts"), home)
	seats := []codex.StoredAccount{
		{ID: "logged-out", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "revoked-token", RefreshToken: "bad-refresh"}},
		{ID: "still-logged-in", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "healthy-token", RefreshToken: "good-refresh"}},
	}
	if err := store.Save(&codex.AccountsStore{Accounts: seats, ActiveAccountID: &seats[0].ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(seats[0], time.Now()); err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer healthy-token" {
			http.Error(w, `{"error":{"code":"token_revoked"}}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-fixture"},{"slug":"gpt-6.3-astra","default_reasoning_level":"medium"}]}`)
	}))
	defer upstream.Close()

	s := NewServer(NewPool(store, nil, nil, nil), home, DefaultAPIKey)
	s.CodexResponsesURL = upstream.URL + "/responses"

	req := httptest.NewRequest(http.MethodGet, nativeCodexPath+"/models", nil)
	req.RemoteAddr = "127.0.0.1:45000"
	req.Header.Set("Authorization", "Bearer revoked-token")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gpt-6.3-astra") || strings.Contains(rec.Body.String(), "gpt-fixture") || !strings.Contains(rec.Body.String(), `"default_reasoning_level":"high"`) {
		t.Fatalf("expected /models fallback to still-logged-in seat, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestNativeCodexCompletionAndMetricsRestart(t *testing.T) {
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, availableWeeklyQuota)
	})
	dir := t.TempDir()
	if err := s.EnableMetrics(dir); err != nil {
		t.Fatal(err)
	}
	s.Stats.Record(TierPrimary, "oauth", false)
	data, err := s.Pool.CodexStore.Load()
	if err != nil {
		t.Fatal(err)
	}
	data.Accounts[0].Name = "secret@example.com"
	if err := s.Pool.CodexStore.Save(data); err != nil {
		t.Fatal(err)
	}
	var logs []string
	s.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	// Delay the tail after the first client-visible event.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"private\"}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(60 * time.Millisecond)
		io.WriteString(w, "data: {\"type\":\"response.completed\"}\n\n")
	}))
	defer upstream.Close()
	s.CodexResponsesURL = upstream.URL
	rec := nativeResetTestRequest(s)
	if rec.Code != 200 || !rec.Flushed || len(logs) != 3 || !strings.Contains(logs[0], `model="gpt-6.3-astra" effort=high`) || !strings.Contains(logs[1], "model_present=false effort_present=false") {
		t.Fatalf("status=%d flushed=%t logs=%v", rec.Code, rec.Flushed, logs)
	}
	alias := registry.SafeAlias(data.Accounts[0].Name, data.Accounts[0].ID)
	var ttfb, dur int64
	if _, err := fmt.Sscanf(logs[2], "native_codex status=200 seat="+alias+" ttfb_ms=%d dur_ms=%d committed=true", &ttfb, &dur); err != nil || dur-ttfb < 30 {
		t.Fatalf("completion %v: %v", logs, err)
	}
	bad := httptest.NewRequest("GET", nativeCodexPath+"/models?secret=private", nil)
	bad.RemoteAddr = "127.0.0.1:5000"
	bad.Header.Set("Authorization", "Bearer bad-token")
	s.ServeHTTP(httptest.NewRecorder(), bad)
	if len(logs) != 4 || !strings.Contains(logs[3], "status=401 seat=-") || !strings.HasSuffix(logs[3], "committed=false") {
		t.Fatalf("failure log: %v", logs)
	}
	path := filepath.Join(dir, "gateway_metrics.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret@example.com", "test-token", "bad-token", "private", "test-refresh"} {
		if strings.Contains(strings.Join(logs, "\n")+string(raw), secret) {
			t.Fatalf("sensitive data in logs or metrics")
		}
	}
	next := NewServer(nil, "", "")
	if err := next.EnableMetrics(dir); err != nil {
		t.Fatal(err)
	}
	snap := next.Metrics.Snapshot(&next.Stats)
	if snap.TotalRequests != 2 || snap.TotalFailed != 1 || snap.Routing["primary_requests"] != 1 || len(snap.Routes) != 1 || snap.Routes[0].Route != "native_codex" || snap.Routes[0].P95Ms != dur || snap.Routes[0].TTFBP95Ms >= dur {
		t.Fatalf("snapshot: %+v", snap)
	}
}

func TestOAuthCompletionMeter(t *testing.T) {
	dir := t.TempDir()
	store := codex.NewStore(filepath.Join(dir, "accounts"), dir)
	seat := codex.StoredAccount{ID: "seat1", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "seat-one", RefreshToken: "refresh-one"}}
	if err := store.Save(&codex.AccountsStore{Accounts: []codex.StoredAccount{seat}, ActiveAccountID: &seat.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteLiveAuth(seat, time.Now()); err != nil {
		t.Fatal(err)
	}
	fixtures := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			io.WriteString(w, `{"models":[]}`)
			return
		}
		body := <-fixtures
		if strings.HasPrefix(body, "data:") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		io.WriteString(w, body)
	}))
	defer upstream.Close()
	const done = "data: {\"type\":\"response.completed\"}\n\n"
	var epoch int64
	for _, tc := range []struct {
		body, header string
		want         int64
	}{
		{"", "", 0},
		{"data: {\"type\":\"response.output_text.delta\"}\n\n", "", 0},
		{"data: {\"type\":\"response.incomplete\"}\n\n", "", 0},
		{`{"status":"failed"}`, "", 0},
		{`{}`, "", 0},
		{done, "X-Quotaswitch-Probe", 0},
		{done, "X-Quotaswitch-Test", 0},
		{done, "", 1},
		{`{"status":"completed"}`, "", 2},
	} {
		s := NewServer(NewPool(store, nil, nil, nil), dir, DefaultAPIKey)
		if err := s.EnableMetrics(dir); err != nil {
			t.Fatal(err)
		}
		s.CodexResponsesURL = upstream.URL + "/responses"
		s.CodexUsage = nativeTestUsageClient(t, map[string]string{"Bearer seat-one": availableWeeklyQuota})
		r := httptest.NewRequest(http.MethodPost, nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-6.3-astra"}`))
		if tc.body == "" {
			r = httptest.NewRequest(http.MethodGet, nativeCodexPath+"/models", nil)
		} else {
			fixtures <- tc.body
		}
		r.RemoteAddr = "127.0.0.1:45000"
		r.Header.Set("Authorization", "Bearer seat-one")
		if tc.header != "" {
			r.Header.Set(tc.header, "1")
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		saved, err := readMetrics(s.Metrics.path)
		if err != nil {
			t.Fatal(err)
		}
		b := saved.Routes["native_codex"]
		if w.Code != 200 || b.OAuthCompleted != tc.want || (epoch > 0 && epoch != b.OAuthEpoch) || (tc.want > 0 && b.OAuthEpoch == 0) {
			t.Fatalf("%+v: %d %+v %s", tc, w.Code, b, w.Body)
		}
		epoch = b.OAuthEpoch
	}
}

type cancelAfterEvent struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w cancelAfterEvent) Flush() {
	w.ResponseRecorder.Flush()
	if strings.HasSuffix(w.Body.String(), "\n\n") {
		w.cancel()
	}
}

func TestOAuthCompletionBeforeUpstreamEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	capture := &statusCaptureWriter{ResponseWriter: cancelAfterEvent{httptest.NewRecorder(), cancel}}
	resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\"}\n\n"))}
	_, complete, _, err := new(Server).forwardResponsesStream(ctx, capture, resp, CodexCandidate{}, "", "", false, true)
	if err != context.Canceled || complete || !capture.oauthResponse {
		t.Fatalf("transport=%v err=%v delivered=%v", complete, err, capture.oauthResponse)
	}
}
