// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

//go:build windows

package cli

import "errors"

func terminateProcessGracefully(_ int) error {
	return errors.New("graceful agy acp process recovery is not supported on Windows")
}
