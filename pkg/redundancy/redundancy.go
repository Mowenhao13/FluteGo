package redundancy

import (
	"errors"
	"fmt"
	"math"
)

// CalcRequest specifies parameters for file-level FEC redundancy optimization.
type CalcRequest struct {
	FileSize         uint64  `json:"fileSize"`                   // File size in bytes (used to derive NumBlocks if NumBlocks == 0)
	SymbolSize       uint32  `json:"symbolSize"`                 // Payload bytes per symbol
	ChunkSymbols     uint32  `json:"chunkSymbols"`               // Source symbols K per block/chunk
	NumBlocks        uint64  `json:"numBlocks,omitempty"`        // Explicit block count M; if 0, derived from FileSize/(SymbolSize*ChunkSymbols)
	LossRate         float64 `json:"lossRate"`                   // Packet loss rate p in [0, 1)
	TargetFailProb   float64 `json:"targetFailProb"`             // Target file-level failure probability P_{f,target} in (0, 1)
	OverheadSymbols  uint32  `json:"overheadSymbols,omitempty"`  // Codec overhead delta (default 0; e.g. 0 or 2 for RaptorQ)
	ActualTotalRatio float64 `json:"actualTotalRatio,omitempty"` // Optional configured total ratio (1+r) for waste evaluation
}

// CalcResult holds the optimal file-level redundancy, single-block comparison, and waste metrics.
type CalcResult struct {
	NumBlocks             uint64  `json:"numBlocks"`
	SourceSymbolsPerBlock uint32  `json:"sourceSymbolsPerBlock"`
	TotalSymbolsPerBlock  uint64  `json:"totalSymbolsPerBlock"`
	LossRate              float64 `json:"lossRate"`
	TargetFailProb        float64 `json:"targetFailProb"`
	OverheadSymbols       uint32  `json:"overheadSymbols"`

	MinRedundancyRatio float64 `json:"minRedundancyRatio"` // r (overhead ratio, e.g. 0.1896 for 18.96%)
	MinTotalRatio      float64 `json:"minTotalRatio"`      // 1 + r (e.g. 1.1896)
	FileFailProb       float64 `json:"fileFailProb"`       // P_f at r
	BlockFailProb      float64 `json:"blockFailProb"`      // P_c at r

	SingleBlockMinRedundancyRatio float64 `json:"singleBlockMinRedundancyRatio"` // r_1 for M=1
	SingleBlockMinTotalRatio      float64 `json:"singleBlockMinTotalRatio"`      // 1 + r_1 for M=1
	SingleBlockSymbolsPerBlock    uint64  `json:"singleBlockSymbolsPerBlock"`    // N_1 for M=1
	FileFailProbAtSingleBlock     float64 `json:"fileFailProbAtSingleBlock"`     // Actual P_f if deploying r_1 on M-block file

	ActualTotalRatio       float64 `json:"actualTotalRatio,omitempty"`
	FileFailProbAtActual   float64 `json:"fileFailProbAtActual,omitempty"`
	BandwidthWasteRatio    float64 `json:"bandwidthWasteRatio,omitempty"`
	BandwidthWastePercent  float64 `json:"bandwidthWastePercent,omitempty"`
	RedundancyInsufficient bool    `json:"redundancyInsufficient,omitempty"`
}

func logBinomPMF(n, i uint64, logQ, logP float64) float64 {
	lgN, _ := math.Lgamma(float64(n + 1))
	lgI, _ := math.Lgamma(float64(i + 1))
	lgNI, _ := math.Lgamma(float64(n - i + 1))
	return (lgN - lgI - lgNI) + float64(i)*logQ + float64(n-i)*logP
}

// blockAndFileProbForN computes (P_f, P_c) in log-space for integer total symbols nSent per block.
func blockAndFileProbForN(k uint32, numBlocks uint64, lossRate float64, nSent uint64, delta uint32) (pf float64, pc float64) {
	required := uint64(k) + uint64(delta)
	if required == 0 {
		return 0, 0
	}
	if lossRate == 0 {
		if nSent >= required {
			return 0, 0
		}
		return 1, 1
	}
	if lossRate >= 1 {
		return 1, 1
	}
	if nSent < required {
		return 1, 1
	}

	// We need P_c = P(X < required) = P(X <= t) where t = required - 1 and X ~ Binomial(nSent, 1 - lossRate).
	t := required - 1
	q := 1.0 - lossRate
	logQ := math.Log(q)
	logP := math.Log(lossRate)

	mean := float64(nSent) * q
	if float64(t) <= mean {
		// Left tail: terms decrease monotonically from i = t down to 0.
		lMax := logBinomPMF(nSent, t, logQ, logP)
		sum := 0.0
		for i := t; i > 0; {
			i--
			diff := logBinomPMF(nSent, i, logQ, logP) - lMax
			if diff < -60 {
				break
			}
			sum += math.Exp(diff)
		}
		lnPc := lMax + math.Log1p(sum)
		if lnPc > 0 {
			lnPc = 0
		}
		pc = math.Exp(lnPc)
		if lnPc > -30 {
			pf = -math.Expm1(float64(numBlocks) * math.Log1p(-pc))
		} else {
			// For very small pc, log1p(-pc) == -pc; computing M*pc in log-space preserves accuracy even if pc < 1e-300.
			mp := math.Exp(math.Log(float64(numBlocks)) + lnPc)
			pf = -math.Expm1(-mp)
		}
		if pf > 1 {
			pf = 1
		}
		return pf, pc
	}

	// Right tail: P_c = 1 - P(X > t), terms decrease monotonically from i = t+1 up to nSent.
	if t+1 > nSent {
		return 1, 1
	}
	lStart := logBinomPMF(nSent, t+1, logQ, logP)
	sum := 0.0
	for i := t + 2; i <= nSent; i++ {
		diff := logBinomPMF(nSent, i, logQ, logP) - lStart
		if diff < -60 {
			break
		}
		sum += math.Exp(diff)
	}
	lnRight := lStart + math.Log1p(sum)
	if lnRight > 0 {
		lnRight = 0
	}
	rightTail := math.Exp(lnRight)
	pc = 1.0 - rightTail
	if pc < 0 {
		pc = 0
	}
	pf = -math.Expm1(float64(numBlocks) * lnRight)
	if pf > 1 {
		pf = 1
	}
	return pf, pc
}

// symbolsForRatio computes N = ceil(K * (1 + r)).
func symbolsForRatio(k uint32, redundancyRatio float64) uint64 {
	total := 1.0 + redundancyRatio
	if total <= 1.0 {
		return uint64(k)
	}
	return uint64(math.Ceil(float64(k) * total))
}

// ratioForSymbols computes the exact redundancy ratio r such that ceil(K * (1 + r)) == nSent.
func ratioForSymbols(k uint32, nSent uint64) float64 {
	if nSent <= uint64(k) {
		return 0
	}
	total := float64(nSent) / float64(k)
	r := total - 1.0
	// Guard against 1-ULP floating-point overshoot pushing ceil(K*(1+r)) to nSent+1.
	for uint64(math.Ceil(float64(k)*(1.0+r))) > nSent {
		next := math.Nextafter(r, 0)
		if uint64(math.Ceil(float64(k)*(1.0+next))) < nSent {
			break
		}
		r = next
	}
	return r
}

// BlockFailureProb computes single-block decoding failure probability
// P_c = P(X < K + delta) where X ~ Binomial(N, 1 - lossRate) and N = ceil(K * (1 + redundancyRatio)).
func BlockFailureProb(k uint32, lossRate float64, redundancyRatio float64, delta uint32) (pc float64, nSent uint64, err error) {
	if k == 0 {
		return 0, 0, errors.New("redundancy: k must be >= 1")
	}
	if lossRate < 0 || lossRate >= 1 || math.IsNaN(lossRate) {
		return 0, 0, fmt.Errorf("redundancy: lossRate %v must be in [0, 1)", lossRate)
	}
	if redundancyRatio < 0 || math.IsNaN(redundancyRatio) || math.IsInf(redundancyRatio, 0) {
		return 0, 0, fmt.Errorf("redundancy: redundancyRatio %v must be finite and >= 0", redundancyRatio)
	}
	nSent = symbolsForRatio(k, redundancyRatio)
	_, pc = blockAndFileProbForN(k, 1, lossRate, nSent, delta)
	return pc, nSent, nil
}

// FileFailureProb computes file-level failure probability P_f = 1 - (1 - P_c)^M
// for a file consisting of numBlocks blocks of K source symbols each.
func FileFailureProb(k uint32, numBlocks uint64, lossRate float64, redundancyRatio float64, delta uint32) (pf float64, pc float64, nSent uint64, err error) {
	if k == 0 {
		return 0, 0, 0, errors.New("redundancy: k must be >= 1")
	}
	if numBlocks == 0 {
		return 0, 0, 0, errors.New("redundancy: numBlocks must be >= 1")
	}
	if lossRate < 0 || lossRate >= 1 || math.IsNaN(lossRate) {
		return 0, 0, 0, fmt.Errorf("redundancy: lossRate %v must be in [0, 1)", lossRate)
	}
	if redundancyRatio < 0 || math.IsNaN(redundancyRatio) || math.IsInf(redundancyRatio, 0) {
		return 0, 0, 0, fmt.Errorf("redundancy: redundancyRatio %v must be finite and >= 0", redundancyRatio)
	}
	nSent = symbolsForRatio(k, redundancyRatio)
	pf, pc = blockAndFileProbForN(k, numBlocks, lossRate, nSent, delta)
	return pf, pc, nSent, nil
}

// BandwidthWaste returns the fraction of actual sent bandwidth wasted compared to
// the minimum required total ratio: (actualTotalRatio - minTotalRatio) / actualTotalRatio.
// Returns 0 if actualTotalRatio <= minTotalRatio or either input is non-positive.
func BandwidthWaste(actualTotalRatio, minTotalRatio float64) float64 {
	if actualTotalRatio <= 0 || minTotalRatio <= 0 || actualTotalRatio <= minTotalRatio {
		return 0
	}
	return (actualTotalRatio - minTotalRatio) / actualTotalRatio
}

// findMinSymbols searches over N (and implicitly r = N/K - 1) using binary search to find
// the minimum total symbols N >= K + delta achieving P_f <= targetFailProb.
func findMinSymbols(k uint32, numBlocks uint64, lossRate float64, targetFailProb float64, delta uint32) (uint64, float64, float64, error) {
	lo := uint64(k) + uint64(delta)
	if lossRate == 0 {
		pf, pc := blockAndFileProbForN(k, numBlocks, lossRate, lo, delta)
		return lo, pf, pc, nil
	}

	// Start with an informed upper bound above the mean K/(1-p) and double until P_f <= target.
	hi := uint64(math.Ceil(float64(lo)/(1.0-lossRate))) + 64
	if hi < lo*2 {
		hi = lo * 2
	}
	const maxSearchCap = uint64(1) << 40
	for {
		pf, _ := blockAndFileProbForN(k, numBlocks, lossRate, hi, delta)
		if pf <= targetFailProb {
			break
		}
		if hi >= maxSearchCap {
			return 0, 0, 0, errors.New("redundancy: unable to meet targetFailProb within symbol limit")
		}
		lo = hi + 1
		hi *= 2
	}

	// Binary search over [lo, hi] for smallest N satisfying P_f <= targetFailProb.
	bestN := hi
	for lo <= hi {
		mid := lo + (hi-lo)/2
		pf, _ := blockAndFileProbForN(k, numBlocks, lossRate, mid, delta)
		if pf <= targetFailProb {
			bestN = mid
			if mid == 0 {
				break
			}
			hi = mid - 1
		} else {
			lo = mid + 1
		}
	}

	pf, pc := blockAndFileProbForN(k, numBlocks, lossRate, bestN, delta)
	return bestN, pf, pc, nil
}

// CalculateOptimalRedundancy finds the minimum redundancy ratio r (via binary search)
// achieving file-level decoding failure probability P_f <= req.TargetFailProb, along with
// a comparison against the naive single-block (M=1) model and optional bandwidth waste.
func CalculateOptimalRedundancy(req CalcRequest) (CalcResult, error) {
	if req.ChunkSymbols == 0 {
		return CalcResult{}, errors.New("redundancy: chunkSymbols (K) must be >= 1")
	}
	if req.LossRate < 0 || req.LossRate >= 1 || math.IsNaN(req.LossRate) {
		return CalcResult{}, fmt.Errorf("redundancy: lossRate %v must be in [0, 1)", req.LossRate)
	}
	if req.TargetFailProb <= 0 || req.TargetFailProb >= 1 || math.IsNaN(req.TargetFailProb) {
		return CalcResult{}, fmt.Errorf("redundancy: targetFailProb %v must be in (0, 1)", req.TargetFailProb)
	}

	numBlocks := req.NumBlocks
	if numBlocks == 0 {
		if req.FileSize == 0 || req.SymbolSize == 0 {
			return CalcResult{}, errors.New("redundancy: either numBlocks or (fileSize and symbolSize) must be > 0")
		}
		blockBytes := uint64(req.SymbolSize) * uint64(req.ChunkSymbols)
		numBlocks = (req.FileSize + blockBytes - 1) / blockBytes
	}

	nOpt, pf, pc, err := findMinSymbols(req.ChunkSymbols, numBlocks, req.LossRate, req.TargetFailProb, req.OverheadSymbols)
	if err != nil {
		return CalcResult{}, err
	}
	rOpt := ratioForSymbols(req.ChunkSymbols, nOpt)

	nSingle, _, _, err := findMinSymbols(req.ChunkSymbols, 1, req.LossRate, req.TargetFailProb, req.OverheadSymbols)
	if err != nil {
		return CalcResult{}, err
	}
	rSingle := ratioForSymbols(req.ChunkSymbols, nSingle)
	pfAtSingle, _ := blockAndFileProbForN(req.ChunkSymbols, numBlocks, req.LossRate, nSingle, req.OverheadSymbols)

	res := CalcResult{
		NumBlocks:                     numBlocks,
		SourceSymbolsPerBlock:         req.ChunkSymbols,
		TotalSymbolsPerBlock:          nOpt,
		LossRate:                      req.LossRate,
		TargetFailProb:                req.TargetFailProb,
		OverheadSymbols:               req.OverheadSymbols,
		MinRedundancyRatio:            rOpt,
		MinTotalRatio:                 1.0 + rOpt,
		FileFailProb:                  pf,
		BlockFailProb:                 pc,
		SingleBlockMinRedundancyRatio: rSingle,
		SingleBlockMinTotalRatio:      1.0 + rSingle,
		SingleBlockSymbolsPerBlock:    nSingle,
		FileFailProbAtSingleBlock:     pfAtSingle,
	}

	if req.ActualTotalRatio > 0 {
		actualR := req.ActualTotalRatio - 1.0
		if actualR < 0 {
			actualR = 0
		}
		pfActual, _, _, err := FileFailureProb(req.ChunkSymbols, numBlocks, req.LossRate, actualR, req.OverheadSymbols)
		if err != nil {
			return CalcResult{}, err
		}
		waste := BandwidthWaste(req.ActualTotalRatio, res.MinTotalRatio)
		res.ActualTotalRatio = req.ActualTotalRatio
		res.FileFailProbAtActual = pfActual
		res.BandwidthWasteRatio = waste
		res.BandwidthWastePercent = waste * 100.0
		res.RedundancyInsufficient = req.ActualTotalRatio < res.MinTotalRatio
	}

	return res, nil
}
