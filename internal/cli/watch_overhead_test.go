// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/gateway"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

func TestWatchOverheadZeroDetailAndSharedIgniteCache(t *testing.T) {
	var summaryCalls, detailCalls, statusCalls, igniteCalls atomic.Int64
	untouched := atomic.Bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "retrieveUserQuotaSummary"):
			summaryCalls.Add(1)
			reset := testNow.Add(3 * time.Hour).Format(time.RFC3339)
			weeklyReset := testNow.Add(5 * 24 * time.Hour).Format(time.RFC3339)
			rem := 0.85
			if untouched.Load() {
				rem = 1.0
				reset = ""
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"description": "Within each group, models share a weekly limit and a 5-hour limit.",
				"groups": []map[string]any{
					{
						"displayName": "Gemini Models",
						"description": "Models within this group: Gemini Flash, Gemini Pro",
						"buckets": []map[string]any{
							{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": rem, "resetTime": reset},
							{"bucketId": "gemini-weekly", "window": "weekly", "remainingFraction": 0.90, "resetTime": weeklyReset},
						},
					},
					{
						"displayName": "Claude and GPT models",
						"description": "Models within this group: Claude Opus, Claude Sonnet",
						"buckets": []map[string]any{
							{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.80, "resetTime": testNow.Add(3 * time.Hour).Format(time.RFC3339)},
							{"bucketId": "3p-weekly", "window": "weekly", "remainingFraction": 0.90, "resetTime": weeklyReset},
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "retrieveUserQuota"):
			detailCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"buckets": []any{}})
		case strings.Contains(r.URL.Path, "loadCodeAssist"):
			statusCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"currentTier":             map[string]any{"id": "g1-ultra-tier", "name": "Ultra"},
				"cloudaicompanionProject": "proj-test",
			})
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			igniteCalls.Add(1)
			untouched.Store(false)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"response\":{\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]}}]}}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env := newTestEnv(t, true)
	app, _, errOut := env.app("")
	if code := app.Run([]string{"account", "add", "--alias", "acct1"}); code != 0 {
		t.Fatalf("add acct1 failed: %s", errOut)
	}
	addSecondAccount(t, env, "second@example.com", "sub-2", "ref-2", "acct2")
	addSecondAccount(t, env, "third@example.com", "sub-3", "ref-3", "acct3")

	now := testNow
	client := usage.NewClient("proj-test")
	client.HTTPClient = srv.Client()
	client.Endpoint = srv.URL + "/v1internal"
	client.Now = func() time.Time { return now }

	fullCache := usage.NewFullCache(client.SummaryProvider())
	fullCache.Now = func() time.Time { return now }
	fullCache.SetTTL(20 * time.Second)

	watchApp, _, _ := env.app("")
	watchApp.Now = func() time.Time { return now }
	watchApp.UsageFull = fullCache
	watchApp.UsageGroups = client
	watchApp.UsageIgniter = client

	// Simulate 10 watch cycles at 30s intervals (5 minutes total).
	// On cycle 0 and cycle 10 (5m ignite cadence), runWatchIgnite runs right after rotateOnce.
	if defaultIgniteInterval != 5*time.Minute {
		t.Fatalf("defaultIgniteInterval = %s, want 5m", defaultIgniteInterval)
	}
	lastIgnite := time.Time{}
	for cycle := 0; cycle < 10; cycle++ {
		if code := watchApp.rotateOnceWithGroupAndRecovery("cli", "any", false, true, false, false, true, false); code != 0 {
			t.Fatalf("cycle %d rotateOnce exit=%d", cycle, code)
		}
		if lastIgnite.IsZero() || now.Sub(lastIgnite) >= defaultIgniteInterval {
			watchApp.runWatchIgnite("agy")
			lastIgnite = now
		}
		now = now.Add(30 * time.Second)
	}

	// Zero retrieveUserQuota (agy_detail) calls across all 10 cycles!
	if got := detailCalls.Load(); got != 0 {
		t.Fatalf("agy_detail (retrieveUserQuota) calls = %d, want 0", got)
	}
	// Across 10 cycles with 3 accounts (1 active + 2 standby):
	// - rotateOnce fetches ONLY the active account on healthy cycles (10 summary calls).
	// - runWatchIgnite runs once (at cycle 0), reuses active account from FullCache (0 extra calls for acct1),
	//   and fetches only the 2 standby accounts (2 summary calls) -> 12 total summary calls!
	if got := summaryCalls.Load(); got != 12 {
		t.Fatalf("agy_summary calls across 10 cycles (3 accounts) = %d, want 12 (10 active rotate + 2 standby ignite, 0 duplicate active ignite)", got)
	}

	// Verify ignition still triggers promptly when an untouched 100% bucket appears.
	now = now.Add(5 * time.Minute)
	untouched.Store(true)
	if code := watchApp.rotateOnceWithGroupAndRecovery("cli", "any", false, true, false, false, true, false); code != 0 {
		t.Fatalf("untouched rotateOnce exit=%d", code)
	}
	watchApp.runWatchIgnite("agy")
	if got := igniteCalls.Load(); got == 0 {
		t.Fatal("expected runWatchIgnite to ignite untouched 100% window via cached FullCache groups")
	}
	if got := detailCalls.Load(); got != 0 {
		t.Fatalf("agy_detail calls after ignite = %d, want 0", got)
	}
}

func TestQuotaWatchIntervalValidationAndStatusMetadata(t *testing.T) {
	env := newTestEnv(t, true)
	for _, bad := range []string{"4s", "2h", "notaduration"} {
		app, out, _ := env.app("")
		if code := app.Run([]string{"quota", "--watch", "--interval", bad, "--json"}); code != 2 {
			t.Fatalf("quota --interval %s exit=%d, want 2", bad, code)
		}
		doc := decodeTestEnvelope(t, out)
		if doc.Error == nil || doc.Error.Code != "usage" {
			t.Fatalf("quota --interval %s error=%+v, want usage", bad, doc.Error)
		}
	}

	// account status --json exposes encryption_key (replacing retired account path).
	stApp, stOut, stErr := env.app("")
	if code := stApp.Run([]string{"account", "status", "--json"}); code != 0 {
		t.Fatalf("account status exit=%d stderr=%s", code, stErr)
	}
	var stPayload struct {
		AccountsDir   string `json:"accounts_dir"`
		EncryptionKey string `json:"encryption_key"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, stOut).Data, &stPayload); err != nil {
		t.Fatal(err)
	}
	if stPayload.AccountsDir == "" || stPayload.EncryptionKey == "" {
		t.Fatalf("missing paths in account status --json: %+v", stPayload)
	}

	// gateway status includes weekly savings when telemetry exists (replacing retired ops savings).
	weekStart := testNow.UTC()
	offset := (int(weekStart.Weekday()) + 6) % 7
	weekKey := time.Date(weekStart.Year(), weekStart.Month(), weekStart.Day()-offset, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	metricsJSON := `{"Routes":{"responses":{"Total":12,"RateLimit":1}},"Savings":{"week_start":"` + weekKey + `","avoided_429":3,"input_tokens":1000,"cached_tokens":600,"subscription_usd":1.50,"cache_discount_usd":0.25}}`
	if err := os.MkdirAll(env.storeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.storeDir, "gateway_metrics.json"), []byte(metricsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	settingsPath := filepath.Join(env.dir, "settings.json")
	gwApp, gwOut, gwErr := env.app("")
	gwApp.GatewayListenAddr = closedGatewayAddr(t)
	if code := gwApp.Run([]string{"gateway", "status", "--listen", gwApp.GatewayListenAddr, "--settings", settingsPath, "--json"}); code != 0 {
		t.Fatalf("gateway status --json exit=%d stderr=%s", code, gwErr)
	}
	var gwPayload struct {
		Savings *gateway.SavingsReport `json:"savings"`
	}
	if err := json.Unmarshal(decodeTestEnvelope(t, gwOut).Data, &gwPayload); err != nil {
		t.Fatal(err)
	}
	if gwPayload.Savings == nil || gwPayload.Savings.Requests != 12 || gwPayload.Savings.Avoided != 3 {
		t.Fatalf("unexpected gateway status savings: %+v", gwPayload.Savings)
	}

	txtApp, txtOut, txtErr := env.app("")
	txtApp.GatewayListenAddr = closedGatewayAddr(t)
	if code := txtApp.Run([]string{"gateway", "status", "--listen", txtApp.GatewayListenAddr, "--settings", settingsPath}); code != 0 {
		t.Fatalf("gateway status text exit=%d stderr=%s", code, txtErr)
	}
	if !strings.Contains(txtOut.String(), "this week: 3 429s avoided · 60.0% cache hit · ~$1.75 saved · 12 reqs") {
		t.Fatalf("gateway status text missing weekly savings summary:\n%s", txtOut.String())
	}
}
