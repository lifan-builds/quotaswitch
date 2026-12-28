// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/agy"
	"github.com/lifan-builds/quotaswitch/internal/codex"
	"github.com/lifan-builds/quotaswitch/internal/usage"
)

const usageFetchTimeout = 30 * time.Second
const usageWorkers = 8

type usageRowResult struct {
	snapshot usage.Snapshot
	detail   *usage.Detail
	groups   *usage.Groups
	err      error
}

type usageFetcher func(ctx context.Context, key string, token *agy.TokenFile) usageRowResult

func (a *App) quotaContext(ctx context.Context, model string) context.Context {
	if model = strings.TrimSpace(model); model != "" {
		return usage.WithModel(ctx, model, "explicit")
	}
	var dir string
	if a.Desktop != nil {
		dir = a.Desktop.ConfigDir
	}
	if spec, _ := detectActiveModelSpecAndGroup(dir, a.AntigravityDataDir); spec.BaseModel != "" {
		return usage.WithModel(ctx, spec.BaseModel, "active")
	}
	return ctx
}

func (a *App) enrichUsage(rows []accountRow, model string) map[string]int {
	if a.Usage == nil {
		return nil
	}
	return a.enrichRows(rows, model, func(ctx context.Context, key string, token *agy.TokenFile) usageRowResult {
		snapshot, err := a.Usage.Fetch(ctx, key, token)
		return usageRowResult{snapshot: snapshot, err: err}
	})
}

func (a *App) enrichUsageFull(rows []accountRow, model string) map[string]int {
	if a.UsageFull == nil {
		return a.enrichUsage(rows, model)
	}
	return a.enrichRows(rows, model, func(ctx context.Context, key string, token *agy.TokenFile) usageRowResult {
		full, err := a.UsageFull.FetchFull(ctx, key, token)
		result := usageRowResult{snapshot: full.Snapshot, err: err}
		if result.err == nil {
			result.err = full.Err
		}
		if len(full.Detail.Buckets) > 0 {
			detail := full.Detail
			result.detail = &detail
		}
		if full.Groups.Sample != nil || len(full.Groups.Groups) > 0 {
			groups := full.Groups
			result.groups = &groups
		}
		if err == nil && !full.Snapshot.Stale && !full.Groups.Stale && result.groups != nil && !errors.Is(result.err, usage.ErrForbidden) {
			result.err = nil
		}
		return result
	})
}

func (a *App) enrichRows(rows []accountRow, model string, fetch usageFetcher) map[string]int {
	if fetch == nil || len(rows) == 0 {
		return nil
	}
	type job struct {
		index int
		key   string
		token *agy.TokenFile
	}
	jobs := make([]job, 0, len(rows))
	for i := range rows {
		if rows[i].token == nil {
			continue
		}
		jobs = append(jobs, job{index: i, key: usageKey(rows[i]), token: rows[i].token})
	}
	if len(jobs) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(a.quotaContext(context.Background(), model), usageFetchTimeout)
	defer cancel()
	queue := make(chan job)
	var wait sync.WaitGroup
	var mu sync.Mutex
	failures := map[string]int{}
	workers := usageWorkers
	if len(jobs) < workers {
		workers = len(jobs)
	}
	for i := 0; i < workers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for job := range queue {
				result := fetch(ctx, job.key, job.token)
				if result.snapshot.Plan != "" {
					rows[job.index].Plan = result.snapshot.Plan
				}
				if result.snapshot.Sample != nil || result.snapshot.FiveHour != nil || result.snapshot.Weekly != nil || len(result.snapshot.Groups) > 0 {
					value := result.snapshot
					rows[job.index].Usage = &value
				}
				if result.detail != nil {
					rows[job.index].detail = result.detail
				}
				if result.groups != nil {
					rows[job.index].groups = result.groups
				}
				if result.err != nil {
					code := usage.ShortError(result.err)
					rows[job.index].UsageError = code
					checked := a.now().UTC()
					status, reason, retryAt := codex.AuthStatusForErrorAt(result.err, checked)
					rows[job.index].AuthStatus = status
					rows[job.index].AuthReason = reason
					rows[job.index].AuthCheckedAt = &checked
					rows[job.index].AuthRetryAt = retryAt
					mu.Lock()
					failures[code]++
					mu.Unlock()
					continue
				}
				rows[job.index].UsageError = ""
				checked := a.now().UTC()
				rows[job.index].AuthCheckedAt = &checked
				rows[job.index].AuthRetryAt = nil
				exhausted := false
				if min, ok := result.snapshot.PrimaryHeadroom(); ok {
					exhausted = min == 0
				} else {
					exhausted = (result.snapshot.FiveHour != nil && result.snapshot.FiveHour.RemainingPercent == 0) ||
						(result.snapshot.Weekly != nil && result.snapshot.Weekly.RemainingPercent == 0)
				}
				if exhausted {
					rows[job.index].AuthStatus = codex.AuthStatusQuotaExhausted
					rows[job.index].AuthReason = "OAuth healthy; quota exhausted"
				} else {
					rows[job.index].AuthStatus = codex.AuthStatusValid
					rows[job.index].AuthReason = "OAuth healthy"
				}
			}
		}()
	}
	for _, job := range jobs {
		queue <- job
	}
	close(queue)
	wait.Wait()
	return failures
}

func usageKey(row accountRow) string {
	if row.ID != "" {
		return row.ID
	}
	if row.token != nil {
		return "fp:" + row.token.Fingerprint()
	}
	return ""
}

func (a *App) warnUsageFailures(failures map[string]int) {
	if len(failures) == 0 {
		return
	}
	codes := make([]string, 0, len(failures))
	total := 0
	for code, count := range failures {
		codes = append(codes, code)
		total += count
	}
	sort.Strings(codes)
	parts := make([]string, 0, len(codes))
	for _, code := range codes {
		parts = append(parts, fmt.Sprintf("%s (%d)", code, failures[code]))
	}
	a.warn("quota lookup failed for %d account(s): %s", total, strings.Join(parts, ", "))
}
