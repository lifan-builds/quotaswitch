// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/registry"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

type fakeIgniteUsage struct {
	mu      sync.Mutex
	groups  map[string]usage.Groups
	errors  map[string]error
	ignited []string
}

func (f *fakeIgniteUsage) FetchGroups(_ context.Context, token *agy.TokenFile) (usage.Groups, error) {
	email := token.Email()
	if err := f.errors[email]; err != nil {
		return usage.Groups{}, err
	}
	return f.groups[email], nil
}

func (f *fakeIgniteUsage) IgniteGroup(_ context.Context, token *agy.TokenFile, group usage.Group) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ignited = append(f.ignited, token.Email()+":"+group.Name)
	if err := f.errors[token.Email()+":"+group.Name]; err != nil {
		return "", err
	}
	models := usage.IgniteModelsForGroup(group)
	if len(models) > 0 {
		return models[0], nil
	}
	return "mock-model", nil
}

func TestCmdIgniteAcrossAgyAndCodexPools(t *testing.T) {
	now := time.Date(2026, 11, 24, 2, 50, 0, 0, time.UTC)
	env := newTestEnv(t, false)
	agyStore := registry.NewStore(env.storeDir)
	for _, seed := range []struct {
		email  string
		sub    string
		alias  string
		active bool
	}{
		{"ultra@gmail.com", "sub-ultra", "ultra", true},
		{"free@gmail.com", "sub-free", "free", false},
		{"unactivated@gmail.com", "sub-unact", "unact", false},
	} {
		if _, err := agyStore.Upsert(makeCLIToken(t, seed.email, seed.sub, "ref-"+seed.alias), seed.alias, seed.active); err != nil {
			t.Fatal(err)
		}
	}

	fakeAgy := &fakeIgniteUsage{
		groups: map[string]usage.Groups{
			"ultra@gmail.com": {
				UpdatedAt: now,
				Groups: []usage.Group{
					{
						Name: "Gemini Models",
						Buckets: []usage.GroupBucket{
							{ID: "gemini-5h", Window: "5h", RemainingFraction: 0.999, RemainingPercent: 100, ResetTime: now.Add(4 * time.Hour).Format(time.RFC3339)},
						},
					},
					{
						Name: "Claude and GPT models",
						Buckets: []usage.GroupBucket{
							{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
							{ID: "3p-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(7 * 24 * time.Hour).Format(time.RFC3339)},
						},
					},
				},
			},
			"free@gmail.com": {
				UpdatedAt: now,
				Groups: []usage.Group{
					{
						Name: "Gemini Models",
						Buckets: []usage.GroupBucket{
							{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
						},
					},
				},
			},
		},
		errors: map[string]error{
			"unactivated@gmail.com": usage.ErrForbidden,
		},
	}

	var codexWarmups []string
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acctID := r.Header.Get("chatgpt-account-id")
		switch r.URL.Path {
		case "/usage":
			w.Header().Set("Content-Type", "application/json")
			if acctID == "ws-idle" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"plan_type": "team",
					"rate_limit": map[string]any{
						"primary_window":   map[string]any{"used_percent": 0, "limit_window_seconds": 18000, "reset_at": now.Add(5 * time.Hour).Unix()},
						"secondary_window": map[string]any{"used_percent": 30, "limit_window_seconds": 604800, "reset_at": now.Add(3 * 24 * time.Hour).Unix()},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": 5, "limit_window_seconds": 18000, "reset_at": now.Add(3 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 20, "limit_window_seconds": 604800, "reset_at": now.Add(4 * 24 * time.Hour).Unix()},
				},
			})
		case "/warmup":
			codexWarmups = append(codexWarmups, acctID)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\"}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer codexSrv.Close()

	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-store"), filepath.Join(env.dir, "codex-home"))
	wsIdle := "ws-idle"
	wsBusy := "ws-busy"
	apiKey := "sk-test-grant"
	idleEmail := "idle@codex.test"
	busyEmail := "busy@codex.test"
	apiEmail := "api@codex.test"
	if err := codexStore.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "c-idle", Name: "idle-ws", Email: &idleEmail, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-idle", AccountID: &wsIdle}},
			{ID: "c-busy", Name: "busy-ws", Email: &busyEmail, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok-busy", AccountID: &wsBusy}},
			{ID: "c-api", Name: "api-grant", Email: &apiEmail, AuthMode: codex.AuthModeAPIKey, AuthData: codex.AuthData{Key: &apiKey}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	makeApp := func(at time.Time) (*App, *bytes.Buffer, *bytes.Buffer) {
		app, out, errOut := env.app("")
		app.Now = func() time.Time { return at }
		app.UsageGroups = fakeAgy
		app.UsageIgniter = fakeAgy
		app.CodexStore = codexStore
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.CodexUsage = &codex.UsageClient{
			UsageURL:   codexSrv.URL + "/usage",
			WarmupURL:  codexSrv.URL + "/warmup",
			HTTPClient: codexSrv.Client(),
			Now:        func() time.Time { return at },
		}
		return app, out, errOut
	}

	// Dry run must not invoke upstream igniters.
	app, out, errOut := makeApp(now)
	if code := app.Run([]string{"ops", "ignite", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("dry-run exit=%d err=%s", code, errOut)
	}
	if len(fakeAgy.ignited) != 0 || len(codexWarmups) != 0 {
		t.Fatalf("dry-run invoked igniters: agy=%v codex=%v", fakeAgy.ignited, codexWarmups)
	}
	env1 := decodeTestEnvelope(t, out)
	var rep1 igniteReport
	if err := json.Unmarshal(env1.Data, &rep1); err != nil {
		t.Fatal(err)
	}
	if len(rep1.Ignited) != 3 {
		t.Fatalf("dry-run ignited count = %d, want 3: %+v", len(rep1.Ignited), rep1.Ignited)
	}

	// Live run ignites untouched pools and skips already-ticking, forbidden, and api_key.
	app, out, errOut = makeApp(now)
	if code := app.Run([]string{"ops", "ignite", "--json"}); code != 0 {
		t.Fatalf("ignite exit=%d err=%s", code, errOut)
	}
	if len(fakeAgy.ignited) != 2 {
		t.Fatalf("agy ignited = %v, want 2", fakeAgy.ignited)
	}
	if len(codexWarmups) != 1 || codexWarmups[0] != "ws-idle" {
		t.Fatalf("codex warmups = %v, want [ws-idle]", codexWarmups)
	}

	// Immediate re-run (within cooldown) must not re-ignite.
	app, out, errOut = makeApp(now.Add(1 * time.Minute))
	if code := app.Run([]string{"ops", "ignite", "--json"}); code != 0 {
		t.Fatalf("second ignite exit=%d err=%s", code, errOut)
	}
	if len(fakeAgy.ignited) != 2 || len(codexWarmups) != 1 {
		t.Fatalf("cooldown failed: agy=%v codex=%v", fakeAgy.ignited, codexWarmups)
	}

	// --force bypasses cooldown and already-ticking state.
	app, out, errOut = makeApp(now.Add(1 * time.Minute))
	if code := app.Run([]string{"ops", "ignite", "--provider=codex", "--force", "idle-ws", "--json"}); code != 0 {
		t.Fatalf("force ignite exit=%d err=%s", code, errOut)
	}
	if len(codexWarmups) != 2 {
		t.Fatalf("force ignite did not warm up codex: %v", codexWarmups)
	}
}

func TestAppNowStripsMonotonic(t *testing.T) {
	if got := (&App{}).now().String(); strings.Contains(got, " m=") {
		t.Fatalf("(&App{}).now() retained monotonic clock: %q", got)
	}
	if got := (&App{Now: time.Now}).now().String(); strings.Contains(got, " m=") {
		t.Fatalf("(&App{Now: time.Now}).now() retained monotonic clock: %q", got)
	}
}

func TestIgniteFailureNeverRecordsCooldown(t *testing.T) {
	env := newTestEnv(t, false)
	now := testNow
	const email = "agent@example.com"
	seedApp, _, _ := env.app("")
	acct, err := seedApp.Store.Upsert(makeCLIToken(t, email, "test-sub", "refresh"), "seat", true)
	if err != nil {
		t.Fatal(err)
	}
	group := func(name, window string, reset time.Time) usage.Group {
		return usage.Group{Name: name, Buckets: []usage.GroupBucket{{Window: window, RemainingFraction: 1, RemainingPercent: 100, ResetTime: reset.Format(time.RFC3339)}}}
	}
	fake := &fakeIgniteUsage{
		groups: map[string]usage.Groups{},
		errors: map[string]error{email + ":Claude and GPT models": usage.ErrForbidden},
	}
	run := func(at time.Time) string {
		fake.groups[email] = usage.Groups{Groups: []usage.Group{
			group("Gemini Models", "5h", at.Add(5*time.Hour)),
			group("Claude and GPT models", "5h", at.Add(5*time.Hour)),
		}}
		app, _, stderr := env.app("")
		app.Now = func() time.Time { return at }
		app.UsageGroups, app.UsageIgniter = fake, fake
		app.runWatchIgnite("agy")
		return stderr.String()
	}

	// Cycle 1: Gemini succeeds (recorded in ignite_state.json), Claude fails with ErrForbidden (MUST NOT record cooldown).
	if log := run(now); strings.Count(log, "forbidden") != 1 {
		t.Fatalf("first cycle stderr = %q, want 1 forbidden warning", log)
	}
	state := loadIgniteState(env.storeDir)
	geminiKey := igniteStateKey("agy", acct.Account.ID, "Gemini Models")
	claudeKey := igniteStateKey("agy", acct.Account.ID, "Claude and GPT models")
	if _, ok := state[geminiKey]; !ok {
		t.Fatalf("expected successful Gemini ignite to record cooldown, state=%v", state)
	}
	if _, ok := state[claudeKey]; ok {
		t.Fatalf("failed Claude ignite must NEVER record cooldown in ignite_state.json, state=%v", state)
	}

	// Cycle 2 (1 minute later): Gemini is skipped via 10m cooldown, Claude retries and succeeds once error clears.
	delete(fake.errors, email+":Claude and GPT models")
	if log := run(now.Add(time.Minute)); log != "" {
		t.Fatalf("second cycle unexpected stderr = %q", log)
	}
	if len(fake.ignited) != 3 || fake.ignited[2] != email+":Claude and GPT models" {
		t.Fatalf("expected immediate retry for failed group only, calls=%v", fake.ignited)
	}
	state = loadIgniteState(env.storeDir)
	if _, ok := state[claudeKey]; !ok {
		t.Fatalf("expected confirmed successful Claude ignite to record cooldown, state=%v", state)
	}
}

func TestCodexIgniteFailureNeverRecordsCooldown(t *testing.T) {
	env := newTestEnv(t, false)
	store := codex.NewStore(filepath.Join(env.dir, "accounts"), filepath.Join(env.dir, "codex"))
	if err := store.Save(&codex.AccountsStore{Version: 1, Accounts: []codex.StoredAccount{{ID: "c1", Name: "seat", AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "test"}}}}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	statusCode := atomic.Int32{}
	statusCode.Store(http.StatusForbidden)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "err", int(statusCode.Load()))
	}))
	defer srv.Close()
	run := func(at time.Time) string {
		app, _, stderr := env.app("")
		app.CodexStore = store
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.CodexUsage = &codex.UsageClient{UsageURL: srv.URL, HTTPClient: srv.Client(), Now: func() time.Time { return at }}
		app.Now = func() time.Time { return at }
		app.runWatchIgnite("codex")
		return stderr.String()
	}
	if log := run(testNow); strings.Count(log, "forbidden") != 1 {
		t.Fatalf("initial log %q", log)
	}
	if _, err := os.Stat(filepath.Join(env.storeDir, "ignite_state.json")); !os.IsNotExist(err) {
		t.Fatalf("expected no ignite_state.json written on failure, stat err=%v", err)
	}
	// Auth-invalid seat backs off for 5m instead of hammering OpenAI every minute.
	if log := run(testNow.Add(time.Minute)); log != "" || calls.Load() != 1 {
		t.Fatalf("expected invalid-poll backoff at +1m: log=%q calls=%d", log, calls.Load())
	}
	// Once 5m invalid-poll backoff expires, it probes again (still never recording ignite cooldown).
	if log := run(testNow.Add(5 * time.Minute)); strings.Count(log, "forbidden") != 1 || calls.Load() != 2 {
		t.Fatalf("expected retry after invalid-poll backoff: log=%q calls=%d", log, calls.Load())
	}
}

func TestCodexIgniteStaggersAndCapsWatchBurst(t *testing.T) {
	now := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	env := newTestEnv(t, false)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-store"), filepath.Join(env.dir, "codex-home"))
	var accounts []codex.StoredAccount
	for i := 1; i <= 4; i++ {
		ws := "ws-burst-" + string(rune('0'+i))
		email := "burst" + string(rune('0'+i)) + "@codex.test"
		accounts = append(accounts, codex.StoredAccount{
			ID:       "c" + string(rune('0'+i)),
			Name:     "seat-" + string(rune('0'+i)),
			Email:    &email,
			AuthMode: codex.AuthModeChatGPT,
			AuthData: codex.AuthData{AccessToken: "tok", AccountID: &ws},
		})
	}
	if err := codexStore.Save(&codex.AccountsStore{Version: 1, Accounts: accounts}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var warmed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/usage":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plan_type": "team",
				"rate_limit": map[string]any{
					"primary_window":   map[string]any{"used_percent": 0, "limit_window_seconds": 18000, "reset_at": now.Add(5 * time.Hour).Unix()},
					"secondary_window": map[string]any{"used_percent": 0, "limit_window_seconds": 604800, "reset_at": now.Add(7 * 24 * time.Hour).Unix()},
				},
			})
		case "/warmup":
			mu.Lock()
			warmed = append(warmed, r.Header.Get("chatgpt-account-id"))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\"}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var sleeps []time.Duration
	makeApp := func(at time.Time) *App {
		app, _, _ := env.app("")
		app.Now = func() time.Time { return at }
		app.CodexStore = codexStore
		app.CodexIgniteDelay = 12 * time.Second
		app.Sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.CodexUsage = &codex.UsageClient{
			UsageURL:   srv.URL + "/usage",
			WarmupURL:  srv.URL + "/warmup",
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return at },
		}
		return app
	}

	// Watch cycle 1 caps ignition at 2 seats with a 12s stagger between them.
	makeApp(now).runWatchIgnite("codex")
	if len(warmed) != 2 {
		t.Fatalf("watch cycle 1 warmed %d seats (%v), want cap of 2", len(warmed), warmed)
	}
	if len(sleeps) != 1 || sleeps[0] != 12*time.Second {
		t.Fatalf("watch cycle 1 sleeps = %v, want [12s]", sleeps)
	}

	// Watch cycle 2 (1m later) ignites the remaining 2 deferred seats with 12s stagger.
	makeApp(now.Add(time.Minute)).runWatchIgnite("codex")
	if len(warmed) != 4 {
		t.Fatalf("watch cycle 2 warmed total %d seats (%v), want 4", len(warmed), warmed)
	}
	if len(sleeps) != 2 || sleeps[1] != 12*time.Second {
		t.Fatalf("watch cycle 2 sleeps = %v, want [12s 12s]", sleeps)
	}
}

func TestMaintainPooledCodexBackoffAndTriggersAutoRelogin(t *testing.T) {
	now := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	env := newTestEnv(t, false)
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-store"), filepath.Join(env.dir, "codex-home"))
	ws := "ws-pool-invalid"
	acct, _, err := codexStore.UpsertTokens(codex.TokenData{
		IDToken:      makeCodexIDTokenAt(t, "pool@example.com", "sub-pool", ws, "team", now.Add(time.Hour)),
		AccessToken:  makeCodexIDTokenAt(t, "pool@example.com", "sub-pool", ws, "team", now.Add(24*time.Hour)),
		RefreshToken: "ref-pool-revoked",
		AccountID:    &ws,
	}, "pool-seat", false, now)
	if err != nil {
		t.Fatal(err)
	}

	var usageHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"token_revoked","message":"revoked"}}`))
			return
		}
		usageHits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	var autoRuns atomic.Int32
	relog := &codex.AutoReloginer{
		Store:          codexStore,
		StateDir:       env.storeDir,
		Enabled:        true,
		InterSeatDelay: -1,
		Cooldown:       15 * time.Minute,
		Now:            func() time.Time { return now },
		Run: func(_ context.Context, req codex.AutoReloginRequest) codex.AutoReloginResult {
			autoRuns.Add(1)
			return codex.AutoReloginResult{Outcome: "failed", Reason: "simulated_failure"}
		},
	}
	relog.Start(t.Context())

	runMaintain := func(at time.Time) {
		app, _, _ := env.app("")
		app.Now = func() time.Time { return at }
		app.CodexStore = codexStore
		app.CodexAutoRelogin = relog
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.CodexUsage = &codex.UsageClient{
			UsageURL:   srv.URL + "/usage",
			OAuth:      codex.OAuthConfig{Issuer: srv.URL, HTTPClient: srv.Client()},
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return at },
		}
		data, lErr := codexStore.Load()
		if lErr != nil {
			t.Fatal(lErr)
		}
		app.maintainPooledCodex(codexStore, data, false, false, true)
	}

	// Cycle 1: detects token_revoked -> marks invalid -> triggers AutoRelogin immediately.
	runMaintain(now)
	wctx, wcancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer wcancel()
	if err := relog.WaitIdle(wctx); err != nil {
		t.Fatal(err)
	}
	if usageHits.Load() != 1 {
		t.Fatalf("cycle 1 usage hits = %d, want 1", usageHits.Load())
	}
	if autoRuns.Load() != 1 {
		t.Fatalf("cycle 1 auto-relogin runs = %d, want 1", autoRuns.Load())
	}

	// Cycle 2 (+1m): seat is skipped by 5m invalid-poll backoff (0 new HTTP hits) and cooldown prevents relogin loop.
	now = now.Add(time.Minute)
	runMaintain(now)
	if err := relog.WaitIdle(wctx); err != nil {
		t.Fatal(err)
	}
	if usageHits.Load() != 1 {
		t.Fatalf("cycle 2 must back off invalid seat, got usageHits=%d", usageHits.Load())
	}
	if autoRuns.Load() != 1 {
		t.Fatalf("cycle 2 must respect auto-relogin cooldown, got autoRuns=%d", autoRuns.Load())
	}
	_ = acct
}

func TestRunWatchLoopExitsPromptlyOnContextCancel(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, _ := env.app("")
	ctx, cancel := context.WithCancel(t.Context())
	var steps atomic.Int32
	done := make(chan int, 1)
	go func() {
		done <- app.runWatchLoop(ctx, time.Hour, "test", "msg", func() int {
			if steps.Add(1) == 1 {
				cancel()
			}
			return 0
		})
	}()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("runWatchLoop exit code = %d, want 0", code)
		}
		if steps.Load() != 1 {
			t.Fatalf("runWatchLoop steps = %d, want 1", steps.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runWatchLoop did not exit promptly after ctx cancel")
	}
}

func TestIgniteScheduledAndSuddenResetCoverageAcrossPools(t *testing.T) {
	now := time.Date(2026, 12, 24, 17, 0, 0, 0, time.UTC)
	env := newTestEnv(t, false)
	agyStore := registry.NewStore(env.storeDir)
	if _, err := agyStore.Upsert(makeCLIToken(t, "agy@example.com", "sub-agy", "ref-agy"), "agy-seat", true); err != nil {
		t.Fatal(err)
	}

	fakeAgy := &fakeIgniteUsage{groups: map[string]usage.Groups{}}
	codexStore := codex.NewStore(filepath.Join(env.dir, "codex-store"), filepath.Join(env.dir, "codex-home"))
	ws1, ws2 := "ws-team-1", "ws-team-2"
	e1, e2 := "team1@codex.test", "team2@codex.test"
	if err := codexStore.Save(&codex.AccountsStore{
		Version: 1,
		Accounts: []codex.StoredAccount{
			{ID: "c1", Name: "team1", Email: &e1, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok1", AccountID: &ws1}},
			{ID: "c2", Name: "team2", Email: &e2, AuthMode: codex.AuthModeChatGPT, AuthData: codex.AuthData{AccessToken: "tok2", AccountID: &ws2}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	codexPhase := "zero_weekly"
	var codexWarmups []string
	var curNow time.Time
	codexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		phase := codexPhase
		at := curNow
		acctID := r.Header.Get("chatgpt-account-id")
		mu.Unlock()
		switch r.URL.Path {
		case "/usage":
			w.Header().Set("Content-Type", "application/json")
			switch phase {
			case "zero_weekly":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"plan_type": "team",
					"rate_limit": map[string]any{
						"primary_window":   map[string]any{"used_percent": 0, "limit_window_seconds": 18000, "reset_at": at.Add(5 * time.Hour).Unix()},
						"secondary_window": map[string]any{"used_percent": 100, "limit_window_seconds": 604800, "reset_at": at.Add(48 * time.Hour).Unix()},
					},
				})
			case "weekly_reset":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"plan_type": "team",
					"rate_limit": map[string]any{
						"primary_window":   map[string]any{"used_percent": 0, "limit_window_seconds": 18000, "reset_at": at.Add(5 * time.Hour).Unix()},
						"secondary_window": map[string]any{"used_percent": 0, "limit_window_seconds": 604800, "reset_at": at.Add(7 * 24 * time.Hour).Unix()},
					},
				})
			case "sudden_5h_reset":
				// 5h suddenly resets (expired past reset_at), weekly still 82% ticking.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"plan_type": "team",
					"rate_limit": map[string]any{
						"primary_window":   map[string]any{"used_percent": 0, "limit_window_seconds": 18000, "reset_at": at.Add(-10 * time.Second).Unix()},
						"secondary_window": map[string]any{"used_percent": 18, "limit_window_seconds": 604800, "reset_at": at.Add(5 * 24 * time.Hour).Unix()},
					},
				})
			}
		case "/warmup":
			mu.Lock()
			codexWarmups = append(codexWarmups, acctID)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"response.completed\"}\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer codexSrv.Close()

	runIgnite := func(at time.Time) igniteReport {
		t.Helper()
		mu.Lock()
		curNow = at
		mu.Unlock()
		app, out, errOut := env.app("")
		app.Now = func() time.Time { return at }
		app.UsageGroups = fakeAgy
		app.UsageIgniter = fakeAgy
		app.CodexStore = codexStore
		app.CodexOps = &codex.ProcessOps{Inspect: func() codex.ProcessSummary { return codex.ProcessSummary{} }}
		app.CodexUsage = &codex.UsageClient{
			UsageURL:   codexSrv.URL + "/usage",
			WarmupURL:  codexSrv.URL + "/warmup",
			HTTPClient: codexSrv.Client(),
			Now:        func() time.Time { return at },
		}
		if code := app.Run([]string{"ops", "ignite", "--json"}); code != 0 {
			t.Fatalf("ignite exit=%d out=%s err=%s", code, out, errOut)
		}
		var rep igniteReport
		if err := json.Unmarshal(decodeTestEnvelope(t, out).Data, &rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}

	// Phase 1: Agy Gemini has scheduled 5h reset (weekly 88%), 3p has 0% weekly (vetoed), Codex Team seats have 0% weekly (vetoed).
	fakeAgy.groups["agy@example.com"] = usage.Groups{
		UpdatedAt: now,
		Groups: []usage.Group{
			{
				ModelGroup: "gemini-4",
				Name:       "Gemini Models",
				Buckets: []usage.GroupBucket{
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.88, RemainingPercent: 88, ResetTime: now.Add(2 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
				},
			},
			{
				ModelGroup: "3p",
				Name:       "Claude and GPT models",
				Buckets: []usage.GroupBucket{
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 0, RemainingPercent: 0, ResetTime: now.Add(2 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: now.Add(5 * time.Hour).Format(time.RFC3339)},
				},
			},
		},
	}
	rep1 := runIgnite(now)
	if len(rep1.Ignited) != 1 || rep1.Ignited[0].Group != "Gemini Models" || rep1.Ignited[0].Window != "5h" {
		t.Fatalf("phase 1 ignited = %+v, want only Gemini Models 5h", rep1.Ignited)
	}
	if len(codexWarmups) != 0 {
		t.Fatalf("phase 1 must not ignite 0%%-weekly Codex seats, got %v", codexWarmups)
	}

	// Phase 2 (4 minutes later, past 3m cooldown): sudden early full reset on Agy Gemini + 3p AND scheduled weekly reset on both Codex Team seats.
	t2 := now.Add(4 * time.Minute)
	fakeAgy.groups["agy@example.com"] = usage.Groups{
		UpdatedAt: t2,
		Groups: []usage.Group{
			{
				ModelGroup: "gemini-4",
				Name:       "Gemini Models",
				Buckets: []usage.GroupBucket{
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: ""},
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: ""},
				},
			},
			{
				ModelGroup: "3p",
				Name:       "Claude and GPT models",
				Buckets: []usage.GroupBucket{
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 1, RemainingPercent: 100, ResetTime: t2.Add(7 * 24 * time.Hour).Format(time.RFC3339)},
					{ID: "3p-5h", Window: "5h", RemainingFraction: 1, RemainingPercent: 100, ResetTime: t2.Add(5 * time.Hour).Format(time.RFC3339)},
				},
			},
		},
	}
	mu.Lock()
	codexPhase = "weekly_reset"
	mu.Unlock()
	rep2 := runIgnite(t2)
	if len(rep2.Ignited) != 4 {
		t.Fatalf("phase 2 ignited = %d (%+v), want 4 (Gemini + 3p + 2 Codex Team seats)", len(rep2.Ignited), rep2.Ignited)
	}
	if len(codexWarmups) != 2 {
		t.Fatalf("phase 2 codex warmups = %v, want 2", codexWarmups)
	}

	// Phase 3 (4 minutes after phase 2): sudden early 5h reset on Codex Team seats with expired past reset_at while weekly is 82%.
	t3 := t2.Add(4 * time.Minute)
	fakeAgy.groups["agy@example.com"] = usage.Groups{
		UpdatedAt: t3,
		Groups: []usage.Group{
			{
				ModelGroup: "gemini-4",
				Name:       "Gemini Models",
				Buckets: []usage.GroupBucket{
					{ID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.999998, RemainingPercent: 100, ResetTime: t3.Add(7*24*time.Hour - 4*time.Minute).Format(time.RFC3339)},
					{ID: "gemini-5h", Window: "5h", RemainingFraction: 0.999997, RemainingPercent: 100, ResetTime: t3.Add(5*time.Hour - 4*time.Minute).Format(time.RFC3339)},
				},
			},
			{
				ModelGroup: "3p",
				Name:       "Claude and GPT models",
				Buckets: []usage.GroupBucket{
					{ID: "3p-weekly", Window: "weekly", RemainingFraction: 0.999998, RemainingPercent: 100, ResetTime: t3.Add(7*24*time.Hour - 4*time.Minute).Format(time.RFC3339)},
					{ID: "3p-5h", Window: "5h", RemainingFraction: 0.999997, RemainingPercent: 100, ResetTime: t3.Add(5*time.Hour - 4*time.Minute).Format(time.RFC3339)},
				},
			},
		},
	}
	mu.Lock()
	codexPhase = "sudden_5h_reset"
	mu.Unlock()
	rep3 := runIgnite(t3)
	if len(rep3.Ignited) != 2 {
		t.Fatalf("phase 3 ignited = %d (%+v), want 2 Codex sudden 5h resets only", len(rep3.Ignited), rep3.Ignited)
	}
	for _, item := range rep3.Ignited {
		if item.Provider != "codex" || item.Window != "5h" {
			t.Fatalf("phase 3 unexpected ignite item: %+v", item)
		}
	}
	if len(rep3.AlreadyActive) != 2 {
		t.Fatalf("phase 3 agy already_active = %d, want 2", len(rep3.AlreadyActive))
	}
}
