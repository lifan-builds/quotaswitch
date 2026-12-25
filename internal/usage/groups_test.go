// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFetchGroups(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(request.URL.Path, ":loadCodeAssist"):
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"cloudaicompanionProject": "project-1",
				"paidTier":                map[string]any{"id": "g1-pro-tier"},
			})
		case strings.HasSuffix(request.URL.Path, ":retrieveUserQuotaSummary"):
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"description": "Within each group, models share a weekly limit and a 5-hour limit.",
				"groups": []any{
					map[string]any{
						"displayName": "Gemini Models",
						"description": "Models within this group: Gemini Flash, Gemini Pro",
						"buckets": []any{
							map[string]any{"bucketId": "gemini-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 0.58, "resetTime": "2026-10-24T02:39:46Z"},
							map[string]any{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 1, "resetTime": "2026-10-22T22:32:29Z"},
						},
					},
					map[string]any{
						"displayName": "Claude and GPT models",
						"description": "Models within this group: Claude Opus, Claude Sonnet, GPT-OSS",
						"buckets": []any{
							map[string]any{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "window": "weekly", "remainingFraction": 1, "resetTime": "2026-10-29T17:32:29Z"},
							map[string]any{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "window": "5h", "remainingFraction": 1, "resetTime": "2026-10-22T22:32:29Z"},
						},
					},
				},
			})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  DefaultUserAgent("0.1.0"),
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	groups, err := client.FetchGroups(context.Background(), usageTestToken(usageTestNow.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups.Groups) != 2 {
		t.Fatalf("groups = %+v", groups.Groups)
	}
	if groups.Groups[0].Name != "Gemini Models" || len(groups.Groups[0].Buckets) != 2 {
		t.Errorf("gemini group = %+v", groups.Groups[0])
	}
	if groups.Groups[0].Buckets[0].RemainingPercent != 58 {
		t.Errorf("weekly percent = %d", groups.Groups[0].Buckets[0].RemainingPercent)
	}
	if groups.Groups[1].Name != "Claude and GPT models" || groups.Groups[1].Buckets[1].RemainingPercent != 100 {
		t.Errorf("claude group = %+v", groups.Groups[1])
	}
	if groups.UpdatedAt.IsZero() || groups.Description == "" {
		t.Errorf("groups metadata = %+v", groups)
	}
}

func TestFetchGroupsRequestUsesCLIUserAgent(t *testing.T) {
	var userAgent string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		userAgent = request.Header.Get("User-Agent")
		writer.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			_ = json.NewEncoder(writer).Encode(map[string]any{"cloudaicompanionProject": "project-1"})
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"groups": []any{}})
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  DefaultUserAgent("0.1.0"),
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	if _, err := client.FetchGroups(context.Background(), usageTestToken(usageTestNow.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(userAgent, "antigravity/cli/1.4.5") || !strings.Contains(userAgent, "quotaswitch/0.1.0") {
		t.Errorf("user agent = %q", userAgent)
	}
}

func TestFetchGroupsRetriesOnAuthError(t *testing.T) {
	cases := []struct {
		name               string
		failLoadCodeAssist bool
	}{
		{name: "loadCodeAssist_401", failLoadCodeAssist: true},
		{name: "retrieveUserQuotaSummary_401", failLoadCodeAssist: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refreshCalls := 0
			var summaryAuths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
					if tc.failLoadCodeAssist && auth == "Bearer stale-cached" {
						w.WriteHeader(http.StatusUnauthorized)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"cloudaicompanionProject": "project-1"})
				case strings.HasSuffix(r.URL.Path, ":retrieveUserQuotaSummary"):
					summaryAuths = append(summaryAuths, auth)
					if !tc.failLoadCodeAssist && auth == "Bearer stale-cached" {
						w.WriteHeader(http.StatusUnauthorized)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"groups": []any{
							map[string]any{
								"displayName": "Gemini Models",
								"buckets": []any{
									map[string]any{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 1, "resetTime": "2026-10-22T22:32:29Z"},
								},
							},
						},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client := &Client{
				Endpoint:   server.URL + "/v1internal",
				ProjectID:  FallbackProjectID,
				UserAgent:  DefaultUserAgent("0.1.0"),
				HTTPClient: server.Client(),
				Now:        func() time.Time { return usageTestNow },
				RefreshToken: func(ctx context.Context, refreshToken string) (string, time.Time, error) {
					refreshCalls++
					return "fresh-token", usageTestNow.Add(time.Hour), nil
				},
				tokenCache: map[string]cachedAccessToken{
					"refresh-token": {
						accessToken: "stale-cached",
						expiry:      usageTestNow.Add(time.Hour),
					},
				},
			}

			groups, err := client.FetchGroups(context.Background(), usageTestToken(usageTestNow.Add(-time.Hour)))
			if err != nil {
				t.Fatalf("FetchGroups() error = %v", err)
			}
			if refreshCalls != 1 {
				t.Fatalf("refreshCalls = %d, want 1", refreshCalls)
			}
			if len(groups.Groups) != 1 || groups.Groups[0].Name != "Gemini Models" {
				t.Fatalf("groups = %+v", groups)
			}
			if got := client.tokenCache["refresh-token"].accessToken; got != "fresh-token" {
				t.Fatalf("tokenCache accessToken = %q, want fresh-token", got)
			}
			if tc.failLoadCodeAssist {
				if len(summaryAuths) != 1 || summaryAuths[0] != "Bearer fresh-token" {
					t.Fatalf("summaryAuths = %v, want [Bearer fresh-token]", summaryAuths)
				}
			} else {
				if len(summaryAuths) != 2 || summaryAuths[0] != "Bearer stale-cached" || summaryAuths[1] != "Bearer fresh-token" {
					t.Fatalf("summaryAuths = %v, want [Bearer stale-cached Bearer fresh-token]", summaryAuths)
				}
			}
		})
	}
}

func TestModelWindowProvenance(t *testing.T) {
	const other = `{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","remainingFraction":1},{"bucketId":"3p-weekly","remainingFraction":1}]}`
	const gemini = `{"displayName":"Gemini Models","description":"Gemini 4 Neon, Gemini 4 Carbon","buckets":[{"bucketId":"gemini-5h","remainingFraction":0.86},{"bucketId":"gemini-weekly","remainingFraction":0.05}]}`
	const argon = `{"displayName":"Gemini 4 Argon","buckets":[{"bucketId":"gemini-4-argon-5h","remainingFraction":0.7},{"bucketId":"gemini-4-argon-weekly","remainingFraction":0.6}]}`
	for _, tc := range []struct {
		name, model, groups, sampled string
		five, weekly                 int
		warnings                     []string
	}{
		{"low vs full", DefaultModel, other + "," + gemini, "gemini-4", 86, 5, []string{LowWeekly}},
		{"unversioned neon", "gemini-4-neon-high", other + "," + strings.Replace(gemini, "Gemini 4 Neon, Gemini 4 Carbon", "Models within this group: Gemini Neon, Gemini Carbon, Gemini Helium, Gemini Hydrogen", 1), "gemini-4", 86, 5, []string{LowWeekly}},
		{"matching healthy", "claude-opus", gemini + "," + other, "3p", 100, 100, nil},
		{"low boundary", DefaultModel, strings.Replace(gemini, "0.05", "0.09", 1), "gemini-4", 86, 9, []string{LowWeekly}},
		{"healthy boundary", DefaultModel, strings.Replace(gemini, "0.05", "0.10", 1), "gemini-4", 86, 10, nil},
		{"full matching", "gemini-4-carbon", strings.Replace(gemini, "0.05", "1", 1), "gemini-4", 86, 100, nil},
		{"missing weekly", DefaultModel, strings.Replace(gemini, "0.05", "null", 1) + "," + other, "gemini-4", 86, -1, nil},
		{"missing five", DefaultModel, strings.Replace(gemini, "0.86", "null", 1) + "," + other, "gemini-4", -1, 5, []string{LowWeekly}},
		{"mismatch", DefaultModel, other, "3p", -1, -1, []string{GroupMismatch}},
		{"unified neon", DefaultModel, strings.Replace(gemini, "Gemini 4 Carbon", "Gemini 4 Argon, Gemini 3.8 Flash", 1), "gemini-4", 86, 5, []string{LowWeekly}},
		{"unified argon", "gemini-4-argon", strings.Replace(gemini, "Gemini 4 Carbon", "Gemini 4 Argon, Gemini 3.8 Flash", 1), "gemini-4", 86, 5, []string{LowWeekly}},
		{"argon unnamed in shared group", "gemini-4-argon", gemini, "gemini-4", 86, 5, []string{LowWeekly}},
		{"argon display name", "Gemini 4 Argon", other + "," + strings.Replace(gemini, "Gemini 4 Neon, Gemini 4 Carbon", "Models within this group: Gemini Neon, Gemini Carbon, Gemini Helium, Gemini Hydrogen", 1), "gemini-4", 86, 5, []string{LowWeekly}},
		{"argon standalone pool", "Gemini 4 Argon", gemini + "," + argon, "gemini-4-argon", 70, 60, nil},
		{"argon vs 3p only", "Gemini 4 Argon", other, "3p", -1, -1, []string{GroupMismatch}},
		{"claude vs gemini only", "claude-opus", gemini, "gemini-4", -1, -1, []string{GroupMismatch}},
		{"flash unnamed stays distinct", "gemini-3.8-flash", gemini, "gemini-4", -1, -1, []string{GroupMismatch}},
		{"legacy only", DefaultModel, strings.Replace(gemini, "Gemini 4 Neon, Gemini 4 Carbon", "Gemini Flash, Gemini Pro", 1), "gemini-3", -1, -1, []string{GroupMismatch}},
		{"unknown group", DefaultModel, strings.Replace(gemini, "Gemini 4 Neon, Gemini 4 Carbon", "", 1), "unknown", -1, -1, nil},
		{"unknown model", "other", gemini, "gemini-4", -1, -1, nil},
		{"missing groups", DefaultModel, "", "unknown", -1, -1, nil},
		{"unwindowed", DefaultModel, `{"displayName":"All Models","buckets":[{"bucketId":"gemini-4-neon-high","remainingFraction":1}]}`, "gemini-4", -1, -1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var summary quotaSummaryResponse
			if err := json.Unmarshal([]byte(`{"groups":[`+tc.groups+`]}`), &summary); err != nil {
				t.Fatal(err)
			}
			full := parseSummary(WithModel(t.Context(), tc.model, "active"), summary, "Ultra", usageTestNow, cloudCodeSource, "unknown")
			s := full.Snapshot.Sample
			if s != full.Groups.Sample || s.Model != tc.model || s.ModelSource != "active" || s.SampledGroup != tc.sampled || !s.Fallback || s.Source != cloudCodeSource || s.SampledAt != usageTestNow || s.Warnings == nil || !slices.Equal(s.Warnings, tc.warnings) {
				t.Fatalf("sample = %+v", s)
			}
			check := func(w SampleWindow, raw *Window, want int) {
				t.Helper()
				if want < 0 {
					if raw != nil || w.Status != "missing" || w.RemainingPercent != nil {
						t.Fatalf("missing window = %+v, raw = %+v", w, raw)
					}
				} else if raw == nil || raw.RemainingPercent != want || w.Status != "ok" || w.RemainingPercent == nil || *w.RemainingPercent != want || w.BucketID == "" {
					t.Fatalf("window = %+v, raw = %+v, want %d", w, raw, want)
				}
			}
			check(s.FiveHour, full.Snapshot.FiveHour, tc.five)
			check(s.Weekly, full.Snapshot.Weekly, tc.weekly)
		})
	}
}

func TestAICodeArgonUnnamedStaysSeparate(t *testing.T) {
	var summary quotaSummaryResponse
	raw := `{"groups":[{"displayName":"Gemini Models","description":"Gemini 4 Neon, Gemini 4 Carbon","buckets":[{"bucketId":"gemini-5h","remainingFraction":0.86},{"bucketId":"gemini-weekly","remainingFraction":0.5}]}]}`
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		t.Fatal(err)
	}
	s := parseSummary(WithModel(t.Context(), "Gemini 4 Argon", "active"), summary, "Ultra", usageTestNow, aiCodeSource, "gemini-4").Snapshot.Sample
	if s.ExpectedGroup != "gemini-4-argon" || s.SampledGroup != "gemini-4" || !slices.Equal(s.Warnings, []string{GroupMismatch}) || s.Complete() {
		t.Fatalf("sample = %+v", s)
	}
}

func TestConsumerTrackFallbackAndModelCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Aicode-Account-Track") != "consumer" || !strings.HasPrefix(r.UserAgent(), "antigravity/cli/") {
			t.Errorf("missing consumer header or CLI user agent on %s", r.URL.Path)
			fmt.Fprint(w, `{"groups":[{"displayName":"All Models","buckets":[{"remainingFraction":1}]}]}`)
			return
		}
		switch r.URL.Path {
		case "/ai:fetchLicenses":
			fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
		case "/ai:fetchQuotaStatus":
			fmt.Fprint(w, `{"buckets":[{"model":{"modelId":"gemini-3.8-flash"}}],"quotaSummary":{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","remainingFraction":1},{"bucketId":"gemini-5h","remainingFraction":1}]}]}}`)
		case "/cc:loadCodeAssist":
			fmt.Fprint(w, `{}`)
		case "/cc:retrieveUserQuotaSummary":
			fmt.Fprint(w, `{"groups":[{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[{"bucketId":"gemini-weekly","remainingFraction":0.05},{"bucketId":"gemini-5h","remainingFraction":0.86}]}]}`)
		case "/cc:retrieveUserQuota":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := &Client{Endpoint: server.URL + "/cc", AICodeEndpoint: server.URL + "/ai", HTTPClient: server.Client(), UserAgent: DefaultUserAgent("test"), Now: func() time.Time { return usageTestNow }}
	tok := usageTestToken(usageTestNow.Add(time.Hour))
	cache, full := NewCache(c), NewFullCache(c)
	for _, model := range []string{"gemini-3.8-flash", DefaultModel, "gemini-3.8-flash"} {
		ctx := WithModel(t.Context(), model, "explicit")
		snap, err := cache.Fetch(ctx, "same", tok)
		if err != nil {
			t.Fatal(err)
		}
		all, err := full.FetchFull(ctx, "same", tok)
		if err != nil || all.Err != nil {
			t.Fatalf("full: %v, %v", err, all.Err)
		}
		groups, err := c.FetchGroups(ctx, tok)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []*Sample{snap.Sample, all.Snapshot.Sample, all.Groups.Sample, groups.Sample} {
			if s.Model != model || s.SampledGroup != modelGroup(model) || s.SampledAt != usageTestNow {
				t.Fatalf("cache crossed models: %+v", s)
			}
			if model == DefaultModel {
				if !s.Fallback || s.Source != cloudCodeSource || *s.Weekly.RemainingPercent != 5 || !slices.Equal(s.Warnings, []string{LowWeekly}) {
					t.Fatalf("fallback: %+v", s)
				}
			} else if s.Fallback || s.Source != aiCodeSource || *s.Weekly.RemainingPercent != 100 || len(s.Warnings) != 0 {
				t.Fatalf("legacy sample: %+v", s)
			}
		}
	}
}

func TestLegacyAICodeFallbackAcrossBothFamilies(t *testing.T) {
	const legacyAICode = `{
		"buckets": [
			{"remainingFraction": 1, "resetTime": "2026-12-30T01:55:19Z", "model": {"modelId": "gemini-3.8-flash"}},
			{"remainingFraction": 1, "resetTime": "2026-12-30T01:55:19Z", "model": {"modelId": "gemini-nano-banana-3"}}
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

	failCloudCode := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ai:fetchLicenses":
			fmt.Fprint(w, `{"licenses":[{"userTier":"free-tier"}]}`)
		case "/ai:fetchQuotaStatus":
			fmt.Fprint(w, legacyAICode)
		case "/cc:loadCodeAssist":
			fmt.Fprint(w, `{"cloudaicompanionProject":"aicode-consumers","paidTier":{"id":"free-tier"}}`)
		case "/cc:retrieveUserQuotaSummary":
			if failCloudCode {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, cloudCodeSummary)
		case "/cc:retrieveUserQuota":
			fmt.Fprint(w, `{"buckets":[{"modelId":"gemini-4-neon-high","remainingFraction":0.8818},{"modelId":"claude-opus-5-5-high","remainingFraction":1}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := &Client{Endpoint: server.URL + "/cc", AICodeEndpoint: server.URL + "/ai", HTTPClient: server.Client(), UserAgent: DefaultUserAgent("test"), Now: func() time.Time { return usageTestNow }}
	tok := usageTestToken(usageTestNow.Add(time.Hour))
	tok.Unified = true
	cache, fullCache := NewCache(c), NewFullCache(c)

	for _, tc := range []struct {
		name      string
		ctx       context.Context
		wantGroup string
		want5h    int
		wantWeek  int
	}{
		{"active claude", WithModel(t.Context(), "Claude Opus 5.5", "active"), "3p", 100, 100},
		{"explicit claude", WithModel(t.Context(), "claude-opus-5.5", "explicit"), "3p", 100, 100},
		{"explicit neon", WithModel(t.Context(), DefaultModel, "explicit"), "gemini-4", 88, 36},
		{"default neon", t.Context(), "gemini-4", 88, 36},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := cache.Fetch(tc.ctx, "acct_free", tok)
			if err != nil {
				t.Fatalf("Cache.Fetch() error = %v", err)
			}
			full, err := fullCache.FetchFull(tc.ctx, "acct_free", tok)
			if err != nil || full.Err != nil {
				t.Fatalf("FullCache.FetchFull() = %v, %v", err, full.Err)
			}
			groups, err := c.FetchGroups(tc.ctx, tok)
			if err != nil {
				t.Fatalf("FetchGroups() error = %v", err)
			}

			for label, s := range map[string]*Sample{"snap": snap.Sample, "full": full.Snapshot.Sample, "groups": groups.Sample} {
				if s == nil || !s.Fallback || s.Source != cloudCodeSource || s.SampledGroup != tc.wantGroup || !s.Complete() {
					t.Fatalf("%s sample = %+v", label, s)
				}
				if *s.FiveHour.RemainingPercent != tc.want5h || *s.Weekly.RemainingPercent != tc.wantWeek {
					t.Fatalf("%s windows = %d/%d, want %d/%d", label, *s.FiveHour.RemainingPercent, *s.Weekly.RemainingPercent, tc.want5h, tc.wantWeek)
				}
				if s.FiveHour.ResetsAt == nil || s.Weekly.ResetsAt == nil {
					t.Fatalf("%s missing reset timestamps: %+v", label, s)
				}
			}
			if pct, ok := snap.PrimaryHeadroom(); !ok || pct != 36 {
				t.Fatalf("PrimaryHeadroom() = %d, %v; want 36, true", pct, ok)
			}
			if len(groups.Groups) != 2 || groups.Groups[0].ModelGroup != "gemini-4" || groups.Groups[1].ModelGroup != "3p" {
				t.Fatalf("groups = %+v", groups.Groups)
			}
		})
	}

	// Legacy-only AI Code must never be silently returned when Cloud Code fails.
	failCloudCode = true
	for _, ctx := range []context.Context{
		WithModel(t.Context(), "Claude Opus 5.5", "active"),
		WithModel(t.Context(), DefaultModel, "explicit"),
	} {
		if _, err := c.Fetch(ctx, "acct_free", tok); err == nil {
			t.Fatalf("expected Cloud Code error instead of legacy AI Code fallback for %+v", modelTarget(ctx))
		}
	}
}

func TestAICodeCatalogPartialUnverifiedAndStaleStates(t *testing.T) {
	t.Run("mixed gemini-3 and gemini-4 buckets identify gemini-4 without description", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ai:fetchLicenses":
				fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			case "/ai:fetchQuotaStatus":
				fmt.Fprint(w, `{
					"buckets":[
						{"model":{"modelId":"gemini-3.8-flash"},"remainingFraction":1},
						{"model":{"modelId":"gemini-4-neon-high"},"remainingFraction":1}
					],
					"quotaSummary":{"groups":[
						{"displayName":"Gemini Models","buckets":[
							{"bucketId":"gemini-5h","remainingFraction":1,"resetTime":"2026-12-23T06:00:00Z"},
							{"bucketId":"gemini-weekly","remainingFraction":1,"resetTime":"2026-12-30T01:00:00Z"}
						]}
					]}
				}`)
			default:
				t.Errorf("unexpected request %s", r.URL.Path)
			}
		}))
		defer server.Close()
		c := &Client{Endpoint: server.URL + "/cc", AICodeEndpoint: server.URL + "/ai", HTTPClient: server.Client(), Now: func() time.Time { return usageTestNow }}
		snap, err := c.Fetch(t.Context(), "u", usageTestToken(usageTestNow.Add(time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		if snap.Sample == nil || snap.Sample.Source != aiCodeSource || snap.Sample.Fallback || !snap.Sample.Complete() {
			t.Fatalf("sample = %+v", snap.Sample)
		}
		if pct, ok := snap.PrimaryHeadroom(); !ok || pct != 100 {
			t.Fatalf("PrimaryHeadroom = %d, %v; want 100, true", pct, ok)
		}
	})

	t.Run("partial aicode upgrades to complete cloudcode and falls back to partial when cloudcode fails", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			model     string
			aiBody    string
			ccBody    string
			want5h    int
			wantWeek  int
			wantPart5 bool
			wantPartW bool
		}{
			{
				name:  "gemini-4 weekly-only upgrades to complete cloudcode",
				model: DefaultModel,
				aiBody: `{
					"buckets":[{"model":{"modelId":"gemini-4-neon-high"},"remainingFraction":1}],
					"quotaSummary":{"groups":[{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
						{"bucketId":"gemini-weekly","refreshWindowLabel":"weekly","remainingFraction":1}
					]}]}
				}`,
				ccBody: `{"groups":[{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
					{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.75,"resetTime":"2026-12-23T06:00:00Z"},
					{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.40,"resetTime":"2026-12-26T22:00:00Z"}
				]}]}`,
				want5h: 75, wantWeek: 40, wantPart5: false, wantPartW: true,
			},
			{
				name:  "3p five-hour-only upgrades to complete cloudcode",
				model: "claude-opus-5.5",
				aiBody: `{
					"buckets":[
						{"model":{"modelId":"gemini-4-neon-high"},"remainingFraction":0.9},
						{"model":{"modelId":"claude-opus-5-5-high"},"remainingFraction":0.9}
					],
					"quotaSummary":{"groups":[
						{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
							{"bucketId":"gemini-5h","refreshWindowLabel":"5h","remainingFraction":0.9},
							{"bucketId":"gemini-weekly","refreshWindowLabel":"weekly","remainingFraction":0.8}
						]},
						{"displayName":"Claude and GPT models","buckets":[
							{"bucketId":"3p-5h","refreshWindowLabel":"5h","remainingFraction":0.9}
						]}
					]}
				}`,
				ccBody: `{"groups":[
					{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
						{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.9},
						{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.8}
					]},
					{"displayName":"Claude and GPT models","buckets":[
						{"bucketId":"3p-5h","window":"5h","remainingFraction":0.9,"resetTime":"2026-12-23T06:00:00Z"},
						{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.22,"resetTime":"2026-12-29T01:00:00Z"}
					]}
				]}`,
				want5h: 90, wantWeek: 22, wantPart5: true, wantPartW: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ccFail := false
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/ai:fetchLicenses":
						fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
					case "/ai:fetchQuotaStatus":
						fmt.Fprint(w, tc.aiBody)
					case "/cc:loadCodeAssist":
						fmt.Fprint(w, `{"paidTier":{"id":"g1-pro-tier"}}`)
					case "/cc:retrieveUserQuotaSummary":
						if ccFail {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						fmt.Fprint(w, tc.ccBody)
					default:
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				c := &Client{Endpoint: server.URL + "/cc", AICodeEndpoint: server.URL + "/ai", HTTPClient: server.Client(), Now: func() time.Time { return usageTestNow }}
				ctx := WithModel(t.Context(), tc.model, "explicit")
				tok := usageTestToken(usageTestNow.Add(time.Hour))

				complete, err := c.Fetch(ctx, "acct", tok)
				if err != nil {
					t.Fatalf("Fetch complete error = %v", err)
				}
				if complete.Sample == nil || !complete.Sample.Complete() || complete.Sample.Source != cloudCodeSource {
					t.Fatalf("expected complete cloudcode upgrade, got %+v", complete.Sample)
				}
				if *complete.Sample.FiveHour.RemainingPercent != tc.want5h || *complete.Sample.Weekly.RemainingPercent != tc.wantWeek {
					t.Fatalf("got %d/%d, want %d/%d", *complete.Sample.FiveHour.RemainingPercent, *complete.Sample.Weekly.RemainingPercent, tc.want5h, tc.wantWeek)
				}

				ccFail = true
				partial, err := c.Fetch(ctx, "acct", tok)
				if err != nil {
					t.Fatalf("expected partial aicode preserved on cloudcode failure, got err=%v", err)
				}
				if partial.Sample == nil || partial.Sample.Complete() || partial.Sample.Source != aiCodeSource {
					t.Fatalf("expected partial aicode sample, got %+v", partial.Sample)
				}
				if (partial.FiveHour != nil) != tc.wantPart5 || (partial.Weekly != nil) != tc.wantPartW {
					t.Fatalf("partial windows = 5h:%v weekly:%v", partial.FiveHour, partial.Weekly)
				}
			})
		}
	})

	t.Run("unverified reset-less 3p 100/100 on modern aicode verifies via cloudcode", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ai:fetchLicenses":
				fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			case "/ai:fetchQuotaStatus":
				fmt.Fprint(w, `{
					"buckets":[{"model":{"modelId":"gemini-4-neon-high"},"remainingFraction":0.8}],
					"quotaSummary":{"groups":[
						{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
							{"bucketId":"gemini-5h","refreshWindowLabel":"5h","remainingFraction":0.8,"resetTime":"2026-12-23T06:00:00Z"},
							{"bucketId":"gemini-weekly","refreshWindowLabel":"weekly","remainingFraction":0.7,"resetTime":"2026-12-28T01:00:00Z"}
						]},
						{"displayName":"Claude and GPT models","buckets":[
							{"bucketId":"3p-5h","refreshWindowLabel":"5h","remainingFraction":1},
							{"bucketId":"3p-weekly","refreshWindowLabel":"weekly","remainingFraction":1}
						]}
					]}
				}`)
			case "/cc:loadCodeAssist":
				fmt.Fprint(w, `{"paidTier":{"id":"g1-ultra-tier"}}`)
			case "/cc:retrieveUserQuotaSummary":
				fmt.Fprint(w, `{"groups":[
					{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
						{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.8,"resetTime":"2026-12-23T06:00:00Z"},
						{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.7,"resetTime":"2026-12-28T01:00:00Z"}
					]},
					{"displayName":"Claude and GPT models","buckets":[
						{"bucketId":"3p-5h","window":"5h","remainingFraction":0.6,"resetTime":"2026-12-23T06:00:00Z"},
						{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.15,"resetTime":"2026-12-28T01:00:00Z"}
					]}
				]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		c := &Client{Endpoint: server.URL + "/cc", AICodeEndpoint: server.URL + "/ai", HTTPClient: server.Client(), Now: func() time.Time { return usageTestNow }}
		snap, err := c.Fetch(WithModel(t.Context(), "claude-opus-5.5", "explicit"), "acct", usageTestToken(usageTestNow.Add(time.Hour)))
		if err != nil {
			t.Fatal(err)
		}
		if snap.Sample == nil || snap.Sample.Source != cloudCodeSource || *snap.Sample.FiveHour.RemainingPercent != 60 || *snap.Sample.Weekly.RemainingPercent != 15 {
			t.Fatalf("expected verified cloudcode 3p 60/15, got %+v", snap.Sample)
		}
		// FetchGroups (used by ignite) must also verify unverified reset-less 3p via CloudCode under default ctx.
		groups, err := c.FetchGroups(t.Context(), usageTestToken(usageTestNow.Add(time.Hour)))
		if err != nil {
			t.Fatalf("FetchGroups error = %v", err)
		}
		if groups.Sample == nil || groups.Sample.Source != cloudCodeSource || len(groups.Groups) != 2 {
			t.Fatalf("expected FetchGroups to verify 3p via cloudcode, got %+v", groups)
		}
		if need, _ := GroupNeedsIgnite(groups.Groups[1], usageTestNow); need {
			t.Fatalf("verified ticking 3p group (60/15) must not report GroupNeedsIgnite=true: %+v", groups.Groups[1])
		}
	})

	t.Run("stale cache rejects PrimaryHeadroom for both families", func(t *testing.T) {
		now := usageTestNow
		fail := false
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fail {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			switch r.URL.Path {
			case "/cc:loadCodeAssist":
				fmt.Fprint(w, `{"paidTier":{"id":"g1-ultra-tier"}}`)
			case "/cc:retrieveUserQuotaSummary":
				fmt.Fprint(w, `{"groups":[
					{"displayName":"Gemini Models","description":"Gemini 4 Neon","buckets":[
						{"bucketId":"gemini-5h","window":"5h","remainingFraction":1,"resetTime":"2026-12-23T06:00:00Z"},
						{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":1,"resetTime":"2026-12-30T01:00:00Z"}
					]},
					{"displayName":"Claude and GPT models","buckets":[
						{"bucketId":"3p-5h","window":"5h","remainingFraction":1,"resetTime":"2026-12-23T06:00:00Z"},
						{"bucketId":"3p-weekly","window":"weekly","remainingFraction":1,"resetTime":"2026-12-30T01:00:00Z"}
					]}
				]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()
		c := &Client{Endpoint: server.URL + "/cc", HTTPClient: server.Client(), Now: func() time.Time { return now }}
		cache := NewCache(c)
		cache.Now = func() time.Time { return now }
		tok := usageTestToken(now.Add(time.Hour))

		for _, model := range []string{DefaultModel, "claude-opus-5.5"} {
			ctx := WithModel(t.Context(), model, "explicit")
			fresh, err := cache.Fetch(ctx, "acct", tok)
			if err != nil || fresh.Stale {
				t.Fatalf("fresh %s = %+v, %v", model, fresh, err)
			}
			if pct, ok := fresh.PrimaryHeadroom(); !ok || pct != 100 {
				t.Fatalf("fresh %s PrimaryHeadroom = %d, %v; want 100, true", model, pct, ok)
			}
		}
		now = now.Add(2 * time.Minute)
		fail = true
		for _, model := range []string{DefaultModel, "claude-opus-5.5"} {
			ctx := WithModel(t.Context(), model, "explicit")
			stale, err := cache.Fetch(ctx, "acct", tok)
			if err == nil || !stale.Stale {
				t.Fatalf("stale %s = %+v, %v; want stale + err", model, stale, err)
			}
			if _, ok := stale.PrimaryHeadroom(); ok {
				t.Fatalf("stale %s PrimaryHeadroom must be rejected", model)
			}
		}
	})
}
