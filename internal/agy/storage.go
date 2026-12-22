// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package agy

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/backup"
	keyring "github.com/zalando/go-keyring"
)

const (
	KeyringService     = "gemini"
	KeyringUser        = "antigravity"
	KeyringUnifiedUser = "antigravity-unified"

	keyringTimeout = 5 * time.Second
)

var (
	ErrNoCredentials = errors.New("no Antigravity credentials found")
	ErrBackup        = errors.New("credential backup failed")
)

// Storage reads and writes the credential documents agy and Antigravity
// language_server use.
//
// Starting in agy 1.5.30, Antigravity uses slottedTokenStorage with two slots
// controlled by the sentinel file ~/.gemini/antigravity-unified-session:
//   - Unified slot (active when UnifiedFlagPath exists): keyring user
//     "antigravity-unified" and file "<token>-unified" ("unified": true).
//   - Legacy slot (active when UnifiedFlagPath is absent): keyring user
//     "antigravity" and file "<token>".
//
// QuotaSwitch mirrors writes across keyring and file within the active slot and
// clears or reconciles the inactive slot so CLI, Orca `agy acp`, Desktop, and
// QuotaSwitch never diverge on which account is active.
type Storage struct {
	Service         string
	User            string
	FilePath        string
	UnifiedUser     string
	UnifiedFilePath string
	UnifiedFlagPath string
	NoKeyring       bool
	Backup          *backup.Store
}

func DefaultStorage() *Storage {
	tokenFile := defaultTokenFilePath()
	return &Storage{
		Service:         KeyringService,
		User:            KeyringUser,
		FilePath:        tokenFile,
		UnifiedUser:     KeyringUnifiedUser,
		UnifiedFilePath: defaultUnifiedTokenFilePath(tokenFile),
		UnifiedFlagPath: defaultUnifiedFlagPath(),
		NoKeyring:       os.Getenv("QUOTASWITCH_STORAGE") == "file" || os.Getenv("AGY_AUTH_STORAGE") == "file",
	}
}

func defaultTokenFilePath() string {
	if override := os.Getenv("QUOTASWITCH_AGY_TOKEN_FILE"); override != "" {
		return override
	}
	if override := os.Getenv("AGY_AUTH_AGY_TOKEN_FILE"); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".gemini", "antigravity-cli", "antigravity-oauth-token")
	}
	return filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
}

func defaultUnifiedTokenFilePath(tokenFile string) string {
	if override := os.Getenv("QUOTASWITCH_AGY_UNIFIED_TOKEN_FILE"); override != "" {
		return override
	}
	if override := os.Getenv("AGY_AUTH_AGY_UNIFIED_TOKEN_FILE"); override != "" {
		return override
	}
	return tokenFile + "-unified"
}

func defaultUnifiedFlagPath() string {
	if override := os.Getenv("QUOTASWITCH_AGY_UNIFIED_FLAG"); override != "" {
		return override
	}
	if override := os.Getenv("AGY_AUTH_AGY_UNIFIED_FLAG"); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".gemini", "antigravity-unified-session")
	}
	return filepath.Join(home, ".gemini", "antigravity-unified-session")
}

func (s *Storage) unifiedConfigured() bool {
	return s.UnifiedFlagPath != "" || s.UnifiedFilePath != "" || s.UnifiedUser != ""
}

func (s *Storage) unifiedUser() string {
	if s.UnifiedUser != "" {
		return s.UnifiedUser
	}
	if s.User != "" {
		return s.User + "-unified"
	}
	return KeyringUnifiedUser
}

func (s *Storage) unifiedFilePath() string {
	if s.UnifiedFilePath != "" {
		return s.UnifiedFilePath
	}
	if s.FilePath != "" {
		return s.FilePath + "-unified"
	}
	return ""
}

// UnifiedFlagActive reports whether ~/.gemini/antigravity-unified-session exists,
// selecting agy 1.5.30+'s unified credential slot.
func (s *Storage) UnifiedFlagActive() bool {
	active, _ := s.unifiedFlag()
	return active
}

func (s *Storage) unifiedFlag() (bool, error) {
	if s.UnifiedFlagPath == "" {
		return false, nil
	}
	info, err := os.Stat(s.UnifiedFlagPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read unified flag: %w", err)
	}
	return !info.IsDir(), nil
}

type Source string

const (
	SourceKeyring Source = "keyring"
	SourceFile    Source = "file"
)

type ReadResult struct {
	Raw     []byte
	Source  Source
	Unified bool
}

func (s *Storage) Read() (ReadResult, error) {
	unified, err := s.unifiedFlag()
	if err != nil {
		return ReadResult{}, err
	}
	var keyringRaw, fileRaw []byte
	var keyringErr, fileErr error
	if unified {
		keyringRaw, fileRaw, keyringErr, fileErr = s.ReadUnifiedBoth()
	} else {
		keyringRaw, fileRaw, keyringErr, fileErr = s.ReadBoth()
	}

	if keyringErr == nil {
		if _, err := ParseTokenFile(keyringRaw); err == nil {
			return ReadResult{Raw: keyringRaw, Source: SourceKeyring, Unified: unified}, nil
		} else {
			keyringErr = fmt.Errorf("keyring credential is invalid: %w", err)
		}
	}
	if fileErr == nil {
		if _, err := ParseTokenFile(fileRaw); err == nil {
			return ReadResult{Raw: fileRaw, Source: SourceFile, Unified: unified}, nil
		} else {
			fileErr = fmt.Errorf("file credential is invalid: %w", err)
		}
	}
	if errors.Is(keyringErr, ErrNoCredentials) && errors.Is(fileErr, ErrNoCredentials) {
		return ReadResult{}, ErrNoCredentials
	}
	if keyringErr == nil || fileErr == nil {
		return ReadResult{}, fmt.Errorf("%w: credential stores are unreadable", ErrNoCredentials)
	}
	return ReadResult{}, fmt.Errorf("read credentials: keyring: %v; file: %v", keyringErr, fileErr)
}

// ReadBoth returns both legacy stores without choosing one.
func (s *Storage) ReadBoth() (keyringRaw, fileRaw []byte, keyringErr, fileErr error) {
	keyringRaw, keyringErr = s.readKeyringFor(s.User)
	fileRaw, fileErr = s.readFileAt(s.FilePath)
	return
}

// ReadUnifiedBoth returns both unified-slot stores without choosing one.
func (s *Storage) ReadUnifiedBoth() (keyringRaw, fileRaw []byte, keyringErr, fileErr error) {
	if !s.unifiedConfigured() {
		return nil, nil, ErrNoCredentials, ErrNoCredentials
	}
	keyringRaw, keyringErr = s.readKeyringFor(s.unifiedUser())
	fileRaw, fileErr = s.readFileAt(s.unifiedFilePath())
	return
}

// MirrorInspection describes the keyring and file selected by agy's session flag.
type MirrorInspection struct {
	State                            string
	InSync, NeedsHeal, UnifiedActive bool
	ActiveSlot                       string
}

func (s *Storage) InspectMirror() MirrorInspection {
	info, _ := s.inspectMirror()
	return info
}

// Repair only the missing or stale copy in the slot we inspected. The document's
// optional unified field is a hint for explicit switches, not a slot selector here.
func (s *Storage) inspectMirror() (MirrorInspection, func() error) {
	unified, err := s.unifiedFlag()
	if err != nil {
		return MirrorInspection{ActiveSlot: "unknown", State: "session flag unreadable"}, func() error { return err }
	}
	info := MirrorInspection{ActiveSlot: "legacy", UnifiedActive: unified}
	user, path := s.User, s.FilePath
	if info.UnifiedActive {
		info.ActiveSlot = "unified"
		user, path = s.unifiedUser(), s.unifiedFilePath()
	}
	keyRaw, keyReadErr := s.readKeyringFor(user)
	fileRaw, fileReadErr := s.readFileAt(path)
	key, keyErr := ParseTokenFile(keyRaw)
	file, fileErr := ParseTokenFile(fileRaw)
	switch {
	case keyErr == nil && fileErr == nil:
		info.InSync = key.Fingerprint() == file.Fingerprint()
		info.NeedsHeal = !info.InSync
		info.State = "in sync"
		if info.NeedsHeal {
			info.State = "keyring and file contain different credentials"
		}
	case keyErr == nil:
		info.State = "keyring only (file mirror missing)"
		info.NeedsHeal = path != ""
	case fileErr == nil:
		info.State = "file only (keyring unavailable or empty)"
		info.NeedsHeal = s.KeyringAvailable() && user != ""
		info.InSync = !info.NeedsHeal
	default:
		info.State = "no credentials"
	}
	if !info.NeedsHeal {
		return info, nil
	}
	return info, func() error {
		displaced, readErr := fileRaw, fileReadErr
		if keyErr != nil {
			displaced, readErr = keyRaw, keyReadErr
		}
		if readErr != nil && !errors.Is(readErr, ErrNoCredentials) {
			return fmt.Errorf("read mirror: %w", readErr)
		}
		if s.Backup != nil && len(displaced) > 0 {
			if err := s.Backup.Snapshot(backup.Active, displaced); err != nil {
				return fmt.Errorf("%w: %v", ErrBackup, err)
			}
		}
		if keyErr != nil {
			return s.writeKeyringFor(user, fileRaw)
		}
		return backup.WriteFileAtomic(path, keyRaw, 0o600)
	}
}

func (s *Storage) HealMirror() (bool, string, error) {
	mirror, repair := s.inspectMirror()
	if repair == nil {
		return false, "", nil
	}
	err := repair()
	return err == nil, mirror.State, err
}

type WriteReport struct {
	Written []Source
	Unified bool
	Errors  []error
}

func (r WriteReport) OK() bool { return len(r.Written) > 0 && len(r.Errors) == 0 }

func (r WriteReport) Error() error { return errors.Join(r.Errors...) }

func (s *Storage) Write(raw []byte) WriteReport {
	tf, err := ParseTokenFile(raw)
	if err != nil {
		return WriteReport{Errors: []error{err}}
	}
	report := WriteReport{Unified: tf.Unified && s.unifiedConfigured()}
	user, path := s.User, s.FilePath
	if report.Unified {
		if s.UnifiedFlagPath == "" {
			return WriteReport{Errors: []error{errors.New("unified flag path is missing")}}
		}
		user, path = s.unifiedUser(), s.unifiedFilePath()
	}
	useKeyring := s.KeyringAvailable() && user != ""
	if !useKeyring && path == "" {
		return WriteReport{Errors: []error{errors.New("no credential storage configured")}}
	}
	wasUnified, err := s.unifiedFlag()
	if err != nil {
		return WriteReport{Errors: []error{err}}
	}
	if err := s.snapshotCurrentExcept(raw); err != nil {
		return WriteReport{Errors: []error{fmt.Errorf("%w: %v", ErrBackup, err)}}
	}

	// Publish the selector last. Until then a failed write must leave the old
	// selection usable and restore any copies already replaced in the target.
	oldKey, keyErr := s.readKeyringFor(user)
	if keyErr != nil && !errors.Is(keyErr, ErrNoCredentials) {
		return WriteReport{Errors: []error{fmt.Errorf("read keyring: %w", keyErr)}}
	}
	oldFile, fileErr := s.readFileAt(path)
	if fileErr != nil && !errors.Is(fileErr, ErrNoCredentials) {
		return WriteReport{Errors: []error{fmt.Errorf("read file: %w", fileErr)}}
	}
	if path != "" {
		if err := backup.WriteFileAtomic(path, raw, 0o600); err != nil {
			return WriteReport{Errors: []error{fmt.Errorf("file: %w", err)}}
		}
		report.Written = append(report.Written, SourceFile)
	}
	rollback := func(cause error) WriteReport {
		var restoreErr error
		if path != "" {
			if fileErr == nil {
				restoreErr = backup.WriteFileAtomic(path, oldFile, 0o600)
			} else {
				restoreErr = os.Remove(path)
			}
		}
		return WriteReport{Errors: []error{errors.Join(cause, restoreErr)}}
	}
	if useKeyring {
		if err := s.writeKeyringFor(user, raw); err != nil {
			return rollback(fmt.Errorf("keyring: %w", err))
		}
		report.Written = append(report.Written, SourceKeyring)
	}
	if !s.unifiedConfigured() {
		return report
	}
	if report.Unified && !wasUnified {
		err = backup.WriteFileAtomic(s.UnifiedFlagPath, nil, 0o600)
	} else if !report.Unified && wasUnified {
		err = os.Remove(s.UnifiedFlagPath)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		var restoreErr error
		if useKeyring {
			if keyErr == nil {
				restoreErr = s.writeKeyringFor(user, oldKey)
			} else {
				restoreErr = s.deleteKeyringFor(user)
			}
		}
		return rollback(errors.Join(fmt.Errorf("unified flag: %w", err), restoreErr))
	}
	if report.Unified {
		s.cleanCrossAccountLegacy(tf)
	} else {
		if useKeyring {
			_ = s.deleteKeyringFor(s.unifiedUser())
		}
		if uPath := s.unifiedFilePath(); uPath != "" {
			_ = os.Remove(uPath)
		}
	}
	return report
}

func (s *Storage) cleanCrossAccountLegacy(target *TokenFile) {
	lKeyRaw, lFileRaw, lKeyErr, lFileErr := s.ReadBoth()
	if lKeyErr == nil && len(lKeyRaw) > 0 {
		if lTok, err := ParseTokenFile(lKeyRaw); err != nil || !target.SameAccount(lTok) {
			_ = s.deleteKeyringFor(s.User)
		}
	}
	if lFileErr == nil && len(lFileRaw) > 0 {
		if lTok, err := ParseTokenFile(lFileRaw); err != nil || !target.SameAccount(lTok) {
			_ = os.Remove(s.FilePath)
		}
	}
}

func (s *Storage) SnapshotCurrent() error {
	return s.snapshotCurrentExcept(nil)
}

func (s *Storage) snapshotCurrentExcept(newRaw []byte) error {
	if s.Backup == nil {
		return nil
	}
	keyringRaw, fileRaw, keyErr, fileErr := s.ReadBoth()
	candidates := [][]byte{keyringRaw, fileRaw}
	readErrors := []error{keyErr, fileErr}
	if s.unifiedConfigured() {
		uKeyRaw, uFileRaw, uKeyErr, uFileErr := s.ReadUnifiedBoth()
		candidates = append(candidates, uKeyRaw, uFileRaw)
		readErrors = append(readErrors, uKeyErr, uFileErr)
	}
	for _, err := range readErrors {
		if err != nil && !errors.Is(err, ErrNoCredentials) {
			return err
		}
	}
	seen := make([][]byte, 0, len(candidates))
	for _, current := range candidates {
		if len(current) == 0 || (newRaw != nil && bytes.Equal(current, newRaw)) {
			continue
		}
		dup := false
		for _, prev := range seen {
			if bytes.Equal(prev, current) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if _, err := ParseTokenFile(current); err != nil {
			continue
		}
		if err := s.Backup.Snapshot(backup.Active, current); err != nil {
			return err
		}
		seen = append(seen, current)
	}
	return nil
}

func (s *Storage) Delete() error {
	if err := s.snapshotCurrentExcept(nil); err != nil {
		return fmt.Errorf("%w: %v", ErrBackup, err)
	}
	var errs []error
	if err := s.deleteKeyringFor(s.User); err != nil && !errors.Is(err, ErrNoCredentials) {
		errs = append(errs, fmt.Errorf("keyring: %w", err))
	}
	if s.FilePath != "" {
		if err := os.Remove(s.FilePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("file: %w", err))
		}
	}
	if s.unifiedConfigured() {
		if s.UnifiedFlagPath != "" {
			if err := os.Remove(s.UnifiedFlagPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("unified flag: %w", err))
			}
		}
		if err := s.deleteKeyringFor(s.unifiedUser()); err != nil && !errors.Is(err, ErrNoCredentials) {
			errs = append(errs, fmt.Errorf("unified keyring: %w", err))
		}
		if uPath := s.unifiedFilePath(); uPath != "" {
			if err := os.Remove(uPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("unified file: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Storage) KeyringAvailable() bool {
	if s.NoKeyring {
		return false
	}
	if runtime.GOOS == "linux" && os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" && os.Getenv("XDG_RUNTIME_DIR") == "" {
		return false
	}
	return true
}

func (s *Storage) readKeyringFor(user string) ([]byte, error) {
	if !s.KeyringAvailable() || user == "" {
		return nil, ErrNoCredentials
	}
	value, err := keyringGet(s.Service, user)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, ErrNoCredentials
		}
		return nil, err
	}
	return []byte(value), nil
}

func (s *Storage) writeKeyringFor(user string, raw []byte) error {
	if !s.KeyringAvailable() {
		return errors.New("OS keyring unavailable")
	}
	return keyringSet(s.Service, user, string(raw))
}

func (s *Storage) deleteKeyringFor(user string) error {
	if !s.KeyringAvailable() || user == "" {
		return ErrNoCredentials
	}
	err := keyringDelete(s.Service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return ErrNoCredentials
	}
	return err
}

func (s *Storage) readFileAt(path string) ([]byte, error) {
	if path == "" {
		return nil, ErrNoCredentials
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoCredentials
	}
	return raw, err
}

type keyringResult struct {
	value string
	err   error
}

func keyringGet(service, user string) (string, error) {
	ch := make(chan keyringResult, 1)
	go func() {
		value, err := keyring.Get(service, user)
		ch <- keyringResult{value: value, err: err}
	}()
	select {
	case result := <-ch:
		return result.value, result.err
	case <-time.After(keyringTimeout):
		return "", errors.New("OS keyring timed out")
	}
}

func keyringSet(service, user, secret string) error {
	ch := make(chan error, 1)
	go func() { ch <- keyring.Set(service, user, secret) }()
	select {
	case err := <-ch:
		return err
	case <-time.After(keyringTimeout):
		return errors.New("OS keyring timed out")
	}
}

func keyringDelete(service, user string) error {
	ch := make(chan error, 1)
	go func() { ch <- keyring.Delete(service, user) }()
	select {
	case err := <-ch:
		return err
	case <-time.After(keyringTimeout):
		return errors.New("OS keyring timed out")
	}
}
