// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/lifan-builds/quotaswitch/internal/backup"
)

const serviceLogLimit = 8 << 20

type serviceLog struct {
	mu   sync.Mutex
	file *os.File
	path string
}

func (a *App) rotateServiceLogs(role string) {
	for suffix, stream := range map[string]*io.Writer{".log": &a.Out, ".err.log": &a.Err} {
		file, ok := (*stream).(*os.File)
		if !ok {
			continue
		}
		path := filepath.Join(a.Store.Dir, role+suffix)
		dst, err := os.Stat(path)
		if err != nil || !dst.Mode().IsRegular() {
			continue
		}
		if info, err := file.Stat(); err == nil && os.SameFile(info, dst) {
			*stream = &serviceLog{file: file, path: path}
		}
	}
}

// Keep launchd's descriptor open. Copy the bounded tail, then truncate in place.
func (l *serviceLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	info, err := l.file.Stat()
	if err != nil {
		return 0, err
	}
	n := len(p)
	if n > serviceLogLimit {
		p = p[n-serviceLogLimit:]
	}
	if info.Size()+int64(len(p)) > serviceLogLimit {
		src, err := os.Open(l.path)
		if err != nil {
			return 0, err
		}
		tail := make([]byte, min(info.Size(), serviceLogLimit))
		_, err = src.ReadAt(tail, info.Size()-int64(len(tail)))
		src.Close()
		if err != nil {
			return 0, err
		}
		if err := backup.WriteFileAtomic(l.path+".1", tail, 0600); err != nil {
			return 0, err
		}
		if err := l.file.Truncate(0); err != nil {
			return 0, err
		}
		if _, err := l.file.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
	}
	written, err := l.file.Write(p)
	return n - len(p) + written, err
}
