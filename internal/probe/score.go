// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 lifan-builds and contributors. QuotaSwitch; Section 7 attribution terms in ATTRIBUTION.md.

package probe

import (
	"math"
	"sort"
)

const (
	smoothingAlpha = 0.5
	rangeBucketN   = 16
	digitBucketN   = 10
	softmaxTau     = 2.0
)

// CountIntegers builds a 355-bin histogram for values in 1..355.
func CountIntegers(runs [][]int) []int {
	counts := make([]int, Dimension)
	for _, run := range runs {
		for _, v := range run {
			if v >= ValueMin && v <= ValueMax {
				counts[v-ValueMin]++
			}
		}
	}
	return counts
}

// ExtractFeatures computes distribution statistics (entropy, 16 range buckets,
// final-digit frequencies, and top favorite integers) from a 1..355 histogram.
func ExtractFeatures(counts []int) *DistributionFeatures {
	total := 0
	unique := 0
	for _, c := range counts {
		if c > 0 {
			total += c
			unique++
		}
	}

	// Empirical Shannon entropy (bits) on raw observed counts.
	entropy := 0.0
	if total > 0 {
		ftotal := float64(total)
		for _, c := range counts {
			if c > 0 {
				p := float64(c) / ftotal
				entropy -= p * math.Log2(p)
			}
		}
	}

	rangeRaw := make([]float64, rangeBucketN)
	digitRaw := make([]float64, digitBucketN)
	for i, c := range counts {
		if c == 0 {
			continue
		}
		b := int(math.Floor(float64(i) / float64(Dimension) * float64(rangeBucketN)))
		if b >= rangeBucketN {
			b = rangeBucketN - 1
		}
		rangeRaw[b] += float64(c)
		digitRaw[(i+ValueMin)%digitBucketN] += float64(c)
	}
	rangeFreq := normalizeFreqs(rangeRaw)
	digitFreq := normalizeFreqs(digitRaw)

	// Top 5 favorite integers ranked by count (tie-break by value).
	type pair struct {
		val   int
		count int
	}
	pairs := make([]pair, 0, unique)
	for i, c := range counts {
		if c > 0 {
			pairs = append(pairs, pair{val: i + ValueMin, count: c})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].count != pairs[j].count {
			return pairs[i].count > pairs[j].count
		}
		return pairs[i].val < pairs[j].val
	})
	topN := min(5, len(pairs))
	favorites := make([]FavoriteInteger, topN)
	uniformExpected := float64(total) / float64(Dimension)
	for i := 0; i < topN; i++ {
		ratio := 0.0
		if uniformExpected > 0 {
			ratio = float64(pairs[i].count) / uniformExpected
		}
		favorites[i] = FavoriteInteger{
			Value: pairs[i].val,
			Count: pairs[i].count,
			Ratio: round4(ratio),
		}
	}

	return &DistributionFeatures{
		TotalNumbers:   total,
		UniqueNumbers:  unique,
		EntropyBits:    round4(entropy),
		MaxEntropyBits: round4(math.Log2(float64(Dimension))),
		RangeBuckets:   rangeFreq,
		FinalDigits:    digitFreq,
		TopFavorites:   favorites,
		Counts:         append([]int(nil), counts...),
	}
}

func normalizeFreqs(raw []float64) []float64 {
	sum := 0.0
	for _, v := range raw {
		sum += v
	}
	out := make([]float64, len(raw))
	if sum == 0 {
		return out
	}
	for i, v := range raw {
		out[i] = round4(v / sum)
	}
	return out
}

func smoothedProbs(counts []int) []float64 {
	total := smoothingAlpha * float64(Dimension)
	for _, c := range counts {
		total += float64(c)
	}
	probs := make([]float64, Dimension)
	for i, c := range counts {
		probs[i] = (float64(c) + smoothingAlpha) / total
	}
	return probs
}

func combinedFeatureVec(counts []int, probs []float64) []float64 {
	vec := make([]float64, 0, Dimension+rangeBucketN+digitBucketN)
	for _, p := range probs {
		vec = append(vec, math.Sqrt(p))
	}
	var rb [rangeBucketN]float64
	for i := range rb {
		rb[i] = smoothingAlpha
	}
	var db [digitBucketN]float64
	for i := range db {
		db[i] = smoothingAlpha
	}
	for i, c := range counts {
		b := int(math.Floor(float64(i) / float64(Dimension) * float64(rangeBucketN)))
		if b >= rangeBucketN {
			b = rangeBucketN - 1
		}
		rb[b] += float64(c)
		db[(i+ValueMin)%digitBucketN] += float64(c)
	}
	vec = appendSqrtNormalized(vec, rb[:])
	vec = appendSqrtNormalized(vec, db[:])
	return vec
}

func appendSqrtNormalized(dst, bins []float64) []float64 {
	sum := 0.0
	for _, v := range bins {
		sum += v
	}
	for _, v := range bins {
		dst = append(dst, math.Sqrt(v/sum))
	}
	return dst
}

// JSDivergence computes the base-2 Jensen-Shannon divergence in [0, 1].
func JSDivergence(p, q []float64) float64 {
	jsd := 0.0
	for i := range p {
		m := 0.5 * (p[i] + q[i])
		if p[i] > 0 {
			jsd += 0.5 * p[i] * math.Log2(p[i]/m)
		}
		if q[i] > 0 {
			jsd += 0.5 * q[i] * math.Log2(q[i]/m)
		}
	}
	if jsd < 0 {
		return 0
	}
	return jsd
}

// HellingerDistance computes sqrt(1 - sum(sqrt(p_i * q_i))) in [0, 1].
func HellingerDistance(p, q []float64) float64 {
	bc := 0.0
	for i := range p {
		bc += math.Sqrt(p[i] * q[i])
	}
	if bc >= 1.0 {
		return 0
	}
	return math.Sqrt(1.0 - bc)
}

// CosineDistance computes 1 - cos(a, b) in [0, 1].
func CosineDistance(a, b []float64) float64 {
	var dot, na, nb float64
	for i := range a {
		dot += a[i] * b[i]
		na += a[i] * a[i]
		nb += b[i] * b[i]
	}
	if na == 0 || nb == 0 {
		return 1.0
	}
	sim := dot / (math.Sqrt(na) * math.Sqrt(nb))
	if sim > 1.0 {
		sim = 1.0
	}
	if sim < 0 {
		sim = 0
	}
	return 1.0 - sim
}

func rangeBucketProbs(counts []int) []float64 {
	var rb [rangeBucketN]float64
	for i := range rb {
		rb[i] = smoothingAlpha
	}
	for i, c := range counts {
		b := int(math.Floor(float64(i) / float64(Dimension) * float64(rangeBucketN)))
		if b >= rangeBucketN {
			b = rangeBucketN - 1
		}
		rb[b] += float64(c)
	}
	sum := 0.0
	for _, v := range rb {
		sum += v
	}
	out := make([]float64, rangeBucketN)
	for i, v := range rb {
		out[i] = v / sum
	}
	return out
}

// ScoreDistribution ranks every model in bank against the observed counts.
func ScoreDistribution(counts []int, bank *Bank) []ModelScore {
	if bank == nil || len(bank.Models) == 0 {
		return nil
	}
	obsP := smoothedProbs(counts)
	obsF := combinedFeatureVec(counts, obsP)
	obsB := rangeBucketProbs(counts)

	scores := make([]ModelScore, len(bank.Models))
	sumDist := 0.0
	for i, m := range bank.Models {
		refP := smoothedProbs(m.Counts)
		refF := combinedFeatureVec(m.Counts, refP)
		refB := rangeBucketProbs(m.Counts)
		jsd := JSDivergence(obsP, refP)
		bjsd := JSDivergence(obsB, refB)
		hel := HellingerDistance(obsP, refP)
		cos := CosineDistance(obsF, refF)
		comp := 0.45*math.Sqrt(jsd) + 0.35*hel + 0.20*math.Sqrt(cos)
		sumDist += comp
		scores[i] = ModelScore{
			Model:             m.ID,
			DisplayName:       m.DisplayName,
			Family:            m.Family,
			CompositeDistance: comp,
			JSDivergence:      jsd,
			BucketJSD:         bjsd,
			HellingerDistance: hel,
			CosineDistance:    cos,
		}
	}

	meanDist := sumDist / float64(len(scores))
	varSq := 0.0
	for _, s := range scores {
		d := s.CompositeDistance - meanDist
		varSq += d * d
	}
	stdDist := math.Sqrt(varSq / float64(len(scores)))
	if stdDist < 1e-9 {
		stdDist = 1.0
	}

	maxLogit := math.Inf(-1)
	logits := make([]float64, len(scores))
	for i := range scores {
		z := (meanDist - scores[i].CompositeDistance) / stdDist
		scores[i].ZScore = z
		logits[i] = softmaxTau * z
		if logits[i] > maxLogit {
			maxLogit = logits[i]
		}
	}
	expSum := 0.0
	for i, l := range logits {
		logits[i] = math.Exp(l - maxLogit)
		expSum += logits[i]
	}
	for i := range scores {
		scores[i].Probability = logits[i] / expSum
	}

	sort.SliceStable(scores, func(i, j int) bool {
		if scores[i].CompositeDistance != scores[j].CompositeDistance {
			return scores[i].CompositeDistance < scores[j].CompositeDistance
		}
		return scores[i].Model < scores[j].Model
	})
	for i := range scores {
		scores[i].Rank = i + 1
		scores[i].CompositeDistance = round4(scores[i].CompositeDistance)
		scores[i].JSDivergence = round4(scores[i].JSDivergence)
		scores[i].BucketJSD = round4(scores[i].BucketJSD)
		scores[i].HellingerDistance = round4(scores[i].HellingerDistance)
		scores[i].CosineDistance = round4(scores[i].CosineDistance)
		scores[i].ZScore = round4(scores[i].ZScore)
		scores[i].Probability = round4(scores[i].Probability)
	}
	return scores
}
