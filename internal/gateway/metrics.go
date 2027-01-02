// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/codex"
)

const maxLatencySamples = 256

type routeBucket struct {
	// A new epoch distinguishes a rebuilt metrics file from a normal restart.
	OAuthEpoch     int64
	OAuthCompleted int64
	Total          int64
	Failed         int64
	RateLimit      int64
	Latencies      []int64
	TTFB           []int64
}

type WeeklySavings struct {
	WeekStart        string  `json:"week_start"`
	Avoided          int64   `json:"avoided_429"`
	Input            int64   `json:"input_tokens"`
	Cached           int64   `json:"cached_tokens"`
	Output           int64   `json:"output_tokens"`
	SubscriptionUSD  float64 `json:"subscription_usd"`
	CacheDiscountUSD float64 `json:"cache_discount_usd"`
}

func weekStart(now time.Time) string {
	return now.AddDate(0, 0, -(int(now.Weekday())+6)%7).Format(time.DateOnly)
}

func (s *WeeklySavings) add(w *statusCaptureWriter) {
	if !w.complete || w.status != http.StatusOK {
		return
	}
	// A recovered request counts once even if several seats returned 429.
	if w.upstream429 > 0 {
		s.Avoided++
	}
	u := w.usage
	if u == nil {
		return
	}
	s.Input += int64(u.PromptTokens)
	s.Cached += int64(u.CachedTokens)
	s.Output += int64(u.CompletionTokens)
	if w.codexModel == "" {
		return
	}
	cost := codex.EstimateTokenCostUSD(w.codexModel, u.PromptTokens, u.CachedTokens, u.CompletionTokens, false)
	if w.subscription {
		s.SubscriptionUSD += cost
	} else {
		s.CacheDiscountUSD += codex.EstimateTokenCostUSD(w.codexModel, u.PromptTokens, 0, u.CompletionTokens, false) - cost
	}
}

type metricsFile struct {
	Savings WeeklySavings
	Routes  map[string]*routeBucket
	Routing map[string]int64
}

func readMetrics(path string) (metricsFile, error) {
	var saved metricsFile
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return saved, nil
	}
	if err != nil {
		return saved, err
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		err = json.Unmarshal(raw, &saved)
	}
	return saved, err
}

type SavingsReport struct {
	WeeklySavings
	Requests     int64   `json:"lifetime_requests"`
	RateLimited  int64   `json:"lifetime_429"`
	LedgerInput  int64   `json:"ledger_input_tokens"`
	LedgerCached int64   `json:"ledger_cached_tokens"`
	MeteredUSD   float64 `json:"metered_usd"`
}

func LoadSavings(dir string, store *codex.Store, now time.Time) (SavingsReport, error) {
	var report SavingsReport
	saved, err := readMetrics(filepath.Join(dir, "gateway_metrics.json"))
	if err != nil {
		return report, err
	}
	report.WeekStart = weekStart(now)
	if saved.Savings.WeekStart == report.WeekStart {
		report.WeeklySavings = saved.Savings
	}
	for _, b := range saved.Routes {
		report.Requests += b.Total
		report.RateLimited += b.RateLimit
	}
	ledger, err := store.LoadCreditLedger()
	if err != nil {
		return report, err
	}
	for _, entry := range ledger.Accounts {
		report.LedgerInput += entry.InputTokens
		report.LedgerCached += entry.CachedTokens
		report.MeteredUSD += entry.MeteredUSD
	}
	return report, nil
}

// EnableMetrics restores bounded timing samples and counters before serving.
func (s *Server) EnableMetrics(dir string) error {
	m := &s.Metrics
	m.path = filepath.Join(dir, "gateway_metrics.json")
	m.started = time.Now()
	m.stats = &s.Stats
	saved, err := readMetrics(m.path)
	if err != nil {
		return err
	}
	m.savings = saved.Savings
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
	savings WeeklySavings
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
	return m.record(route, statusCode, duration, ttfb, nil)
}

func (m *LocalMetrics) record(route string, statusCode int, duration, ttfb time.Duration, w *statusCaptureWriter) error {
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
	if w != nil && w.oauthResponse && statusCode == http.StatusOK {
		if b.OAuthEpoch == 0 {
			b.OAuthEpoch = time.Now().UnixNano()
		}
		b.OAuthCompleted++
	}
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
	if week := weekStart(time.Now()); m.savings.WeekStart != week {
		m.savings = WeeklySavings{WeekStart: week}
	}
	if w != nil {
		m.savings.add(w)
	}
	raw, err := json.Marshal(metricsFile{Routes: m.routes, Routing: routingCounts(m.stats), Savings: m.savings})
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
	started       time.Time
	status        int
	ttfb          time.Duration
	seat          string
	committed     bool
	quotaSkips    int
	upstream429   int
	anthropic     bool
	complete      bool
	usage         *ChatCompletionUsage
	codexModel    string
	subscription  bool
	oauthResponse bool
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

func (w *statusCaptureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	if w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	if w.ttfb == 0 {
		w.ttfb = time.Since(w.started)
	}
	return h.Hijack()
}

func (s *Server) finishRoute(route string, w *statusCaptureWriter) time.Duration {
	duration := time.Since(w.started)
	if w.status == 0 {
		w.status = 499 // client disconnected before a response
	}
	if w.ttfb == 0 {
		w.ttfb = duration
	}
	if err := s.Metrics.record(route, w.status, duration, w.ttfb, w); err != nil {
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

// liteMeter parses terminal SSE data events across arbitrary transport chunks.
// It never matches a substring of generated text or persists response data.
type liteMeter struct {
	onFailure   func(*codexFailure)
	eventName   string
	skipLine    bool
	line        []byte
	terminal    bool
	completed   bool
	cancelled   bool
	failed      bool
	sawOutput   bool
	outputBytes int
	usage       *ChatCompletionUsage
}

func (m *liteMeter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !m.failed {
		part, rest, end := bytes.Cut(p, []byte{'\n'})
		if m.skipLine || len(m.line)+len(part) > maxResponseCaptureBytes {
			m.line = m.line[:0]
			m.skipLine = !end
			p = rest
			continue
		}
		m.line = append(m.line, part...)
		if !end {
			break
		}
		line := bytes.TrimSpace(m.line)
		if len(line) == 0 {
			m.eventName = ""
			if m.terminal {
				m.completed = true
			}
		} else if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			m.eventName = string(bytes.TrimSpace(name))
		} else if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data = bytes.TrimSpace(data)
			if !bytes.Equal(data, []byte("[DONE]")) {
				var event map[string]any
				if json.Unmarshal(data, &event) != nil {
					m.failed = true
					break
				}
				kind, _ := event["type"].(string)
				if kind == "" {
					kind = m.eventName
				}
				if addB, minB, out := responseEventOutputBytes(kind, event); out {
					m.sawOutput = true
					m.outputBytes += addB
					if minB > m.outputBytes {
						m.outputBytes = minB
					}
				}
				switch {
				case codexFailureEvent(event, kind):
					m.failed = true
					failure := codexEventFailure(event, kind)
					if failure.usage != nil {
						m.usage = failure.usage
					}
					if m.onFailure != nil {
						m.onFailure(failure)
					}
				case kind == "response.completed":
					response, _ := event["response"].(map[string]any)
					status, _ := response["status"].(string)
					if u := parseResponsesUsage(response["usage"]); u != nil {
						m.usage = u
					}
					m.terminal = status == "" || status == "completed"
				case kind == "response.cancelled", kind == "response.canceled":
					m.cancelled = true
					if response, ok := event["response"].(map[string]any); ok {
						if u := parseResponsesUsage(response["usage"]); u != nil {
							m.usage = u
						}
					} else if event["usage"] != nil {
						if u := parseResponsesUsage(event["usage"]); u != nil {
							m.usage = u
						}
					}
				}
			}
		}
		m.line = m.line[:0]
		p = rest
	}
	if m.failed {
		m.completed = false
	}
	return n, nil
}

// Flush handles a final data line without manufacturing a blank SSE event.
func (m *liteMeter) Flush() {
	if len(m.line) > 0 {
		_, _ = m.Write([]byte{'\n'})
	}
}
