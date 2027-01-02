// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

type timingKey struct{}

type requestTiming struct {
	slots, attempts, replies int
	canceledWait             bool
	wait, upstream           time.Duration
	lastFirstByte            time.Time
}

func withTiming(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), timingKey{}, new(requestTiming)))
}

func timingFor(ctx context.Context) *requestTiming {
	t, _ := ctx.Value(timingKey{}).(*requestTiming)
	return t
}

// Only the model transport sees this trace. The request context also travels
// to quota, auth and reset clients, whose traffic must not enter these phases.
type modelTransport struct{ base http.RoundTripper }

func (m modelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := m.base
	if base == nil {
		base = http.DefaultTransport
	}
	t := timingFor(r.Context())
	if t == nil {
		return base.RoundTrip(r)
	}
	t.attempts++
	t.lastFirstByte = time.Time{}
	start := time.Now()
	// Callbacks may outlive RoundTrip on a canceled request. Only the serving
	// goroutine updates the logical request, once per transport attempt.
	var first atomic.Int64
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { first.CompareAndSwap(0, int64(time.Since(start))+1) }}
	resp, err := base.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
	if ns := first.Load(); ns != 0 {
		elapsed := time.Duration(ns - 1)
		t.replies++
		t.upstream += elapsed
		t.lastFirstByte = start.Add(elapsed)
	}
	return resp, err
}

func (m modelTransport) CloseIdleConnections() {
	if c, ok := m.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

type phaseMetrics struct {
	mu   sync.Mutex
	rows map[string]map[string]*phaseRow
}

type phaseRow struct {
	Requests  uint64       `json:"requests"`
	Attempts  uint64       `json:"attempts"`
	Replies   uint64       `json:"first_bytes"`
	Retried   uint64       `json:"retried_requests"`
	Covered   uint64       `json:"all_phases"`
	Wait      distribution `json:"slot_wait_us"`
	Upstream  distribution `json:"upstream_first_byte_us"`
	Remaining distribution `json:"remaining_us"`
}

type distribution struct {
	count  uint64
	recent [maxLatencySamples]int64
}

func (d *distribution) add(elapsed time.Duration) {
	d.recent[d.count%maxLatencySamples] = elapsed.Microseconds()
	d.count++
}

func (d *distribution) MarshalJSON() ([]byte, error) {
	v := d.recent[:min(d.count, maxLatencySamples)]
	if len(v) == 0 {
		return []byte(`{"count":0}`), nil
	}
	ordered := slices.Clone(v)
	slices.Sort(ordered)
	return json.Marshal(map[string]uint64{"count": d.count, "p50": uint64(ordered[(len(v)-1)/2]), "p95": uint64(ordered[(95*len(v)-1)/100])})
}

func (m *phaseMetrics) finish(route string, r *http.Request, w *statusCaptureWriter) {
	t := timingFor(r.Context())
	end := time.Now()
	outcome := "incomplete"
	switch {
	case w.complete || w.oauthResponse:
		// A client may disconnect after the delivered terminal event.
		outcome = "complete"
	case t.canceledWait:
		outcome = "canceled_wait"
	case r.Context().Err() != nil || w.status == 0:
		outcome = "canceled"
		if !t.lastFirstByte.IsZero() {
			outcome = "canceled_response"
		}
	case w.status >= 400:
		outcome = "error"
		if t.attempts == 0 {
			outcome = "early_error"
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = make(map[string]map[string]*phaseRow)
	}
	rows := m.rows[route]
	if rows == nil {
		rows = make(map[string]*phaseRow)
		m.rows[route] = rows
	}
	row := rows[outcome]
	if row == nil {
		row = &phaseRow{}
		rows[outcome] = row
	}
	row.Requests++
	row.Attempts += uint64(t.attempts)
	row.Replies += uint64(t.replies)
	if t.attempts > 1 {
		row.Retried++
	}
	if t.slots > 0 {
		row.Wait.add(t.wait)
	}
	if t.replies > 0 && t.replies == t.attempts {
		row.Upstream.add(t.upstream)
		if t.slots > 0 && !t.canceledWait {
			row.Covered++
		}
	}
	if !t.canceledWait && !t.lastFirstByte.IsZero() {
		row.Remaining.add(end.Sub(t.lastFirstByte))
	}
}

func (s *Server) serveTiming(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	s.phases.mu.Lock()
	raw, err := json.Marshal(map[string]any{"routes": s.phases.rows, "quota": usage.RefreshSnapshot(), "window": maxLatencySamples})
	s.phases.mu.Unlock()
	if err != nil {
		http.Error(w, "metrics encoding failed", 500)
		return
	}
	_, _ = w.Write(raw)
}
