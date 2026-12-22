// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package backup

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type prefixCodec struct{}

func (prefixCodec) Encode(raw []byte) ([]byte, error) {
	return append([]byte("enc:"), raw...), nil
}

func (prefixCodec) Decode(raw []byte) ([]byte, error) {
	return bytes.TrimPrefix(raw, []byte("enc:")), nil
}

func (prefixCodec) IsEncrypted(raw []byte) bool {
	return bytes.HasPrefix(raw, []byte("enc:"))
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store := New(filepath.Join(t.TempDir(), "backups"))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store.Now = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	return store
}

func TestSnapshotRetentionAndPermissions(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < 6; i++ {
		if err := store.Snapshot(Active, []byte(fmt.Sprintf("payload-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	managed, err := store.Managed(Active)
	if err != nil {
		t.Fatal(err)
	}
	if len(managed) != Retention {
		t.Fatalf("managed = %d, want %d", len(managed), Retention)
	}
	newest, err := os.ReadFile(managed[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(newest) != "payload-5" {
		t.Errorf("newest backup = %q", newest)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(store.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("backup dir permissions = %o", info.Mode().Perm())
		}
		for _, path := range managed {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Errorf("%s permissions = %o", filepath.Base(path), info.Mode().Perm())
			}
		}
	}
}

func TestSnapshotDedupesIdentical(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < 2; i++ {
		if err := store.Snapshot(Active, []byte("same")); err != nil {
			t.Fatal(err)
		}
	}
	managed, err := store.Managed(Active)
	if err != nil {
		t.Fatal(err)
	}
	if len(managed) != 1 {
		t.Errorf("managed = %d, want 1", len(managed))
	}
}

func TestSnapshotSameTimestampKeepsNewest(t *testing.T) {
	store := New(t.TempDir())
	store.Now = func() time.Time { return time.Unix(100, 0) }
	for i := range 14 {
		if err := store.Snapshot(Active, []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := store.Managed(Active)
	if err != nil || len(paths) != Retention {
		t.Fatalf("managed = %d, %v", len(paths), err)
	}
	for i, path := range paths {
		if got, err := os.ReadFile(path); err != nil || string(got) != fmt.Sprint(13-i) {
			t.Errorf("position %d = %s, want %d (%v)", i, got, 13-i, err)
		}
	}
}

func TestConcurrentSnapshotsSameTimestamp(t *testing.T) {
	dir := t.TempDir()
	start := make(chan struct{})
	done := make(chan error, Retention)
	for i := range Retention {
		go func() {
			store := New(dir)
			store.Now = func() time.Time { return time.Unix(100, 0) }
			<-start
			done <- store.Snapshot(Registry, []byte(fmt.Sprint(i)))
		}()
	}
	close(start)
	for range Retention {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	paths, err := New(dir).Managed(Registry)
	if err != nil || len(paths) != Retention {
		t.Fatalf("got %d of %d snapshots (%v)", len(paths), Retention, err)
	}
}

func addOldBackup(t *testing.T, store *Store, kind Kind, payload string) {
	t.Helper()
	path := filepath.Join(store.Dir, fmt.Sprintf("%s-20250101T000000.000000000Z.json", kind))
	if err := WriteFileAtomic(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotEncryptsActiveAndDedupes(t *testing.T) {
	store := newTestStore(t)
	store.SetCodec(prefixCodec{})
	for i := 0; i < 2; i++ {
		if err := store.Snapshot(Active, []byte("secret")); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Snapshot(Registry, []byte("registry")); err != nil {
		t.Fatal(err)
	}
	active, _ := store.Managed(Active)
	if len(active) != 1 {
		t.Fatalf("active backups = %d", len(active))
	}
	data, err := os.ReadFile(active[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "enc:secret" {
		t.Errorf("active backup = %q", data)
	}
	registry, _ := store.Managed(Registry)
	data, err = os.ReadFile(registry[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "registry" {
		t.Errorf("registry backup = %q", data)
	}
}

func TestEncryptAllUpgradesPlaintextBackups(t *testing.T) {
	store := newTestStore(t)
	addOldBackup(t, store, Active, "old-secret")
	store.SetCodec(prefixCodec{})
	if err := store.EncryptAll(); err != nil {
		t.Fatal(err)
	}
	managed, _ := store.Managed(Active)
	data, err := os.ReadFile(managed[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "enc:old-secret" {
		t.Errorf("upgraded backup = %q", data)
	}
	if err := store.EncryptAll(); err != nil {
		t.Fatal(err)
	}
}

func TestPruneDryRun(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < Retention; i++ {
		if err := store.Snapshot(Active, []byte(fmt.Sprintf("payload-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	addOldBackup(t, store, Active, "old")
	removed, err := store.Prune(Active, Retention, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 {
		t.Errorf("removed = %d, want 1", len(removed))
	}
	managed, err := store.Managed(Active)
	if err != nil {
		t.Fatal(err)
	}
	if len(managed) != Retention+1 {
		t.Errorf("dry run removed files: managed = %d", len(managed))
	}
}

func TestPruneAllKeepsKindsSeparate(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < Retention; i++ {
		if err := store.Snapshot(Active, []byte(fmt.Sprintf("active-%d", i))); err != nil {
			t.Fatal(err)
		}
		if err := store.Snapshot(Registry, []byte(fmt.Sprintf("registry-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	addOldBackup(t, store, Active, "old-active")
	addOldBackup(t, store, Registry, "old-registry")
	removed, err := store.PruneAll(Retention, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Errorf("removed = %d, want 2", len(removed))
	}
	for _, kind := range []Kind{Active, Registry} {
		managed, err := store.Managed(kind)
		if err != nil {
			t.Fatal(err)
		}
		if len(managed) != Retention {
			t.Errorf("%s managed = %d, want %d", kind, len(managed), Retention)
		}
	}
}

func TestPruneKeepsUnknownFiles(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < 6; i++ {
		if err := store.Snapshot(Active, []byte(fmt.Sprintf("payload-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	unknown := filepath.Join(store.Dir, "notes.txt")
	if err := os.WriteFile(unknown, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Prune(Active, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unknown); err != nil {
		t.Errorf("unknown file was removed: %v", err)
	}
}

func TestSnapshotRehardensDirectory(t *testing.T) {
	store := newTestStore(t)
	if err := os.MkdirAll(store.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(store.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Snapshot(Active, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(store.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o700 {
			t.Errorf("backup dir permissions = %o", info.Mode().Perm())
		}
	}
}

func TestWriteFileAtomicTightensExisting0644File(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(path, []byte("same"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("same"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("same-content fast path permissions = %04o, want 0600", got)
		}
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("rename path permissions = %04o, want 0600", got)
		}
	}
}

func TestWriteFileAtomicDoesNotChmodRelativeOrSharedParentDir(t *testing.T) {
	sharedDir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(filepath.Join(sharedDir, "abs.json"), []byte("abs"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sharedDir)
	if err := WriteFileAtomic("rel.json", []byte("rel"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"abs.json", "rel.json"} {
			info, err := os.Stat(filepath.Join(sharedDir, name))
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Fatalf("%s permissions = %04o, want 0600", name, got)
			}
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
