// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package backup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/filelock"
)

const Retention = 5

type Kind string

const (
	Active   Kind = "active"
	Registry Kind = "registry"
)

var managedPattern = regexp.MustCompile(`^(active|registry)-\d{8}T\d{6}\.\d{9}Z(-\d+)?\.json$`)

type Codec interface {
	Encode([]byte) ([]byte, error)
	Decode([]byte) ([]byte, error)
	IsEncrypted([]byte) bool
}

// Store manages timestamped credential and registry snapshots. Only names that
// match the managed pattern are ever pruned or removed.
type Store struct {
	Dir   string
	Codec Codec
	Now   func() time.Time
}

func (s *Store) SetCodec(codec Codec) {
	s.Codec = codec
}

func New(dir string) *Store {
	return &Store{Dir: dir}
}

func (s *Store) Snapshot(kind Kind, raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if err := s.ensureDir(); err != nil {
		return err
	}
	encoded := raw
	if kind == Active && s.Codec != nil {
		var err error
		encoded, err = s.Codec.Encode(raw)
		if err != nil {
			return err
		}
	}
	unlock, err := filelock.Acquire(filepath.Join(s.Dir, ".snapshots.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	existing, err := s.Managed(kind)
	if err != nil {
		return err
	}
	for _, path := range existing {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if kind == Active && s.Codec != nil {
			if decoded, err := s.Codec.Decode(data); err == nil {
				data = decoded
			}
		}
		if bytes.Equal(data, raw) {
			return nil
		}
	}

	stamp := s.now().UTC().Format("20060102T150405.000000000Z")
	base := fmt.Sprintf("%s-%s", kind, stamp)
	// Pruning can leave gaps at the beginning of the sequence. Reusing one
	// would make the newest snapshot the first candidate for removal.
	next := 0
	for _, path := range existing {
		if name, n := snapshotSequence(path); name == base {
			next = n + 1
			break
		}
	}
	path := filepath.Join(s.Dir, base+".json")
	for {
		if next > 0 {
			path = filepath.Join(s.Dir, fmt.Sprintf("%s-%d.json", base, next))
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		next++
	}
	if err := WriteFileAtomic(path, encoded, 0o600); err != nil {
		return err
	}
	_, err = s.Prune(kind, Retention, false)
	return err
}

// EncryptAll upgrades plaintext active-credential backups in place. Registry
// backups contain no credentials and are left alone.
func (s *Store) EncryptAll() error {
	if s.Codec == nil {
		return nil
	}
	paths, err := s.Managed(Active)
	if err != nil {
		return err
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if s.Codec.IsEncrypted(data) {
			continue
		}
		encoded, err := s.Codec.Encode(data)
		if err != nil {
			return err
		}
		if err := WriteFileAtomic(path, encoded, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func snapshotSequence(path string) (string, int) {
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	stamp, suffix, ok := strings.Cut(name, "Z-")
	if !ok {
		return name, 0
	}
	n, _ := strconv.Atoi(suffix)
	return stamp + "Z", n
}

// Managed returns managed backup paths for a kind, newest first.
func (s *Store) Managed(kind Kind) ([]string, error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	prefix := string(kind) + "-"
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) || !managedPattern.MatchString(entry.Name()) {
			continue
		}
		paths = append(paths, filepath.Join(s.Dir, entry.Name()))
	}
	sort.Slice(paths, func(i, j int) bool {
		a, x := snapshotSequence(paths[i])
		b, y := snapshotSequence(paths[j])
		if a == b {
			return x > y
		}
		return a > b
	})
	return paths, nil
}

// Prune removes managed backups beyond keep, newest first. It never touches
// unknown files and returns the basenames it removed (or would remove).
func (s *Store) Prune(kind Kind, keep int, dryRun bool) ([]string, error) {
	if keep < 1 {
		keep = Retention
	}
	paths, err := s.Managed(kind)
	if err != nil {
		return nil, err
	}
	if len(paths) <= keep {
		return nil, nil
	}
	removed := make([]string, 0, len(paths)-keep)
	var errs []error
	for _, path := range paths[keep:] {
		removed = append(removed, filepath.Base(path))
		if dryRun {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

func (s *Store) PruneAll(keep int, dryRun bool) ([]string, error) {
	var removed []string
	var errs []error
	for _, kind := range []Kind{Active, Registry} {
		names, err := s.Prune(kind, keep, dryRun)
		removed = append(removed, names...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}

func (s *Store) ensureDir() error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(s.Dir, 0o700)
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func isSafeNewParentDir(dir string) bool {
	cleaned := filepath.Clean(dir)
	if cleaned == "" || cleaned == "." || cleaned == ".." || cleaned == string(filepath.Separator) {
		return false
	}
	if vol := filepath.VolumeName(cleaned); vol != "" && cleaned == vol+string(filepath.Separator) {
		return false
	}
	if cleaned == filepath.Clean(os.TempDir()) {
		return false
	}
	if home, err := os.UserHomeDir(); err == nil && cleaned == filepath.Clean(home) {
		return false
	}
	return true
}

func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		_, statErr := os.Stat(dir)
		existed := statErr == nil
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if !existed && isSafeNewParentDir(dir) {
			if err := os.Chmod(dir, 0o700); err != nil {
				return err
			}
		}
	}
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return os.Chmod(path, mode)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".backup-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}
