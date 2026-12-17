// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
)

const maxLatencySamples = 256

type routeBucket struct {
	Total     int64
	Failed    int64
	RateLimit int64
	Latencies []int64
	TTFB      []int64
}

type metricsFile struct {
	Routes  map[string]*routeBucket
	Routing map[string]int64
}

// EnableMetrics restores bounded timing samples and counters before serving.
func (s *Server) EnableMetrics(dir string) error {
	m := &s.Metrics
	m.path = filepath.Join(dir, "gateway_metrics.json")
	m.started = time.Now()
	m.stats = &s.Stats
	raw, err := os.ReadFile(m.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved metricsFile
	if err := json.Unmarshal(raw, &saved); err != nil {
		return err
	}
	m.routes = saved.Routes
	s.Stats.PrimaryRequests.Store(saved.Routing["primary_requests"])
	s.Stats.BackgroundRequests.Store(saved.Routing["background_requests"])
	s.Stats.PromoCreditRequests.Store(saved.Routing["promo_credit_requests"])
	s.Stats.PromoFallbackRequests.Store(saved.Routing["promo_fallback_requests"])
	return nil
}

// LocalMetrics tracks strictly local-only request counts, HTTP 429s, error rates, and p50/p95 latencies.
// Never transmits data externally; exposed only to authorized callers on GET /v1/metrics.
type LocalMetrics struct {
	mu      sync.Mutex
	started time.Time
	routes  map[string]*routeBucket
	path    string
	stats   *RouterStats
}

type RouteMetricsRow struct {
	Route          string  `json:"route"`
	Total          int64   `json:"total"`
	Failed         int64   `json:"failed"`
	RateLimited429 int64   `json:"rate_limited_429"`
	FailureRatePct float64 `json:"failure_rate_pct"`
	P50Ms          int64   `json:"p50_ms"`
	P95Ms          int64   `json:"p95_ms"`
	TTFBP50Ms      int64   `json:"ttfb_p50_ms"`
	TTFBP95Ms      int64   `json:"ttfb_p95_ms"`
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

func (m *LocalMetrics) Record(route string, statusCode int, duration, ttfb time.Duration) error {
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
	b.Total++
	if statusCode >= 400 {
		b.Failed++
	}
	if statusCode == http.StatusTooManyRequests {
		b.RateLimit++
	}
	b.Latencies = appendSample(b.Latencies, duration)
	b.TTFB = appendSample(b.TTFB, ttfb)
	if m.path == "" {
		return nil
	}
	raw, err := json.Marshal(metricsFile{m.routes, routingCounts(m.stats)})
	if err != nil {
		return err
	}
	return backup.WriteFileAtomic(m.path, raw, 0600)
}

func appendSample(samples []int64, d time.Duration) []int64 {
	if len(samples) >= maxLatencySamples {
		samples = samples[len(samples)-maxLatencySamples+1:]
	}
	return append(samples, max(0, d.Milliseconds()))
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
		totalReq += b.Total
		totalFail += b.Failed
		total429 += b.RateLimit
		failPct := 0.0
		if b.Total > 0 {
			failPct = math.Round((float64(b.Failed)/float64(b.Total))*1000) / 10
		}
		p50 := percentileInt64(b.Latencies, 50)
		p95 := percentileInt64(b.Latencies, 95)
		rows = append(rows, RouteMetricsRow{
			Route:          route,
			Total:          b.Total,
			Failed:         b.Failed,
			RateLimited429: b.RateLimit,
			FailureRatePct: failPct,
			P50Ms:          p50,
			P95Ms:          p95,
			TTFBP50Ms:      percentileInt64(b.TTFB, 50),
			TTFBP95Ms:      percentileInt64(b.TTFB, 95),
		})
		if b.Total >= 10 && failPct > 5.0 {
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
		if b.RateLimit >= 5 {
			alerts = append(alerts, MetricsAlert{
				Code:      "rate_limit_429_spike",
				Severity:  "warning",
				Route:     route,
				Value:     float64(b.RateLimit),
				Threshold: 5,
				Message:   route + " hit 429 rate limits repeatedly",
			})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Total > rows[j].Total })

	return MetricsSnapshot{
		UptimeSeconds: uptime,
		TotalRequests: totalReq,
		TotalFailed:   totalFail,
		Total429:      total429,
		Routes:        rows,
		Routing:       routingCounts(stats),
		Alerts:        alerts,
	}
}

func routingCounts(stats *RouterStats) map[string]int64 {
	routing := map[string]int64{}
	if stats != nil {
		routing["primary_requests"] = stats.PrimaryRequests.Load()
		routing["background_requests"] = stats.BackgroundRequests.Load()
		routing["promo_credit_requests"] = stats.PromoCreditRequests.Load()
		routing["promo_fallback_requests"] = stats.PromoFallbackRequests.Load()
	}

	return routing
}

type statusCaptureWriter struct {
	http.ResponseWriter
	started     time.Time
	status      int
	ttfb        time.Duration
	seat        string
	committed   bool
	quotaSkips  int
	upstream429 int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.ttfb == 0 && len(p) > 0 {
		w.ttfb = time.Since(w.started)
	}
	return w.ResponseWriter.Write(p)
}

func (s *Server) finishRoute(route string, w *statusCaptureWriter) time.Duration {
	duration := time.Since(w.started)
	if w.status == 0 {
		w.status = 499 // client disconnected before a response
	}
	if w.ttfb == 0 {
		w.ttfb = duration
	}
	if err := s.Metrics.Record(route, w.status, duration, w.ttfb); err != nil {
		s.logf("gateway metrics save failed: %v", err)
	}
	return duration
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s.Metrics.Snapshot(&s.Stats))
}
