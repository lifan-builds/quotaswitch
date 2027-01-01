// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package cli

import (
	"fmt"
	"time"

	"github.com/lifan-builds/quotaswitch/internal/registry"
)

const (
	defaultLiveIntervalSeconds = 60
	minLiveIntervalSeconds     = 5
	maxLiveIntervalSeconds     = 3600
	liveDefaultInterval        = time.Duration(defaultLiveIntervalSeconds) * time.Second
)

func (a *App) cmdConfig(args []string) int {
	fs := a.newFlagSet("ops config")
	interval := fs.Int("interval", defaultLiveIntervalSeconds, "live refresh interval in seconds (5-3600)")
	if ok, code := a.parseFlags(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		return a.usageFor("ops config", "config takes no positional arguments")
	}
	reg, err := a.Store.Load()
	if err != nil {
		return a.registryFailure(err, "could not read the account registry")
	}
	if fs.NFlag() == 0 {
		seconds := effectiveLiveIntervalSeconds(reg)
		if a.JSON {
			return a.okJSON(map[string]int{"live_interval_seconds": seconds})
		}
		fmt.Fprintf(a.Out, "Live refresh interval: %ds.\n", seconds)
		return 0
	}
	if *interval < minLiveIntervalSeconds || *interval > maxLiveIntervalSeconds {
		return a.usageFor("ops config", "live interval must be between %d and %d seconds", minLiveIntervalSeconds, maxLiveIntervalSeconds)
	}
	if reg.Config == nil {
		reg.Config = &registry.Config{}
	}
	reg.Config.LiveIntervalSeconds = *interval
	if reg.Accounts == nil {
		reg.Accounts = []registry.Account{}
	}
	if err := a.Store.Save(reg); err != nil {
		return a.registryFailure(err, "could not save the live interval")
	}
	if a.JSON {
		return a.okJSON(map[string]int{"live_interval_seconds": *interval})
	}
	fmt.Fprintf(a.Out, "Live refresh interval set to %ds.\n", *interval)
	return 0
}

func effectiveLiveIntervalSeconds(reg *registry.Registry) int {
	value := reg.LiveIntervalSeconds()
	if value < minLiveIntervalSeconds || value > maxLiveIntervalSeconds {
		return defaultLiveIntervalSeconds
	}
	return value
}

func (a *App) liveInterval() time.Duration {
	reg, err := a.Store.Load()
	if err != nil {
		return liveDefaultInterval
	}
	return time.Duration(effectiveLiveIntervalSeconds(reg)) * time.Second
}
