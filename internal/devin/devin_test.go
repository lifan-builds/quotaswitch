// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package devin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

type fakeRunner struct {
	bin      string
	binErr   error
	authOut  string
	authErr  error
	usageOut string
	usageErr error
}

func (f *fakeRunner) FindBinary() (string, error) {
	if f.binErr != nil {
		return "", f.binErr
	}
	return f.bin, nil
}

func (f *fakeRunner) AuthStatus(_ context.Context, _ string) (string, error) {
	return f.authOut, f.authErr
}

func (f *fakeRunner) UsageOutput(_ context.Context, _ string) (string, error) {
	return f.usageOut, f.usageErr
}

const sampleAuthMax = `Logged in (via Devin).

Credentials:
  File:              /Users/test/.local/share/devin/credentials.toml
  API server:        https://server.codeium.com
  Devin webapp:      https://app.devin.ai
  Devin API:         https://api.devin.ai

User:
  Name:              devin_owner
  Email:             owner@example.com
  User ID:           user-0000000000000000

Account:
  Tier:              Devin Max
  Plan:              Max
  Team ID:           devin-team$account-0000
  Team membership:   Approved
  Enterprise:        no
  Telemetry:         enabled
`

func TestClientDistinguishesAllQuotaStates(t *testing.T) {
	t.Run("missing binary", func(t *testing.T) {
		c := NewClient(&fakeRunner{binErr: ErrBinaryMissing})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateMissing || st.Installed || st.Authenticated || st.Usable || st.RemainingPercent != nil {
			t.Fatalf("unexpected missing status: %+v", st)
		}
	})

	t.Run("logged out", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:     "/usr/local/bin/devin",
			authOut: "Not logged in. Run `devin auth login` first.\n",
			authErr: errors.New("exit status 1"),
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateLoggedOut || !st.Installed || st.Authenticated || st.Usable {
			t.Fatalf("unexpected logged_out status: %+v", st)
		}
	})

	t.Run("auth only never infers quota", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:     "/usr/local/bin/devin",
			authOut: sampleAuthMax,
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), false)
		if st.State != StateUnavailable || !st.Authenticated || st.Plan != "Max" || st.Usable || st.RemainingPercent != nil {
			t.Fatalf("auth-only check inferred usable quota: %+v", st)
		}
	})

	t.Run("no quota data available", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:      "/usr/local/bin/devin",
			authOut:  sampleAuthMax,
			usageOut: "│ /usage\nNo quota data available.\n",
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateUnavailable || st.Usable || st.RemainingPercent != nil || st.UsageError != "quota_unavailable" {
			t.Fatalf("unexpected unavailable status: %+v", st)
		}
	})

	t.Run("overage balance without included subscription quota is blocked", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:      "/usr/local/bin/devin",
			authOut:  sampleAuthMax,
			usageOut: "│ /usage\nNo quota data available.\nExtra usage balance: $42.50\n",
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateUnavailable || st.Usable || !st.OverageBlocked || st.UsageError != "overage_only" {
			t.Fatalf("expected overage_only block, got: %+v", st)
		}
	})

	t.Run("startup status bar never masks failed /usage fetch", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:      "/usr/local/bin/devin",
			authOut:  sampleAuthMax,
			usageOut: "Max · 100% remaining (resets in 5d 7h)\n│ /usage\nFailed to fetch account usage: network error\n",
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateUnavailable || st.Usable || st.RemainingPercent != nil {
			t.Fatalf("startup status bar leaked as usable quota on failed /usage: %+v", st)
		}
	})

	t.Run("usable Devin Max weekly subscription quota and reset", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:     "/usr/local/bin/devin",
			authOut: sampleAuthMax,
			usageOut: "\x1b[32mMax · 82% remaining (resets in 5d 7h)\x1b[0m\n" +
				"│ /usage\nFetching account usage…\nUsage\n" +
				"Weekly ■■■■■■■■■■■■■■■■□□□□ 18% used · resets in 5d 7h\n" +
				"No usage yet in this session.\n",
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateUsable || !st.Usable || st.Plan != "Max" || st.Tier != "Devin Max" {
			t.Fatalf("expected usable Max status, got: %+v", st)
		}
		if st.RemainingPercent == nil || *st.RemainingPercent != 82 || st.Weekly == nil || st.Weekly.RemainingPercent != 82 {
			t.Fatalf("expected 82%% remaining, got: %+v", st)
		}
		wantReset := fixedNow.Add(5*24*time.Hour + 7*time.Hour)
		if st.ResetsAt == nil || !st.ResetsAt.Equal(wantReset) || st.ResetIn != "5d 7h" {
			t.Fatalf("unexpected reset: got %v (%q), want %v", st.ResetsAt, st.ResetIn, wantReset)
		}
		if st.SafeAlias() != "devin_owner" || strings.Contains(st.SafeAlias(), "@") {
			t.Fatalf("unsafe alias: %q", st.SafeAlias())
		}
	})

	t.Run("exhausted subscription blocks overage spend even with extra balance", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:     "/usr/local/bin/devin",
			authOut: sampleAuthMax,
			usageOut: "│ /usage\nUsage\n" +
				"Weekly ■■■■■■■■■■■■■■■■■■■■ 100% used · resets in 4h 30m\n" +
				"Extra usage balance: $100.00\n" +
				"No usage yet in this session.\n",
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if st.State != StateExhausted || st.Usable || !st.OverageBlocked || st.RemainingPercent == nil || *st.RemainingPercent != 0 {
			t.Fatalf("expected exhausted overage-blocked status, got: %+v", st)
		}
		wantReset := fixedNow.Add(4*time.Hour + 30*time.Minute)
		if st.ResetsAt == nil || !st.ResetsAt.Equal(wantReset) {
			t.Fatalf("expected reset %v, got %v", wantReset, st.ResetsAt)
		}
	})

	t.Run("daily and weekly windows select minimum binding quota", func(t *testing.T) {
		c := NewClient(&fakeRunner{
			bin:     "/usr/local/bin/devin",
			authOut: strings.ReplaceAll(strings.ReplaceAll(sampleAuthMax, "Devin Max", "Devin Pro"), "Plan:              Max", "Plan:              Pro"),
			usageOut: "│ /usage\nUsage\n" +
				"Daily  ■■■■■■■■■■■■■■■■■■□□ 90% used · resets in 3h\n" +
				"Weekly ■■■■■□□□□□□□□□□□□□□□ 25% used · resets in 4d 2h\n" +
				"No usage yet in this session.\n",
		})
		c.Now = func() time.Time { return fixedNow }
		st := c.FetchStatus(context.Background(), true)
		if !st.Usable || st.RemainingPercent == nil || *st.RemainingPercent != 10 {
			t.Fatalf("expected binding 10%% daily quota, got: %+v", st)
		}
		if st.Daily == nil || st.Daily.RemainingPercent != 10 || st.Weekly == nil || st.Weekly.RemainingPercent != 75 {
			t.Fatalf("unexpected daily/weekly windows: %+v", st)
		}
		if st.ResetIn != "3h" {
			t.Fatalf("expected binding reset 3h, got %q", st.ResetIn)
		}
	})
}

func TestCacheRetainsStaleOnTransientFailureAndExpiresFreshness(t *testing.T) {
	now := fixedNow
	runner := &fakeRunner{
		bin:      "/usr/local/bin/devin",
		authOut:  sampleAuthMax,
		usageOut: "│ /usage\nUsage\nWeekly ■■■■ 10% used · resets in 2d 1h\nNo usage yet in this session.\n",
	}
	client := NewClient(runner)
	client.Now = func() time.Time { return now }
	cache := NewCache(client, 30*time.Second)
	cache.SetNow(func() time.Time { return now })

	first := cache.FetchStatus(context.Background(), true)
	if first.State != StateUsable || !first.Usable || *first.RemainingPercent != 90 {
		t.Fatalf("unexpected initial status: %+v", first)
	}

	// Advance past TTL and simulate transient fetch failure: retained reading becomes stale & non-usable.
	now = now.Add(45 * time.Second)
	runner.usageOut = "│ /usage\nTimed out fetching account usage.\n"
	runner.usageErr = context.DeadlineExceeded

	second := cache.FetchStatus(context.Background(), true)
	if second.State != StateStale || !second.Stale || second.Usable || second.RemainingPercent == nil || *second.RemainingPercent != 90 {
		t.Fatalf("expected stale non-usable cached reading, got: %+v", second)
	}

	// Fresh snapshot aged beyond MaxSessionAge also transitions to stale via WithFreshness.
	aged := first.WithFreshness(fixedNow.Add(3*time.Minute), MaxSessionAge)
	if aged.State != StateStale || !aged.Stale || aged.Usable {
		t.Fatalf("expected aged snapshot to become stale, got: %+v", aged)
	}
}

func TestDevinPTYHelper(t *testing.T) {
	if os.Getenv("QUOTASWITCH_DEVIN_PTY_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) >= 2 && args[0] == "auth" && args[1] == "status" {
		_, _ = os.Stdout.WriteString("Logged in (via Devin).\n\nUser:\n  Name:              pty_user\n  Email:             pty@example.com\n\nAccount:\n  Tier:              Devin Max\n  Plan:              Max\n  Enterprise:        no\n")
		os.Exit(0)
	}
	_, _ = os.Stdout.WriteString("\x1b[6nDevin CLI v3000.17.16\r\n❭ Ask Devin to build features\r\nMax · 95% remaining (resets in 6d 2h)\r\n")
	var acc strings.Builder
	buf := make([]byte, 64)
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			chunk := string(buf[:n])
			if strings.ContainsRune(chunk, '\x04') {
				os.Exit(0)
			}
			acc.WriteString(chunk)
			if strings.Contains(acc.String(), "/usage") && (strings.ContainsRune(acc.String(), '\r') || strings.ContainsRune(acc.String(), '\n')) {
				_, _ = os.Stdout.WriteString("\r\n│ /usage\r\nUsage\r\nWeekly ■■■■■■■■■■■■■■■■■■■□ 5% used · resets in 6d 2h\r\nNo usage yet in this session.\r\n")
				acc.Reset()
			}
		}
		if err != nil {
			os.Exit(0)
		}
	}
}

func TestDefaultRunnerPTYProbeUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix PTY test")
	}
	testExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "devin")
	script := "#!/bin/sh\nQUOTASWITCH_DEVIN_PTY_HELPER=1 exec \"" + testExe + "\" -test.run=^TestDevinPTYHelper$ -- \"$@\"\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	client := NewClient(DefaultRunner{BinaryPath: fakeBin})
	client.Now = func() time.Time { return fixedNow }
	st := client.FetchStatus(context.Background(), true)
	if st.State != StateUsable || !st.Usable || st.Plan != "Max" || st.RemainingPercent == nil || *st.RemainingPercent != 95 {
		t.Fatalf("PTY probe failed: %+v", st)
	}
	if st.ResetIn != "6d 2h" || st.SafeAlias() != "pty_user" {
		t.Fatalf("unexpected PTY reset/alias: %+v", st)
	}
}
