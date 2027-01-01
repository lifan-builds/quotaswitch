// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func newerTestVersion() string {
	parts, ok := parseVersion(Version)
	if !ok {
		return "99.0.0"
	}
	return fmt.Sprintf("%d.0.0", parts[0]+1)
}

func makeFakeStandaloneBinary(t *testing.T) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "quotaswitch")
	if err := os.WriteFile(target, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return target
}

func TestVersionNewer(t *testing.T) {
	cases := []struct {
		latest  string
		current string
		want    bool
	}{
		{"0.2.0", "0.1.0", true},
		{"v0.2.0", "0.1.9", true},
		{"0.1.0", "0.1.0", false},
		{"0.1.0", "0.2.0", false},
		{"1.0.0", "0.9.9", true},
		{"invalid", "0.1.0", false},
	}
	for _, test := range cases {
		if got := versionNewer(test.latest, test.current); got != test.want {
			t.Errorf("versionNewer(%q, %q) = %v", test.latest, test.current, got)
		}
	}
}

func TestInstallMethodAndCanApplyUpdate(t *testing.T) {

	for _, brewPath := range []string{
		"/opt/homebrew/bin/quotaswitch",
		"/usr/local/Cellar/quotaswitch/0.5.3/bin/quotaswitch",
		"/home/linuxbrew/.linuxbrew/bin/quotaswitch",
	} {
		if got := installMethodForPath(brewPath); got != "homebrew" {
			t.Errorf("installMethodForPath(%q) = %q, want homebrew", brewPath, got)
		}
		app := &App{ExecutablePath: func() (string, error) { return brewPath, nil }}
		if app.canApplyUpdate() {
			t.Errorf("homebrew path %q must not self-update", brewPath)
		}
	}

	// Git checkout detection (repo root and ./bin/quotaswitch).
	gitRepo := t.TempDir()
	if err := os.Mkdir(filepath.Join(gitRepo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(gitRepo, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{filepath.Join(gitRepo, "quotaswitch"), filepath.Join(binDir, "quotaswitch")} {
		if err := os.WriteFile(candidate, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := installMethodForPath(candidate); got != "git" {
			t.Errorf("installMethodForPath(%q) = %q, want git", candidate, got)
		}
		app := &App{ExecutablePath: func() (string, error) { return candidate, nil }}
		if app.canApplyUpdate() {
			t.Errorf("git checkout %q must not self-update", candidate)
		}
	}

	// Writable npm install.
	npmDir := filepath.Join(t.TempDir(), "node_modules", "quotaswitch", "bin")
	if err := os.MkdirAll(npmDir, 0o700); err != nil {
		t.Fatal(err)
	}
	npmBin := filepath.Join(npmDir, "quotaswitch")
	if err := os.WriteFile(npmBin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := installMethodForPath(npmBin); got != "npm" {
		t.Errorf("installMethodForPath(%q) = %q, want npm", npmBin, got)
	}
	npmApp := &App{ExecutablePath: func() (string, error) { return npmBin, nil }}
	if !npmApp.canApplyUpdate() {
		t.Error("writable npm install should allow in-place update")
	}

	// Writable standalone install.
	standaloneBin := makeFakeStandaloneBinary(t)
	if got := installMethodForPath(standaloneBin); got != "standalone" {
		t.Errorf("installMethodForPath(%q) = %q, want standalone", standaloneBin, got)
	}
	standaloneApp := &App{ExecutablePath: func() (string, error) { return standaloneBin, nil }}
	wantStandalone := runtime.GOOS != "windows"
	if standaloneApp.canApplyUpdate() != wantStandalone {
		t.Errorf("standalone canApplyUpdate() = %v, want %v", standaloneApp.canApplyUpdate(), wantStandalone)
	}

	// Unwritable directory must return false on Unix non-root.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(t.TempDir(), "readonly")
		if err := os.MkdirAll(roDir, 0o700); err != nil {
			t.Fatal(err)
		}
		roBin := filepath.Join(roDir, "quotaswitch")
		if err := os.WriteFile(roBin, []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(roDir, 0o700)
		roApp := &App{ExecutablePath: func() (string, error) { return roBin, nil }}
		if roApp.canApplyUpdate() {
			t.Error("unwritable standalone directory must not allow in-place update")
		}
	}
}

func TestCmdUpdateCheckAndJSON(t *testing.T) {
	nextVer := newerTestVersion()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v` + nextVer + `"}`))
	}))
	defer server.Close()

	fakeBin := makeFakeStandaloneBinary(t)
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	app.UpdateURL = server.URL
	app.ExecutablePath = func() (string, error) { return fakeBin, nil }

	if code := app.Run([]string{"ops", "update", "--check", "--json"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut.String())
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Command != "ops.update" || envelope.Error != nil {
		t.Fatalf("envelope = %+v", envelope)
	}
	data := updateCheckResult{AutoUpdateEnabled: true}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Current != Version || data.Latest != nextVer || !data.Available {
		t.Errorf("version fields = %+v", data)
	}
	if data.InstallMethod != "standalone" {
		t.Errorf("install_method = %q, want standalone", data.InstallMethod)
	}
	if data.AutoUpdateEnabled {
		t.Fatalf("unexpected auto-update status: %s", envelope.Data)
	}
	// Plain text check.
	app2, out2, errOut2 := env.app("")
	app2.UpdateURL = server.URL
	app2.ExecutablePath = func() (string, error) { return fakeBin, nil }
	if code := app2.Run([]string{"ops", "update", "--check"}); code != 0 {
		t.Fatalf("text check exit = %d, stderr = %s", code, errOut2.String())
	}
	for _, want := range []string{"quotaswitch " + Version, "latest " + nextVer, "install method: standalone", "update available"} {
		if !strings.Contains(out2.String(), want) {
			t.Errorf("text output missing %q: %q", want, out2.String())
		}
	}
}

func TestCmdUpdateForegroundStandaloneAndHomebrew(t *testing.T) {
	nextVer := newerTestVersion()
	asset, ok := releaseAssetName()
	if !ok {
		t.Skip("unsupported test platform")
	}
	newBinary := []byte("foreground-updated-binary")
	sum := sha256.Sum256(newBinary)
	checksums := hex.EncodeToString(sum[:]) + "  " + asset + "\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v` + nextVer + `"}`))
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(checksums))
		case strings.HasSuffix(r.URL.Path, "/"+asset):
			_, _ = w.Write(newBinary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Homebrew prints package manager instruction instead of replacing binary.
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	app.UpdateURL = server.URL + "/latest"
	app.UpdateReleaseURL = server.URL + "/download"
	app.ExecutablePath = func() (string, error) { return "/opt/homebrew/bin/quotaswitch", nil }
	if code := app.Run([]string{"ops", "update"}); code != 0 {
		t.Fatalf("homebrew update exit = %d, stderr = %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), homebrewUpdateCmd) {
		t.Errorf("homebrew output = %q, want %q", out.String(), homebrewUpdateCmd)
	}

	// Standalone applies update immediately on Unix.
	if runtime.GOOS != "windows" {
		fakeBin := makeFakeStandaloneBinary(t)
		app2, out2, errOut2 := env.app("")
		app2.UpdateURL = server.URL + "/latest"
		app2.UpdateReleaseURL = server.URL + "/download"
		app2.ExecutablePath = func() (string, error) { return fakeBin, nil }
		if code := app2.Run([]string{"ops", "update"}); code != 0 {
			t.Fatalf("standalone update exit = %d, stderr = %s", code, errOut2.String())
		}
		if !strings.Contains(out2.String(), "Updated quotaswitch to "+nextVer) {
			t.Errorf("standalone output = %q", out2.String())
		}
		got, err := os.ReadFile(fakeBin)
		if err != nil || string(got) != string(newBinary) {
			t.Errorf("binary = %q, err = %v", got, err)
		}
	}
}

func TestInstallReleaseBinary(t *testing.T) {
	asset, ok := releaseAssetName()
	if !ok {
		t.Skip("unsupported test platform")
	}
	binary := []byte("new binary")
	sum := sha256.Sum256(binary)
	checksums := hex.EncodeToString(sum[:]) + "  " + asset + "\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(checksums))
		case strings.HasSuffix(r.URL.Path, "/"+asset):
			_, _ = w.Write(binary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	target := filepath.Join(t.TempDir(), "quotaswitch")
	if err := os.WriteFile(target, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installReleaseBinary(server.URL, "0.2.0", target); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(binary) {
		t.Errorf("target = %q", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o755 {
			t.Errorf("target mode = %o", info.Mode().Perm())
		}
	}
}

func TestInstallReleaseBinaryRejectsBadChecksum(t *testing.T) {
	asset, ok := releaseAssetName()
	if !ok {
		t.Skip("unsupported test platform")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + asset + "\n"))
		case strings.HasSuffix(r.URL.Path, "/"+asset):
			_, _ = w.Write([]byte("tampered"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	target := filepath.Join(t.TempDir(), "quotaswitch")
	if err := os.WriteFile(target, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installReleaseBinary(server.URL, "0.2.0", target); err == nil {
		t.Fatal("bad checksum was accepted")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "old binary" {
		t.Errorf("target changed: %q", got)
	}
}

func TestVersionCheck(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v` + newerTestVersion() + `"}`))
	}))
	defer server.Close()

	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	app.UpdateURL = server.URL
	if code := app.Run([]string{"version", "--check"}); code != 0 {
		t.Fatalf("version check exit = %d, stderr = %s", code, errOut.String())
	}
	for _, want := range []string{"quotaswitch " + Version, "latest " + newerTestVersion(), "update available", "go install github.com/lifan-builds/quotaswitch/cmd/quotaswitch@latest"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q: %q", want, out.String())
		}
	}
}

func TestOnlyExplicitCommandsCheckForUpdates(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	env := newTestEnv(t, false)
	for _, args := range [][]string{{"version"}, {"account", "list", "--json"}, {"account", "path"}, {"account", "status"}} {
		app, _, _ := env.app("")
		app.UpdateURL = server.URL
		if code := app.Run(args); code != 0 || calls.Load() != 0 {
			t.Fatalf("%v exit=%d update checks=%d", args, code, calls.Load())
		}
	}
	app, out, _ := env.app("")
	app.UpdateURL = server.URL
	if code := app.Run([]string{"ops", "update", "--check", "--json"}); code != 1 || calls.Load() != 1 {
		t.Fatalf("explicit check exit=%d requests=%d", code, calls.Load())
	}
	if got := decodeTestEnvelope(t, out); got.Error == nil || got.Error.Code != "update_check_failed" {
		t.Fatalf("unexpected error: %+v", got)
	}
}
