// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package devin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNormalizeModel(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"claude-opus-5-5-high", "claude-opus-5-5-high"},
		{"CLAUDE-OPUS-5-5-HIGH", "claude-opus-5-5-high"},
		{"opus-5.5-high", "claude-opus-5-5-high"},
		{"opus55-high", "claude-opus-5-5-high"},
		{"opus-55-high", "claude-opus-5-5-high"},
		{"opus-5-5-high", "claude-opus-5-5-high"},
		{"opus55", "claude-opus-5-5-high"},
		{"opus-5.5", "claude-opus-5-5-high"},
		{"opus-5.5-xhigh", "claude-opus-5-5-xhigh"},
		{"opus55-max", "claude-opus-5-5-max"},
		{"opus-5.5-medium", "claude-opus-5-5-medium"},
		{"opus55-low", "claude-opus-5-5-low"},
		{"swe-2-1-high", "swe-2-1-high"},
		{"opus", "opus"},
	}
	for _, tc := range valid {
		got, err := NormalizeModel(tc.in)
		if err != nil {
			t.Fatalf("NormalizeModel(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeModel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"claude opus",
		"../etc/passwd",
		"-bad-leading-dash",
		".hidden",
		"model;rm -rf /",
		strings.Repeat("a", 129),
	}
	for _, bad := range invalid {
		if got, err := NormalizeModel(bad); err == nil {
			t.Fatalf("NormalizeModel(%q) = %q, want error", bad, got)
		}
	}
}

func TestSetAndRestoreConfiguredModelPreservesFieldsAndPermissions(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "devin", "config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}

	initial := `{
  "version": 1,
  "devin": {
    "org_id": "org-example-123"
  },
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "/bin/true"}]}]
  },
  "agent": {
    "preferred_family_models": {"claude-opus-5.5": "claude-opus-5-5-high"}
  },
  "custom_unknown": {"nested": [1, 2, 3]},
  "theme_mode": "dark"
}
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set via friendly alias.
	upd, err := SetConfiguredModel(cfgPath, "opus55-high")
	if err != nil {
		t.Fatalf("SetConfiguredModel: %v", err)
	}
	if !upd.Changed || upd.HadPrevious || upd.Previous != "" || upd.Current != DefaultHardModel {
		t.Fatalf("unexpected update receipt: %+v", upd)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("config permissions = %o, want 0600", mode)
		}
	}

	got, err := ReadConfiguredModel(cfgPath)
	if err != nil || got != DefaultHardModel {
		t.Fatalf("ReadConfiguredModel = %q (%v), want %q", got, err, DefaultHardModel)
	}

	// Verify unknown/existing fields were preserved verbatim.
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["theme_mode"] != "dark" {
		t.Fatalf("lost theme_mode: %+v", doc)
	}
	if _, ok := doc["hooks"]; !ok {
		t.Fatalf("lost hooks: %+v", doc)
	}
	if _, ok := doc["custom_unknown"]; !ok {
		t.Fatalf("lost custom_unknown: %+v", doc)
	}
	agentMap, ok := doc["agent"].(map[string]any)
	if !ok || agentMap["model"] != DefaultHardModel || agentMap["preferred_family_models"] == nil {
		t.Fatalf("unexpected agent section: %+v", doc["agent"])
	}

	// Idempotent second write returns Changed=false.
	upd2, err := SetConfiguredModel(cfgPath, "claude-opus-5-5-high")
	if err != nil || upd2.Changed || !upd2.HadPrevious || upd2.Previous != DefaultHardModel {
		t.Fatalf("expected idempotent no-op, got upd=%+v err=%v", upd2, err)
	}

	// Compare-and-swap rollback skips restoring if another caller changed the model.
	upd3, err := SetConfiguredModel(cfgPath, "swe-2-1-high")
	if err != nil || !upd3.Changed || upd3.Previous != DefaultHardModel {
		t.Fatalf("SetConfiguredModel swe-2-1-high: upd=%+v err=%v", upd3, err)
	}
	if err := RestoreConfiguredModel(upd); err != nil {
		t.Fatalf("RestoreConfiguredModel stale CAS: %v", err)
	}
	got, err = ReadConfiguredModel(cfgPath)
	if err != nil || got != "swe-2-1-high" {
		t.Fatalf("stale rollback clobbered newer model: got %q (%v)", got, err)
	}

	// Matching CAS rollback restores previous model cleanly.
	if err := RestoreConfiguredModel(upd3); err != nil {
		t.Fatalf("RestoreConfiguredModel matching CAS: %v", err)
	}
	got, err = ReadConfiguredModel(cfgPath)
	if err != nil || got != DefaultHardModel {
		t.Fatalf("rollback did not restore %q: got %q (%v)", DefaultHardModel, got, err)
	}

	// Original update rollback removes agent.model while keeping agent.preferred_family_models.
	if err := RestoreConfiguredModel(upd); err != nil {
		t.Fatalf("RestoreConfiguredModel initial: %v", err)
	}
	got, err = ReadConfiguredModel(cfgPath)
	if err != nil || got != "" {
		t.Fatalf("expected cleared model after rollback, got %q (%v)", got, err)
	}
	raw, _ = os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), "preferred_family_models") {
		t.Fatalf("rollback dropped agent.preferred_family_models:\n%s", raw)
	}
}

func TestSetConfiguredModelCreatesFreshAndRejectsCorruptAgent(t *testing.T) {
	dir := t.TempDir()
	freshPath := filepath.Join(dir, "new", "config.json")
	upd, err := SetConfiguredModel(freshPath, "opus-5.5-high")
	if err != nil || !upd.Changed || upd.Current != DefaultHardModel {
		t.Fatalf("fresh SetConfiguredModel failed: upd=%+v err=%v", upd, err)
	}
	clearUpd, err := SetConfiguredModel(freshPath, "")
	if err != nil || !clearUpd.Changed || clearUpd.Current != "" {
		t.Fatalf("clear SetConfiguredModel failed: upd=%+v err=%v", clearUpd, err)
	}
	raw, _ := os.ReadFile(freshPath)
	if strings.Contains(string(raw), `"agent"`) {
		t.Fatalf("expected empty agent section to be omitted after clear:\n%s", raw)
	}

	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`{"version":1,"agent":"not-an-object"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetConfiguredModel(corruptPath, "claude-opus-5-5-high"); err == nil {
		t.Fatalf("expected error on non-object agent field")
	}
}
