// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const apiPool = "api_credits"

type authAlert struct {
	Timestamp time.Time `json:"timestamp"`
	Pool      string    `json:"pool"`
	Seat      string    `json:"seat"`
	Reason    string    `json:"reason"`
	Remaining *int      `json:"remaining_pct"`
	Action    string    `json:"recommended_action"`
}

type lowHeadroomAlert struct {
	seat      string
	remaining int
}

// StartAuthAlerts runs once before serving. Only the consumer touches the filesystem.
func (p *Pool) StartAuthAlerts(ctx context.Context) {
	path := os.Getenv("QUOTASWITCH_AUTH_ALERT")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		path = filepath.Join(home, ".local", "state", "quotaswitch", "events", "auth-alert.json")
	}
	p.alerts = make(chan authAlert, 32)
	last := map[string]time.Time{}
	if raw, err := os.ReadFile(path); err == nil {
		var prev authAlert
		if json.Unmarshal(raw, &prev) == nil && prev.Pool != "" && prev.Reason != "" {
			if !prev.Timestamp.IsZero() {
				last[prev.Pool+"/"+prev.Reason] = prev.Timestamp
			}
			if prev.Reason == "low_headroom" && prev.Remaining != nil {
				p.recordLowHeadroom(prev.Pool, prev.Seat, *prev.Remaining)
			}
		}
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-p.alerts:
				p.writeAlert(path, last, e)
			}
		}
	}()
}

func (p *Pool) recordLowHeadroom(pool, seat string, remaining int) {
	p.mu.Lock()
	if p.activeLowHeadroom == nil {
		p.activeLowHeadroom = make(map[string]lowHeadroomAlert)
	}
	p.activeLowHeadroom[pool] = lowHeadroomAlert{seat: seat, remaining: remaining}
	p.mu.Unlock()
}

func (p *Pool) clearLowHeadroom(pool string) {
	p.mu.Lock()
	delete(p.activeLowHeadroom, pool)
	p.mu.Unlock()
}

func (p *Pool) sameLowHeadroom(pool, seat string, remaining int) bool {
	p.mu.Lock()
	prev, ok := p.activeLowHeadroom[pool]
	p.mu.Unlock()
	if !ok {
		return false
	}
	if prev.remaining == 0 && remaining == 0 {
		return true
	}
	return prev.seat == seat && prev.remaining == remaining
}

func (p *Pool) writeAlert(path string, last map[string]time.Time, e authAlert) {
	if e.Reason == "low_headroom" && e.Pool != apiPool {
		p.mu.Lock()
		seats := p.alertSeats[e.Pool]
		p.mu.Unlock()
		for id, alias := range seats {
			pct, known := p.SeatHeadroom(e.Pool, id)
			if !known || pct >= usage.LowHeadroomPercent {
				e.Remaining = nil
				break
			}
			if e.Remaining == nil || pct > *e.Remaining {
				e.Remaining = &pct
				e.Seat = alias
			}
		}
		if e.Remaining == nil {
			p.clearLowHeadroom(e.Pool)
			return
		}
	}
	key := e.Pool + "/" + e.Reason
	if !last[key].IsZero() && e.Timestamp.Sub(last[key]) < 30*time.Minute {
		return
	}
	if e.Reason == "low_headroom" && e.Remaining != nil && p.sameLowHeadroom(e.Pool, e.Seat, *e.Remaining) {
		return
	}
	raw, err := json.Marshal(e)
	if err == nil && backup.WriteFileAtomic(path, raw, 0600) == nil {
		last[key] = e.Timestamp
		if e.Reason == "low_headroom" && e.Remaining != nil {
			p.recordLowHeadroom(e.Pool, e.Seat, *e.Remaining)
		}
	}
}

func (p *Pool) queueAlert(e authAlert) {
	e.Timestamp = p.now().UTC()
	select {
	case p.alerts <- e:
	default:
	}
}

// Include every non-isolated seat in the sampler's roster. Unknown headroom
// must never turn a partial sample into a pool-wide warning.
func (p *Pool) setAlertSeats(pool string, seats map[string]string) {
	if p.alerts == nil {
		return
	}
	for id, alias := range seats {
		if p.health.auth(alias, pool).State != "" {
			delete(seats, id)
		}
	}
	p.mu.Lock()
	if p.alertSeats == nil {
		p.alertSeats = make(map[string]map[string]string)
	}
	p.alertSeats[pool] = seats
	p.mu.Unlock()
	p.queueAlert(authAlert{Pool: pool, Reason: "low_headroom", Action: "rotate"})
}

func (p *Pool) alertAuth(pool, seat string, status int, err error) {
	if p.alerts == nil {
		return
	}
	reason := ""
	switch {
	case status == http.StatusUnauthorized:
		reason = "401_unauthorized"
	case healthClass(err) == "refresh_failed":
		reason = "refresh_failed"
	case errors.Is(err, usage.ErrAuth):
		reason = "401_unauthorized"
	case err != nil:
		msg := strings.ToLower(err.Error())
		for _, fragment := range []string{"token_expired", "expired_token", "auth_expired", "auth-expired", "token has expired", "token expired", "invalid_grant"} {
			if strings.Contains(msg, fragment) {
				reason = "refresh_failed"
				break
			}
		}
	}
	if reason != "" {
		if seat == "" {
			seat = "active"
		}
		action := "quotaswitch-relogin"
		if pool == apiPool {
			action = "rotate"
		}
		p.queueAlert(authAlert{Pool: pool, Seat: seat, Reason: reason, Action: action})
	}
}

func (p *Pool) alertCodex(c CodexCandidate, status int, err error) {
	pool := BackendCodex
	if c.Account.IsRelay() {
		pool = "relay"
	} else if c.AuthMode == codex.AuthModeAPIKey {
		pool = apiPool
	}
	p.alertAuth(pool, registry.SafeAlias(c.Account.Name, c.ID), status, err)
}

// codexOAuthHealthy reports whether Codex OAuth has at least one non-isolated
// seat that is not known to be below usage.LowHeadroomPercent.
func (p *Pool) codexOAuthHealthy() bool {
	p.mu.Lock()
	seats := p.alertSeats[BackendCodex]
	p.mu.Unlock()
	if len(seats) == 0 {
		return false
	}
	for id := range seats {
		pct, known := p.SeatHeadroom(BackendCodex, id)
		if !known || pct >= usage.LowHeadroomPercent {
			return true
		}
	}
	return false
}

func (p *Pool) alertCredits(report *CreditsReport) {
	if p.alerts == nil {
		return
	}
	if p.codexOAuthHealthy() {
		p.clearLowHeadroom(apiPool)
		return
	}
	var best *AccountCreditStatus
	bestPct := -1
	for i := range report.Accounts {
		seat := &report.Accounts[i]
		if seat.IsRelay || seat.Expired || seat.CoolingDown {
			continue
		}
		pct := seat.RemainingPercent
		if seat.Exhausted || seat.AtSafetyFloor {
			pct = 0
		} else if seat.GrantUSD <= 0 || pct >= usage.LowHeadroomPercent {
			p.clearLowHeadroom(apiPool)
			return
		}
		if best == nil || pct > bestPct {
			best = seat
			bestPct = pct
		}
	}
	if best != nil {
		pct := bestPct
		p.queueAlert(authAlert{Pool: apiPool, Seat: registry.SafeAlias(best.Alias, best.ID), Reason: "low_headroom", Remaining: &pct, Action: "rotate"})
		return
	}
	p.clearLowHeadroom(apiPool)
}
