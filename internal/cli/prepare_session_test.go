// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func sessionGroups(gemini, third int) usage.Groups {
	group := func(name, id string, pct int) usage.Group {
		return usage.Group{Name: name, ModelGroup: id, Buckets: []usage.GroupBucket{{Window: "5h", RemainingPercent: 100}, {Window: "weekly", RemainingPercent: pct}}}
	}
	return usage.Groups{UpdatedAt: testNow, Groups: []usage.Group{group("Gemini Models", "gemini-4", gemini), group("Claude Family", "3p", third), group("Gemini 4 Argon", "gemini-4-argon", 0)}}
}

func sessionRow(id, plan string, g usage.Groups, model string) accountRow {
	snapshot := g.Snapshot(usage.WithModel(context.Background(), model, "explicit"))
	return accountRow{ID: id, Plan: plan, Usage: &snapshot, groups: &g}
}

func TestPrepareSessionBucketAndHysteresis(t *testing.T) {
	for _, tc := range []struct {
		model, active string
		primary, free int
		want          string
	}{
		{"gemini-4-neon", "u", 0, 100, "primary"},
		{"gemini-4-carbon", "f", 0, 100, "return_ultra"},
		{"claude-opus", "u", 0, 100, "rotate_free"},
		{"gpt-6.3-astra", "u", 9, 20, "rotate_free"},
		{"claude-opus", "u", 10, 100, "primary"},
		{"claude-opus", "u", 9, 19, "primary"},
		{"claude-opus", "u", 0, 19, "pause"},
		{"claude-opus", "f", 24, 100, "hold_free"},
		{"claude-opus", "f", 25, 100, "return_ultra"},
		{"claude-opus", "f", 24, 0, "pause"},
	} {
		u, f := sessionGroups(92, tc.primary), sessionGroups(47, tc.free)
		rows := []accountRow{sessionRow("u", "Ultra", u, tc.model), sessionRow("f", "Free", f, tc.model)}
		_, d := chooseSession(rows, tc.active, sessionBucket(tc.model), testNow)
		if d.Decision != tc.want {
			t.Errorf("%s %d/%d: %s", tc.model, tc.primary, tc.free, d.Decision)
		}
	}
	u, f := sessionGroups(92, 100), sessionGroups(47, 100)
	u.Groups[1].Buckets[0].RemainingPercent = 5
	rows := []accountRow{sessionRow("u", "Ultra", u, "claude-opus"), sessionRow("f", "Free", f, "claude-opus")}
	if target, _ := chooseSession(rows, "u", "3p", testNow); target != &rows[1] {
		t.Fatal("short window ignored")
	}
	for _, change := range []func(){func() { u.Stale = true }, func() { u.Stale = false; u.UpdatedAt = testNow.Add(-3 * time.Minute) }, func() { u.UpdatedAt = testNow; u.Groups[1].Buckets = u.Groups[1].Buckets[:1] }} {
		change()
		rows[0] = sessionRow("u", "Ultra", u, "claude-opus")
		if target, d := chooseSession(rows, "u", "3p", testNow); target != nil || d.Decision != "snapshot_unknown" {
			t.Fatal("switched on incomplete data")
		}
	}
}

func TestPrepareSessionActiveFreeWithoutPaidQuota(t *testing.T) {
	for _, tc := range []struct {
		remaining int
		want      string
	}{
		{98, "hold_free"},
		{0, "pause"},
	} {
		rows := []accountRow{
			sessionRow("active", "Free", sessionGroups(tc.remaining, 100), "gemini-4-neon"),
			{ID: "other", Plan: "Free", UsageError: "forbidden"},
		}
		target, d := chooseSession(rows, "active", "gemini", testNow)
		if d.Decision != tc.want || (tc.remaining > 0 && target != &rows[0]) || (tc.remaining == 0 && target != nil) {
			t.Fatalf("remaining %d: got %s, want %s", tc.remaining, d.Decision, tc.want)
		}
	}
}

func sessionFixture(t *testing.T) (*testEnv, *mapFullUsageProvider) {
	t.Helper()
	env := newTestEnv(t, true)
	app, _, _ := env.app("")
	u, err := app.Store.Upsert(env.raw, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	f, err := app.Store.Upsert(makeCLIToken(t, "free@example.com", "free", "secondary"), "spare", false)
	if err != nil {
		t.Fatal(err)
	}
	return env, &mapFullUsageProvider{byID: map[string]usage.Full{
		u.Account.ID: {Snapshot: usage.Snapshot{Plan: "Ultra"}, Groups: sessionGroups(92, 0)},
		f.Account.ID: {Snapshot: usage.Snapshot{Plan: "Free"}, Groups: sessionGroups(47, 100)},
	}}
}

func TestPrepareSessionLease(t *testing.T) {
	env, provider := sessionFixture(t)
	now := testNow
	running := 0
	run := func(args ...string) sessionDecision {
		app, out, _ := env.app("")
		app.JSON = true
		app.Now = func() time.Time { return now }
		app.UsageFull = provider
		app.cmdPrepareSession(append(args, "--session", "secret-session"), func() int { return running })
		var response struct {
			Data sessionDecision `json:"data"`
		}
		if json.Unmarshal(out.Bytes(), &response) != nil || response.Data.Decision == "" || strings.Contains(out.String(), "@") || strings.Contains(out.String(), "secret-session") {
			t.Error("invalid or unsafe output")
		}
		return response.Data
	}
	prepare := []string{"--model", "claude-opus"}
	if d := run(append(prepare, "--readonly")...); d.Alias != "spare" || d.Lease != "" || *d.Weekly != 100 {
		t.Fatal("preview did not pick Free")
	}
	if _, err := os.Stat(filepath.Join(env.storeDir, "session.json")); !os.IsNotExist(err) {
		t.Fatal("preview created lease")
	}
	running = 1
	if run(prepare...).Decision != "session_busy" {
		t.Fatal("existing process ignored")
	}
	running = 0
	results := make(chan sessionDecision, 2)
	for range 2 {
		go func() { results <- run(prepare...) }()
	}
	winner, other := <-results, <-results
	if winner.Lease == "" {
		winner, other = other, winner
	}
	if winner.Lease == "" || winner.Alias != "spare" || other.Decision != "lease_busy" {
		t.Fatal("concurrent launch was not serialized")
	}
	if run("rollback", "wrong").Decision != "lease_lost" || run("rollback", winner.Lease).Alias != "main" {
		t.Fatal("rollback ownership failure")
	}
	if run("rollback", winner.Lease).Decision != "lease_lost" {
		t.Fatal("lease replay")
	}
	lease := run(prepare...).Lease
	now = now.Add(time.Minute)
	if run("rollback", lease).Decision != "lease_lost" {
		t.Fatal("expired lease rolled back")
	}
	d := run(prepare...)
	if d.Alias != "spare" || run("confirm", d.Lease).Decision != "confirm" || run("rollback", d.Lease).Decision != "lease_lost" {
		t.Fatal("confirmation failed")
	}
	d = run(prepare...)
	if err := os.WriteFile(env.tokenPath, env.raw, 0600); err != nil {
		t.Fatal(err)
	}
	if run("rollback", d.Lease).Decision != "identity_changed" {
		t.Fatal("manual switch ignored")
	}
}
