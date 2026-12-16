// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"os"
	"strconv"
	"strings"
	"time"
)

func listHostAgyPsEntries() ([]parsedPsEntry, error) {
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil, err
	}
	_, raw, _ := strings.Cut(string(stat), "\nbtime ")
	boot, _, _ := strings.Cut(raw, "\n")
	seconds, err := strconv.ParseInt(boot, 10, 64)
	if err != nil {
		return nil, err
	}
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var entries []parsedPsEntry
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil {
			continue
		}
		base := "/proc/" + p.Name()
		stat, err := os.ReadFile(base + "/stat")
		if err != nil {
			continue
		}
		_, rest, ok := strings.Cut(string(stat), " (agy) ")
		fields := strings.Fields(rest)
		if !ok || len(fields) < 20 {
			continue
		}
		// Field 22 counts USER_HZ ticks since boot (100 Hz on amd64 and arm64).
		ticks, err := strconv.ParseInt(fields[19], 10, 64)
		if err != nil {
			continue
		}
		args, err := os.ReadFile(base + "/cmdline")
		if err != nil {
			continue
		}
		entries = append(entries, parsedPsEntry{pid, time.Unix(seconds, ticks*int64(10*time.Millisecond)), strings.ReplaceAll(string(args), "\x00", " ")})
	}
	return entries, nil
}
