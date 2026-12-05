// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package gateway

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnableAndDisableSettingsTightenPermissionsFrom0644(t *testing.T) {
	dir := t.TempDir()
	codexHome := filepath.Join(dir, "codex-home")
	settingsPath := filepath.Join(dir, "settings.json")

	if err := os.WriteFile(settingsPath, []byte(`{"custom":"keep"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(settingsPath, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := EnableAntigravitySettings(settingsPath, DefaultGatewayURL, DefaultAPIKey, "gpt-6.2-astra", codexHome); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("EnableAntigravitySettings did not tighten 0644 file to 0600: got %04o", got)
		}
		bakInfo, err := os.Stat(settingsPath + ".quotaswitch.bak")
		if err != nil {
			t.Fatal(err)
		}
		if got := bakInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("settings backup permissions = %04o, want 0600", got)
		}
	}

	if err := os.Chmod(settingsPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := DisableAntigravitySettings(settingsPath); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("DisableAntigravitySettings did not tighten 0644 file to 0600: got %04o", got)
		}
	}
}

func TestEnableAntigravitySettingsRelativePathDoesNotChmodParentDir(t *testing.T) {
	sharedDir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexHome := filepath.Join(t.TempDir(), "codex-home")
	t.Chdir(sharedDir)

	if _, err := EnableAntigravitySettings("settings.json", DefaultGatewayURL, DefaultAPIKey, "gpt-6.2-astra", codexHome); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		fileInfo, err := os.Stat(filepath.Join(sharedDir, "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got := fileInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("relative settings.json permissions = %04o, want 0600", got)
		}
		dirInfo, err := os.Stat(sharedDir)
		if err != nil {
			t.Fatal(err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o755 {
			t.Fatalf("shared parent dir permissions mutated to %04o, want 0755", got)
		}
	}
}
