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
	if s.UnifiedFlagPath == "" {
		return false
	}
	info, err := os.Stat(s.UnifiedFlagPath)
	return err == nil && !info.IsDir()
}

// UnifiedFlagModTime returns the modification time of the unified-session flag
// file, or the zero time when absent.
func (s *Storage) UnifiedFlagModTime() time.Time {
	if s.UnifiedFlagPath == "" {
		return time.Time{}
	}
	info, err := os.Stat(s.UnifiedFlagPath)
	if err != nil || info.IsDir() {
		return time.Time{}
	}
	return info.ModTime()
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
	if s.UnifiedFlagActive() {
		res, err := s.readSlot(true)
		if err == nil {
			return res, nil
		}
		legacyRes, legacyErr := s.readSlot(false)
		if legacyErr == nil {
			return legacyRes, nil
		}
		if errors.Is(err, ErrNoCredentials) && errors.Is(legacyErr, ErrNoCredentials) {
			return ReadResult{}, ErrNoCredentials
		}
		return ReadResult{}, err
	}

	res, err := s.readSlot(false)
	if err == nil {
		return res, nil
	}
	if errors.Is(err, ErrNoCredentials) && s.unifiedConfigured() {
		if uRes, uErr := s.readSlot(true); uErr == nil {
			return uRes, nil
		}
	}
	return ReadResult{}, err
}

func (s *Storage) readSlot(unified bool) (ReadResult, error) {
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

// MirrorInspection describes synchronization across keyring, file mirror, and
// agy 1.5.30+'s unified vs legacy credential slots.
type MirrorInspection struct {
	State         string
	InSync        bool
	NeedsHeal     bool
	UnifiedActive bool
	ActiveSlot    string
	UnifiedEmail  string
	LegacyEmail   string
	UnifiedRaw    []byte
	LegacyRaw     []byte
	SplitBrain    bool
}

// InspectMirror checks both the active slot's keyring/file mirror and whether
// unified vs legacy slots have drifted into split-brain state.
func (s *Storage) InspectMirror() MirrorInspection {
	lKeyRaw, lFileRaw, lKeyErr, lFileErr := s.ReadBoth()
	lKeyTok, lKeyOK := parseValidToken(lKeyRaw, lKeyErr)
	lFileTok, lFileOK := parseValidToken(lFileRaw, lFileErr)
	var legacyTok *TokenFile
	var legacyRaw []byte
	switch {
	case lKeyOK:
		legacyTok, legacyRaw = lKeyTok, lKeyRaw
	case lFileOK:
		legacyTok, legacyRaw = lFileTok, lFileRaw
	}

	var uKeyTok, uFileTok, unifiedTok *TokenFile
	var uKeyOK, uFileOK bool
	var unifiedRaw []byte
	unifiedActive := s.UnifiedFlagActive()
	if s.unifiedConfigured() {
		uKeyRaw, uFileRaw, uKeyErr, uFileErr := s.ReadUnifiedBoth()
		uKeyTok, uKeyOK = parseValidToken(uKeyRaw, uKeyErr)
		uFileTok, uFileOK = parseValidToken(uFileRaw, uFileErr)
		switch {
		case uKeyOK:
			unifiedTok, unifiedRaw = uKeyTok, uKeyRaw
		case uFileOK:
			unifiedTok, unifiedRaw = uFileTok, uFileRaw
		}
	}

	info := MirrorInspection{
		UnifiedActive: unifiedActive,
		ActiveSlot:    "legacy",
		UnifiedRaw:    unifiedRaw,
		LegacyRaw:     legacyRaw,
	}
	if unifiedTok != nil {
		info.UnifiedEmail = unifiedTok.Email()
	}
	if legacyTok != nil {
		info.LegacyEmail = legacyTok.Email()
	}

	if unifiedActive {
		info.ActiveSlot = "unified"
		if !uKeyOK && !uFileOK {
			info.SplitBrain = true
			info.NeedsHeal = legacyTok != nil || s.UnifiedFlagPath != ""
			if legacyTok != nil {
				info.State = fmt.Sprintf("split-brain: unified-session flag is set without unified credentials (legacy has %s)", labelOrUnknown(info.LegacyEmail))
			} else {
				info.State = "unified-session flag is set without credentials"
			}
			return info
		}
		if legacyTok != nil && !unifiedTok.SameAccount(legacyTok) {
			info.SplitBrain = true
			info.NeedsHeal = true
			info.State = fmt.Sprintf("split-brain: unified slot (%s) differs from legacy slot (%s)", labelOrUnknown(info.UnifiedEmail), labelOrUnknown(info.LegacyEmail))
			return info
		}
		switch {
		case uKeyOK && uFileOK:
			if uKeyTok.Fingerprint() == uFileTok.Fingerprint() {
				info.State = "in sync (unified)"
				info.InSync = true
				return info
			}
			info.State = "unified keyring and file contain different credentials (run status --fix or switch)"
			info.NeedsHeal = true
		case uKeyOK:
			info.State = "keyring only (unified file mirror missing)"
			info.NeedsHeal = s.unifiedFilePath() != ""
		case uFileOK:
			info.State = "file only (keyring unavailable or empty)"
			info.NeedsHeal = s.KeyringAvailable()
			info.InSync = !info.NeedsHeal
		}
		return info
	}

	// Legacy slot is active. Flag stale cross-account unified credentials too.
	staleUnified := unifiedTok != nil && (legacyTok == nil || !legacyTok.SameAccount(unifiedTok))
	switch {
	case lKeyOK && lFileOK:
		if lKeyTok.Fingerprint() == lFileTok.Fingerprint() {
			if staleUnified {
				info.State = fmt.Sprintf("in sync (stale unified slot for %s present)", labelOrUnknown(info.UnifiedEmail))
				info.NeedsHeal = true
				return info
			}
			info.State = "in sync"
			info.InSync = true
			return info
		}
		info.State = "keyring and file contain different credentials (run switch again)"
		info.NeedsHeal = true
	case lKeyOK:
		info.State = "keyring only (file mirror missing)"
		info.NeedsHeal = s.FilePath != "" || staleUnified
	case lFileOK:
		info.State = "file only (keyring unavailable or empty)"
		info.NeedsHeal = s.KeyringAvailable() || staleUnified
		info.InSync = !info.NeedsHeal
	default:
		if unifiedTok != nil {
			info.State = fmt.Sprintf("unified credential (%s) present without unified-session flag", labelOrUnknown(info.UnifiedEmail))
			info.NeedsHeal = true
			return info
		}
		info.State = "no credentials"
	}
	return info
}

func parseValidToken(raw []byte, err error) (*TokenFile, bool) {
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	tf, pErr := ParseTokenFile(raw)
	if pErr != nil {
		return nil, false
	}
	return tf, true
}

func labelOrUnknown(email string) string {
	if email == "" {
		return "unknown"
	}
	return email
}

type WriteReport struct {
	Written []Source
	Unified bool
	Errors  []error
}

func (r WriteReport) OK() bool { return len(r.Written) > 0 }

func (r WriteReport) Error() error {
	if len(r.Errors) == 0 {
		return nil
	}
	return errors.Join(r.Errors...)
}

func (s *Storage) Write(raw []byte) WriteReport {
	tf, err := ParseTokenFile(raw)
	if err != nil {
		return WriteReport{Errors: []error{err}}
	}
	if err := s.snapshotCurrentExcept(raw); err != nil {
		return WriteReport{Errors: []error{fmt.Errorf("%w: %v", ErrBackup, err)}}
	}

	if tf.Unified && s.unifiedConfigured() {
		report := WriteReport{Unified: true}
		if s.KeyringAvailable() {
			if err := s.writeKeyringFor(s.unifiedUser(), raw); err != nil {
				report.Errors = append(report.Errors, fmt.Errorf("keyring: %w", err))
			} else {
				report.Written = append(report.Written, SourceKeyring)
			}
		}
		if uPath := s.unifiedFilePath(); uPath != "" {
			if err := backup.WriteFileAtomic(uPath, raw, 0o600); err != nil {
				report.Errors = append(report.Errors, fmt.Errorf("file: %w", err))
			} else {
				report.Written = append(report.Written, SourceFile)
			}
		}
		if report.OK() {
			if s.UnifiedFlagPath != "" {
				if err := backup.WriteFileAtomic(s.UnifiedFlagPath, []byte{}, 0o600); err != nil {
					report.Errors = append(report.Errors, fmt.Errorf("unified flag: %w", err))
				}
			}
			s.cleanCrossAccountLegacy(tf)
		}
		return report
	}

	var report WriteReport
	if s.KeyringAvailable() {
		if err := s.writeKeyringFor(s.User, raw); err != nil {
			report.Errors = append(report.Errors, fmt.Errorf("keyring: %w", err))
		} else {
			report.Written = append(report.Written, SourceKeyring)
		}
	}
	if err := backup.WriteFileAtomic(s.FilePath, raw, 0o600); err != nil {
		report.Errors = append(report.Errors, fmt.Errorf("file: %w", err))
	} else {
		report.Written = append(report.Written, SourceFile)
	}
	if report.OK() && s.unifiedConfigured() {
		s.clearUnifiedSlot()
	}
	return report
}

func (s *Storage) clearUnifiedSlot() {
	if s.UnifiedFlagPath != "" {
		_ = os.Remove(s.UnifiedFlagPath)
	}
	if s.KeyringAvailable() {
		_ = s.deleteKeyringFor(s.unifiedUser())
	}
	if uPath := s.unifiedFilePath(); uPath != "" {
		_ = os.Remove(uPath)
	}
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
	keyringRaw, fileRaw, _, _ := s.ReadBoth()
	candidates := [][]byte{keyringRaw, fileRaw}
	if s.unifiedConfigured() {
		uKeyRaw, uFileRaw, _, _ := s.ReadUnifiedBoth()
		candidates = append(candidates, uKeyRaw, uFileRaw)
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
