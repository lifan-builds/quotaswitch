// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

//go:build linux || darwin

package cli

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lifan-builds/quotaswitch/internal/registry"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestLivePTY(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "quotaswitch")
	build := exec.Command("go", "build", "-o", binary, "./cmd/quotaswitch")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, output)
	}

	storeDir := filepath.Join(t.TempDir(), "config")
	store := registry.NewStore(storeDir)
	first := makeCLIToken(t, "first@example.com", "subject-first", "refresh-first")
	second := makeCLIToken(t, "second@example.com", "subject-second", "refresh-second")
	if _, err := store.Upsert(first, "first", true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Upsert(second, "second", false); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "antigravity-oauth-token")
	if err := os.WriteFile(tokenPath, first, 0o600); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(binary, "account", "list", "--live")
	command.Env = append(os.Environ(),
		"QUOTASWITCH_HOME="+storeDir,
		"QUOTASWITCH_STORAGE=file",
		"QUOTASWITCH_AGY_TOKEN_FILE="+tokenPath,
		"TERM=xterm-256color",
		"NO_COLOR=1",
	)
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Rows: 12, Cols: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	defer func() {
		if command.Process != nil {
			_ = command.Process.Kill()
		}
	}()

	var output lockedBuffer
	read := make(chan error, 1)
	go func() {
		_, err := io.Copy(&output, terminal)
		read <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(output.String(), "Accounts (live)") || !strings.Contains(output.String(), "second@example.com") {
		if time.Now().After(deadline) {
			t.Fatalf("live view did not render: %q", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := terminal.Write([]byte("j2q")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-read:
	case <-time.After(3 * time.Second):
		t.Fatalf("live view did not exit: %q", output.String())
	}
	if err := command.Wait(); err != nil {
		t.Logf("live view wait: %v", err)
	}
	text := output.String()
	for _, want := range []string{"Accounts (live)", "first@example.com", "second@example.com", "\x1b[?1049l"} {
		if !strings.Contains(text, want) {
			t.Errorf("PTY output missing %q: %q", want, text)
		}
	}
}

func TestLiveSwitchOptionsPTY(t *testing.T) {
	for _, tc := range []struct {
		name          string
		flags         []string
		switchCLI     bool
		switchDesktop bool
		relaunch      bool
	}{
		{name: "default keeps running desktop", switchCLI: true},
		{name: "cli only", flags: []string{"--target", " CLI ", "--relaunch"}, switchCLI: true},
		{name: "running desktop without relaunch", flags: []string{"--target=desktop"}},
		{name: "close desktop", flags: []string{"--target=desktop", "--close-desktop", "--no-relaunch"}, switchDesktop: true},
		{name: "relaunch desktop", flags: []string{"--target=desktop", "--relaunch", "--no-auto-continue"}, switchDesktop: true, relaunch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, true)
			app, out, errOut := env.app("")
			next := makeCLIToken(t, "next@example.com", "next", "refresh-next")
			added, err := app.Store.Upsert(next, "next", false)
			if err != nil {
				t.Fatal(err)
			}
			profile := app.Store.DesktopProfilePath(added.Account.ID)
			if err := os.MkdirAll(profile, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(profile, "Preferences"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			var stopped, started bool
			app.Desktop.Ops.FindProcesses = func() ([]int, error) {
				if stopped {
					return nil, nil
				}
				return []int{1234}, nil
			}
			app.Desktop.Ops.KillProcess = func(int) error {
				stopped = true
				return nil
			}
			app.Desktop.Ops.StartProcess = func(string) error {
				started = true
				return nil
			}

			input, tty, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			defer tty.Close()
			app.StdinFile, app.StdoutFile = tty, tty
			app.TTY, app.OutTTY = true, true
			if _, err := input.WriteString("\nq\n"); err != nil {
				t.Fatal(err)
			}
			if code := app.Run(append([]string{"switch", "agy", "--live"}, tc.flags...)); code != 0 {
				t.Fatalf("exit = %d, stderr = %s", code, errOut)
			}

			wantAction := "Switch failed."
			if tc.switchCLI || tc.switchDesktop {
				wantAction = "Switched to next"
			}
			if !strings.Contains(out.String(), wantAction) {
				t.Errorf("live view did not report %q", wantAction)
			}
			wantCLI := env.raw
			if tc.switchCLI {
				wantCLI = next
			}
			if raw, err := os.ReadFile(env.tokenPath); err != nil || !bytes.Equal(raw, wantCLI) {
				t.Errorf("unexpected live CLI credential (read error: %v)", err)
			}
			_, err = os.Stat(filepath.Join(app.Desktop.ConfigDir, "Preferences"))
			if tc.switchDesktop && err != nil || !tc.switchDesktop && !os.IsNotExist(err) {
				t.Errorf("desktop profile stat = %v, wanted restored = %v", err, tc.switchDesktop)
			}
			if stopped != tc.switchDesktop || started != tc.relaunch {
				t.Errorf("desktop stopped = %v, started = %v", stopped, started)
			}
		})
	}
}
