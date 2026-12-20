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
		{"argon separate", "gemini-4-argon", gemini, "gemini-4", -1, -1, []string{GroupMismatch}},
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
