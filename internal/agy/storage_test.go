// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	"github.com/zalando/go-keyring"
)

func mirrorFixture(t *testing.T) *Storage {
	t.Helper()
	if os.Getenv("AGY_AUTH_KEYRING_TEST") == "1" {
		t.Skip("mock keyring replaces the process-wide provider")
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	keyring.MockInit()
	dir := t.TempDir()
	return &Storage{
		Service: "fixture", User: "legacy", UnifiedUser: "unified",
		FilePath: filepath.Join(dir, "legacy"), UnifiedFilePath: filepath.Join(dir, "unified"),
		UnifiedFlagPath: filepath.Join(dir, "selected"), Backup: backup.New(filepath.Join(dir, "backups")),
	}
}

func TestHealMirrorKeepsSelectedSlot(t *testing.T) {
	for _, slot := range []string{"legacy", "unified"} {
		for _, source := range []Source{SourceKeyring, SourceFile} {
			t.Run(slot+"/"+string(source), func(t *testing.T) {
				s := mirrorFixture(t)
				active, inactive := s.FilePath, s.UnifiedFilePath
				user, other := s.User, s.UnifiedUser
				raw := []byte(`{"unified":true,"token":{"refresh_token":"selected"},"extra":1234567890123456789}`)
				if slot == "unified" {
					active, inactive = inactive, active
					user, other = other, user
					raw = []byte(`{"token":{"refresh_token":"selected"},"extra":1234567890123456789}`)
					if err := os.WriteFile(s.UnifiedFlagPath, []byte("sentinel"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				spare := []byte(`{"token":{"refresh_token":"inactive"}}`)
				if err := keyring.Set(s.Service, other, string(spare)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(inactive, spare, 0600); err != nil {
					t.Fatal(err)
				}
				if source == SourceFile {
					if err := os.WriteFile(active, raw, 0600); err != nil {
						t.Fatal(err)
					}
				} else if err := keyring.Set(s.Service, user, string(raw)); err != nil {
					t.Fatal(err)
				}
				if ok, state, err := s.HealMirror(); !ok || state == "" || err != nil {
					t.Fatalf("heal = %v, %q, %v", ok, state, err)
				}
				if info := s.InspectMirror(); info.ActiveSlot != slot || !info.InSync {
					t.Errorf("after repair: %+v", info)
				}
				for path, want := range map[string][]byte{active: raw, inactive: spare} {
					if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
						t.Errorf("unexpected file %s: %v", path, err)
					}
				}
				for name, want := range map[string][]byte{user: raw, other: spare} {
					if got, err := keyring.Get(s.Service, name); err != nil || got != string(want) {
						t.Errorf("unexpected keyring %s: %v", name, err)
					}
				}
				if slot == "unified" {
					if flag, err := os.ReadFile(s.UnifiedFlagPath); err != nil || string(flag) != "sentinel" {
						t.Errorf("flag changed: %v", err)
					}
				}
				if ok, _, err := s.HealMirror(); ok || err != nil {
					t.Fatalf("second repair = %v, %v", ok, err)
				}
			})
		}
	}
}

func TestHealMirrorBacksUpOnlyDisplacedFile(t *testing.T) {
	s := mirrorFixture(t)
	key := []byte(`{"token":{"refresh_token":"from-keyring"}}`)
	file := []byte(`{"token":{"refresh_token":"from-file"}}`)
	if err := keyring.Set(s.Service, s.User, string(key)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.FilePath, file, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.UnifiedFilePath, []byte(`{"token":{"refresh_token":"other"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Backup.Dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := s.HealMirror(); ok || !errors.Is(err, ErrBackup) {
		t.Fatalf("blocked backup: %v, %v", ok, err)
	}
	if got, err := os.ReadFile(s.FilePath); err != nil || !bytes.Equal(got, file) {
		t.Fatal("file changed after failed backup")
	}
	s.Backup.Dir += "-working"
	if ok, _, err := s.HealMirror(); !ok || err != nil {
		t.Fatalf("heal = %v, %v", ok, err)
	}
	paths, err := s.Backup.Managed(backup.Active)
	if err != nil || len(paths) != 1 {
		t.Fatalf("backup count = %d, %v", len(paths), err)
	}
	if got, err := os.ReadFile(paths[0]); err != nil || !bytes.Equal(got, file) {
		t.Fatal("missing displaced file backup")
	}
	if got, err := os.ReadFile(s.FilePath); err != nil || !bytes.Equal(got, key) {
		t.Fatal("keyring did not take precedence")
	}
}

func TestHealMirrorFailedWriteKeepsSource(t *testing.T) {
	s := mirrorFixture(t)
	raw := []byte(`{"token":{"refresh_token":"selected"}}`)
	if err := os.WriteFile(s.UnifiedFlagPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(s.UnifiedFilePath, 0700); err != nil {
		t.Fatal(err)
	}
	if err := keyring.Set(s.Service, s.UnifiedUser, string(raw)); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := s.HealMirror(); ok || err == nil {
		t.Errorf("blocked mirror: %v, %v", ok, err)
	}
	if got, err := s.Read(); err != nil || !got.Unified || !bytes.Equal(got.Raw, raw) {
		t.Fatalf("lost selected credential: %v", err)
	}
}

func TestWriteFailedActivationPreservesSelectedSlot(t *testing.T) {
	for _, failure := range []string{"create flag", "missing flag path", "remove flag", "file", "keyring"} {
		t.Run(failure, func(t *testing.T) {
			s := mirrorFixture(t)
			old := []byte(`{"token":{"refresh_token":"old"}}`)
			next := []byte(`{"unified":true,"token":{"refresh_token":"next"}}`)
			if failure == "remove flag" {
				old, next = next, old
				dir := t.TempDir()
				s.UnifiedFlagPath = filepath.Join(dir, "selected")
				if err := os.WriteFile(s.UnifiedFlagPath, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0500); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(dir, 0700)
				if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0600); err == nil {
					t.Skip("cannot simulate a read-only directory")
				}
			}
			path, user := s.FilePath, s.User
			if failure == "remove flag" {
				path, user = s.UnifiedFilePath, s.UnifiedUser
			}
			if err := os.WriteFile(path, old, 0600); err != nil {
				t.Fatal(err)
			}
			if err := keyring.Set(s.Service, user, string(old)); err != nil {
				t.Fatal(err)
			}
			switch failure {
			case "create flag":
				if err := os.WriteFile(s.UnifiedFilePath, []byte("previous file"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := keyring.Set(s.Service, s.UnifiedUser, "previous key"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(s.UnifiedFlagPath, 0700); err != nil {
					t.Fatal(err)
				}
			case "missing flag path":
				s.UnifiedFlagPath = ""
			case "file":
				if err := os.Mkdir(s.UnifiedFilePath, 0700); err != nil {
					t.Fatal(err)
				}
			case "keyring":
				keyring.MockInitWithError(errors.New("unavailable"))
			}
			if report := s.Write(next); report.OK() || report.Error() == nil {
				t.Errorf("reported successful activation: %+v", report)
			}
			if failure == "create flag" {
				if got, err := os.ReadFile(s.UnifiedFilePath); err != nil || string(got) != "previous file" {
					t.Errorf("failed to restore target file: %v", err)
				}
				if got, err := keyring.Get(s.Service, s.UnifiedUser); err != nil || got != "previous key" {
					t.Errorf("failed to restore target key: %v", err)
				}
			}
			if got, err := s.Read(); err != nil || got.Unified != (failure == "remove flag") || !bytes.Equal(got.Raw, old) {
				t.Errorf("lost previously selected credential: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, old) {
				t.Errorf("lost original file: %v", err)
			}
			if failure != "keyring" {
				if got, err := keyring.Get(s.Service, user); err != nil || got != string(old) {
					t.Errorf("lost original keyring: %v", err)
				}
			}
		})
	}
}

func TestHealMirrorKeepsFileWhenKeyringIsUnreadable(t *testing.T) {
	s := mirrorFixture(t)
	keyring.MockInitWithError(os.ErrPermission)
	raw := []byte(`{"token":{"refresh_token":"selected"}}`)
	if err := os.WriteFile(s.FilePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := s.HealMirror(); ok || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("inaccessible keyring: %v, %v", ok, err)
	}
	if got, err := os.ReadFile(s.FilePath); err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("lost file: %v", err)
	}
}

func TestUnreadableSelectorPreservesBothSlots(t *testing.T) {
	s := mirrorFixture(t)
	s.UnifiedFlagPath = filepath.Join(s.FilePath, "flag")
	legacy := []byte(`{"token":{"refresh_token":"legacy"}}`)
	unified := []byte(`{"token":{"refresh_token":"unified"}}`)
	if err := os.WriteFile(s.FilePath, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.UnifiedFilePath, unified, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.UnifiedFlagPath); errors.Is(err, os.ErrNotExist) {
		t.Skip("OS reports invalid directory as absent")
	}
	if healed, _, err := s.HealMirror(); healed || err == nil {
		t.Error("repaired a slot without knowing the selection")
	}
	if report := s.Write([]byte(`{"token":{"refresh_token":"replacement"}}`)); report.OK() || report.Error() == nil {
		t.Error("switch succeeded with unreadable selector")
	}
	for path, want := range map[string][]byte{s.FilePath: legacy, s.UnifiedFilePath: unified} {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("lost %s: %v", path, err)
		}
	}
}

func TestWriteKeyringOnly(t *testing.T) {
	s := mirrorFixture(t)
	s.FilePath = ""
	raw := []byte(`{"token":{"refresh_token":"selected"}}`)
	if r := s.Write(raw); !r.OK() || r.Error() != nil || len(r.Written) != 1 || r.Written[0] != SourceKeyring {
		t.Fatalf("keyring only: %+v", r)
	}
	s.NoKeyring = true
	if r := s.Write(raw); r.OK() || r.Error() == nil {
		t.Fatal("no destination should fail")
	}
}

func TestFileStorageRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "antigravity-oauth-token")
	storage := &Storage{Service: "test", User: "test", FilePath: path, NoKeyring: true}
	raw := makeTokenFile(t, "user@example.com", "subject-1", "refresh-1", time.Now().Add(time.Hour).Format(time.RFC3339Nano))

	report := storage.Write(raw)
	if !report.OK() {
		t.Fatalf("Write failed: %v", report.Error())
	}
	if len(report.Written) != 1 || report.Written[0] != SourceFile {
		t.Fatalf("written = %v", report.Written)
	}

	read, err := storage.Read()
	if err != nil {
		t.Fatal(err)
	}
	if read.Source != SourceFile {
		t.Errorf("source = %s", read.Source)
	}
	if string(read.Raw) != string(raw) {
		t.Error("round trip content mismatch")
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("permissions = %o", info.Mode().Perm())
		}
	}

	if err := storage.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Read(); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("expected ErrNoCredentials, got %v", err)
	}
}

func TestStorageBacksUpChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	backups := backup.New(filepath.Join(dir, "backups"))
	storage := &Storage{FilePath: path, NoKeyring: true, Backup: backups}
	expiry := time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	first := makeTokenFile(t, "first@example.com", "subject-1", "refresh-1", expiry)
	second := makeTokenFile(t, "second@example.com", "subject-2", "refresh-2", expiry)

	if report := storage.Write(first); !report.OK() {
		t.Fatalf("first write failed: %v", report.Error())
	}
	if report := storage.Write(second); !report.OK() {
		t.Fatalf("second write failed: %v", report.Error())
	}
	managed, err := backups.Managed(backup.Active)
	if err != nil {
		t.Fatal(err)
	}
	if len(managed) != 1 {
		t.Fatalf("backups = %d, want 1", len(managed))
	}
	backedUp, err := os.ReadFile(managed[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(backedUp, first) {
		t.Error("backup does not contain the previous credential")
	}

	if report := storage.Write(second); !report.OK() {
		t.Fatalf("idempotent write failed: %v", report.Error())
	}
	managed, err = backups.Managed(backup.Active)
	if err != nil {
		t.Fatal(err)
	}
	if len(managed) != 1 {
		t.Errorf("identical write created a backup: %d", len(managed))
	}

	if err := storage.Delete(); err != nil {
		t.Fatal(err)
	}
	managed, err = backups.Managed(backup.Active)
	if err != nil {
		t.Fatal(err)
	}
	if len(managed) != 2 {
		t.Errorf("backups after delete = %d, want 2", len(managed))
	}
}

func TestBackupFailureStopsWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	backupPath := filepath.Join(dir, "backups")
	if err := os.WriteFile(backupPath, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	storage := &Storage{FilePath: path, NoKeyring: true, Backup: backup.New(backupPath)}
	expiry := time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	first := makeTokenFile(t, "first@example.com", "subject-1", "refresh-1", expiry)
	second := makeTokenFile(t, "second@example.com", "subject-2", "refresh-2", expiry)

	if report := storage.Write(first); !report.OK() {
		t.Fatalf("first write failed: %v", report.Error())
	}
	report := storage.Write(second)
	if report.OK() {
		t.Fatal("expected backup failure")
	}
	if !errors.Is(report.Error(), ErrBackup) {
		t.Fatalf("error = %v, want ErrBackup", report.Error())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, first) {
		t.Error("credential was overwritten despite backup failure")
	}
	if err := storage.Delete(); err == nil || !errors.Is(err, ErrBackup) {
		t.Errorf("delete error = %v, want ErrBackup", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("credential was deleted despite backup failure: %v", err)
	}
}

func TestWriteRejectsInvalidDocument(t *testing.T) {
	storage := &Storage{FilePath: filepath.Join(t.TempDir(), "token"), NoKeyring: true}
	report := storage.Write([]byte("not json"))
	if report.OK() {
		t.Error("expected write to fail")
	}
	if _, err := os.Stat(storage.FilePath); !errors.Is(err, os.ErrNotExist) {
		t.Error("invalid document must not be written")
	}
}

func TestReadRejectsCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	storage := &Storage{FilePath: path, NoKeyring: true}
	if _, err := storage.Read(); err == nil {
		t.Fatal("expected corrupt credential error")
	}
}

func TestKeyringAvailableHonorsNoKeyring(t *testing.T) {
	storage := &Storage{NoKeyring: true}
	if storage.KeyringAvailable() {
		t.Error("expected keyring to be disabled")
	}
}

// TestKeyringRoundTrip is opt-in because it writes to the real OS keyring. It
// uses a throwaway service name and never touches agy's own entry.
func TestKeyringRoundTrip(t *testing.T) {
	if os.Getenv("AGY_AUTH_KEYRING_TEST") != "1" {
		t.Skip("set AGY_AUTH_KEYRING_TEST=1 to exercise the OS keyring")
	}
	storage := &Storage{
		Service:  "agy-auth-selftest",
		User:     "selftest",
		FilePath: filepath.Join(t.TempDir(), "token"),
	}
	if !storage.KeyringAvailable() {
		t.Skip("OS keyring unavailable")
	}
	raw := makeTokenFile(t, "test@example.com", "subject-test", "refresh-test", time.Now().Add(time.Hour).Format(time.RFC3339Nano))
	report := storage.Write(raw)
	if !report.OK() {
		t.Fatalf("Write: %v", report.Error())
	}
	hasKeyring := false
	for _, source := range report.Written {
		if source == SourceKeyring {
			hasKeyring = true
		}
	}
	if !hasKeyring {
		t.Fatalf("keyring write failed: %v", report.Error())
	}
	read, err := storage.Read()
	if err != nil {
		t.Fatal(err)
	}
	if read.Source != SourceKeyring {
		t.Errorf("source = %s", read.Source)
	}
	if string(read.Raw) != string(raw) {
		t.Error("keyring round trip mismatch")
	}
	if err := storage.Delete(); err != nil {
		t.Fatal(err)
	}
	if err := storage.Delete(); err != nil && !errors.Is(err, ErrNoCredentials) {
		t.Errorf("second delete: %v", err)
	}
}

func makeUnifiedTokenFile(t *testing.T, email, subject, refresh, expiry string, unified bool) []byte {
	t.Helper()
	raw := makeTokenFile(t, email, subject, refresh, expiry)
	if !unified {
		return raw
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["unified"] = true
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStorageFollowsSessionFlag(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "antigravity-oauth-token")
	unifiedPath := legacyPath + "-unified"
	flagPath := filepath.Join(dir, "antigravity-unified-session")
	backups := backup.New(filepath.Join(dir, "backups"))
	storage := &Storage{
		Service:         "test",
		User:            "antigravity",
		FilePath:        legacyPath,
		UnifiedUser:     "antigravity-unified",
		UnifiedFilePath: unifiedPath,
		UnifiedFlagPath: flagPath,
		NoKeyring:       true,
		Backup:          backups,
	}

	expiry := time.Now().Add(time.Hour).Format(time.RFC3339Nano)
	freeUnified := makeUnifiedTokenFile(t, "fantasychen2016@example.com", "sub-free", "refresh-free-u", expiry, true)
	ultraLegacy := makeUnifiedTokenFile(t, "clfgame1@example.com", "sub-ultra", "refresh-ultra-l", expiry, false)
	ultraUnified := makeUnifiedTokenFile(t, "clfgame1@example.com", "sub-ultra", "refresh-ultra-u", expiry, true)

	if err := os.WriteFile(unifiedPath, freeUnified, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(flagPath, []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, ultraLegacy, 0o600); err != nil {
		t.Fatal(err)
	}

	// Read() must return the unified slot that agy 1.5.30 actually loads.
	read, err := storage.Read()
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if !read.Unified {
		t.Fatalf("expected Read() to select active unified slot")
	}
	tf, err := ParseTokenFile(read.Raw)
	if err != nil || tf.Email() != "fantasychen2016@example.com" {
		t.Fatalf("Read() email = %v, err = %v", tf, err)
	}

	if mirror := storage.InspectMirror(); !mirror.InSync || mirror.NeedsHeal || !mirror.UnifiedActive {
		t.Fatalf("expected only active slot inspected, got %+v", mirror)
	}
	if err := os.Remove(unifiedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.Read(); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("inactive slot was used, err=%v", err)
	}
	if err := os.WriteFile(unifiedPath, freeUnified, 0o600); err != nil {
		t.Fatal(err)
	}

	// Writing legacy token must clear the unified slot & flag and back up freeUnified.
	if rep := storage.Write(ultraLegacy); !rep.OK() {
		t.Fatalf("Write legacy failed: %v", rep.Error())
	}
	if storage.UnifiedFlagActive() {
		t.Fatalf("expected unified flag to be removed when writing non-unified token")
	}
	if _, err := os.Stat(unifiedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unified token file removed, stat err = %v", err)
	}
	read, err = storage.Read()
	if err != nil || read.Unified {
		t.Fatalf("Read after legacy write: unified=%v err=%v", read.Unified, err)
	}
	if got, _ := ParseTokenFile(read.Raw); got.Email() != "clfgame1@example.com" {
		t.Fatalf("Read after legacy write email = %q", got.Email())
	}
	if after := storage.InspectMirror(); !after.InSync || after.NeedsHeal {
		t.Fatalf("expected clean legacy mirror, got %+v", after)
	}
	managed, err := backups.Managed(backup.Active)
	if err != nil || len(managed) == 0 {
		t.Fatalf("expected displaced unified token backed up, count=%d err=%v", len(managed), err)
	}

	// Seed a stale cross-account legacy file, then write ultraUnified: must write unified slot,
	// create unified flag, and clean the cross-account legacy file.
	freeLegacy := makeUnifiedTokenFile(t, "fantasychen2016@example.com", "sub-free", "refresh-free-l", expiry, false)
	if err := os.WriteFile(legacyPath, freeLegacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if rep := storage.Write(ultraUnified); !rep.OK() || !rep.Unified {
		t.Fatalf("Write unified failed: %+v", rep)
	}
	if !storage.UnifiedFlagActive() {
		t.Fatalf("expected unified flag created")
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(flagPath); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("unified flag stat/perm = %v, %v", info, err)
		}
	}
	if _, err := os.Stat(legacyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale cross-account legacy file removed, err = %v", err)
	}
	if after := storage.InspectMirror(); !after.InSync || after.NeedsHeal || after.ActiveSlot != "unified" {
		t.Fatalf("expected clean unified mirror, got %+v", after)
	}

	if err := storage.Delete(); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if storage.UnifiedFlagActive() {
		t.Fatalf("expected unified flag deleted")
	}
	if _, err := storage.Read(); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("expected ErrNoCredentials after Delete, got %v", err)
	}
}
