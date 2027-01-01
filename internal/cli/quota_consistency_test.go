// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestUsageAndDashConsistencyAcrossDefaultAndModelViews(t *testing.T) {
	const legacyAICode = `{
		"buckets": [
			{"remainingFraction": 1, "resetTime": "2026-12-30T01:55:19Z", "model": {"modelId": "gemini-3.8-flash"}}
		],
		"quotaSummary": {
			"groups": [
				{
					"displayName": "Gemini Models",
					"description": "Models within this group: Gemini Flash, Gemini Pro",
					"buckets": [
						{"bucketId": "gemini-weekly", "refreshWindowLabel": "weekly", "remainingFraction": 1, "resetTime": "2026-12-30T01:55:19Z"}
					]
				},
				{
					"displayName": "Claude and GPT models",
					"description": "Models within this group: Claude Opus, Claude Sonnet, GPT-OSS",
					"buckets": [
						{"bucketId": "3p-weekly", "refreshWindowLabel": "weekly", "remainingFraction": 1},
						{"bucketId": "3p-5h", "refreshWindowLabel": "5h", "remainingFraction": 1}
					]
				}
			]
		}
	}`
	const cloudCodeSummary = `{
		"groups": [
			{
				"displayName": "Gemini Models",
				"description": "Models within this group: Gemini Neon, Gemini Carbon, Gemini Helium, Gemini Hydrogen",
				"buckets": [
					{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.3637, "resetTime": "2026-12-26T22:13:16Z"},
					{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.8818, "resetTime": "2026-12-23T05:06:57Z"}
				]
			},
			{
				"displayName": "Claude and GPT models",
				"description": "Models within this group: Claude Opus 5.5, Claude Sonnet 5.5",
				"buckets": [
					{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 1, "resetTime": "2026-12-30T01:55:20Z"},
					{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1, "resetTime": "2026-12-23T06:55:20Z"}
				]
			}
		]
	}`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ai:fetchLicenses":
			fmt.Fprint(w, `{"licenses":[{"userTier":"free-tier"}]}`)
		case "/ai:fetchQuotaStatus":
			fmt.Fprint(w, legacyAICode)
		case "/cc:loadCodeAssist":
			fmt.Fprint(w, `{"cloudaicompanionProject":"aicode-consumers","paidTier":{"id":"free-tier"}}`)
		case "/cc:retrieveUserQuotaSummary":
			fmt.Fprint(w, cloudCodeSummary)
		case "/cc:retrieveUserQuota":
			fmt.Fprint(w, `{"buckets":[{"modelId":"gemini-4-neon-high","remainingFraction":0.8818},{"modelId":"claude-opus-5-5-high","remainingFraction":1}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	env := newTestEnv(t, true)
	agyDataDir := filepath.Join(env.dir, "agy-data")
	if err := os.MkdirAll(agyDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Active desktop selection is Claude Opus 5.5 (3p), matching the Item 522 bug trigger.
	if err := os.WriteFile(filepath.Join(agyDataDir, "antigravity_state.pbtxt"), []byte("last_selected_agent_model: MODEL_PLACEHOLDER_M401\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	setup, _, errOut := env.app("")
	if code := setup.Run([]string{"account", "add", "--alias", "fantasychen2016"}); code != 0 {
		t.Fatalf("add failed: %s", errOut.String())
	}

	newApp := func() (*App, *strings.Builder) {
		app, _, _ := env.app("")
		client := &usage.Client{
			Endpoint:       server.URL + "/cc",
			AICodeEndpoint: server.URL + "/ai",
			HTTPClient:     server.Client(),
			UserAgent:      usage.DefaultUserAgent("test"),
			Now:            func() time.Time { return testNow },
		}
		app.AntigravityDataDir = agyDataDir
		app.Usage = usage.NewCache(client)
		app.UsageFull = usage.NewFullCache(client)
		app.UsageGroups = client
		app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
		app.GatewayListenAddr = closedGatewayAddr(t)
		var captured strings.Builder
		app.Out = &captured
		return app, &captured
	}

	for _, tc := range []struct {
		name      string
		args      []string
		wantGroup string
		want5h    int
		wantWeek  int
	}{
		{"default usage", []string{"account", "usage", "--json"}, "3p", 100, 100},
		{"explicit gemini-4-neon", []string{"account", "usage", "--model", "gemini-4-neon", "--json"}, "gemini-4", 88, 36},
		{"explicit claude-opus-5.5", []string{"account", "usage", "--model", "claude-opus-5.5", "--json"}, "3p", 100, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, out := newApp()
			if code := app.Run(tc.args); code != 0 {
				t.Fatalf("%v exit=%d out=%s", tc.args, code, out.String())
			}
			var envDoc struct {
				Data struct {
					Plan   string        `json:"plan"`
					Sample *usage.Sample `json:"sample"`
					Groups []usage.Group `json:"groups"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(out.String()), &envDoc); err != nil {
				t.Fatalf("decode: %v\n%s", err, out.String())
			}
			d := envDoc.Data
			if d.Plan != "Free" || d.Sample == nil || !d.Sample.Fallback || d.Sample.Source != "cloudcode.retrieveUserQuotaSummary" || d.Sample.SampledGroup != tc.wantGroup || !d.Sample.Complete() {
				t.Fatalf("unexpected sample: %+v", d.Sample)
			}
			if *d.Sample.FiveHour.RemainingPercent != tc.want5h || *d.Sample.Weekly.RemainingPercent != tc.wantWeek {
				t.Fatalf("sample windows = %d/%d, want %d/%d", *d.Sample.FiveHour.RemainingPercent, *d.Sample.Weekly.RemainingPercent, tc.want5h, tc.wantWeek)
			}
			if len(d.Groups) != 2 || d.Groups[0].ModelGroup != "gemini-4" || d.Groups[1].ModelGroup != "3p" {
				t.Fatalf("groups = %+v", d.Groups)
			}
			if d.Groups[0].Bucket("5h").RemainingPercent != 88 || d.Groups[0].Bucket("weekly").RemainingPercent != 36 {
				t.Fatalf("gemini group mismatch: %+v", d.Groups[0])
			}
			if d.Groups[1].Bucket("5h").RemainingPercent != 100 || d.Groups[1].Bucket("weekly").RemainingPercent != 100 || d.Groups[1].Bucket("weekly").ResetTime == "" {
				t.Fatalf("3p group mismatch: %+v", d.Groups[1])
			}
		})
	}

	// Verify dash text & JSON consistency and PrimaryHeadroom propagation.
	app, out := newApp()
	if code := app.Run([]string{"quota", "--json"}); code != 0 {
		t.Fatalf("dash --json exit=%d", code)
	}
	var dashDoc struct {
		Data dashReport `json:"data"`
	}
	if err := json.Unmarshal([]byte(out.String()), &dashDoc); err != nil {
		t.Fatalf("decode dash: %v\n%s", err, out.String())
	}
	if len(dashDoc.Data.Antigravity) != 1 || dashDoc.Data.Antigravity[0].Usage == nil {
		t.Fatalf("unexpected dash antigravity: %+v", dashDoc.Data.Antigravity)
	}
	row := dashDoc.Data.Antigravity[0]
	if pct, ok := agyRowHeadroomPct(row); !ok || pct != 36 {
		t.Fatalf("agyRowHeadroomPct = %d, %v; want 36, true", pct, ok)
	}
	if len(row.Usage.Groups) != 2 || row.Usage.Groups[0].ModelGroup != "gemini-4" || row.Usage.Groups[0].Weekly.RemainingPercent != 36 {
		t.Fatalf("dash groups = %+v", row.Usage.Groups)
	}

	textApp, textOut := newApp()
	if code := textApp.Run([]string{"quota"}); code != 0 {
		t.Fatalf("dash text exit=%d", code)
	}
	if !strings.Contains(textOut.String(), "Gemini Models (4)") || !strings.Contains(textOut.String(), "88%") || !strings.Contains(textOut.String(), "36%") {
		t.Fatalf("dash text missing Gemini Models (4) 88%%/36%%:\n%s", textOut.String())
	}
	if strings.Contains(textOut.String(), "Gemini Models (3)") {
		t.Fatalf("dash text leaked legacy Gemini Models (3):\n%s", textOut.String())
	}
}

type staticGroupsProvider struct {
	groups usage.Groups
	err    error
}

func (s staticGroupsProvider) FetchGroups(context.Context, *agy.TokenFile) (usage.Groups, error) {
	return s.groups, s.err
}

type staleFullProvider struct {
	full usage.Full
	err  error
}

func (s staleFullProvider) FetchFull(context.Context, string, *agy.TokenFile) (usage.Full, error) {
	return s.full, s.err
}

func TestUsageDashAndSelectionQuotaStatesBothFamilies(t *testing.T) {
	now := testNow
	reset5h := now.Add(3 * time.Hour).UTC()
	resetWeek := now.Add(4 * 24 * time.Hour).UTC()

	makeGroups := func(g5, gw, c5, cw *int, stale bool) usage.Groups {
		buckets := func(prefix string, five, week *int) []usage.GroupBucket {
			var out []usage.GroupBucket
			if five != nil {
				out = append(out, usage.GroupBucket{
					ID: prefix + "-5h", Window: "5h", RemainingFraction: float64(*five) / 100,
					RemainingPercent: *five, ResetTime: reset5h.Format(time.RFC3339),
				})
			}
			if week != nil {
				out = append(out, usage.GroupBucket{
					ID: prefix + "-weekly", Window: "weekly", RemainingFraction: float64(*week) / 100,
					RemainingPercent: *week, ResetTime: resetWeek.Format(time.RFC3339),
				})
			}
			return out
		}
		return usage.Groups{
			Plan:      "Ultra",
			UpdatedAt: now,
			Stale:     stale,
			Groups: []usage.Group{
				{Name: "Gemini Models", ModelGroup: "gemini-4", Buckets: buckets("gemini", g5, gw)},
				{Name: "Claude and GPT models", ModelGroup: "3p", Buckets: buckets("3p", c5, cw)},
			},
		}
	}
	intPtr := func(v int) *int { return &v }

	// 1. Selection across true full, partial, missing, and stale for BOTH families.
	for _, family := range []struct {
		name   string
		model  string
		bucket string
		build  func(five, week *int, stale bool) usage.Groups
	}{
		{
			name: "gemini-4", model: usage.DefaultModel, bucket: "gemini",
			build: func(five, week *int, stale bool) usage.Groups {
				return makeGroups(five, week, intPtr(100), intPtr(100), stale)
			},
		},
		{
			name: "3p", model: "claude-opus-5.5", bucket: "3p",
			build: func(five, week *int, stale bool) usage.Groups {
				return makeGroups(intPtr(100), intPtr(100), five, week, stale)
			},
		},
	} {
		t.Run("selection_"+family.name, func(t *testing.T) {
			makeRow := func(id string, g usage.Groups, usageErr string) accountRow {
				snap := g.Snapshot(usage.WithModel(context.Background(), family.model, "explicit"))
				g.Sample = snap.Sample
				return accountRow{ID: id, Plan: "Ultra", Usage: &snap, groups: &g, UsageError: usageErr}
			}

			// True full (100/100): eligible for session selection and rotation.
			fullRow := makeRow("full", family.build(intPtr(100), intPtr(100), false), "")
			if target, d := chooseSession([]accountRow{fullRow}, "full", family.bucket, now); target == nil || d.Decision != "primary" || *d.Five != 100 || *d.Weekly != 100 {
				t.Fatalf("true full chooseSession = %v, %+v", target, d)
			}
			if !quotaAvailable(&fullRow) || !quotaDataFresh(&fullRow) {
				t.Fatalf("true full should be fresh and available")
			}
			if family.name == "gemini-4" {
				if pct, ok := agyRowHeadroomPct(fullRow); !ok || pct != 100 {
					t.Fatalf("true full PrimaryHeadroom = %d, %v", pct, ok)
				}
			}

			// Partial (5h only and weekly only): rejected by chooseSession, quotaAvailable, PrimaryHeadroom.
			for _, part := range []struct {
				label      string
				five, week *int
			}{
				{"5h_only", intPtr(100), nil},
				{"weekly_only", nil, intPtr(100)},
			} {
				row := makeRow("part", family.build(part.five, part.week, false), "")
				if target, d := chooseSession([]accountRow{row}, "part", family.bucket, now); target != nil || d.Decision != "snapshot_unknown" {
					t.Fatalf("%s chooseSession = %v, %+v; want snapshot_unknown", part.label, target, d)
				}
				if quotaAvailable(&row) {
					t.Fatalf("%s must not be quotaAvailable", part.label)
				}
				if family.name == "gemini-4" {
					if _, ok := agyRowHeadroomPct(row); ok {
						t.Fatalf("%s must not report PrimaryHeadroom", part.label)
					}
				}
			}

			// Missing (both windows nil): rejected everywhere.
			missRow := makeRow("miss", family.build(nil, nil, false), "")
			if target, d := chooseSession([]accountRow{missRow}, "miss", family.bucket, now); target != nil || d.Decision != "snapshot_unknown" {
				t.Fatalf("missing chooseSession = %v, %+v; want snapshot_unknown", target, d)
			}
			if quotaAvailable(&missRow) {
				t.Fatalf("missing must not be quotaAvailable")
			}
			if family.name == "gemini-4" {
				if _, ok := agyRowHeadroomPct(missRow); ok {
					t.Fatalf("missing must not report PrimaryHeadroom")
				}
			}

			// Stale: rejected by chooseSession, quotaAvailable, quotaDataFresh, and agyRowHeadroomPct.
			staleRow := makeRow("stale", family.build(intPtr(100), intPtr(100), true), "network")
			if target, d := chooseSession([]accountRow{staleRow}, "stale", family.bucket, now); target != nil || d.Decision != "snapshot_unknown" {
				t.Fatalf("stale chooseSession = %v, %+v; want snapshot_unknown", target, d)
			}
			if quotaAvailable(&staleRow) || quotaDataFresh(&staleRow) {
				t.Fatalf("stale must not be available or fresh")
			}
			if _, ok := agyRowHeadroomPct(staleRow); ok {
				t.Fatalf("stale must not report PrimaryHeadroom")
			}
		})
	}

	// 2. enrichUsageFull preserves stale Snapshot/Groups alongside UsageError.
	t.Run("enrichUsageFull_preserves_stale_and_error", func(t *testing.T) {
		env := newTestEnv(t, true)
		app, _, _ := env.app("")
		g := makeGroups(intPtr(85), intPtr(40), intPtr(100), intPtr(100), true)
		snap := g.Snapshot(usage.WithModel(context.Background(), usage.DefaultModel, "explicit"))
		g.Sample = snap.Sample
		app.UsageFull = staleFullProvider{
			full: usage.Full{Snapshot: snap, Groups: g},
			err:  usage.ErrNetwork,
		}
		tok, err := agy.ParseTokenFile(env.raw)
		if err != nil {
			t.Fatal(err)
		}
		rows := []accountRow{{ID: "acct_1", Plan: "Ultra", token: tok}}
		failures := app.enrichUsageFull(rows, usage.DefaultModel)
		if failures["network"] != 1 || rows[0].UsageError != "network" {
			t.Fatalf("failures=%v row.UsageError=%q", failures, rows[0].UsageError)
		}
		if rows[0].Usage == nil || !rows[0].Usage.Stale || rows[0].groups == nil || !rows[0].groups.Stale {
			t.Fatalf("stale snapshot/groups dropped: usage=%+v groups=%+v", rows[0].Usage, rows[0].groups)
		}
		if _, ok := agyRowHeadroomPct(rows[0]); ok {
			t.Fatal("stale errored row must not provide headroom")
		}
	})

	// 3. usage command renders stale, partial, and true full distinctly in text and JSON.
	t.Run("usage_rendering_stale_and_partial", func(t *testing.T) {
		env := newTestEnv(t, true)
		setup, _, _ := env.app("")
		if code := setup.Run([]string{"account", "add", "--alias", "main"}); code != 0 {
			t.Fatalf("add failed")
		}

		// Stale true-full output must carry stale marker in both text and JSON.
		staleGroups := makeGroups(intPtr(100), intPtr(100), intPtr(100), intPtr(100), true)
		staleSnap := staleGroups.Snapshot(usage.WithModel(context.Background(), usage.DefaultModel, "explicit"))
		staleGroups.Sample = staleSnap.Sample

		app, out, _ := env.app("")
		app.UsageGroups = staticGroupsProvider{groups: staleGroups}
		if code := app.Run([]string{"account", "usage"}); code != 0 {
			t.Fatalf("usage stale exit=%d", code)
		}
		if !strings.Contains(out.String(), "stale ") || !strings.Contains(out.String(), "100%*") {
			t.Fatalf("expected stale prefix and 100%%*, got:\n%s", out.String())
		}

		appJSON, outJSON, _ := env.app("")
		appJSON.UsageGroups = staticGroupsProvider{groups: staleGroups}
		if code := appJSON.Run([]string{"account", "usage", "--json"}); code != 0 {
			t.Fatalf("usage --json stale exit=%d", code)
		}
		if !strings.Contains(outJSON.String(), `"stale": true`) {
			t.Fatalf("expected stale:true in JSON, got:\n%s", outJSON.String())
		}

		// Partial output (Gemini 4 weekly-only, 3p 5h-only) distinguishes missing from 100%.
		partialGroups := makeGroups(nil, intPtr(100), intPtr(100), nil, false)
		partialSnap := partialGroups.Snapshot(usage.WithModel(context.Background(), usage.DefaultModel, "explicit"))
		partialGroups.Sample = partialSnap.Sample
		appPart, outPart, _ := env.app("")
		appPart.UsageGroups = staticGroupsProvider{groups: partialGroups}
		if code := appPart.Run([]string{"account", "usage"}); code != 0 {
			t.Fatalf("usage partial exit=%d", code)
		}
		if !strings.Contains(outPart.String(), "5h missing · weekly 100%") {
			t.Fatalf("expected partial sample indicator, got:\n%s", outPart.String())
		}
	})
}
