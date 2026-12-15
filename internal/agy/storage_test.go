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
)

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

func TestSlottedStorageUnifiedAndLegacySplitBrain(t *testing.T) {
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

	// Reproduce Dec 14 split-brain: unified slot holds freeUnified + sentinel flag,
	// while legacy file holds ultraLegacy.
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

	// InspectMirror must report split-brain between unified and legacy slots.
	mirror := storage.InspectMirror()
	if !mirror.SplitBrain || !mirror.NeedsHeal || !mirror.UnifiedActive {
		t.Fatalf("expected SplitBrain + NeedsHeal, got %+v", mirror)
	}
	if mirror.UnifiedEmail != "fantasychen2016@example.com" || mirror.LegacyEmail != "clfgame1@example.com" {
		t.Fatalf("unexpected mirror emails: %+v", mirror)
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
	if after := storage.InspectMirror(); !after.InSync || after.NeedsHeal || after.SplitBrain {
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
	if after := storage.InspectMirror(); !after.InSync || after.NeedsHeal || after.SplitBrain || after.ActiveSlot != "unified" {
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
