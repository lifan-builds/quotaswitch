// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

type SessionRouting struct {
	Category      string `json:"category"`
	Complexity    string `json:"complexity"`
	TelemetryUsed bool   `json:"telemetry_used"`
	Reason        string `json:"routing_reason"`
}

func (d sessionDecision) printRouting(w io.Writer) {
	if d.SessionRouting != nil {
		fmt.Fprintf(w, "category=%s complexity=%s effort=%s telemetry_used=%t reason=%s\n", d.Category, d.Complexity, d.Effort, d.TelemetryUsed, d.Reason)
	}
}

func (r *SessionRouting) workKind(work string) string {
	if r == nil || work != "" {
		return work
	}
	switch r.Category {
	case "ops_release":
		return "coordination"
	case "writing_voice":
		return "creative"
	case "research_analysis", "general_assistant":
		return "hard"
	}
	return "coding"
}

func (r *SessionRouting) codexEffort(pin string) string {
	if pin != "" {
		return pin
	}
	if r != nil {
		switch r.Complexity {
		case "low":
			return "medium"
		case "medium":
			return "high"
		}
	}
	return defaultOrcaCodexEffort
}

func (d sessionDecision) lowHeadroom() bool {
	return d.Five != nil && *d.Five < usage.LowHeadroomPercent || d.Weekly != nil && *d.Weekly < usage.LowHeadroomPercent
}

type routingScore struct {
	N     int
	Score float64
	Scope string
}

func loadRoutingScores(category, complexity string, now time.Time) (map[string]routingScore, string) {
	path := os.Getenv("QUOTASWITCH_ROUTING_SCORES")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, "scores_unavailable"
		}
		path = filepath.Join(home, ".local", "state", "quotaswitch", "routing-scores.json")
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, "scores_missing"
	}
	if err != nil {
		return nil, "scores_unavailable"
	}
	var data struct {
		Generated time.Time `json:"generated_at"`
		Version   int       `json:"schema_version"`
		Scores    []struct {
			Category   string   `json:"task_category"`
			Complexity string   `json:"complexity"`
			Model      string   `json:"model"`
			N          int      `json:"sample_count"`
			Score      *float64 `json:"overall_score"`
		} `json:"scores"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Generated.IsZero() || data.Generated.After(now) || data.Scores == nil || data.Version != 1 {
		return nil, "scores_malformed"
	}
	if now.Sub(data.Generated) > 7*24*time.Hour {
		return nil, "scores_stale"
	}
	totals := map[string]routingScore{}
	exact := map[string]routingScore{}
	for _, row := range data.Scores {
		if row.Category != category {
			continue
		}
		if row.Score == nil || *row.Score < 0 || *row.Score > 100 || row.N <= 0 || (row.Complexity != "low" && row.Complexity != "medium" && row.Complexity != "high") {
			return nil, "scores_malformed"
		}
		s := totals[row.Model]
		s.Score += *row.Score * float64(row.N)
		s.N += row.N
		totals[row.Model] = s
		if row.Complexity == complexity && row.N >= 5 {
			exact[row.Model] = routingScore{row.N, *row.Score, complexity}
		}
	}
	for model, s := range totals {
		if _, ok := exact[model]; !ok && s.N >= 5 {
			s.Score /= float64(s.N)
			s.Scope = "category"
			exact[model] = s
		}
	}
	return exact, ""
}

// Scores can reorder eligible pools, never add a pool or supply a model ID.
func (r *SessionRouting) preference(work string, now time.Time) (codexFirst bool, gemini string) {
	codexFirst = work == "coding"
	if r == nil {
		return codexFirst, defaultOrcaGeminiModel
	}
	gemini = defaultOrcaGeminiModel
	if r.Category == "" {
		r.Reason = "work_policy"
		return
	}
	scores, reason := loadRoutingScores(r.Category, r.Complexity, now)
	if reason != "" {
		r.Reason = reason
		return
	}
	astra, hasAstra := scores[defaultOrcaCodexModel]
	neon, hasNeon := scores[gateway.DefaultAgyPrimaryModel]
	eligible := work == "coding" || work == "hard"
	r.Reason = "insufficient_samples"
	selected := func(model string, s routingScore) {
		r.TelemetryUsed = true
		r.Reason = fmt.Sprintf("%s score=%.2f n=%d scope=%s", model, s.Score, s.N, s.Scope)
	}
	switch r.Category {
	case "coding_implementation", "debugging_repair", "browser_ui_ops":
		if !eligible {
			r.Reason = "gemini_only_work_policy"
		} else if hasAstra {
			codexFirst = true
			selected(defaultOrcaCodexModel, astra)
		}
	case "ops_release", "writing_voice":
		if r.Complexity != "low" {
			r.Reason = "hydrogen_requires_low_complexity"
			return
		}
		if !hasNeon {
			return
		}
		for _, model := range []string{"gemini-4-hydrogen-tiered-high", "gemini-4-hydrogen-high"} {
			if hydrogen, ok := scores[model]; ok {
				codexFirst = false
				if hydrogen.Score >= neon.Score {
					// Orca exposes base model IDs and a separate effort.
					gemini = "gemini-4-hydrogen"
					selected(model, hydrogen)
					r.Reason += fmt.Sprintf(" baseline=%.2f", neon.Score)
					return
				}
				selected(gateway.DefaultAgyPrimaryModel, neon)
				r.Reason += fmt.Sprintf(" hydrogen=%.2f below_baseline", hydrogen.Score)
			}
		}
	case "research_analysis", "general_assistant":
		if !eligible {
			r.Reason = "gemini_only_work_policy"
			return
		}
		if hasAstra && hasNeon {
			codexFirst = astra.Score > neon.Score
			if codexFirst {
				selected(defaultOrcaCodexModel, astra)
			} else {
				selected(gateway.DefaultAgyPrimaryModel, neon)
			}
		}
	default:
		r.Reason = "unknown_category"
	}
	return
}
