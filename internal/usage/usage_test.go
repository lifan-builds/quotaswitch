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

	"github.com/lifan-builds/quotaswitch/internal/agy"
)

var usageTestNow = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

func usageTestToken(expiry time.Time) *agy.TokenFile {
	return &agy.TokenFile{
		Token: agy.Token{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			TokenType:    "Bearer",
			Expiry:       expiry.Format(time.RFC3339Nano),
		},
		AuthMethod: "consumer",
	}
}

func TestFetchPlanAndSummary(t *testing.T) {
	var requests []struct {
		method string
		auth   string
		ua     string
		body   map[string]any
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests = append(requests, struct {
			method string
			auth   string
			ua     string
			body   map[string]any
		}{request.URL.Path, request.Header.Get("Authorization"), request.Header.Get("User-Agent"), body})
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(request.URL.Path, ":loadCodeAssist"):
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"currentTier":             map[string]any{"id": "free-tier", "name": "Antigravity"},
				"paidTier":                map[string]any{"id": "g1-pro-tier", "name": "Google AI Pro"},
				"cloudaicompanionProject": "aicode-consumers",
			})
		case strings.HasSuffix(request.URL.Path, ":retrieveUserQuotaSummary"):
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"groups": []any{
					map[string]any{"buckets": []any{
						map[string]any{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 1, "resetTime": "2026-10-29T13:11:00Z"},
						map[string]any{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1, "resetTime": "2026-10-22T18:11:00Z"},
					}},
					map[string]any{"buckets": []any{
						map[string]any{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 0.5, "resetTime": "2026-10-29T14:11:00Z"},
						map[string]any{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.75, "resetTime": "2026-10-22T19:11:00Z"},
					}},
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
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	cache := NewCache(client)
	before := RefreshSnapshot()["agy_summary"]
	ctx := WithModel(t.Context(), "claude-opus", "explicit")
	token := usageTestToken(usageTestNow.Add(time.Hour))
	snapshot, err := cache.Fetch(ctx, "acct_1", token)
	if _, cacheErr := cache.Fetch(ctx, "acct_1", token); cacheErr != nil {
		t.Fatal(cacheErr)
	}
	if n := RefreshSnapshot()["agy_summary"].Attempts - before.Attempts; n != 1 {
		t.Fatalf("expected only one outbound summary, got %d", n)
	}
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Plan != "Pro" {
		t.Errorf("plan = %q", snapshot.Plan)
	}
	if snapshot.FiveHour == nil || snapshot.FiveHour.RemainingPercent != 75 {
		t.Errorf("five hour = %+v", snapshot.FiveHour)
	}
	if snapshot.Weekly == nil || snapshot.Weekly.RemainingPercent != 50 {
		t.Errorf("weekly = %+v", snapshot.Weekly)
	}
	if snapshot.FiveHour.ResetsAt == nil || snapshot.FiveHour.ResetsAt.Hour() != 19 {
		t.Errorf("five hour reset = %v", snapshot.FiveHour.ResetsAt)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %d", len(requests))
	}
	for _, request := range requests {
		if request.auth != "Bearer access-token" {
			t.Errorf("authorization = %q", request.auth)
		}
		if !strings.HasPrefix(request.ua, "antigravity/") {
			t.Errorf("user agent = %q", request.ua)
		}
		if got := request.body["cloudaicompanionProject"]; got != nil && got != "project-1" {
			t.Errorf("project = %v", got)
		}
		if got := request.body["project"]; got != nil && got != "project-1" {
			t.Errorf("summary project = %v", got)
		}
	}
}

func TestFetchRefreshesExpiredToken(t *testing.T) {
	refreshed := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "Bearer refreshed-token" {
			t.Errorf("authorization = %q", got)
		}
		writer.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"paidTier": map[string]any{"id": "g1-pro-tier"},
			})
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{})
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
		RefreshToken: func(ctx context.Context, refreshToken string) (string, time.Time, error) {
			refreshed = true
			if refreshToken != "refresh-token" {
				t.Errorf("refresh token = %q", refreshToken)
			}
			return "refreshed-token", usageTestNow.Add(time.Hour), nil
		},
	}
	if _, err := client.Fetch(context.Background(), "acct_1", usageTestToken(usageTestNow.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if !refreshed {
		t.Error("expired token was not refreshed")
	}
}

func TestFetchFull(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(request.URL.Path, ":loadCodeAssist"):
			_ = json.NewEncoder(writer).Encode(map[string]any{"paidTier": map[string]any{"id": "g1-pro-tier"}})
		case strings.HasSuffix(request.URL.Path, ":retrieveUserQuotaSummary"):
			_ = json.NewEncoder(writer).Encode(map[string]any{"groups": []any{
				map[string]any{"displayName": "Gemini Models", "description": "Gemini 4 Neon", "buckets": []any{
					map[string]any{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.6, "resetTime": "2026-10-29T13:11:00Z"},
					map[string]any{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.8, "resetTime": "2026-10-22T18:11:00Z"},
				}},
			}})
		case strings.HasSuffix(request.URL.Path, ":retrieveUserQuota"):
			_ = json.NewEncoder(writer).Encode(map[string]any{"buckets": []any{
				map[string]any{"modelId": "gemini-2.5-pro", "remainingFraction": 0.95, "resetTime": "2026-10-22T14:11:00Z"},
			}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	full, err := client.FetchFull(context.Background(), "acct_1", usageTestToken(usageTestNow.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if full.Err != nil {
		t.Errorf("partial error = %v", full.Err)
	}
	if full.Snapshot.Plan != "Pro" || full.Snapshot.FiveHour == nil || full.Snapshot.FiveHour.RemainingPercent != 80 {
		t.Errorf("snapshot = %+v", full.Snapshot)
	}
	if full.Detail.Lowest() == nil || full.Detail.Lowest().RemainingPercent != 95 {
		t.Errorf("detail = %+v", full.Detail)
	}
	if len(full.Groups.Groups) != 1 || full.Groups.Groups[0].Name != "Gemini Models" {
		t.Errorf("groups = %+v", full.Groups)
	}
	if len(full.Groups.Groups[0].Buckets) != 2 || full.Groups.Groups[0].Buckets[0].RemainingPercent != 60 {
		t.Errorf("group buckets = %+v", full.Groups.Groups[0].Buckets)
	}
}

func TestFetchFullKeepsDetailWhenSummaryFails(t *testing.T) {
	before := RefreshSnapshot()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(request.URL.Path, ":loadCodeAssist"):
			_ = json.NewEncoder(writer).Encode(map[string]any{"paidTier": map[string]any{"id": "g1-pro-tier"}})
		case strings.HasSuffix(request.URL.Path, ":retrieveUserQuotaSummary"):
			writer.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(writer).Encode(map[string]any{})
		case strings.HasSuffix(request.URL.Path, ":retrieveUserQuota"):
			_ = json.NewEncoder(writer).Encode(map[string]any{"buckets": []any{
				map[string]any{"modelId": "gemini-2.5-pro", "remainingFraction": 0.95},
			}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	full, err := client.FetchFull(context.Background(), "acct_1", usageTestToken(usageTestNow.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	after := RefreshSnapshot()
	if after["agy_summary"].Failed-before["agy_summary"].Failed != 1 || after["agy_detail"].Attempts-before["agy_detail"].Attempts != 1 {
		t.Fatalf("summary/detail counters %+v -> %+v", before, after)
	}
	if !errors.Is(full.Err, ErrForbidden) {
		t.Errorf("partial error = %v", full.Err)
	}
	if full.Detail.Lowest() == nil || full.Detail.Lowest().RemainingPercent != 95 {
		t.Errorf("detail = %+v", full.Detail)
	}
}

type fakeFullProvider struct {
	calls int
	full  Full
	err   error
}

func (f *fakeFullProvider) FetchFull(context.Context, string, *agy.TokenFile) (Full, error) {
	f.calls++
	return f.full, f.err
}

func TestFullCacheTTLAndStaleFallback(t *testing.T) {
	now := usageTestNow
	provider := &fakeFullProvider{full: Full{
		Snapshot: Snapshot{Plan: "Pro", FiveHour: &Window{RemainingPercent: 80}},
		Detail:   Detail{Buckets: []Model{{ModelID: "gemini-2.5-pro", RemainingPercent: 95}}},
		Groups:   Groups{Groups: []Group{{Name: "Gemini Models", Buckets: []GroupBucket{{Window: "5h", RemainingPercent: 80}}}}},
	}}
	cache := &FullCache{Provider: provider, TTL: time.Minute, Now: func() time.Time { return now }}
	token := usageTestToken(now.Add(time.Hour))

	first, err := cache.FetchFull(context.Background(), "acct_1", token)
	if err != nil || first.Detail.Lowest() == nil {
		t.Fatalf("first fetch = %+v, %v", first, err)
	}
	now = now.Add(30 * time.Second)
	second, err := cache.FetchFull(context.Background(), "acct_1", token)
	if err != nil || provider.calls != 1 || second.Snapshot.Stale {
		t.Fatalf("cached fetch calls=%d stale=%v err=%v", provider.calls, second.Snapshot.Stale, err)
	}

	now = now.Add(2 * time.Minute)
	provider.err = ErrTimeout
	stale, err := cache.FetchFull(context.Background(), "acct_1", token)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("stale error = %v", err)
	}
	if !stale.Snapshot.Stale || !stale.Detail.Stale || !stale.Groups.Stale || stale.Detail.Lowest() == nil {
		t.Fatalf("stale full = %+v", stale)
	}
}

func TestDetailLowestAndExhausted(t *testing.T) {
	detail := Detail{Buckets: []Model{
		{ModelID: "a", RemainingPercent: 100},
		{ModelID: "b", RemainingPercent: 20},
		{ModelID: "c", RemainingPercent: 20},
	}}
	if lowest := detail.Lowest(); lowest == nil || lowest.ModelID != "b" {
		t.Errorf("lowest = %+v", lowest)
	}
	if detail.Exhausted() {
		t.Error("detail should not be exhausted")
	}
	detail.Buckets[1].RemainingPercent = 0
	if !detail.Exhausted() {
		t.Error("detail should be exhausted")
	}
}

func TestFetchKeepsPlanOnForbiddenQuota(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"paidTier": map[string]any{"id": "g1-pro-tier"},
			})
			return
		}
		writer.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(writer).Encode(map[string]any{"error": map[string]any{"status": "PERMISSION_DENIED"}})
	}))
	defer server.Close()

	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return usageTestNow },
	}
	snapshot, err := client.Fetch(context.Background(), "acct_1", usageTestToken(usageTestNow.Add(time.Hour)))
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("error = %v", err)
	}
	if snapshot.Plan != "Pro" {
		t.Errorf("plan = %q", snapshot.Plan)
	}
	if ShortError(err) != "forbidden" {
		t.Errorf("short error = %q", ShortError(err))
	}
}

type fakeUsageProvider struct {
	calls    int
	snapshot Snapshot
	err      error
}

func (f *fakeUsageProvider) Fetch(context.Context, string, *agy.TokenFile) (Snapshot, error) {
	f.calls++
	return f.snapshot, f.err
}

func TestCacheTTLAndStaleFallback(t *testing.T) {
	now := usageTestNow
	provider := &fakeUsageProvider{snapshot: Snapshot{
		Plan:      "Pro",
		FiveHour:  &Window{RemainingPercent: 80},
		UpdatedAt: now,
	}}
	cache := &Cache{Provider: provider, TTL: time.Minute, Now: func() time.Time { return now }}
	token := usageTestToken(now.Add(time.Hour))

	first, err := cache.Fetch(context.Background(), "acct_1", token)
	if err != nil || first.FiveHour == nil {
		t.Fatalf("first fetch = %+v, %v", first, err)
	}
	now = now.Add(30 * time.Second)
	second, err := cache.Fetch(context.Background(), "acct_1", token)
	if err != nil || provider.calls != 1 || second.Stale {
		t.Fatalf("cached fetch calls=%d stale=%v err=%v", provider.calls, second.Stale, err)
	}

	now = now.Add(2 * time.Minute)
	provider.err = ErrTimeout
	stale, err := cache.Fetch(context.Background(), "acct_1", token)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("stale error = %v", err)
	}
	if !stale.Stale || stale.FiveHour == nil || stale.FiveHour.RemainingPercent != 80 {
		t.Fatalf("stale snapshot = %+v", stale)
	}
}

func TestCacheSetTTL(t *testing.T) {
	cache := &Cache{TTL: time.Minute}
	cache.SetTTL(5 * time.Second)
	if got := cache.ttl(); got != 5*time.Second {
		t.Errorf("ttl = %s", got)
	}
	cache.SetTTL(0)
	if got := cache.ttl(); got != DefaultTTL {
		t.Errorf("default ttl = %s", got)
	}
}

func TestSummaryChoosesMostConstrainedWindow(t *testing.T) {
	var summary quotaSummaryResponse
	if err := json.Unmarshal([]byte(`{
		"groups": [
			{"buckets": [
				{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.8, "resetTime": "2026-10-22T18:11:00Z"},
				{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 0.6, "resetTime": "2026-10-29T13:11:00Z"}
			]},
			{"buckets": [
				{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.2, "resetTime": "2026-10-22T19:11:00Z"},
				{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 0.4, "resetTime": "2026-10-29T14:11:00Z"}
			]}
		]
	}`), &summary); err != nil {
		t.Fatal(err)
	}
	snapshot := parseSummary(WithModel(t.Context(), "claude-opus", "explicit"), summary, "", usageTestNow, cloudCodeSource, "unknown").Snapshot
	if snapshot.FiveHour == nil || snapshot.FiveHour.RemainingPercent != 20 {
		t.Errorf("five hour = %+v", snapshot.FiveHour)
	}
	if snapshot.Weekly == nil || snapshot.Weekly.RemainingPercent != 40 {
		t.Errorf("weekly = %+v", snapshot.Weekly)
	}
}

func TestSnapshotLimitGroup(t *testing.T) {
	snapshot := Snapshot{
		FiveHour: &Window{RemainingPercent: 100, Group: "Claude and GPT models"},
		Weekly:   &Window{RemainingPercent: 58, Group: "Gemini Models"},
	}
	if got := snapshot.LimitGroup(); got != "Gemini Models" {
		t.Errorf("limit group = %q", got)
	}
	snapshot.Weekly.RemainingPercent = 100
	if got := snapshot.LimitGroup(); got != "Claude and GPT models" {
		t.Errorf("tie group = %q", got)
	}
}

func TestShortError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{ErrMissingAuth, "missing_auth"},
		{ErrAuth, "auth"},
		{ErrForbidden, "forbidden"},
		{ErrTimeout, "timeout"},
		{ErrNetwork, "network"},
		{ErrInvalidResponse, "invalid_response"},
		{ErrRefresh, "refresh_failed"},
		{&HTTPError{Status: 500}, "http_500"},
		{errors.New("other"), "unavailable"},
	}
	for _, test := range cases {
		if got := ShortError(test.err); got != test.want {
			t.Errorf("ShortError(%v) = %q, want %q", test.err, got, test.want)
		}
	}
}

func TestDefaultProjectAndUserAgent(t *testing.T) {
	t.Setenv("QUOTASWITCH_PROJECT_ID", "project-from-env")
	if got := DefaultProjectID(); got != "project-from-env" {
		t.Errorf("project = %q", got)
	}
	if got := DefaultUserAgent("1.2.3"); !strings.HasPrefix(got, "antigravity/cli/1.4.5") || !strings.Contains(got, "quotaswitch/1.2.3") {
		t.Errorf("user agent = %q", got)
	}
}

func TestAccessTokenRefreshCachedAcrossCalls(t *testing.T) {
	refreshCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "Bearer cached-refreshed-token" {
			t.Errorf("authorization = %q", got)
		}
		writer.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(request.URL.Path, ":loadCodeAssist") {
			_ = json.NewEncoder(writer).Encode(map[string]any{"paidTier": map[string]any{"id": "g1-pro-tier"}})
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{})
	}))
	defer server.Close()

	now := usageTestNow
	client := &Client{
		Endpoint:   server.URL + "/v1internal",
		ProjectID:  "project-1",
		UserAgent:  "antigravity/test",
		HTTPClient: server.Client(),
		Now:        func() time.Time { return now },
		RefreshToken: func(ctx context.Context, refreshToken string) (string, time.Time, error) {
			refreshCalls++
			return "cached-refreshed-token", now.Add(time.Hour), nil
		},
	}

	// Pass distinct TokenFile instances with expired on-disk timestamps (as read from registry on each poll).
	for i := 0; i < 3; i++ {
		if _, err := client.FetchFull(context.Background(), "acct_1", usageTestToken(usageTestNow.Add(-time.Hour))); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if refreshCalls != 1 {
		t.Fatalf("refreshCalls = %d, want 1", refreshCalls)
	}
}

func TestFullCacheCachesForbiddenWithinTTL(t *testing.T) {
	now := usageTestNow
	provider := &fakeFullProvider{err: ErrForbidden}
	cache := &FullCache{Provider: provider, TTL: time.Minute, Now: func() time.Time { return now }}
	token := usageTestToken(now.Add(time.Hour))

	for i := 0; i < 3; i++ {
		_, err := cache.FetchFull(context.Background(), "acct_unactivated", token)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("call %d err = %v, want ErrForbidden", i, err)
		}
		now = now.Add(10 * time.Second)
	}
	if provider.calls != 1 {
		t.Fatalf("provider.calls = %d, want 1 within TTL", provider.calls)
	}
}

func TestWallClockStripsMonotonic(t *testing.T) {
	client := &Client{
		Now: time.Now,
		RefreshToken: func(context.Context, string) (string, time.Time, error) {
			return "fresh-token", time.Now().Add(time.Hour), nil
		},
	}
	if got := client.now().String(); strings.Contains(got, " m=") {
		t.Fatalf("client.now() retained monotonic clock: %q", got)
	}
	if got := (&Client{}).now().String(); strings.Contains(got, " m=") {
		t.Fatalf("default client.now() retained monotonic clock: %q", got)
	}
	if got := (&Cache{Now: time.Now}).now().String(); strings.Contains(got, " m=") {
		t.Fatalf("cache.now() retained monotonic clock: %q", got)
	}
	if got := (&FullCache{Now: time.Now}).now().String(); strings.Contains(got, " m=") {
		t.Fatalf("fullCache.now() retained monotonic clock: %q", got)
	}

	tok, err := client.accessToken(context.Background(), usageTestToken(time.Now().Add(-time.Hour)))
	if err != nil {
		t.Fatalf("accessToken() error = %v", err)
	}
	if tok != "fresh-token" {
		t.Fatalf("accessToken() = %q, want fresh-token", tok)
	}
	cached, ok := client.tokenCache["refresh-token"]
	if !ok {
		t.Fatal("tokenCache missing refresh-token")
	}
	if got := cached.expiry.String(); strings.Contains(got, " m=") {
		t.Fatalf("tokenCache expiry retained monotonic clock: %q", got)
	}
}

func TestSnapshotPreservesPerGroupSummariesAndModelHeadroom(t *testing.T) {
	var ultraSummary quotaSummaryResponse
	_ = json.Unmarshal([]byte(`{
		"groups": [
			{
				"displayName": "Gemini Models",
				"buckets": [
					{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.99, "resetTime": "2026-12-15T04:30:00Z"},
					{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.91, "resetTime": "2026-12-20T04:30:00Z"}
				]
			},
			{
				"displayName": "Claude and GPT models",
				"buckets": [
					{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0, "resetTime": "2026-12-15T04:30:00Z"},
					{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 0.0, "resetTime": "2026-12-19T04:30:00Z"}
				]
			}
		]
	}`), &ultraSummary)
	ultraSnap := parseSummary(t.Context(), ultraSummary, "Ultra", usageTestNow, aiCodeSource, "gemini-4").Snapshot

	if len(ultraSnap.Groups) != 2 {
		t.Fatalf("groups = %d, want 2", len(ultraSnap.Groups))
	}
	if ultraSnap.Groups[0].Name != "Gemini Models" || ultraSnap.Groups[0].FiveHour.RemainingPercent != 99 || ultraSnap.Groups[0].Weekly.RemainingPercent != 91 {
		t.Fatalf("unexpected Gemini group summary: %+v", ultraSnap.Groups[0])
	}
	if ultraSnap.Groups[1].Name != "Claude and GPT models" || ultraSnap.Groups[1].FiveHour.RemainingPercent != 100 || ultraSnap.Groups[1].Weekly.RemainingPercent != 0 {
		t.Fatalf("unexpected Claude group summary: %+v", ultraSnap.Groups[1])
	}
	if pct, ok := ultraSnap.PrimaryHeadroom(); !ok || pct != 91 {
		t.Fatalf("Ultra Headroom() = %d, %v; want 91, true", pct, ok)
	}

	var freeSummary quotaSummaryResponse
	_ = json.Unmarshal([]byte(`{
		"groups": [
			{
				"displayName": "Gemini Models",
				"buckets": [
					{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.0},
					{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.89}
				]
			},
			{
				"displayName": "Claude and GPT models",
				"buckets": [
					{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0},
					{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 1.0}
				]
			}
		]
	}`), &freeSummary)
	freeSnap := parseSummary(t.Context(), freeSummary, "Free", usageTestNow, aiCodeSource, "gemini-4").Snapshot
	if pct, ok := freeSnap.PrimaryHeadroom(); !ok || pct != 0 {
		t.Fatalf("Free Headroom() = %d, %v; want 0, true (must ignore Free Claude 100%%)", pct, ok)
	}
}

func TestClientPrefersAICodeForUnifiedTokens(t *testing.T) {
	ccpa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Cloud Code request %s", r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, ":loadCodeAssist"):
			_, _ = w.Write([]byte(`{
				"paidTier": {"id":"free-tier"}
			}`))
		case strings.HasSuffix(r.URL.Path, ":retrieveUserQuotaSummary"):
			_, _ = w.Write([]byte(`{
				"groups": [{
					"displayName": "Gemini Models",
					"description": "Models within this group: Gemini Flash, Gemini Pro",
					"buckets": [{"bucketId": "gemini-weekly", "window":"weekly", "remainingFraction": 1}]
				}]
			}`))
		case strings.HasSuffix(r.URL.Path, ":retrieveUserQuota"):
			_, _ = w.Write([]byte(`{"buckets": []}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ccpa.Close()

	aicode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("AICode method = %s, want GET", r.Method)
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "antigravity/cli/") {
			t.Errorf("unexpected User-Agent: %q", r.Header.Get("User-Agent"))
		}
		switch {
		case strings.HasSuffix(r.URL.Path, ":fetchLicenses"):
			_, _ = w.Write([]byte(`{
				"licenses": [{"userTier": "g1-ultra-tier", "tierDisplayName": "Google AI Ultra"}]
			}`))
		case strings.HasSuffix(r.URL.Path, ":fetchQuotaStatus"):
			_, _ = w.Write([]byte(`{
				"buckets": [
					{"remainingFraction": 1, "model": {"modelId": "gemini-3.8-flash"}},
					{"remainingFraction": 0.8, "resetTime": "2026-12-15T04:49:09Z", "model": {"modelId": "gemini-4-neon-high"}}
				],
				"quotaSummary": {
					"description": "Within each group, models share a weekly limit and a 5-hour limit.",
					"groups": [
						{
							"displayName": "Gemini Models",
							"description": "Models within this group: Gemini 4 Neon, Gemini 4 Carbon, Gemini 4 Hydrogen",
							"buckets": [
								{"bucketId": "gemini-5h", "displayName": "Five Hour Limit Remaining", "refreshWindowLabel": "5h", "remainingFraction": 0.80, "resetTime": "2026-12-15T04:49:09Z"},
								{"bucketId": "gemini-weekly", "displayName": "Weekly Limit Remaining", "refreshWindowLabel": "weekly", "remainingFraction": 0.86, "resetTime": "2026-12-19T21:51:20Z"}
							]
						},
						{
							"displayName": "Claude and GPT models",
							"buckets": [
								{"bucketId": "3p-5h", "displayName": "Five Hour Limit Remaining", "refreshWindowLabel": "5h", "remainingFraction": 1.0, "disabled": true},
								{"bucketId": "3p-weekly", "displayName": "Weekly Limit Remaining", "refreshWindowLabel": "weekly", "resetTime": "2026-12-16T04:12:52Z"}
							]
						}
					]
				}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer aicode.Close()

	now := time.Date(2026, 12, 15, 1, 20, 0, 0, time.UTC)
	client := &Client{
		Endpoint:       ccpa.URL + "/v1internal",
		AICodeEndpoint: aicode.URL + "/v1alpha",
		UserAgent:      DefaultUserAgent("0.5.7"),
		HTTPClient:     ccpa.Client(),
		Now:            func() time.Time { return now },
	}
	tok := usageTestToken(now.Add(time.Hour))
	tok.Unified = true

	snap, err := client.Fetch(context.Background(), "acct_unified", tok)
	if err != nil {
		t.Fatalf("Fetch() error = %v", err)
	}
	if snap.Plan != "Ultra" {
		t.Fatalf("snap.Plan = %q, want Ultra", snap.Plan)
	}
	if len(snap.Groups) != 2 {
		t.Fatalf("len(snap.Groups) = %d, want 2", len(snap.Groups))
	}
	if snap.Groups[0].Name != "Gemini Models" || snap.Groups[0].FiveHour == nil || snap.Groups[0].FiveHour.RemainingPercent != 80 || snap.Groups[0].FiveHour.ResetsAt == nil || snap.Groups[0].Weekly == nil || snap.Groups[0].Weekly.RemainingPercent != 86 || snap.Groups[0].Weekly.ResetsAt == nil {
		t.Fatalf("unexpected Gemini group: %+v", snap.Groups[0])
	}
	if snap.Groups[1].Name != "Claude and GPT models" || snap.Groups[1].FiveHour == nil || snap.Groups[1].FiveHour.RemainingPercent != 100 || snap.Groups[1].FiveHour.ResetsAt != nil || snap.Groups[1].Weekly == nil || snap.Groups[1].Weekly.RemainingPercent != 0 || snap.Groups[1].Weekly.ResetsAt == nil {
		t.Fatalf("unexpected Claude/GPT group (must preserve proto3-omitted 0%% weekly + reset): %+v", snap.Groups[1])
	}

	groups, err := client.FetchGroups(context.Background(), tok)
	if err != nil {
		t.Fatalf("FetchGroups() error = %v", err)
	}
	if groups.Plan != "Ultra" || len(groups.Groups) != 2 || groups.Groups[1].Buckets[1].RemainingPercent != 0 || groups.Groups[1].Buckets[1].ResetTime == "" {
		t.Fatalf("unexpected FetchGroups() result: %+v", groups)
	}

	full, err := client.FetchFull(context.Background(), "acct_unified", tok)
	if err != nil {
		t.Fatalf("FetchFull() error = %v", err)
	}
	if full.Snapshot.Plan != "Ultra" || full.Detail.Plan != "Ultra" || len(full.Snapshot.Groups) != 2 || len(full.Groups.Groups) != 2 {
		t.Fatalf("unexpected FetchFull() result: snap=%+v groups=%+v detail=%+v", full.Snapshot, full.Groups, full.Detail)
	}
	if lowest := full.Detail.Lowest(); lowest == nil || lowest.ModelID != "gemini-4-neon-high" || lowest.RemainingPercent != 80 {
		t.Fatalf("unexpected detail: %+v", full.Detail)
	}
}

func TestAICodeQuotaKeepsFullGemini4WindowWhenLicenseFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1alpha:fetchLicenses":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/v1alpha:fetchQuotaStatus":
			_, _ = w.Write([]byte(`{
				"buckets":[{"model":{"modelId":"gemini-4-neon"},"remainingFraction":1}],
				"quotaSummary":{"groups":[{"displayName":"Gemini Models",
					"buckets":[
						{"bucketId":"gemini-5h","remainingFraction":1},
						{"bucketId":"gemini-weekly","remainingFraction":1}
					]}]}
			}`))
		case "/v1internal:loadCodeAssist":
			_, _ = w.Write([]byte(`{"paidTier":{"id":"g1-ultra-tier"}}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()
	c := &Client{Endpoint: server.URL + "/v1internal", AICodeEndpoint: server.URL + "/v1alpha", HTTPClient: server.Client()}
	snap, err := c.Fetch(context.Background(), "", usageTestToken(time.Now().Add(time.Hour)))
	if err != nil || snap.Plan != "Ultra" || snap.Weekly == nil || snap.Weekly.RemainingPercent != 100 {
		t.Fatalf("Fetch = %+v, %v", snap, err)
	}
}

func TestClientFallsBackToCloudCode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"error", http.StatusServiceUnavailable, ""},
		{"empty with license", http.StatusOK, `{"quotaSummary":{"groups":[]}}`},
		{"missing track response", http.StatusOK, `{"quotaSummary":{"groups":[{"displayName":"All Models","buckets":[{"bucketId":"gemini-4-neon-high","remainingFraction":1}]}]}}`},
		{"legacy IDs override label", http.StatusOK, `{"buckets":[{"model":{"modelId":"gemini-3.8-flash"}}],"quotaSummary":{"groups":[{"displayName":"Gemini 4","buckets":[{"bucketId":"gemini-weekly","remainingFraction":1}]}]}}`},
		{"legacy catalog", http.StatusOK, `{
			"buckets":[{"model":{"modelId":"gemini-3.8-flash"},"remainingFraction":1}],
			"quotaSummary":{"groups":[{"displayName":"Gemini Models",
				"description":"Models within this group: Gemini Flash, Gemini Pro",
				"buckets":[{"bucketId":"gemini-weekly","refreshWindowLabel":"weekly","remainingFraction":1}]}]}
		}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("X-Aicode-Account-Track"); got != "consumer" {
					t.Errorf("%s account track = %q", r.URL.Path, got)
				}
				switch r.URL.Path {
				case "/v1alpha:fetchLicenses":
					_, _ = w.Write([]byte(`{"licenses":[{"userTier":"free-tier"}]}`))
				case "/v1alpha:fetchQuotaStatus":
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				case "/v1internal:loadCodeAssist":
					_, _ = w.Write([]byte(`{}`))
				case "/v1internal:retrieveUserQuotaSummary":
					_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini Models",
						"description":"Models within this group: Gemini 4 Neon, Gemini 4 Carbon, Gemini 4 Hydrogen",
						"buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.115255944,"resetTime":"2026-12-19T22:13:16Z"}]}]}`))
				case "/v1internal:retrieveUserQuota":
					_, _ = w.Write([]byte(`{"buckets":[{"modelId":"gemini-4-neon-high","remainingFraction":0.115255944}]}`))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			c := &Client{Endpoint: server.URL + "/v1internal", AICodeEndpoint: server.URL + "/v1alpha", HTTPClient: server.Client(), Now: func() time.Time { return usageTestNow }}
			tok := usageTestToken(usageTestNow.Add(time.Hour))
			tok.Unified = true
			ctx := context.Background()
			snap, err := c.Fetch(ctx, "", tok)
			if err != nil || snap.Plan != "Free" || snap.Weekly == nil || snap.Weekly.RemainingPercent != 12 {
				t.Fatalf("Fetch = %+v, %v", snap, err)
			}
			groups, err := c.FetchGroups(ctx, tok)
			if err != nil || groups.Plan != "Free" || len(groups.Groups) != 1 || len(groups.Groups[0].Buckets) != 1 {
				t.Fatalf("FetchGroups = %+v, %v", groups, err)
			}
			if got := groups.Groups[0].Buckets[0]; got.RemainingFraction != 0.115255944 || got.ResetTime != "2026-12-19T22:13:16Z" {
				t.Fatalf("unexpected Cloud Code bucket: %+v", got)
			}
			full, err := c.FetchFull(ctx, "", tok)
			if err != nil || full.Err != nil || full.Snapshot.Weekly == nil || full.Snapshot.Weekly.RemainingPercent != 12 || full.Detail.Plan != "Free" || len(full.Detail.Buckets) != 1 || full.Detail.Buckets[0].RemainingPercent != 12 {
				t.Fatalf("FetchFull = %+v, %v", full, err)
			}
		})
	}
}
