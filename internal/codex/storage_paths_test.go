// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package codex

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lifan-builds/quotaswitch/internal/backup"
)

func TestResolveAccountsDir(t *testing.T) {
	base := t.TempDir()
	native := filepath.Join(base, "quotaswitch", "codex")
	if got := resolveAccountsDir(base, ""); got != native {
		t.Fatalf("new installation: got %q, want %q", got, native)
	}
	isolated := t.TempDir()
	if got := resolveAccountsDir(base, isolated); got != filepath.Join(isolated, "codex") {
		t.Fatalf("explicit config home: got %q, want %q", got, filepath.Join(isolated, "codex"))
	}
	if err := backup.WriteFileAtomic(filepath.Join(native, "accounts.json"), []byte(`{"version":1,"accounts":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Join(native, "accounts.json")); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("native store must remain private: info=%v err=%v", info, err)
		}
	}
}
