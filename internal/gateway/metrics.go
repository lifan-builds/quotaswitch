// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"
)

const maxLatencySamples = 256

type routeBucket struct {
	total      int64
	failed     int64
	rateLimit  int64
	latencies  []int64
	sampleHead int
}

// LocalMetrics tracks strictly local-only request counts, HTTP 429s, error rates, and p50/p95 latencies.
// Never transmits data externally; exposed only to authorized callers on GET /v1/metrics.
type LocalMetrics struct {
	mu      sync.Mutex
	started time.Time
	routes  map[string]*routeBucket
}

type RouteMetricsRow struct {
	Route          string  `json:"route"`
	Total          int64   `json:"total"`
	Failed         int64   `json:"failed"`
	RateLimited429 int64   `json:"rate_limited_429"`
	FailureRatePct float64 `json:"failure_rate_pct"`
	P50Ms          int64   `json:"p50_ms"`
	P95Ms          int64   `json:"p95_ms"`
}

type MetricsAlert struct {
	Code      string  `json:"code"`
	Severity  string  `json:"severity"`
	Route     string  `json:"route,omitempty"`
	Value     float64 `json:"value"`
	Threshold float64 `json:"threshold"`
	Message   string  `json:"message"`
}

type MetricsSnapshot struct {
	UptimeSeconds int64             `json:"uptime_seconds"`
	TotalRequests int64             `json:"total_requests"`
	TotalFailed   int64             `json:"total_failed"`
	Total429      int64             `json:"total_429"`
	Routes        []RouteMetricsRow `json:"routes"`
	Routing       map[string]int64  `json:"routing"`
	Alerts        []MetricsAlert    `json:"alerts"`
}

func (m *LocalMetrics) Record(route string, statusCode int, duration time.Duration) {
	if m == nil || route == "" {
		return
	}
	ms := duration.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started.IsZero() {
		m.started = time.Now()
	}
	if m.routes == nil {
		m.routes = make(map[string]*routeBucket)
	}
	b := m.routes[route]
	if b == nil {
		b = &routeBucket{}
		m.routes[route] = b
	}
	b.total++
	if statusCode >= 400 {
		b.failed++
	}
	if statusCode == http.StatusTooManyRequests {
		b.rateLimit++
	}
	if len(b.latencies) < maxLatencySamples {
		b.latencies = append(b.latencies, ms)
	} else {
		b.latencies[b.sampleHead] = ms
		b.sampleHead = (b.sampleHead + 1) % maxLatencySamples
	}
}

func percentileInt64(samples []int64, p float64) int64 {
	if len(samples) == 0 {
		return 0
	}
	cp := make([]int64, len(samples))
	copy(cp, samples)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(math.Ceil((p/100.0)*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func (m *LocalMetrics) Snapshot(stats *RouterStats) MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	uptime := int64(0)
	if !m.started.IsZero() {
		uptime = int64(time.Since(m.started).Seconds())
	}
	rows := make([]RouteMetricsRow, 0, len(m.routes))
	alerts := make([]MetricsAlert, 0)
	var totalReq, totalFail, total429 int64
	for route, b := range m.routes {
		totalReq += b.total
		totalFail += b.failed
		total429 += b.rateLimit
		failPct := 0.0
		if b.total > 0 {
			failPct = math.Round((float64(b.failed)/float64(b.total))*1000) / 10
		}
		p50 := percentileInt64(b.latencies, 50)
		p95 := percentileInt64(b.latencies, 95)
		rows = append(rows, RouteMetricsRow{
			Route:          route,
			Total:          b.total,
			Failed:         b.failed,
			RateLimited429: b.rateLimit,
			FailureRatePct: failPct,
			P50Ms:          p50,
			P95Ms:          p95,
		})
		if b.total >= 10 && failPct > 5.0 {
			sev := "warning"
			if failPct >= 15.0 {
				sev = "critical"
			}
			alerts = append(alerts, MetricsAlert{
				Code:      "high_failure_rate",
				Severity:  sev,
				Route:     route,
				Value:     failPct,
				Threshold: 5.0,
				Message:   route + " failure rate exceeds 5%",
			})
		}
		if b.rateLimit >= 5 {
			alerts = append(alerts, MetricsAlert{
				Code:      "rate_limit_429_spike",
				Severity:  "warning",
				Route:     route,
				Value:     float64(b.rateLimit),
				Threshold: 5,
				Message:   route + " hit 429 rate limits repeatedly",
			})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Total > rows[j].Total })

	routing := map[string]int64{}
	if stats != nil {
		routing["primary_requests"] = stats.PrimaryRequests.Load()
		routing["background_requests"] = stats.BackgroundRequests.Load()
		routing["promo_credit_requests"] = stats.PromoCreditRequests.Load()
		routing["promo_fallback_requests"] = stats.PromoFallbackRequests.Load()
	}

	return MetricsSnapshot{
		UptimeSeconds: uptime,
		TotalRequests: totalReq,
		TotalFailed:   totalFail,
		Total429:      total429,
		Routes:        rows,
		Routing:       routing,
		Alerts:        alerts,
	}
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s.Metrics.Snapshot(&s.Stats))
}
