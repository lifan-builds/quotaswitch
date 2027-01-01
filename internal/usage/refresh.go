// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package usage

import "sync"

// Each daemon owns its own counters. Only the quota clients record calls.
// A transport retry inside a single Client.Do is not a new provider attempt.
type RefreshCount struct {
	Attempts uint64 `json:"attempts"`
	Failed   uint64 `json:"failed"`
}

type RefreshKind uint8

const (
	CodexUsage RefreshKind = iota
	CodexResets
	agyStatus
	agySummary
	agyDetail
)

var refreshLabels = [...]string{"codex_usage", "codex_reset_credits", "agy_status", "agy_summary", "agy_detail"}
var refresh struct {
	sync.Mutex
	counts [len(refreshLabels)]RefreshCount
}

func (k RefreshKind) Record(err error) {
	refresh.Lock()
	defer refresh.Unlock()
	refresh.counts[k].Attempts++
	if err != nil {
		refresh.counts[k].Failed++
	}
}

func RefreshSnapshot() map[string]RefreshCount {
	refresh.Lock()
	counts := refresh.counts
	refresh.Unlock()
	out := make(map[string]RefreshCount, len(refreshLabels))
	for i, name := range refreshLabels {
		out[name] = counts[i]
	}
	return out
}
