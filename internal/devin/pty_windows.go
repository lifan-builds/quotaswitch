// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

//go:build windows

package devin

import "context"

func (r DefaultRunner) UsageOutput(_ context.Context, _ string) (string, error) {
	return "", ErrPTYUnsupported
}
