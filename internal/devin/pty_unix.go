// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

//go:build !windows

package devin

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

func (r DefaultRunner) UsageOutput(ctx context.Context, binary string) (string, error) {
	workDir, err := os.MkdirTemp("", "quotaswitch-devin-work-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	xdgDir, cleanup, err := isolatedDevinConfigDir()
	if err != nil {
		return "", err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, binary, "--process-model", "in-process", "--respect-workspace-trust", "false")
	cmd.Dir = workDir
	cmd.Env = devinProbeEnv(xdgDir)

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		return "", err
	}
	var closeOnce sync.Once
	closePTY := func() {
		closeOnce.Do(func() { _ = ptmx.Close() })
	}
	defer closePTY()

	var mu sync.Mutex
	var buf bytes.Buffer
	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		tmp := make([]byte, 4096)
		for {
			n, rErr := ptmx.Read(tmp)
			if n > 0 {
				chunk := tmp[:n]
				if bytes.Contains(chunk, []byte("\x1b[6n")) {
					_, _ = ptmx.Write([]byte("\x1b[1;1R"))
				}
				mu.Lock()
				_, _ = buf.Write(chunk)
				mu.Unlock()
			}
			if rErr != nil {
				return
			}
		}
	}()

	snapshot := func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}

	sentUsage := false
	startTime := time.Now()
	var promptSeenAt time.Time
	var windowSeenAt time.Time
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-doneRead:
			break loop
		case <-ticker.C:
			clean := StripANSI(snapshot())
			lower := strings.ToLower(clean)
			if strings.Contains(lower, "not logged in") || strings.Contains(lower, "run /login to authenticate") {
				break loop
			}
			if !sentUsage {
				if isDevinREPLReady(clean, startTime, &promptSeenAt) {
					_, _ = ptmx.Write([]byte("/usage"))
					select {
					case <-ctx.Done():
						break loop
					case <-time.After(150 * time.Millisecond):
					}
					_, _ = ptmx.Write([]byte("\r"))
					sentUsage = true
				}
				continue
			}
			complete, hasWindow := checkDevinUsageProgress(clean)
			if complete {
				break loop
			}
			if hasWindow {
				if windowSeenAt.IsZero() {
					windowSeenAt = time.Now()
				} else if time.Since(windowSeenAt) >= 150*time.Millisecond {
					break loop
				}
			}
		}
	}

	_, _ = ptmx.Write([]byte("\x04"))
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case <-waitCh:
	case <-time.After(400 * time.Millisecond):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		closePTY()
		<-waitCh
	}
	closePTY()
	<-doneRead

	return snapshot(), ctx.Err()
}

func isDevinREPLReady(clean string, started time.Time, promptSeenAt *time.Time) bool {
	lower := strings.ToLower(clean)
	if strings.Contains(lower, "% remaining (") || strings.Contains(lower, "type while devin works") {
		return true
	}
	if strings.Contains(lower, "ask devin") || strings.Contains(clean, "> ") || strings.Contains(clean, "❭") {
		if promptSeenAt.IsZero() {
			*promptSeenAt = time.Now()
		}
		// Wait briefly if "Starting session" is still visible without status bar completion.
		if !strings.Contains(lower, "starting session") && time.Since(*promptSeenAt) >= 120*time.Millisecond {
			return true
		}
		if time.Since(*promptSeenAt) >= 3500*time.Millisecond {
			return true
		}
	}
	return time.Since(started) >= 4500*time.Millisecond
}

func checkDevinUsageProgress(clean string) (complete bool, hasWindow bool) {
	idx := strings.Index(clean, "/usage")
	if idx < 0 {
		return false, false
	}
	after := clean[idx+len("/usage"):]
	lower := strings.ToLower(after)
	for _, terminal := range []string{
		"no usage yet in this session",
		"this session",
		"no quota data available",
		"failed to fetch account usage",
		"timed out fetching account usage",
		"not logged in",
		"run /login to authenticate",
	} {
		if strings.Contains(lower, terminal) {
			return true, true
		}
	}
	for _, line := range strings.Split(after, "\n") {
		norm := strings.Join(strings.Fields(line), " ")
		if usageWindowRe.MatchString(norm) {
			return false, true
		}
	}
	return false, false
}
