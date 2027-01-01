// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/codex"
)

func TestGatewayRotationPreservesSession(t *testing.T) {
	env := newTestEnv(t, true)
	app, out, errOut := env.app("")
	app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	if err := os.WriteFile(app.GatewaySettingsPath, []byte(`{"gateway":{"enabled":true,"url":"http://127.0.0.1:18455"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// No registry accounts or usage provider are needed: gateway mode must return
	// before reading credentials, inspecting the Hub, or restarting processes.
	if code := app.Run([]string{"ops", "rotate", "--json", "--relaunch"}); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, errOut)
	}
	envelope := decodeTestEnvelope(t, out)
	var result map[string]any
	if err := json.Unmarshal(envelope.Data, &result); err != nil {
		t.Fatal(err)
	}
	if result["rotated"] != false || result["reason"] != "gateway_managed" {
		t.Fatalf("unexpected result: %v", result)
	}
	current, err := os.ReadFile(env.tokenPath)
	if err != nil || string(current) != string(env.raw) {
		t.Fatalf("live credential changed: %v", err)
	}
	state := &liveState{}
	if got := app.maybeAutoSwitch(state, liveModeSwitch); got != "" || state.autoSwitched {
		t.Fatalf("live view attempted automatic switching: %q", got)
	}
	// Read the setting again on each cycle; disabling restores normal rotation.
	if err := os.WriteFile(app.GatewaySettingsPath, []byte(`{"gateway":{"enabled":false}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	app.JSON = false
	if code := app.Run([]string{"ops", "rotate"}); code == 0 || !strings.Contains(errOut.String(), "no stored accounts") {
		t.Fatalf("native rotation did not resume: exit=%d stderr=%s", code, errOut)
	}
}

func TestGatewayRotationAllowsExplicitForce(t *testing.T) {
	env := newTestEnv(t, false)
	app, _, errOut := env.app("")
	app.GatewaySettingsPath = filepath.Join(env.dir, "settings.json")
	if err := os.WriteFile(app.GatewaySettingsPath, []byte(`{"gateway":{"enabled":true,"url":"http://127.0.0.1:18455"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := app.Run([]string{"ops", "rotate", "--force"}); code == 0 || !strings.Contains(errOut.String(), "no stored accounts") {
		t.Fatalf("explicit rotation was skipped: exit=%d stderr=%s", code, errOut)
	}
}

func TestCodexGatewayActivationReusesInstalledService(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS plutil")
	}
	env := newTestEnv(t, false)
	t.Setenv("HOME", env.dir)
	readyFile := filepath.Join(env.dir, "ready")
	t.Setenv("GATEWAY_TEST_READY_FILE", readyFile)
	if err := os.WriteFile(filepath.Join(env.dir, "launchctl"), []byte("#!/bin/sh\ncase \"$1\" in print) exit 0;; kickstart) touch \"$GATEWAY_TEST_READY_FILE\";; *) exit 1;; esac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", env.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/healthz" || !fileExists(readyFile) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Quotaswitch-Native-Codex", "1")
	}))
	defer service.Close()
	plist := gatewayLaunchAgentPath()
	if err := os.MkdirAll(filepath.Dir(plist), 0o700); err != nil {
		t.Fatal(err)
	}
	installed := gatewayLaunchAgentPlist("custom-binary", strings.TrimPrefix(service.URL, "http://"), "custom-test-key")
	if err := os.WriteFile(plist, []byte(installed), 0o600); err != nil {
		t.Fatal(err)
	}
	app, _, stderr := env.app("")
	app.CodexStore = codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
	args := []string{"gateway", "enable", "--client=codex"}
	unrelated := httptest.NewServer(http.NotFoundHandler())
	defer unrelated.Close()
	listenFlag := "--listen=" + strings.TrimPrefix(unrelated.URL, "http://")
	if code := app.Run(append(args, listenFlag)); code == 0 || fileExists(readyFile) || codex.CodexPoolEnabled(app.gatewayCodexHome()) {
		t.Fatalf("conflicting listener was activated: exit=%d stderr=%s", code, stderr)
	}
	if code := app.Run(args); code != 0 {
		t.Fatalf("could not activate existing gateway: exit=%d stderr=%s", code, stderr)
	}
	raw, err := os.ReadFile(filepath.Join(app.gatewayCodexHome(), "config.toml"))
	if err != nil || !strings.Contains(string(raw), service.URL+codex.NativePoolPath) {
		t.Fatalf("gateway listener in config: %s (%v)", raw, err)
	}
	raw, err = os.ReadFile(plist)
	if err != nil || string(raw) != installed {
		t.Fatalf("existing gateway service definition changed: %v", err)
	}
}

func TestCodexGatewayRollsBackFailedInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell launchctl fixture")
	}
	for _, bootstrap := range []string{"failure", "unready"} {
		t.Run(bootstrap, func(t *testing.T) {
			env := newTestEnv(t, false)
			t.Setenv("HOME", env.dir)
			t.Setenv("PATH", env.dir)
			script := "#!/bin/sh\nexit 0\n"
			if bootstrap == "failure" {
				script = "#!/bin/sh\nexit 1\n"
			}
			if err := os.WriteFile(filepath.Join(env.dir, "launchctl"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			service := httptest.NewServer(http.NotFoundHandler())
			defer service.Close()
			app, _, stderr := env.app("")
			app.CodexStore = codex.NewStore(filepath.Join(env.dir, "store"), filepath.Join(env.dir, "codex-home"))
			code := app.Run([]string{"gateway", "enable", "--client=codex", "--listen=" + strings.TrimPrefix(service.URL, "http://")})
			if code == 0 || fileExists(gatewayLaunchAgentPath()) || fileExists(filepath.Join(app.gatewayCodexHome(), "config.toml")) {
				t.Fatalf("partial gateway installation: exit=%d stderr=%s", code, stderr)
			}
		})
	}
}

func TestGatewayWatchListenAddr(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantBase string
		wantAddr string
		wantOK   bool
	}{
		{"http://127.0.0.1:8317", "http://127.0.0.1:8317", "127.0.0.1:8317", true},
		{"http://localhost:8317/", "http://localhost:8317", "localhost:8317", true},
		{"http://[::1]:8317", "http://[::1]:8317", "[::1]:8317", true},
		{"https://127.0.0.1:8317", "", "", false},
		{"http://127.0.0.1:8317/v1", "", "", false},
		{"http://example.com:8317", "", "", false},
		{"", "", "", false},
	} {
		base, listen, ok := gatewayWatchListenAddr(tc.raw)
		if ok != tc.wantOK || base != tc.wantBase || listen != tc.wantAddr {
			t.Errorf("gatewayWatchListenAddr(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.raw, base, listen, ok, tc.wantBase, tc.wantAddr, tc.wantOK)
		}
	}
}

func TestAutoReloginStateDirUsesParentOfCodexDir(t *testing.T) {
	dir := t.TempDir()
	app := &App{
		CodexStore: codex.NewStore(filepath.Join(dir, "codex"), filepath.Join(dir, ".codex")),
	}
	if got := app.autoReloginStateDir(); got != dir {
		t.Fatalf("autoReloginStateDir() = %q, want %q", got, dir)
	}
}
