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
	go func() {
		last := map[string]time.Time{}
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

func (p *Pool) writeAlert(path string, last map[string]time.Time, e authAlert) {
	key := e.Pool + "/" + e.Reason
	if e.Timestamp.Sub(last[key]) < 30*time.Minute {
		return
	}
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
			return
		}
	}
	raw, err := json.Marshal(e)
	if err == nil && backup.WriteFileAtomic(path, raw, 0600) == nil {
		last[key] = e.Timestamp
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

func (p *Pool) alertCredits(report *CreditsReport) {
	var best *AccountCreditStatus
	for i := range report.Accounts {
		seat := &report.Accounts[i]
		if seat.Expired || seat.CoolingDown || seat.Exhausted {
			continue
		}
		if seat.GrantUSD <= 0 || seat.RemainingPercent >= usage.LowHeadroomPercent {
			return
		}
		if best == nil || seat.RemainingPercent > best.RemainingPercent {
			best = seat
		}
	}
	if best != nil {
		pct := best.RemainingPercent
		p.queueAlert(authAlert{Pool: apiPool, Seat: registry.SafeAlias(best.Alias, best.ID), Reason: "low_headroom", Remaining: &pct, Action: "rotate"})
	}
}
