// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"bytes"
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
	"time"

	"github.com/lifan-builds/quotaswitch/internal/registry"
)

func newerTestVersion() string {
	parts, ok := parseVersion(Version)
	if !ok {
		return "99.0.0"
	}
	return fmt.Sprintf("%d.0.0", parts[0]+1)
}

func clearUpdateEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		noUpdateCheckEnv,
		legacyNoUpdateCheckEnv,
		noUpdateNotifierEnv,
		ciEnv,
		noAutoUpdateEnv,
		disableAutoUpdaterEnv,
	} {
		t.Setenv(key, "")
	}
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

func TestUpdateEnvOptOuts(t *testing.T) {
	clearUpdateEnv(t)
	if isUpdateCheckDisabled() {
		t.Fatal("update check should be enabled by default")
	}
	if isAutoUpdateDisabled() {
		t.Fatal("auto-update should be enabled by default")
	}

	// Falsey values must not disable checks or auto-update.
	for _, val := range []string{"0", "false", "FALSE", " "} {
		clearUpdateEnv(t)
		t.Setenv(noUpdateCheckEnv, val)
		t.Setenv(ciEnv, val)
		t.Setenv(noAutoUpdateEnv, val)
		t.Setenv(disableAutoUpdaterEnv, val)
		if isUpdateCheckDisabled() || isAutoUpdateDisabled() {
			t.Errorf("value %q should not disable updates", val)
		}
	}

	// Each check-disable env var disables both check and auto-update.
	for _, key := range []string{noUpdateCheckEnv, legacyNoUpdateCheckEnv, noUpdateNotifierEnv, ciEnv} {
		clearUpdateEnv(t)
		t.Setenv(key, "true")
		if !isUpdateCheckDisabled() {
			t.Errorf("%s=true did not disable update checks", key)
		}
		if !isAutoUpdateDisabled() {
			t.Errorf("%s=true did not disable auto-update", key)
		}
	}

	// Auto-update opt-outs disable auto-update while keeping checks enabled.
	for _, key := range []string{noAutoUpdateEnv, disableAutoUpdaterEnv} {
		for _, val := range []string{"1", "true", "yes", "YES"} {
			clearUpdateEnv(t)
			t.Setenv(key, val)
			if isUpdateCheckDisabled() {
				t.Errorf("%s=%s should not disable update check", key, val)
			}
			if !isAutoUpdateDisabled() {
				t.Errorf("%s=%s did not disable auto-update", key, val)
			}
		}
	}
}

func TestInstallMethodAndCanAutoUpdate(t *testing.T) {
	clearUpdateEnv(t)

	for _, brewPath := range []string{
		"/opt/homebrew/bin/quotaswitch",
		"/usr/local/Cellar/quotaswitch/0.5.3/bin/quotaswitch",
		"/home/linuxbrew/.linuxbrew/bin/quotaswitch",
	} {
		if got := installMethodForPath(brewPath); got != "homebrew" {
			t.Errorf("installMethodForPath(%q) = %q, want homebrew", brewPath, got)
		}
		app := &App{ExecutablePath: func() (string, error) { return brewPath, nil }}
		if app.canAutoUpdate() {
			t.Errorf("homebrew path %q must not auto-update", brewPath)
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
		if app.canAutoUpdate() {
			t.Errorf("git checkout %q must not auto-update", candidate)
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
	if !npmApp.canAutoUpdate() {
		t.Error("writable npm install should allow auto-update")
	}

	// Writable standalone install.
	standaloneBin := makeFakeStandaloneBinary(t)
	if got := installMethodForPath(standaloneBin); got != "standalone" {
		t.Errorf("installMethodForPath(%q) = %q, want standalone", standaloneBin, got)
	}
	standaloneApp := &App{ExecutablePath: func() (string, error) { return standaloneBin, nil }}
	wantStandalone := runtime.GOOS != "windows"
	if standaloneApp.canAutoUpdate() != wantStandalone {
		t.Errorf("standalone canAutoUpdate() = %v, want %v", standaloneApp.canAutoUpdate(), wantStandalone)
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
		if roApp.canAutoUpdate() {
			t.Error("unwritable standalone directory must not allow auto-update")
		}
	}
}

func TestCheckForUpdateCaches(t *testing.T) {
	clearUpdateEnv(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":"` + newerTestVersion() + `"}`))
	}))
	defer server.Close()

	dir := t.TempDir()
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	app := &App{
		Store:     registry.NewStore(dir),
		UpdateURL: server.URL,
		Now:       func() time.Time { return now },
	}
	status, err := app.checkForUpdate(true)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Available || status.Latest != newerTestVersion() || status.Current != Version {
		t.Errorf("status = %+v", status)
	}
	if requests.Load() != 1 {
		t.Errorf("requests = %d", requests.Load())
	}
	status, err = app.checkForUpdate(false)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Available || requests.Load() != 1 {
		t.Errorf("cached status = %+v requests=%d", status, requests.Load())
	}
	raw, err := os.ReadFile(filepath.Join(dir, updateCacheFilename))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"`+newerTestVersion()+`"`) {
		t.Errorf("cache = %q", raw)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, updateCacheFilename))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("cache permissions = %o", info.Mode().Perm())
		}
	}
}

func TestMaybeNotifyUpdatePassiveFallback(t *testing.T) {
	clearUpdateEnv(t)
	t.Setenv(disableAutoUpdaterEnv, "1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"` + newerTestVersion() + `"}`))
	}))
	defer server.Close()

	var out, errOut bytes.Buffer
	app := &App{
		Store:          registry.NewStore(t.TempDir()),
		Out:            &out,
		Err:            &errOut,
		UpdateURL:      server.URL,
		ExecutablePath: func() (string, error) { return "/opt/homebrew/bin/quotaswitch", nil },
		Now:            func() time.Time { return testNow },
		TTY:            false,
		OutTTY:         false,
	}
	app.maybeNotifyUpdate()
	if !strings.Contains(errOut.String(), "update available") || !strings.Contains(errOut.String(), newerTestVersion()) || !strings.Contains(errOut.String(), homebrewUpdateCmd) {
		t.Errorf("stderr = %q", errOut.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q", out.String())
	}

	// JSON mode suppresses passive stderr notice.
	out.Reset()
	errOut.Reset()
	app.JSON = true
	app.maybeNotifyUpdate()
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("JSON mode produced output: stdout=%q stderr=%q", out.String(), errOut.String())
	}
}

func TestMaybeNotifyUpdateSpawnsDetachedBackgroundWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("standalone auto-update is disabled on Windows")
	}
	clearUpdateEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"` + newerTestVersion() + `"}`))
	}))
	defer server.Close()

	fakeBin := makeFakeStandaloneBinary(t)
	var spawnedExe string
	var spawnedArgs []string
	var spawnedEnv []string
	var spawnCount int

	var out, errOut bytes.Buffer
	app := &App{
		Store:          registry.NewStore(t.TempDir()),
		Out:            &out,
		Err:            &errOut,
		UpdateURL:      server.URL,
		ExecutablePath: func() (string, error) { return fakeBin, nil },
		SpawnBackgroundUpdate: func(executable string, args []string, env []string) error {
			spawnCount++
			spawnedExe = executable
			spawnedArgs = append([]string(nil), args...)
			spawnedEnv = append([]string(nil), env...)
			return nil
		},
		Now:    func() time.Time { return testNow },
		TTY:    false,
		OutTTY: false,
		JSON:   true, // Must trigger even in non-TTY + --json agent runs!
	}

	app.maybeNotifyUpdate()
	if spawnCount != 1 {
		t.Fatalf("spawnCount = %d, want 1", spawnCount)
	}
	if spawnedExe != fakeBin {
		t.Errorf("spawnedExe = %q, want %q", spawnedExe, fakeBin)
	}
	if strings.Join(spawnedArgs, " ") != "update --background-apply" {
		t.Errorf("spawnedArgs = %v", spawnedArgs)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("background trigger polluted output: stdout=%q stderr=%q", out.String(), errOut.String())
	}
	envSet := make(map[string]bool, len(spawnedEnv))
	for _, e := range spawnedEnv {
		envSet[e] = true
	}
	for _, want := range []string{
		noAutoUpdateEnv + "=1",
		noUpdateCheckEnv + "=1",
		disableAutoUpdaterEnv + "=1",
	} {
		if !envSet[want] {
			t.Errorf("child env missing %q", want)
		}
	}
}

func TestAutoUpdateLockAndStaleRecovery(t *testing.T) {
	dir := t.TempDir()
	now := testNow
	app := &App{
		Store: registry.NewStore(dir),
		Now:   func() time.Time { return now },
	}

	release, ok := app.acquireAutoUpdateLock()
	if !ok {
		t.Fatal("first lock acquisition failed")
	}
	if !app.isAutoUpdateLocked() {
		t.Fatal("expected lock to be active")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(app.autoUpdateLockPath())
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("lockfile permissions = %o, want 0600", info.Mode().Perm())
		}
	}
	if _, secondOK := app.acquireAutoUpdateLock(); secondOK {
		t.Fatal("second lock acquisition should fail while lock is fresh")
	}

	// Advance clock past 15-minute staleness threshold.
	now = now.Add(autoUpdateLockStaleAfter + time.Minute)
	if app.isAutoUpdateLocked() {
		t.Fatal("stale lock should not report as active")
	}
	release2, ok2 := app.acquireAutoUpdateLock()
	if !ok2 {
		t.Fatal("stale lock was not recovered")
	}
	release2()
	release() // safe idempotent remove after release2
	if _, err := os.Stat(app.autoUpdateLockPath()); !os.IsNotExist(err) {
		t.Errorf("lockfile still exists after release: %v", err)
	}
}

func TestAutoUpdateRetryCooldown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("standalone auto-update is disabled on Windows")
	}
	clearUpdateEnv(t)
	fakeBin := makeFakeStandaloneBinary(t)
	now := testNow
	spawns := 0
	app := &App{
		Store:          registry.NewStore(t.TempDir()),
		ExecutablePath: func() (string, error) { return fakeBin, nil },
		SpawnBackgroundUpdate: func(executable string, args []string, env []string) error {
			spawns++
			return nil
		},
		Now: func() time.Time { return now },
	}
	nextVer := newerTestVersion()
	if !app.maybeTriggerAutoUpdate(updateStatus{Current: Version, Latest: nextVer, Available: true}) {
		t.Fatal("first trigger should spawn")
	}
	if spawns != 1 {
		t.Fatalf("spawns = %d, want 1", spawns)
	}

	// Within 6h cooldown: suppressed.
	now = now.Add(autoUpdateRetryCooldown - time.Minute)
	if app.maybeTriggerAutoUpdate(updateStatus{Current: Version, Latest: nextVer, Available: true}) {
		t.Fatal("trigger within 6h cooldown should be skipped")
	}
	if spawns != 1 {
		t.Fatalf("spawns = %d, want 1", spawns)
	}

	// Different newer version bypasses cooldown for previous version.
	higherVer := "999.0.0"
	if !app.maybeTriggerAutoUpdate(updateStatus{Current: Version, Latest: higherVer, Available: true}) {
		t.Fatal("trigger for newer version should spawn")
	}
	if spawns != 2 {
		t.Fatalf("spawns = %d, want 2", spawns)
	}

	// After 6h cooldown expires: retries.
	now = now.Add(autoUpdateRetryCooldown + time.Minute)
	if !app.maybeTriggerAutoUpdate(updateStatus{Current: Version, Latest: higherVer, Available: true}) {
		t.Fatal("trigger after 6h cooldown should retry")
	}
	if spawns != 3 {
		t.Fatalf("spawns = %d, want 3", spawns)
	}
}

func TestMaybeNotifyUpdateReportsBackgroundUpdateOnce(t *testing.T) {
	clearUpdateEnv(t)
	nextVer := newerTestVersion()
	dir := t.TempDir()
	fakeBin := makeFakeStandaloneBinary(t)
	spawns := 0
	var out, errOut bytes.Buffer
	app := &App{
		Store:          registry.NewStore(dir),
		Out:            &out,
		Err:            &errOut,
		UpdateURL:      "http://127.0.0.1:0/unused",
		ExecutablePath: func() (string, error) { return fakeBin, nil },
		SpawnBackgroundUpdate: func(executable string, args []string, env []string) error {
			spawns++
			return nil
		},
		Now: func() time.Time { return testNow },
	}
	app.writeUpdateCache(updateCache{
		CheckedAt:     testNow,
		Latest:        nextVer,
		AutoUpdatedTo: nextVer,
	})

	// JSON mode must not print notice or consume it.
	app.JSON = true
	app.maybeNotifyUpdate()
	if errOut.Len() != 0 || out.Len() != 0 || spawns != 0 {
		t.Fatalf("JSON run unexpected: out=%q err=%q spawns=%d", out.String(), errOut.String(), spawns)
	}

	// First human run prints concise notice once and does not re-spawn.
	app.JSON = false
	app.maybeNotifyUpdate()
	wantNotice := fmt.Sprintf("Updated quotaswitch to %s in the background (active on next run; restart running gateway/rotate instances).", nextVer)
	if !strings.Contains(errOut.String(), wantNotice) {
		t.Errorf("stderr = %q, want %q", errOut.String(), wantNotice)
	}
	if spawns != 0 {
		t.Errorf("spawns = %d, want 0", spawns)
	}

	// Second human run stays silent.
	errOut.Reset()
	app.maybeNotifyUpdate()
	if errOut.Len() != 0 {
		t.Errorf("second run should not repeat notice: %q", errOut.String())
	}
}

func TestUpdateBackgroundApplyEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("standalone auto-update is disabled on Windows")
	}
	asset, ok := releaseAssetName()
	if !ok {
		t.Skip("unsupported test platform")
	}
	clearUpdateEnv(t)
	nextVer := newerTestVersion()
	newBinary := []byte("new-background-binary")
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

	// Set child opt-out env vars just as parent sets them: explicit --background-apply must still run.
	t.Setenv(noAutoUpdateEnv, "1")
	t.Setenv(noUpdateCheckEnv, "1")
	t.Setenv(disableAutoUpdaterEnv, "1")

	fakeBin := makeFakeStandaloneBinary(t)
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	app.UpdateURL = server.URL + "/latest"
	app.UpdateReleaseURL = server.URL + "/download"
	app.ExecutablePath = func() (string, error) { return fakeBin, nil }

	if code := app.Run([]string{"update", "--background-apply"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, errOut.String())
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("background-apply must be silent: out=%q err=%q", out.String(), errOut.String())
	}
	gotBin, err := os.ReadFile(fakeBin)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBin) != string(newBinary) {
		t.Errorf("binary = %q, want %q", gotBin, newBinary)
	}
	cache, ok := app.readUpdateCache()
	if !ok || cache.AutoUpdatedTo != nextVer || cache.AutoUpdateError != "" {
		t.Errorf("cache = %+v", cache)
	}
	if _, err := os.Stat(app.autoUpdateLockPath()); !os.IsNotExist(err) {
		t.Errorf("lockfile should be removed after completion: %v", err)
	}
}

func TestUpdateBackgroundApplyRecordsErrorSilently(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("standalone auto-update is disabled on Windows")
	}
	asset, ok := releaseAssetName()
	if !ok {
		t.Skip("unsupported test platform")
	}
	clearUpdateEnv(t)
	nextVer := newerTestVersion()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v` + nextVer + `"}`))
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			_, _ = w.Write([]byte(strings.Repeat("0", 64) + "  " + asset + "\n"))
		case strings.HasSuffix(r.URL.Path, "/"+asset):
			_, _ = w.Write([]byte("tampered"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	fakeBin := makeFakeStandaloneBinary(t)
	env := newTestEnv(t, false)
	app, out, errOut := env.app("")
	app.UpdateURL = server.URL + "/latest"
	app.UpdateReleaseURL = server.URL + "/download"
	app.ExecutablePath = func() (string, error) { return fakeBin, nil }

	if code := app.Run([]string{"update", "--background-apply"}); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("background-apply error must stay silent: out=%q err=%q", out.String(), errOut.String())
	}
	cache, ok := app.readUpdateCache()
	if !ok || cache.AutoUpdatedTo != "" || !strings.Contains(cache.AutoUpdateError, "checksum") {
		t.Errorf("cache = %+v", cache)
	}
	if _, err := os.Stat(app.autoUpdateLockPath()); !os.IsNotExist(err) {
		t.Errorf("lockfile should be removed on error: %v", err)
	}
}

func TestCmdUpdateCheckAndJSON(t *testing.T) {
	clearUpdateEnv(t)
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
	app.writeUpdateCache(updateCache{AutoUpdatedTo: nextVer})

	if code := app.Run([]string{"update", "--check", "--json"}); code != 0 {
		t.Fatalf("exit = %d, stderr = %s", code, errOut.String())
	}
	envelope := decodeTestEnvelope(t, out)
	if envelope.Command != "update" || envelope.Error != nil {
		t.Fatalf("envelope = %+v", envelope)
	}
	var data updateCheckResult
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data.Current != Version || data.Latest != nextVer || !data.Available {
		t.Errorf("version fields = %+v", data)
	}
	if data.InstallMethod != "standalone" {
		t.Errorf("install_method = %q, want standalone", data.InstallMethod)
	}
	wantAuto := runtime.GOOS != "windows"
	if data.AutoUpdateEnabled != wantAuto {
		t.Errorf("auto_update_enabled = %v, want %v", data.AutoUpdateEnabled, wantAuto)
	}
	if data.AutoUpdatedTo != nextVer {
		t.Errorf("auto_updated_to = %q, want %q", data.AutoUpdatedTo, nextVer)
	}

	// Plain text check.
	app2, out2, errOut2 := env.app("")
	app2.UpdateURL = server.URL
	app2.ExecutablePath = func() (string, error) { return fakeBin, nil }
	if code := app2.Run([]string{"update", "--check"}); code != 0 {
		t.Fatalf("text check exit = %d, stderr = %s", code, errOut2.String())
	}
	for _, want := range []string{"quotaswitch " + Version, "latest " + nextVer, "install method: standalone", "update available"} {
		if !strings.Contains(out2.String(), want) {
			t.Errorf("text output missing %q: %q", want, out2.String())
		}
	}
}

func TestCmdUpdateForegroundStandaloneAndHomebrew(t *testing.T) {
	clearUpdateEnv(t)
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
	if code := app.Run([]string{"update"}); code != 0 {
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
		if code := app2.Run([]string{"update"}); code != 0 {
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

func TestUpdateCheckOptOut(t *testing.T) {
	clearUpdateEnv(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"version":"` + newerTestVersion() + `"}`))
	}))
	defer server.Close()

	t.Setenv(noUpdateCheckEnv, "1")
	app := &App{
		Store:     registry.NewStore(t.TempDir()),
		Out:       &bytes.Buffer{},
		Err:       &bytes.Buffer{},
		UpdateURL: server.URL,
		Now:       func() time.Time { return testNow },
		TTY:       true,
	}
	app.maybeNotifyUpdate()
	if requests.Load() != 0 {
		t.Errorf("requests = %d", requests.Load())
	}
	if app.Out.(*bytes.Buffer).Len() != 0 || app.Err.(*bytes.Buffer).Len() != 0 {
		t.Errorf("opt-out produced output")
	}
}

func TestVersionCheck(t *testing.T) {
	clearUpdateEnv(t)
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

func TestShouldCheckForUpdates(t *testing.T) {
	if !shouldCheckForUpdates("ls", nil) {
		t.Error("list alias should check")
	}
	if !shouldCheckForUpdates("codex", []string{"exec", "--json", "test"}) {
		t.Error("codex exec should check")
	}
	if !shouldCheckForUpdates("rotate", []string{"--watch"}) {
		t.Error("rotate should check")
	}
	if !shouldCheckForUpdates("gateway", []string{"serve"}) {
		t.Error("gateway should check")
	}
	if shouldCheckForUpdates("list", []string{"--live"}) {
		t.Error("live list should not check")
	}
	if shouldCheckForUpdates("update", nil) {
		t.Error("update must not trigger recursive update check")
	}
	if shouldCheckForUpdates("version", nil) {
		t.Error("version handles its own check")
	}
	if shouldCheckForUpdates("help", nil) {
		t.Error("help should not check")
	}
}

func TestClaudePluginManifestsValid(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	pluginRaw, err := os.ReadFile(filepath.Join(repoRoot, ".claude-plugin", "plugin.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plugin struct {
		Name    string   `json:"name"`
		Version string   `json:"version"`
		Skills  []string `json:"skills"`
	}
	if err := json.Unmarshal(pluginRaw, &plugin); err != nil {
		t.Fatalf("invalid plugin.json: %v", err)
	}
	if plugin.Name != "quotaswitch" || plugin.Version == "" || len(plugin.Skills) < 2 {
		t.Fatalf("unexpected plugin.json: %+v", plugin)
	}
	for _, skill := range plugin.Skills {
		skillDoc := filepath.Join(repoRoot, filepath.FromSlash(skill), "SKILL.md")
		if _, err := os.Stat(skillDoc); err != nil {
			t.Errorf("missing skill doc %s: %v", skillDoc, err)
		}
	}

	marketRaw, err := os.ReadFile(filepath.Join(repoRoot, ".claude-plugin", "marketplace.json"))
	if err != nil {
		t.Fatal(err)
	}
	var market struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name   string   `json:"name"`
			Source string   `json:"source"`
			Skills []string `json:"skills"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(marketRaw, &market); err != nil {
		t.Fatalf("invalid marketplace.json: %v", err)
	}
	if market.Name != "quotaswitch" || len(market.Plugins) != 1 || market.Plugins[0].Name != "quotaswitch" || len(market.Plugins[0].Skills) < 2 {
		t.Fatalf("unexpected marketplace.json: %+v", market)
	}
}
