// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTimingNative(t *testing.T) {
	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, availableWeeklyQuota) })
	const secret = "never-in-metrics"
	for _, tc := range []struct{ content, body, outcome string }{
		{"application/json", `{"status":"completed"}`, "complete"},
		{"text/event-stream", completedCodexTestStream, "complete"},
		{"text/event-stream", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"never-in-metrics\"}\n\n", "incomplete"},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(2 * time.Millisecond)
			w.Header().Set("Content-Type", tc.content)
			w.(http.Flusher).Flush()
			time.Sleep(2 * time.Millisecond)
			io.WriteString(w, tc.body)
		}))
		s.CodexResponsesURL = up.URL
		rec := nativeResetTestRequest(s)
		up.Close()
		row := s.phases.rows["native_codex"][tc.outcome]
		if rec.Code != 200 || row == nil || row.Covered != row.Requests || row.Upstream.recent[0] < 1000 || row.Remaining.recent[0] < 1000 {
			t.Fatalf("missing phases %s %d", tc.outcome, rec.Code)
		}
	}
	for _, path := range []string{"/models", "/" + secret, "/responses"} {
		method := "GET"
		if path == "/responses" {
			method = "POST"
		}
		req := httptest.NewRequest(method, nativeCodexPath+path+"?"+secret, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		s.ServeHTTP(httptest.NewRecorder(), req)
	}
	rows := s.phases.rows["native_codex"]
	if len(rows) != 3 || rows["complete"].Requests != 2 || rows["incomplete"].Requests != 1 || rows["early_error"].Requests != 1 || rows["early_error"].Attempts != 0 {
		t.Fatal("unexpected native timing totals")
	}
	s.APIKey = "local"
	req := httptest.NewRequest("GET", "/v1/metrics/timing", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatal("unauthenticated metrics")
	}
	req.Header.Set("Authorization", "Bearer local")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 || !json.Valid(rec.Body.Bytes()) || strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), "account 1") || !strings.Contains(rec.Body.String(), `"slot_wait_us":{"count":0}`) {
		t.Fatal("unexpected metrics schema or label")
	}
}

func TestTimingFailover(t *testing.T) {
	s, calls := codexErrorTestServer(t, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"usage_limit_reached\",\"message\":\"quota unavailable\"}}}\n\n", completedCodexTestStream)
	codexErrorTestRequest(s, true)
	row := s.phases.rows["chat_completions"]["complete"]
	if calls.Load() != 2 || row == nil || row.Requests != 1 || row.Retried != 1 || row.Attempts != 2 || row.Replies != 2 || row.Covered != 1 || row.Wait.count != 1 {
		t.Fatal("failover counted as multiple requests or lost attempts")
	}
}

func TestTimingCancellation(t *testing.T) {
	p := NewPool(nil, nil, nil, nil)
	p.CodexMaxConcurrencyPerSeat = 1
	release, err := p.acquireCodexSeatSlot(t.Context(), "test", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	req := withTiming(httptest.NewRequestWithContext(ctx, "POST", "/", nil))
	timer := time.AfterFunc(10*time.Millisecond, cancel)
	defer timer.Stop()
	if _, err := p.acquireCodexSeatSlot(req.Context(), "test", false, nil); err != context.Canceled {
		t.Fatal(err)
	}
	var m phaseMetrics
	m.finish("responses", req, &statusCaptureWriter{})
	row := m.rows["responses"]["canceled_wait"]
	if row == nil || row.Wait.count != 1 || row.Attempts != 0 || row.Upstream.count+row.Remaining.count != 0 {
		t.Fatal("missing wait or invented later phases")
	}

	s := nativeResetTestServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, availableWeeklyQuota) })
	ctx, cancel = context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer up.Close()
	s.CodexResponsesURL = up.URL
	req = httptest.NewRequestWithContext(ctx, "POST", nativeCodexPath+"/responses", strings.NewReader(`{"model":"gpt-test","stream":true}`))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("Authorization", "Bearer test-token-1")
	rec := &cancelOnWrite{httptest.NewRecorder(), cancel}
	s.ServeHTTP(rec, req)
	row = s.phases.rows["native_codex"]["canceled_response"]
	if !rec.Flushed || row == nil || row.Covered != 1 {
		t.Fatal("stream cancellation lost")
	}
}

type cancelOnWrite struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *cancelOnWrite) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	w.cancel()
	return n, err
}

func TestTimingWindow(t *testing.T) {
	var d distribution
	d.add(0)
	raw, _ := json.Marshal(&d)
	if string(raw) != `{"count":1,"p50":0,"p95":0}` {
		t.Fatal(string(raw))
	}
	for i := 1; i <= 256; i++ {
		d.add(time.Duration(i) * time.Microsecond)
	}
	raw, _ = json.Marshal(&d)
	if string(raw) != `{"count":257,"p50":128,"p95":244}` {
		t.Fatal(string(raw))
	}
	var s Server
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := withTiming(httptest.NewRequest("POST", "/v1/messages", nil))
			s.phases.finish("messages", r, &statusCaptureWriter{status: 400})
			s.serveTiming(httptest.NewRecorder())
		}()
	}
	wg.Wait()
	if s.phases.rows["messages"]["early_error"].Requests != 64 {
		t.Fatal("lost concurrent requests")
	}
}
