// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package lint

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSource(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkSource(t *testing.T, rel, content string) []Finding {
	t.Helper()
	root := t.TempDir()
	path := writeSource(t, root, rel, content)
	findings, err := Check(root, []string{path})
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

func hasRule(findings []Finding, rule string) bool {
	for _, finding := range findings {
		if finding.Rule == rule {
			return true
		}
	}
	return false
}

func TestRuleOutputBoundary(t *testing.T) {
	for _, rel := range []string{"internal/agy/x.go", "internal/gateway/x.go", "internal/desktop/x.go"} {
		findings := checkSource(t, rel, `package x
import "fmt"
func f() { fmt.Println("x") }
`)
		if !hasRule(findings, "output-boundary") {
			t.Errorf("%s: expected output-boundary, got %v", rel, findings)
		}
	}
}

func TestRuleJSONBoundary(t *testing.T) {
	findings := checkSource(t, "internal/cli/x.go", `package cli
import "encoding/json"
func f() { _ = json.NewEncoder(nil) }
`)
	if !hasRule(findings, "json-boundary") {
		t.Errorf("expected json-boundary, got %v", findings)
	}
}

func TestRuleKeyringBoundary(t *testing.T) {
	findings := checkSource(t, "internal/foo/x.go", `package foo
import "github.com/zalando/go-keyring"
func f() { _ = keyring.Get("a", "b") }
`)
	if !hasRule(findings, "keyring-boundary") {
		t.Errorf("expected keyring-boundary, got %v", findings)
	}
}

func TestRuleAtomicWrites(t *testing.T) {
	findings := checkSource(t, "internal/agy/x.go", `package agy
import "os"
func f() { _ = os.WriteFile("x", []byte("x"), 0o600) }
`)
	if !hasRule(findings, "atomic-writes") {
		t.Errorf("expected atomic-writes, got %v", findings)
	}

	allowed := checkSource(t, "internal/backup/x.go", `package backup
import "os"
func WriteFileAtomic() { _ = os.WriteFile("x", []byte("x"), 0o600) }
`)
	if hasRule(allowed, "atomic-writes") {
		t.Errorf("backup.WriteFileAtomic should be allowed, got %v", allowed)
	}
}

func TestRuleFilePermissions(t *testing.T) {
	for _, rel := range []string{"internal/agy/x.go", "internal/desktop/x.go", "internal/gateway/x.go", "internal/backup/x.go"} {
		findings := checkSource(t, rel, `package x
import "os"
func f() { _, _ = os.OpenFile("x", os.O_CREATE, 0o644) }
`)
		if !hasRule(findings, "file-permissions") {
			t.Errorf("%s: expected file-permissions, got %v", rel, findings)
		}
	}
}

func TestRuleArchitecture(t *testing.T) {
	findings := checkSource(t, "internal/agy/x.go", `package agy
import _ "github.com/lifan-builds/quotaswitch/internal/cli"
`)
	if !hasRule(findings, "architecture") {
		t.Errorf("expected architecture, got %v", findings)
	}

	clean := checkSource(t, "internal/cli/x.go", `package cli
import _ "github.com/lifan-builds/quotaswitch/internal/agy"
`)
	if hasRule(clean, "architecture") {
		t.Errorf("internal/cli may import internal/agy, got %v", clean)
	}
}

func TestRuleNoPanic(t *testing.T) {
	findings := checkSource(t, "internal/agy/x.go", `package agy
func f() { panic("x") }
`)
	if !hasRule(findings, "no-panic") {
		t.Errorf("expected no-panic, got %v", findings)
	}
}

func TestRuleNoOSExit(t *testing.T) {
	findings := checkSource(t, "internal/agy/x.go", `package agy
import "os"
func f() { os.Exit(1) }
`)
	if !hasRule(findings, "no-os-exit") {
		t.Errorf("expected no-os-exit, got %v", findings)
	}
}

func TestRuleTestIsolation(t *testing.T) {
	for _, call := range []string{"registry.DefaultStore()", "gateway.DefaultAntigravitySettingsPath()"} {
		findings := checkSource(t, "internal/cli/x_test.go", "package cli\nfunc f() { _ = "+call+" }\n")
		if !hasRule(findings, "test-isolation") {
			t.Errorf("%s: expected test-isolation, got %v", call, findings)
		}
	}
}

func TestRuleParentDirChmod(t *testing.T) {
	findings := checkSource(t, "internal/gateway/x.go", `package gateway
import (
	"os"
	"path/filepath"
)
func f(p string) { _ = os.Chmod(filepath.Dir(p), 0o700) }
`)
	if !hasRule(findings, "parent-dir-chmod") {
		t.Errorf("expected parent-dir-chmod, got %v", findings)
	}
}

func TestRuleWindowsPermGuard(t *testing.T) {
	unguarded := checkSource(t, "internal/gateway/x_test.go", `package gateway
import "os"
func TestX() {
	info, _ := os.Stat("x")
	_ = info.Mode().Perm()
}
`)
	if !hasRule(unguarded, "windows-perm-guard") {
		t.Errorf("expected windows-perm-guard for unguarded Mode().Perm(), got %v", unguarded)
	}

	ifGuarded := checkSource(t, "internal/gateway/x_test.go", `package gateway
import (
	"os"
	"runtime"
)
func TestX() {
	if runtime.GOOS != "windows" {
		info, _ := os.Stat("x")
		_ = info.Mode().Perm()
	}
}
`)
	if hasRule(ifGuarded, "windows-perm-guard") {
		t.Errorf("runtime.GOOS != windows guard should pass, got %v", ifGuarded)
	}

	skipGuarded := checkSource(t, "internal/gateway/x_test.go", `package gateway
import (
	"os"
	"runtime"
	"testing"
)
func TestX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix perms")
	}
	info, _ := os.Stat("x")
	_ = info.Mode().Perm()
}
`)
	if hasRule(skipGuarded, "windows-perm-guard") {
		t.Errorf("early runtime.GOOS skip guard should pass, got %v", skipGuarded)
	}

	tagGuarded := checkSource(t, "internal/gateway/x_test.go", `//go:build !windows

package gateway
import "os"
func TestX() {
	info, _ := os.Stat("x")
	_ = info.Mode().Perm()
}
`)
	if hasRule(tagGuarded, "windows-perm-guard") {
		t.Errorf("//go:build !windows tag should pass, got %v", tagGuarded)
	}
}

func TestCleanSource(t *testing.T) {
	findings := checkSource(t, "internal/cli/x.go", `package cli
func f() {}
`)
	if len(findings) != 0 {
		t.Errorf("expected no findings, got %v", findings)
	}
}
