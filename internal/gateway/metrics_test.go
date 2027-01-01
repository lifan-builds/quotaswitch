// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLocalMetricsSnapshotAndAlerts(t *testing.T) {
	var m LocalMetrics
	var stats RouterStats
	stats.Record(TierPrimary, "oauth", false)
	stats.Record(TierBackground, "api_key", false)

	for i := 0; i < 10; i++ {
		code := http.StatusOK
		if i >= 5 {
			code = http.StatusTooManyRequests
		}
		m.Record("chat_completions", code, time.Duration(100+i*20)*time.Millisecond, 10*time.Millisecond)
	}

	snap := m.Snapshot(&stats)
	if snap.TotalRequests != 10 || snap.TotalFailed != 5 || snap.Total429 != 5 {
		t.Fatalf("unexpected totals: %+v", snap)
	}
	if len(snap.Routes) != 1 || snap.Routes[0].P50Ms <= 0 || snap.Routes[0].P95Ms < snap.Routes[0].P50Ms || snap.Routes[0].TTFBP50Ms != 10 || snap.Routes[0].TTFBP95Ms != 10 {
		t.Fatalf("unexpected route metrics: %+v", snap.Routes)
	}
	if len(snap.Alerts) < 2 {
		t.Fatalf("expected failure + 429 alerts, got %+v", snap.Alerts)
	}
	if snap.Routing["primary_requests"] != 1 || snap.Routing["background_requests"] != 1 {
		t.Fatalf("unexpected routing counts: %+v", snap.Routing)
	}
}

func TestMetricsEndpointRequiresAuth(t *testing.T) {
	srv := NewServer(nil, "", "secret-key")
	srv.Metrics.Record("responses", http.StatusOK, 45*time.Millisecond, 5*time.Millisecond)

	unauth := httptest.NewRecorder()
	srv.ServeHTTP(unauth, httptest.NewRequest(http.MethodGet, "/v1/metrics", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", unauth.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer secret-key")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with key, got %d", rec.Code)
	}
	var snap MetricsSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if snap.TotalRequests != 1 {
		t.Fatalf("expected 1 total request, got %d", snap.TotalRequests)
	}
}

func TestMetricsKeepOnlyRecentTimings(t *testing.T) {
	var m LocalMetrics
	m.Record("responses", 429, time.Minute, time.Second)
	for range maxLatencySamples {
		m.Record("responses", 200, 12*time.Millisecond, 3*time.Millisecond)
	}
	snap := m.Snapshot(nil)
	b := m.routes["responses"]
	if snap.TotalRequests != maxLatencySamples+1 || snap.Total429 != 1 || len(b.TTFB) != maxLatencySamples || len(b.Latencies) != maxLatencySamples || b.TTFB[0] != 3 || b.Latencies[0] != 12 {
		t.Fatalf("metrics window: %+v", snap)
	}
}

func TestResponsesLiteCompletion(t *testing.T) {
	const done = "event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\r\n\r\n"
	for _, tc := range []struct {
		wire string
		want bool
	}{
		{done, true}, {done + done, true},
		{done[:len(done)-2], false},
		{"data: {\"type\":\"response.output_text.delta\",\"delta\":\"response.completed\"}\n\n", false},
		{"data: {\"type\":\"response.incomplete\"}\n\n" + done, false},
		{"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"failed\"}}\n\n", false},
	} {
		for i := 0; i <= len(tc.wire); i++ {
			var m liteMeter
			m.Write([]byte(tc.wire[:i]))
			m.Write([]byte(tc.wire[i:]))
			if m.completed != tc.want {
				t.Fatalf("split %d of %q: got %v", i, tc.wire, m.completed)
			}
		}
	}
}
