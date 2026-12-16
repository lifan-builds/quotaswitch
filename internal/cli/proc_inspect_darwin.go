// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func listHostAgyPsEntries() ([]parsedPsEntry, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	var entries []parsedPsEntry
	for _, p := range procs {
		if unix.ByteSliceToString(p.Proc.P_comm[:]) != "agy" {
			continue
		}
		pid := int(p.Proc.P_pid)
		args, err := exec.Command("ps", "-ww", "-p", strconv.Itoa(pid), "-o", "args=").Output()
		if err != nil {
			continue
		}
		entries = append(entries, parsedPsEntry{pid, time.Unix(p.Proc.P_starttime.Unix()), strings.TrimSpace(string(args))})
	}
	return entries, nil
}
