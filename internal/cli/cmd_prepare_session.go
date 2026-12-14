// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/lifan-builds/quotaswitch/internal/filelock"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

type sessionDecision struct {
	Alias    string     `json:"account_alias"`
	Bucket   string     `json:"bucket"`
	Five     *int       `json:"five_hour_pct"`
	Weekly   *int       `json:"weekly_pct"`
	At       *time.Time `json:"snapshot_at"`
	Decision string     `json:"decision"`
	Lease    string     `json:"lease_id"`
}

type sessionLease struct {
	ID, Previous, Target, Bucket string
	Session                      [32]byte
	Expires                      time.Time
}

func sessionBucket(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	// ACP GPT models share the Claude bucket. Desktop treats GPT as gateway-only.
	switch {
	case strings.HasPrefix(model, "gpt-"), strings.HasPrefix(model, "claude-"):
		return "3p"
	case strings.HasPrefix(model, "gemini-") && classifyModelGroupLabel(model) == "gemini":
		return "gemini"
	}
	return ""
}

// Rotation ignores Free Claude quota and may use the Argon group. For a
// specific ACP model, rank only the two windows belonging to its bucket.
func sessionQuota(row *accountRow, bucket string, now time.Time) (sessionDecision, bool) {
	d := sessionDecision{Alias: registry.SafeAlias(row.Alias, row.ID), Bucket: bucket}
	if !groupDataUsable(row) || row.UsageError != "" {
		return d, false
	}
	at := row.groups.UpdatedAt.UTC()
	if at.After(now) || now.Sub(at) > 2*time.Minute {
		return d, false
	}
	for _, g := range row.groups.Groups {
		if (bucket == "3p" && !isClaudeGroup(g)) || (bucket == "gemini" && !isGeminiModelsGroup(g)) {
			continue
		}
		five, week := groupBucket(g, "5h"), groupBucket(g, "weekly")
		if five == nil || week == nil {
			return d, false
		}
		if d.Five == nil || five.RemainingPercent < *d.Five {
			d.Five = &five.RemainingPercent
		}
		if d.Weekly == nil || week.RemainingPercent < *d.Weekly {
			d.Weekly = &week.RemainingPercent
		}
	}
	d.At = &at
	return d, d.Five != nil && d.Weekly != nil
}

func chooseSession(rows []accountRow, active, bucket string, now time.Time) (*accountRow, sessionDecision) {
	var ultra, free, current *accountRow
	var primary, fallback, live sessionDecision
	bestUltra, bestFree := -1, -1
	unknown := sessionDecision{Bucket: bucket, Decision: "snapshot_unknown"}
	for i := range rows {
		row := &rows[i]
		d, ok := sessionQuota(row, bucket, now)
		if row.ID == active {
			if !ok {
				return nil, unknown
			}
			current, live = row, d
		}
		if !ok {
			continue
		}
		pct := min(*d.Five, *d.Weekly)
		switch row.Plan {
		case "Ultra":
			if pct > bestUltra || (pct == bestUltra && row.ID == active) {
				ultra, primary, bestUltra = row, d, pct
			}
		case "Free":
			if pct > bestFree || (pct == bestFree && row.ID == active) {
				free, fallback, bestFree = row, d, pct
			}
		}
	}
	if current == nil || ultra == nil || (current.Plan != "Ultra" && current.Plan != "Free") {
		return nil, unknown
	}
	if current.Plan == "Free" && bestUltra < 25 {
		if min(*live.Five, *live.Weekly) > 0 {
			live.Decision = "hold_free"
			return current, live
		}
		live.Decision = "pause"
		return nil, live
	}
	if bestUltra < 10 && bestFree >= 20 {
		fallback.Decision = "rotate_free"
		return free, fallback
	}
	if bestUltra == 0 {
		primary.Decision = "pause"
		return nil, primary
	}
	primary.Decision = "primary"
	if current.Plan == "Free" {
		primary.Decision = "return_ultra"
	}
	return ultra, primary
}

func (a *App) sessionIdentity(reg *registry.Registry) string {
	live, err := a.Storage.Read()
	if err != nil {
		return ""
	}
	match, err := reg.Match(live.Raw)
	if err != nil || match == nil {
		return ""
	}
	return match.ID
}

func (a *App) sessionResult(d sessionDecision, code int) int {
	if a.JSON {
		return a.emitJSONExit(code, d)
	}
	fmt.Fprintf(a.Out, "%s %s %s %s\n", d.Decision, d.Bucket, d.Alias, d.Lease)
	return code
}

func (a *App) cmdPrepareSession(args []string, running func() int) int {
	fs := a.newFlagSet("prepare-session")
	model := fs.String("model", "", "")
	session := fs.String("session", "", "")
	readonly := fs.Bool("readonly", false, "")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	bucket := sessionBucket(*model)
	action := fs.Arg(0)
	if fs.NArg() == 0 {
		if bucket == "" {
			return a.usageFor("prepare-session", "expected a Gemini, Claude or GPT model ID")
		}
	} else if fs.NArg() != 2 || (action != "confirm" && action != "rollback") || *readonly || *model != "" {
		return a.usageFor("prepare-session", "expected confirm or rollback and a lease ID")
	}

	path := filepath.Join(a.Store.Dir, "session.json")
	var unlock func()
	var err error
	if !*readonly {
		if err = os.MkdirAll(a.Store.Dir, 0700); err == nil {
			unlock, err = filelock.Acquire(path + ".lock")
		}
		if err != nil {
			return a.failCode("session_lock", "", "could not lock session state")
		}
		defer unlock()
	}
	reg, err := a.Store.Load()
	if err != nil {
		return a.failCode("registry_error", "", "could not load accounts")
	}
	active := a.sessionIdentity(reg)
	if active == "" || (reg.Active != "" && reg.Active != active) {
		return a.sessionResult(sessionDecision{Bucket: bucket, Decision: "identity_changed"}, 1)
	}
	var lease sessionLease
	if !*readonly {
		raw, err := os.ReadFile(path)
		if (err != nil && !errors.Is(err, os.ErrNotExist)) || (err == nil && json.Unmarshal(raw, &lease) != nil) {
			return a.failCode("lease_error", "", "could not read session lease")
		}
	}
	owner := sha256.Sum256([]byte(*session))
	held := a.now().Before(lease.Expires)
	if action != "" {
		d := sessionDecision{Bucket: lease.Bucket, Decision: "lease_lost"}
		if !held || lease.ID != fs.Arg(1) || lease.Session != owner || lease.Target != active {
			return a.sessionResult(d, 1)
		}
		if action == "rollback" && lease.Previous != active {
			previous := reg.FindByID(lease.Previous)
			if previous == nil || running() != 0 || a.sessionIdentity(reg) != active || !a.now().Before(lease.Expires) {
				return a.sessionResult(d, 1)
			}
			if _, code := a.switchAccount(reg, previous, switchOptions{Target: "cli"}); code != 0 {
				return code
			}
			active = lease.Previous
			if a.sessionIdentity(reg) != active {
				return a.sessionResult(d, 1)
			}
		}
		if err := os.Remove(path); err != nil {
			return a.failCode("lease_error", "", "could not release lease")
		}
		d.Alias = registry.SafeAlias(reg.FindByID(active).Alias, active)
		d.Decision = action
		return a.sessionResult(d, 0)
	}
	if held {
		return a.sessionResult(sessionDecision{Bucket: bucket, Decision: "lease_busy"}, 1)
	}
	rows := a.pickerRows(reg.Accounts, active, nil)
	a.enrichUsageFull(rows)
	target, d := chooseSession(rows, active, bucket, a.now())
	if target == nil {
		return a.sessionResult(d, 1)
	}
	if *readonly {
		return a.sessionResult(d, 0)
	}
	if target.ID != active && running() != 0 {
		d.Decision = "session_busy"
		return a.sessionResult(d, 1)
	}
	if a.sessionIdentity(reg) != active {
		d.Decision = "identity_changed"
		return a.sessionResult(d, 1)
	}

	// The lock protects each transaction. The lease excludes other launchers
	// between returning this decision and Orca confirming the child identity.
	lease = sessionLease{ID: rand.Text(), Previous: active, Target: target.ID, Bucket: bucket, Session: owner, Expires: a.now().UTC().Add(time.Minute)}
	raw, err := json.Marshal(lease)
	if err != nil || backup.WriteFileAtomic(path, raw, 0600) != nil {
		return a.failCode("lease_error", "", "could not reserve the session")
	}
	if target.ID != active {
		if _, code := a.switchAccount(reg, reg.FindByID(target.ID), switchOptions{Target: "cli", RefreshedToken: target.token}); code != 0 {
			return code
		}
	}
	if a.sessionIdentity(reg) != target.ID || !a.now().Before(lease.Expires) {
		d.Decision = "lease_lost"
		return a.sessionResult(d, 1)
	}
	d.Lease = lease.ID
	return a.sessionResult(d, 0)
}
