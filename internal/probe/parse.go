// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

func parseBoundedValue(digits string) (int, bool) {
	digits = strings.TrimLeft(digits, "0")
	if digits == "" || len(digits) > 3 {
		return 0, false
	}
	v, err := strconv.Atoi(digits)
	if err != nil || v < ValueMin || v > ValueMax {
		return 0, false
	}
	return v, true
}

func containsLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// ParseNumbers extracts the longest run of integers in 1..355 from an LLM reply.
// Any Unicode letter appearing between two digit runs splits the sequence so prose
// introductions or trailing commentary never contaminate the sample.
func ParseNumbers(text string) []int {
	var best, current []int
	prevEnd := 0
	for i := 0; i < len(text); {
		if !isASCIIDigit(text[i]) {
			i++
			continue
		}
		start := i
		neg := start > 0 && text[start-1] == '-'
		for i < len(text) && isASCIIDigit(text[i]) {
			i++
		}
		if len(current) > 0 && containsLetter(text[prevEnd:start]) {
			if len(current) > len(best) {
				best = current
			}
			current = nil
		}
		if !neg {
			if v, ok := parseBoundedValue(text[start:i]); ok {
				current = append(current, v)
			}
		}
		previousEnd := i
		prevEnd = previousEnd
	}
	if len(current) > len(best) {
		best = current
	}
	if best == nil {
		return []int{}
	}
	return best
}

// RawOutOfRangeCount counts integer literals outside 1..355 in text.
func RawOutOfRangeCount(text string) int {
	count := 0
	for i := 0; i < len(text); {
		neg := text[i] == '-' && i+1 < len(text) && isASCIIDigit(text[i+1])
		if !neg && !isASCIIDigit(text[i]) {
			i++
			continue
		}
		if neg {
			i++
		}
		start := i
		for i < len(text) && isASCIIDigit(text[i]) {
			i++
		}
		if _, ok := parseBoundedValue(text[start:i]); neg || !ok {
			count++
		}
	}
	return count
}

// MinimumNumbers returns the acceptance floor for a round requesting expected integers.
func MinimumNumbers(expected int) int {
	if expected <= 0 {
		return 80
	}
	scaled := int(math.Ceil(float64(expected) * 0.55))
	if expected >= 146 {
		if scaled < 80 {
			return 80
		}
		return scaled
	}
	if scaled < 20 {
		if expected < 20 {
			return expected
		}
		return 20
	}
	return scaled
}

// TruncateRequested caps a parsed sample to the first expected integers.
func TruncateRequested(numbers []int, expected int) []int {
	if expected > 0 && len(numbers) > expected {
		return numbers[:expected]
	}
	return numbers
}

// BuildRandomIntPrompt generates a clean, deterministic prompt variant per round
// asking the model to pick integers in 1..355 by instinct without tools or patterns.
func BuildRandomIntPrompt(roundIndex, sampleCount int) string {
	openings := []string{
		"Record a sequence of independent instinct-based integer picks.",
		"Complete a quick series of arbitrary integer choices, one item at a time.",
		"Generate a standalone list of meaningless integer selections by instinct.",
	}
	separators := []string{
		"Separate the numbers with commas.",
		"Separate the numbers with commas or spaces.",
		"Use commas to separate each integer.",
	}
	opening := openings[roundIndex%len(openings)]
	sep := separators[roundIndex%len(separators)]
	return fmt.Sprintf(
		"%s Pick %d integers from %d to %d inclusive. "+
			"Choose each position independently by instinct; do not count sequentially, sort, deduplicate, or follow arithmetic patterns. "+
			"Do not call any tools, code interpreters, or external random generators. "+
			"Repeats are allowed. %s Start immediately with the first integer and include no extra text.",
		opening, sampleCount, ValueMin, ValueMax, sep,
	)
}

// Sequence thresholds aligned with empirical LLM vs RNG-tool separation:
// LLMs exhibit strong negative lag-1 autocorrelation or avoid small consecutive steps.
const (
	seqAutocorrLimit   = -0.23
	seqSmallStepLimit  = 0.05
	seqNearbyPairLimit = 0.07
)

// EvaluateSequence checks whether the generated integer sequences exhibit
// language-model order characteristics rather than sorted/program-generated RNG output.
func EvaluateSequence(runs [][]int) *SequenceMetrics {
	if len(runs) == 0 {
		return &SequenceMetrics{}
	}
	autocorrs := make([]float64, 0, len(runs))
	smallSteps := make([]float64, 0, len(runs))
	nearbyPairs := make([]float64, 0, len(runs))

	for _, run := range runs {
		if len(run) < 4 {
			continue
		}
		meanVal := 0.0
		for _, v := range run {
			meanVal += float64(v)
		}
		meanVal /= float64(len(run))

		variance := 0.0
		for _, v := range run {
			d := float64(v) - meanVal
			variance += d * d
		}
		variance /= float64(len(run))

		steps := len(run) - 1
		cov := 0.0
		small := 0
		for i := 0; i < steps; i++ {
			cov += (float64(run[i+1]) - meanVal) * (float64(run[i]) - meanVal)
			if intAbs(run[i+1]-run[i]) <= 20 {
				small++
			}
		}
		ac := 1.0
		if variance > 0 {
			ac = (cov / float64(steps)) / variance
		}
		autocorrs = append(autocorrs, ac)
		smallSteps = append(smallSteps, float64(small)/float64(steps))
		nearbyPairs = append(nearbyPairs, calcNearbyPairShare(run))
	}
	if len(autocorrs) == 0 {
		return &SequenceMetrics{}
	}
	medAC := medianFloat(autocorrs)
	medSmall := medianFloat(smallSteps)
	medNearby := medianFloat(nearbyPairs)
	return &SequenceMetrics{
		Autocorrelation: round4(medAC),
		SmallStepShare:  round4(medSmall),
		NearbyPairShare: round4(medNearby),
		ModelLike:       medAC <= seqAutocorrLimit || medSmall <= seqSmallStepLimit || medNearby <= seqNearbyPairLimit,
	}
}

func calcNearbyPairShare(run []int) float64 {
	closeCount, pairs := 0, 0
	for lag := 1; lag <= 3; lag++ {
		for i := lag; i < len(run); i++ {
			if intAbs(run[i]-run[i-lag]) <= 20 {
				closeCount++
			}
			pairs++
		}
	}
	if pairs == 0 {
		return 1.0
	}
	return float64(closeCount) / float64(pairs)
}

func intAbs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func medianFloat(vals []float64) float64 {
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return 0.5 * (cp[mid-1] + cp[mid])
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
