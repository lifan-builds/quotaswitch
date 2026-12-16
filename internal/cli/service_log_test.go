// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestServiceLogRotation(t *testing.T) {
	for _, role := range []string{"autoswitch", "gateway"} {
		t.Run(role, func(t *testing.T) {
			env := newTestEnv(t, false)
			app, _, _ := env.app("")
			if err := os.MkdirAll(app.Store.Dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(app.Store.Dir, role+".err.log")
			fd, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer fd.Close()
			if _, err := fd.Seek(serviceLogLimit-3, 0); err != nil {
				t.Fatal(err)
			}
			if _, err := fd.WriteString("old"); err != nil {
				t.Fatal(err)
			}
			app.Err = fd
			app.rotateServiceLogs(role)
			if _, err := fmt.Fprintln(app.Err, "new"); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintln(fd, "direct"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "new\ndirect\n" {
				t.Fatalf("live length=%d err=%v", len(got), err)
			}
			archive, err := os.Open(path + ".1")
			if err != nil {
				t.Fatal(err)
			}
			defer archive.Close()
			info, err := archive.Stat()
			if err != nil || info.Size() != serviceLogLimit || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Fatalf("archive %v err=%v", info, err)
			}
			var tail [3]byte
			if _, err := archive.ReadAt(tail[:], serviceLogLimit-3); err != nil || string(tail[:]) != "old" {
				t.Fatalf("tail %q err=%v", tail, err)
			}
		})
	}
}
