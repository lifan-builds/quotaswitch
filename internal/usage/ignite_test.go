// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGroupNeedsIgnite(t *testing.T) {
	now := time.Date(2026, 11, 24, 2, 50, 0, 0, time.UTC)

	tests := []struct {
		name     string
		group    Group
		wantNeed bool
		wantWin  string
	}{
		{
			name: "untouched 5h and weekly",
			group: Group{
				Name: "Gemini Models",
				Buckets: []GroupBucket{
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(7 * 24 * time.Hour).Format(time.RFC3339)},
				},
			},
			wantNeed: true,
			wantWin:  "5h+weekly",
		},
		{
			name: "ticking fraction under 1.0 even when percent rounds to 100",
			group: Group{
				Name: "Gemini Models",
				Buckets: []GroupBucket{
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 0.99978, RemainingPercent: 100, ResetTime: now.Add(5*time.Hour - 30*time.Second).Format(time.RFC3339)},
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.99994, RemainingPercent: 100, ResetTime: now.Add(7*24*time.Hour - 30*time.Second).Format(time.RFC3339)},
				},
			},
			wantNeed: false,
		},
		{
			name: "fraction 1.0 but reset already ticked past slack",
			group: Group{
				Name: "Claude and GPT models",
				Buckets: []GroupBucket{
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(4*time.Hour + 50*time.Minute).Format(time.RFC3339)},
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(7*24*time.Hour - 10*time.Minute).Format(time.RFC3339)},
				},
			},
			wantNeed: false,
		},
		{
			name: "5h untouched while weekly already ticking",
			group: Group{
				Name: "Claude and GPT models",
				Buckets: []GroupBucket{
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 0.97, RemainingPercent: 97, ResetTime: now.Add(4 * 24 * time.Hour).Format(time.RFC3339)},
				},
			},
			wantNeed: true,
			wantWin:  "5h",
		},
		{
			name: "weekly exhausted vetoes untouched 5h",
			group: Group{
				Name: "Claude and GPT models",
				Buckets: []GroupBucket{
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 0, RemainingPercent: 0, ResetTime: now.Add(2 * 24 * time.Hour).Format(time.RFC3339)},
				},
			},
			wantNeed: false,
		},
		{
			name: "scheduled 5h reset on gemini-4 while weekly is 88 percent ticking",
			group: Group{
				ModelGroup: "gemini-4",
				Name:       "Gemini Models",
				Buckets: []GroupBucket{
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.88, RemainingPercent: 88, ResetTime: now.Add(3 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
				},
			},
			wantNeed: true,
			wantWin:  "5h",
		},
		{
			name: "sudden early 5h reset with empty reset_time while weekly ticking",
			group: Group{
				ModelGroup: "gemini-4",
				Name:       "Gemini Models",
				Buckets: []GroupBucket{
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.72, RemainingPercent: 72, ResetTime: now.Add(4 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: ""},
				},
			},
			wantNeed: true,
			wantWin:  "5h",
		},
		{
			name: "sudden early full reset with expired past reset_time",
			group: Group{
				ModelGroup: "gemini-4",
				Name:       "Gemini Models",
				Buckets: []GroupBucket{
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(-15 * time.Second).Format(time.RFC3339)},
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(-15 * time.Second).Format(time.RFC3339)},
				},
			},
			wantNeed: true,
			wantWin:  "5h+weekly",
		},
		{
			name: "sudden early full reset with minute-quantized reset_time",
			group: Group{
				ModelGroup: "3p",
				Name:       "Claude and GPT models",
				Buckets: []GroupBucket{
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(4*time.Hour + 59*time.Minute).Format(time.RFC3339)},
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(7*24*time.Hour - time.Minute).Format(time.RFC3339)},
				},
			},
			wantNeed: true,
			wantWin:  "5h+weekly",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotNeed, gotWin := GroupNeedsIgnite(tc.group, now)
			if gotNeed != tc.wantNeed || gotWin != tc.wantWin {
				t.Fatalf("GroupNeedsIgnite() = (%v, %q), want (%v, %q)", gotNeed, gotWin, tc.wantNeed, tc.wantWin)
			}
		})
	}
}

func TestIgniteGroupFallbackAndPayload(t *testing.T) {
	var seenModels []string
	var seenTrackHeaders []string
	var seenProject string
	var lastMaxOut float64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cloudaicompanionProject": "aicode-consumers",
			})
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			seenTrackHeaders = append(seenTrackHeaders, r.Header.Get("X-Aicode-Account-Track"))
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			seenProject, _ = body["project"].(string)
			model, _ := body["model"].(string)
			seenModels = append(seenModels, model)
			if reqObj, ok := body["request"].(map[string]any); ok {
				if genCfg, ok := reqObj["generationConfig"].(map[string]any); ok {
					lastMaxOut, _ = genCfg["maxOutputTokens"].(float64)
				}
			}
			if r.Header.Get("X-Aicode-Account-Track") != "consumer" {
				http.Error(w, `{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED"}}`, http.StatusForbidden)
				return
			}
			if model == "claude-sonnet-5-5-low" {
				http.Error(w, "model not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  FallbackProjectID,
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	tok := usageTestToken(usageTestNow.Add(time.Hour))
	model, err := client.IgniteGroup(context.Background(), tok, Group{ModelGroup: "3p", Name: "Claude and GPT models"})
	if err != nil {
		t.Fatalf("IgniteGroup error: %v", err)
	}
	if model != "claude-opus-5-5-low" {
		t.Fatalf("model = %q, want claude-opus-5-5-low", model)
	}
	if len(seenModels) != 2 || seenModels[0] != "claude-sonnet-5-5-low" || seenModels[1] != "claude-opus-5-5-low" {
		t.Fatalf("seenModels = %v", seenModels)
	}
	if seenProject != "aicode-consumers" {
		t.Fatalf("project = %q, want aicode-consumers", seenProject)
	}
	for i, hdr := range seenTrackHeaders {
		if hdr != "consumer" {
			t.Fatalf("request %d X-Aicode-Account-Track = %q, want consumer", i, hdr)
		}
	}
	if lastMaxOut != 1 {
		t.Fatalf("maxOutputTokens = %v, want 1", lastMaxOut)
	}
}

func TestIgniteModelsForGroupConsumerOrder(t *testing.T) {
	g4 := IgniteModelsForGroup(Group{ModelGroup: "gemini-4", Name: "Gemini Models"})
	if len(g4) == 0 || g4[0] != "gemini-4-carbon-low" {
		t.Fatalf("gemini-4 models = %v, want gemini-4-carbon-low first", g4)
	}
	thirdParty := IgniteModelsForGroup(Group{ModelGroup: "3p", Name: "Claude and GPT models"})
	if len(thirdParty) == 0 || thirdParty[0] != "claude-sonnet-5-5-low" {
		t.Fatalf("3p models = %v, want claude-sonnet-5-5-low first", thirdParty)
	}
}

func TestIgniteGroupPreservesForbiddenDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"cloudaicompanionProject": "aicode-consumers"})
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			if r.Header.Get("X-Aicode-Account-Track") != "consumer" {
				t.Errorf("missing X-Aicode-Account-Track: consumer header")
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"The caller does not have permission","status":"PERMISSION_DENIED"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  FallbackProjectID,
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	_, err := client.IgniteGroup(context.Background(), usageTestToken(usageTestNow.Add(time.Hour)), Group{ModelGroup: "3p", Name: "Claude and GPT models"})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v, want ErrForbidden", err)
	}
	if !strings.Contains(err.Error(), "PERMISSION_DENIED") {
		t.Fatalf("err = %q, want upstream detail preserved", err.Error())
	}
}

func TestIgniteGroupStopsOnRateLimit(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"cloudaicompanionProject": "proj-test"})
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			calls++
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "proj-test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	_, err := client.IgniteGroup(context.Background(), usageTestToken(usageTestNow.Add(time.Hour)), Group{Name: "Gemini Models"})
	if !errors.Is(err, ErrHTTP) {
		t.Fatalf("err = %v, want ErrHTTP", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (should not fall back on 429)", calls)
	}
}

func TestIgniteGroupFallsBackOnServiceUnavailable(t *testing.T) {
	var seenModels []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"cloudaicompanionProject": "proj-test"})
		case strings.HasSuffix(r.URL.Path, ":streamGenerateContent"):
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			model, _ := body["model"].(string)
			seenModels = append(seenModels, model)
			if model == "gemini-3.8-flash-low" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"No capacity available for model gemini-3.8-flash-low on the server","status":"UNAVAILABLE"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "proj-test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	model, err := client.IgniteGroup(context.Background(), usageTestToken(usageTestNow.Add(time.Hour)), Group{Name: "Gemini Models"})
	if err != nil {
		t.Fatalf("IgniteGroup error: %v", err)
	}
	if model != "gemini-4-argon-low" {
		t.Fatalf("model = %q, want gemini-4-argon-low", model)
	}
	if len(seenModels) != 2 || seenModels[0] != "gemini-3.8-flash-low" || seenModels[1] != "gemini-4-argon-low" {
		t.Fatalf("seenModels = %v, want [gemini-3.8-flash-low gemini-4-argon-low]", seenModels)
	}
}
