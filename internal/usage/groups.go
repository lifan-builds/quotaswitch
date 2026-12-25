// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package usage

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
)

type GroupBucket struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description,omitempty"`
	Window            string  `json:"window"`
	RemainingFraction float64 `json:"remaining_fraction"`
	RemainingPercent  int     `json:"remaining_percent"`
	ResetTime         string  `json:"reset_time,omitempty"`
}

func (b GroupBucket) ResetAt() (time.Time, bool) {
	return parseReset(b.ResetTime)
}

type Group struct {
	ModelGroup  string        `json:"model_group"`
	Name        string        `json:"name"`
	Description string        `json:"description,omitempty"`
	Buckets     []GroupBucket `json:"buckets"`
}

type Groups struct {
	source      string
	Sample      *Sample   `json:"sample,omitempty"`
	Plan        string    `json:"-"`
	Description string    `json:"description,omitempty"`
	Groups      []Group   `json:"groups"`
	UpdatedAt   time.Time `json:"updated_at"`
	Stale       bool      `json:"stale,omitempty"`
}

type GroupsProvider interface {
	FetchGroups(ctx context.Context, token *agy.TokenFile) (Groups, error)
}

func (c *Client) FetchGroups(ctx context.Context, token *agy.TokenFile) (Groups, error) {
	full, err := c.fetch(ctx, token, false, true)
	return full.Groups, err
}

const (
	DefaultModel       = "gemini-4-neon"
	LowHeadroomPercent = 10
	LowWeekly          = "low_weekly"
	GroupMismatch      = "model_group_mismatch"
	aiCodeSource       = "aicode.fetchQuotaStatus"
	cloudCodeSource    = "cloudcode.retrieveUserQuotaSummary"
)

type target struct {
	model, source string
}

type targetKey struct{}

func WithModel(ctx context.Context, model, source string) context.Context {
	return context.WithValue(ctx, targetKey{}, target{model, source})
}

func modelTarget(ctx context.Context) target {
	if t, ok := ctx.Value(targetKey{}).(target); ok {
		return t
	}
	return target{DefaultModel, "default"}
}

// A sample always describes one response and one model group. A missing
// window stays null even when another group has quota in that window.
type Sample struct {
	Model         string       `json:"model"`
	ModelSource   string       `json:"model_source"`
	ExpectedGroup string       `json:"expected_group"`
	SampledGroup  string       `json:"sampled_group"`
	Source        string       `json:"source"`
	SampledAt     time.Time    `json:"sampled_at"`
	Fallback      bool         `json:"fallback"`
	FiveHour      SampleWindow `json:"five_hour"`
	Weekly        SampleWindow `json:"weekly"`
	Warnings      []string     `json:"warnings"`
}

func (s Sample) Complete() bool {
	return s.FiveHour.RemainingPercent != nil && s.Weekly.RemainingPercent != nil
}

type SampleWindow struct {
	Status           string     `json:"status"`
	RemainingPercent *int       `json:"remaining_percent"`
	BucketID         string     `json:"bucket_id,omitempty"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
}

func sampleWindow(w *Window) SampleWindow {
	if w == nil {
		return SampleWindow{Status: "missing"}
	}
	return SampleWindow{Status: "ok", RemainingPercent: &w.RemainingPercent, BucketID: w.BucketID, ResetsAt: w.ResetsAt}
}

var modelSeparators = strings.NewReplacer(" ", "-", "_", "-")

func modelGroup(model string) string {
	s := modelSeparators.Replace(strings.ToLower(strings.TrimSpace(model)))
	switch {
	case strings.Contains(s, "gemini-4-neon"), strings.Contains(s, "gemini-4-carbon"), strings.Contains(s, "gemini-4-hydrogen"),
		strings.Contains(s, "gemini-neon"), strings.Contains(s, "gemini-carbon"), strings.Contains(s, "gemini-helium"), strings.Contains(s, "gemini-hydrogen"):
		return "gemini-4"
	case strings.Contains(s, "argon"):
		return "gemini-4-argon"
	case strings.Contains(s, "gemini-4"):
		return "gemini-4"
	case strings.Contains(s, "gemini-3"), strings.Contains(s, "gemini-flash"), strings.Contains(s, "gemini-pro"):
		return "gemini-3"
	case strings.Contains(s, "claude"), strings.Contains(s, "gpt"), s == "3p", strings.HasPrefix(s, "3p-"):
		return "3p"
	}
	return "unknown"
}

func (g Group) identify(catalog string) string {
	if id := modelGroup(g.Name); id != "unknown" {
		return id
	}
	if id := modelGroup(g.Description); id != "unknown" {
		return id
	}
	for _, b := range g.Buckets {
		if id := modelGroup(b.ID); id != "unknown" {
			return id
		}
	}
	if strings.EqualFold(strings.TrimSpace(g.Name), "Gemini Models") {
		return catalog
	}
	return "unknown"
}

func (g Group) Bucket(window string) *GroupBucket {
	var best *GroupBucket
	for i := range g.Buckets {
		b := &g.Buckets[i]
		if bucketWindow(b.Window, b.ID) == window && (best == nil || b.RemainingFraction < best.RemainingFraction) {
			best = b
		}
	}
	return best
}

func (g Group) window(name string) *Window {
	b := g.Bucket(name)
	if b == nil {
		return nil
	}
	w := &Window{Group: g.Name, BucketID: b.ID, RemainingPercent: b.RemainingPercent}
	if reset, ok := b.ResetAt(); ok {
		w.ResetsAt = &reset
	}
	return w
}

func parseSummary(ctx context.Context, summary quotaSummaryResponse, plan string, now time.Time, source, catalog string) Full {
	groups := Groups{Plan: plan, Description: summary.Description, Groups: []Group{}, UpdatedAt: now, source: source}
	for _, raw := range summary.Groups {
		g := Group{Name: raw.DisplayName, Description: raw.Description, Buckets: []GroupBucket{}}
		for _, b := range raw.Buckets {
			window := cmp.Or(strings.TrimSpace(b.Window), strings.TrimSpace(b.RefreshWindowLabel))
			frac := b.RemainingFraction
			if frac == nil {
				// AI Code omits proto3 zero values on exhausted windows.
				if source != aiCodeSource || bucketWindow(window, b.BucketID) == "" {
					continue
				}
				frac = new(float64)
			}
			g.Buckets = append(g.Buckets, GroupBucket{
				ID: b.BucketID, Name: b.DisplayName, Description: b.Description, Window: window,
				RemainingFraction: *frac, RemainingPercent: percent(*frac), ResetTime: b.ResetTime,
			})
		}
		g.ModelGroup = g.identify(catalog)
		if catalog == "gemini-3" && g.ModelGroup == "gemini-4" {
			// The legacy-only AI Code catalog cannot verify a Gemini 4 window.
			g.ModelGroup = "unknown"
		}
		groups.Groups = append(groups.Groups, g)
	}
	snap := groups.Snapshot(ctx)
	groups.Sample = snap.Sample
	return Full{Snapshot: snap, Groups: groups}
}

// Argon has its own quota pool only when the plan lists a standalone Argon
// group. The unified CloudCode summary never itemizes Argon, so there it is
// served from the shared Gemini 4 group even when the description omits it.
// AI Code lists pools explicitly: Argon joins Gemini 4 only when named, and
// Flash likewise.
func (groups Groups) expectedGroup(model string) string {
	want := modelGroup(model)
	if want != "gemini-4-argon" && want != "gemini-3" {
		return want
	}
	standalone := false
	shared := false
	for _, g := range groups.Groups {
		if g.ModelGroup == want {
			standalone = true
		}
		if g.ModelGroup == "gemini-4" && strings.Contains(modelSeparators.Replace(strings.ToLower(g.Description)), want) {
			shared = true
		}
	}
	switch {
	case standalone:
		return want
	case shared, want == "gemini-4-argon" && groups.source == cloudCodeSource:
		return "gemini-4"
	}
	return want
}

func (groups Groups) Snapshot(ctx context.Context) Snapshot {
	t := modelTarget(ctx)
	sample := &Sample{
		Model: t.model, ModelSource: t.source, ExpectedGroup: groups.expectedGroup(t.model), SampledGroup: "unknown",
		Source: groups.source, SampledAt: groups.UpdatedAt, Fallback: groups.source == cloudCodeSource, Warnings: []string{},
	}
	snap := Snapshot{Plan: groups.Plan, UpdatedAt: groups.UpdatedAt, Sample: sample, Stale: groups.Stale}
	for _, g := range groups.Groups {
		five, week := g.window("5h"), g.window("weekly")
		snap.Groups = append(snap.Groups, GroupSummary{ModelGroup: g.ModelGroup, Name: g.Name, Description: g.Description, FiveHour: five, Weekly: week})
		if g.ModelGroup == "" || g.ModelGroup == "unknown" {
			continue
		}
		if g.ModelGroup != sample.ExpectedGroup {
			if sample.SampledGroup == "unknown" && (five != nil || week != nil) {
				sample.SampledGroup = g.ModelGroup
			}
			continue
		}
		sample.SampledGroup = g.ModelGroup
		if five != nil {
			snap.FiveHour = lowerWindow(snap.FiveHour, *five)
		}
		if week != nil {
			snap.Weekly = lowerWindow(snap.Weekly, *week)
		}
	}
	sample.FiveHour, sample.Weekly = sampleWindow(snap.FiveHour), sampleWindow(snap.Weekly)
	if sample.ExpectedGroup != "unknown" && sample.SampledGroup != "unknown" && sample.ExpectedGroup != sample.SampledGroup {
		sample.Warnings = append(sample.Warnings, GroupMismatch)
	}
	if snap.Weekly != nil && snap.Weekly.RemainingPercent < LowHeadroomPercent {
		sample.Warnings = append(sample.Warnings, LowWeekly)
	}
	return snap
}
