// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/gateway"
)

func TestClaudeGatewaySetupAndRestore(t *testing.T) {
	blockLaunchctl(t)
	env := newTestEnv(t, false)
	t.Setenv("HOME", env.dir)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	path := filepath.Join(env.dir, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	initial := `{"permissions":{"allow":["Read"]},"other":9007199254740993,"env":{"EDITOR":"vim","ANTHROPIC_API_KEY":"provider-value","ANTHROPIC_BASE_URL":"https://existing.example","ANTHROPIC_AUTH_TOKEN":"previous-value"}}`
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(sub string, extra ...string) string {
		t.Helper()
		a, out, stderr := env.app("")
		if code := a.Run(append([]string{"--json", "gateway", sub, "--client", "claude-code"}, extra...)); code != 0 {
			t.Fatal(code, stderr)
		}
		if !json.Valid(out.Bytes()) || strings.Contains(out.String()+stderr.String(), "-value") {
			t.Fatal(out, stderr)
		}
		return out.String()
	}
	run("enable", "--no-service")
	s, err := readClaudeSettings(path)
	if err != nil || string(s.env[claudeURL]) != `"http://127.0.0.1:18455"` || string(s.env[claudeToken]) != `"`+gateway.DefaultAPIKey+`"` || s.env[claudeAPIKey] != nil || string(s.root["other"]) != "9007199254740993" || string(s.env["EDITOR"]) != `"vim"` {
		t.Fatalf("%+v %v", s, err)
	}
	s.env["EDITOR"] = json.RawMessage(`"emacs"`)
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	run("enable", "--listen", "127.0.0.1:19555", "--api-key", "gateway-value", "--no-service")
	s, err = readClaudeSettings(path)
	if err != nil || string(s.env[claudeURL]) != `"http://127.0.0.1:19555"` || string(s.env[claudeToken]) != `"gateway-value"` {
		t.Fatal(s, err)
	}
	for _, p := range []string{path, s.backupPath()} {
		if st, err := os.Stat(p); err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0600) {
			t.Fatal(st, err)
		}
	}
	if !strings.Contains(strings.ReplaceAll(run("status"), " ", ""), `"enabled":true`) {
		t.Fatal("missing status")
	}
	// Keep the host LaunchAgent untouched. Claude Code settings teardown does
	// not need to stop the shared service in this isolated test.
	run("disable", "--keep-service")
	run("disable", "--keep-service")
	s, err = readClaudeSettings(path)
	if err != nil || fileExists(s.backupPath()) || string(s.env[claudeToken]) != `"previous-value"` || string(s.env[claudeURL]) != `"https://existing.example"` || string(s.env[claudeAPIKey]) != `"provider-value"` || string(s.env["EDITOR"]) != `"emacs"` || !strings.Contains(string(s.root["permissions"]), "Read") {
		t.Fatal(s, err)
	}
}

func TestClaudeSettingsMissingAndInvalid(t *testing.T) {
	blockLaunchctl(t)
	env := newTestEnv(t, false)
	t.Setenv("HOME", env.dir)
	path := filepath.Join(env.dir, "custom", "settings.json")
	args := []string{"gateway", "enable", "--client=claude-code", "--settings", path, "--no-service"}
	a, _, stderr := env.app("")
	if code := a.Run(args); code != 0 {
		t.Fatal(stderr)
	}
	if !fileExists(path) {
		t.Fatal("settings missing")
	}
	for _, raw := range []string{`{"env":null}`, `{"env":1}`, `null`, `{`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if a.Run(args) == 0 {
			t.Fatal("accepted", raw)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != raw {
			t.Fatal(string(got), err)
		}
	}
}

func TestClaudeGatewayInstalledListenerAndKey(t *testing.T) {
	blockLaunchctl(t)
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS plutil")
	}
	env := newTestEnv(t, false)
	t.Setenv("HOME", env.dir)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(env.dir, "claude"))
	plist := gatewayLaunchAgentPath()
	if err := os.MkdirAll(filepath.Dir(plist), 0700); err != nil {
		t.Fatal(err)
	}
	data := gatewayLaunchAgentPlist("test", "127.0.0.1:20123", "custom-value")
	if err := os.WriteFile(plist, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	a, out, stderr := env.app("")
	if a.Run([]string{"gateway", "enable", "--client", "claude-code", "--no-service"}) != 0 {
		t.Fatal(stderr)
	}
	s, err := readClaudeSettings("")
	if err != nil || string(s.env[claudeURL]) != `"http://127.0.0.1:20123"` || string(s.env[claudeToken]) != `"custom-value"` || strings.Contains(out.String(), "custom-value") {
		t.Fatal(s, err)
	}
}

func blockLaunchctl(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "launchctl")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho unexpected launchctl invocation >&2\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestSavingsTelemetry(t *testing.T) {
	env := newTestEnv(t, false)
	store := codex.NewStore(t.TempDir(), t.TempDir())
	if err := os.MkdirAll(env.storeDir, 0700); err != nil {
		t.Fatal(err)
	}
	metricsPath := filepath.Join(env.storeDir, "gateway_metrics.json")
	settingsPath := filepath.Join(env.dir, "settings.json")
	closedAddr := closedGatewayAddr(t)
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		a, out, stderr := env.app("")
		a.CodexStore = store
		if code := a.Run(append([]string{"gateway", "status", "--listen", closedAddr, "--settings", settingsPath}, args...)); code != 0 {
			t.Fatal(code, stderr)
		}
		return out.String()
	}
	if s := run(); strings.Contains(s, "this week:") {
		t.Fatalf("empty metrics should omit weekly savings line: %s", s)
	}
	write(metricsPath, "")
	write(store.CreditLedgerPath(), "  ")
	if s := run(); strings.Contains(s, "this week:") {
		t.Fatalf("blank metrics should omit weekly savings line: %s", s)
	}
	write(metricsPath, `{"Routes":{"messages":{"Total":22,"RateLimit":3},"responses":{"Total":18,"RateLimit":2}},"Routing":{"promo_fallback_requests":123}}`)
	write(store.CreditLedgerPath(), `{"version":1,"accounts":{"seat-a":{"grant_usd":300,"baseline_used_usd":10,"metered_usd":1.75,"input_tokens":200,"cached_tokens":150},"seat-b":{"metered_usd":2,"input_tokens":100,"cached_tokens":30}}}`)
	if s := run(); !strings.Contains(s, "this week: 0 429s avoided · 60.0% cache hit · ~$0.00 saved · 40 reqs (5 final 429s) · $3.75 metered") || strings.Contains(s, "seat-a") {
		t.Fatal(s)
	}
	write(metricsPath, `{"Savings":{"week_start":"2026-10-19","avoided_429":3,"input_tokens":100,"cached_tokens":70,"output_tokens":500,"subscription_usd":1.50,"cache_discount_usd":0.25}}`)
	if s := run(); !strings.Contains(s, "this week: 3 429s avoided · 70.0% cache hit · ~$1.75 saved") {
		t.Fatal(s)
	}
	if s := run("--json"); !json.Valid([]byte(s)) || strings.Contains(s, "seat-a") || !strings.Contains(s, `"savings"`) {
		t.Fatal(s)
	}
	for _, p := range []string{metricsPath, store.CreditLedgerPath()} {
		write(p, "{")
		if s := run(); strings.Contains(s, "this week:") {
			t.Fatal("invalid data should not emit savings:", p, s)
		}
		write(p, "{}")
	}
}
