// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func scoreFile(t *testing.T, age time.Duration, rows string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routing-scores.json")
	t.Setenv("QUOTASWITCH_ROUTING_SCORES", path)
	data := fmt.Sprintf(`{"schema_version":1,"generated_at":%q,"scores":[%s]}`, testNow.Add(-age).Format(time.RFC3339), rows)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRoutingScores(t *testing.T) {
	const row = `{"task_category":"coding_implementation","complexity":"medium","model":"gpt-6.3-astra","sample_count":4,"overall_score":95}`
	for _, tc := range []struct {
		name, rows, reason string
		age                time.Duration
	}{
		{"missing", "", "scores_missing", 0},
		{"malformed", "{", "scores_malformed", 0},
		{"bad score", strings.Replace(row, "95", "101", 1), "scores_malformed", 0},
		{"no score", "{}", "insufficient_samples", 0},
		{"stale", row, "scores_stale", 8 * 24 * time.Hour},
		{"future", row, "scores_malformed", -time.Hour},
		{"too few", row, "insufficient_samples", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "missing" {
				t.Setenv("QUOTASWITCH_ROUTING_SCORES", filepath.Join(t.TempDir(), "missing"))
			} else {
				scoreFile(t, tc.age, tc.rows)
			}
			r := SessionRouting{Category: "coding_implementation", Complexity: "medium"}
			first, gemini := r.preference("hard", testNow)
			if first || gemini != "gemini-4-neon" || r.TelemetryUsed || r.Reason != tc.reason {
				t.Fatalf("route %+v", r)
			}
		})
	}
	scoreFile(t, 0, row+","+`{"task_category":"coding_implementation","complexity":"high","model":"gpt-6.3-astra","sample_count":6,"overall_score":85}`)
	for _, tc := range []struct {
		level string
		want  routingScore
	}{{"medium", routingScore{10, 89, "category"}}, {"high", routingScore{6, 85, "high"}}} {
		scores, reason := loadRoutingScores("coding_implementation", tc.level, testNow)
		if reason != "" || scores["gpt-6.3-astra"] != tc.want {
			t.Fatal(reason, scores)
		}
	}
}

func TestHydrogenRequiresBaseline(t *testing.T) {
	for _, tc := range []struct {
		n, score int
		want     string
	}{
		{4, 100, "gemini-4-neon"},
		{5, 89, "gemini-4-neon"},
		{5, 90, "gemini-4-hydrogen"},
	} {
		scoreFile(t, 0, fmt.Sprintf(`
 {"task_category":"ops_release","complexity":"low","model":"gemini-4-neon-high","sample_count":5,"overall_score":90},
 {"task_category":"ops_release","complexity":"low","model":"gemini-4-hydrogen-high","sample_count":%d,"overall_score":%d}`, tc.n, tc.score))
		r := SessionRouting{Category: "ops_release", Complexity: "low"}
		first, model := r.preference("coordination", testNow)
		if first || model != tc.want || r.TelemetryUsed != (tc.n >= 5) {
			t.Fatal(tc, model, r)
		}
	}
}

func TestPrepareSessionTelemetry(t *testing.T) {
	const astra = "gpt-6.3-astra"
	const neon = "gemini-4-neon"
	const hydrogen = "gemini-4-hydrogen"
	for _, tc := range []struct {
		category, complexity, work, effort string
		codexPct, geminiPct                int
		model, wantEffort, reason          string
	}{
		{"coding_implementation", "low", "", "", 90, 90, astra, "medium", "score="},
		{"coding_implementation", "medium", "", "", 90, 90, astra, "high", "score="},
		{"coding_implementation", "high", "", "", 90, 90, astra, "xhigh", "score="},
		{"coding_implementation", "low", "", "xhigh", 90, 90, astra, "xhigh", "score="},
		{"coding_implementation", "medium", "creative", "", 90, 90, neon, "high", "gemini_only_work_policy"},
		{"debugging_repair", "medium", "hard", "", 90, 90, astra, "high", "score="},
		{"browser_ui_ops", "medium", "hard", "", 90, 90, astra, "high", "score="},
		{"browser_ui_ops", "medium", "", "", 9, 90, neon, "high", "low_headroom"},
		{"coding_implementation", "medium", "", "", 9, 0, astra, "high", "low_headroom"},
		{"ops_release", "low", "", "", 90, 90, hydrogen, "high", "baseline="},
		{"writing_voice", "low", "", "", 90, 90, hydrogen, "high", "baseline="},
		{"writing_voice", "medium", "", "", 90, 90, neon, "high", "hydrogen_requires_low_complexity"},
		{"research_analysis", "high", "", "", 90, 90, astra, "xhigh", "score="},
		{"general_assistant", "high", "", "", 90, 90, neon, "high", "score="},
		{"general_assistant", "high", "", "", 90, 8, astra, "xhigh", "low_headroom"},
	} {
		t.Run(tc.category+"-"+tc.complexity, func(t *testing.T) {
			astraScore := 95
			if tc.category == "general_assistant" {
				astraScore = 85
			}
			scoreFile(t, 0, fmt.Sprintf(`
 {"task_category":%[1]q,"complexity":%[2]q,"model":"gpt-6.3-astra","sample_count":6,"overall_score":%[3]d},
 {"task_category":%[1]q,"complexity":%[2]q,"model":"gemini-4-neon-high","sample_count":5,"overall_score":90},
 {"task_category":%[1]q,"complexity":%[2]q,"model":"gemini-4-neon-xhigh","sample_count":100,"overall_score":100},
 {"task_category":%[1]q,"complexity":%[2]q,"model":"gemini-4-hydrogen-tiered-high","sample_count":5,"overall_score":90}
 `, tc.category, tc.complexity, astraScore))
			env, provider := sessionFixture(t)
			for id, full := range provider.byID {
				full.Groups = sessionGroups(tc.geminiPct, 100)
				provider.byID[id] = full
			}
			app, out, stderr := env.app("")
			app.UsageFull = provider
			app.CodexStore, app.CodexUsage, app.GatewayListenAddr = setupCodexPoolFixture(t, env, tc.codexPct, 0)
			opts := []string{"--auto", "--category", tc.category, "--complexity", tc.complexity, "--json"}
			if tc.work != "" {
				opts = append(opts, "--work", tc.work)
			}
			if tc.effort != "" {
				opts = append(opts, "--effort", tc.effort)
			}
			var resp struct{ Data sessionDecision }
			if code := app.Run(append([]string{"ops", "prepare-session", "--readonly"}, opts...)); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
				t.Fatal(code, out, stderr)
			}
			d := resp.Data
			if d.SessionRouting == nil || d.Category != tc.category || d.Complexity != tc.complexity || d.Model != tc.model || d.Effort != tc.wantEffort || !strings.Contains(d.Reason, tc.reason) || d.TelemetryUsed != (tc.reason == "score=" || tc.reason == "baseline=" || tc.reason == "low_headroom") {
				t.Fatal(out)
			}
			var got []string
			app.OrcaExec = func(args []string) (string, string, int, error) { got = args; return "", "", 0, nil }
			args := append(append([]string{"ops", "prepare-session", "launch"}, opts...), "--", "agent", "launch")
			if code := app.Run(args); code != 0 || !reflect.DeepEqual(got, append([]string{"agent", "launch"}, d.OrcaArgs...)) {
				t.Fatalf("launch %d %v %s %s", code, got, out, stderr)
			}
		})
	}
}

func TestRoutingPinsAndDefaults(t *testing.T) {
	env, provider := sessionFixture(t)
	app, out, stderr := env.app("")
	app.UsageFull = provider
	t.Setenv("QUOTASWITCH_ROUTING_SCORES", filepath.Join(t.TempDir(), "missing"))
	if code := app.Run([]string{"ops", "prepare-session", "--auto", "--complexity", "extreme", "--readonly"}); code != 2 {
		t.Fatal(code)
	}
	if code := app.Run([]string{"ops", "prepare-session", "--auto", "--category", "writing_voice", "--readonly"}); code != 0 || !strings.Contains(out.String(), "complexity=medium effort=high telemetry_used=false reason=scores_missing") {
		t.Fatal(code, out, stderr)
	}
	out.Reset()
	if code := app.Run([]string{"ops", "prepare-session", "--model", "gemini-4-neon-xhigh", "--category", "writing_voice", "--complexity", "low", "--readonly", "--json"}); code != 0 || !strings.Contains(out.String(), "gemini-4-neon-xhigh") || !strings.Contains(out.String(), "explicit_pin") {
		t.Fatal(code, out, stderr)
	}
}
