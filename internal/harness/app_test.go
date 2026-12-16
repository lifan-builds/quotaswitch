// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors, including MIT-licensed agy-auth code by ahmad fikril (THIRD_PARTY_NOTICES.md). QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package harness

import "testing"

func TestParseProfile(t *testing.T) {
	cases := []struct {
		args    []string
		profile string
		ok      bool
	}{
		{nil, "fast", true},
		{[]string{"--profile", "full"}, "full", true},
		{[]string{"--profile=ci"}, "ci", true},
		{[]string{"--profile", "nope"}, "", false},
		{[]string{"--skip-tests"}, "", false},
		{[]string{"extra"}, "", false},
	}
	for _, test := range cases {
		profile, err := parseProfile(test.args)
		if test.ok && (err != nil || profile != test.profile) {
			t.Errorf("parseProfile(%v) = %q, %v", test.args, profile, err)
		}
		if !test.ok && err == nil {
			t.Errorf("parseProfile(%v) accepted invalid input", test.args)
		}
	}
}
