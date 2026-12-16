package redundancy

import (
	"math"
	"testing"
)

func naiveBinomCDF(n, t int, p float64) float64 {
	q := 1.0 - p
	sum := 0.0
	for i := 0; i <= t; i++ {
		comb := 1.0
		for j := 1; j <= i; j++ {
			comb *= float64(n-j+1) / float64(j)
		}
		sum += comb * math.Pow(q, float64(i)) * math.Pow(p, float64(n-i))
	}
	return sum
}

func TestExactSmallBinomialComparison(t *testing.T) {
	// Verify log-space Binomial CDF matches direct combinatorial calculation for small K.
	cases := []struct {
		k     uint32
		r     float64
		p     float64
		delta uint32
	}{
		{k: 10, r: 0.30, p: 0.10, delta: 0}, // N=13, t=9
		{k: 10, r: 0.05, p: 0.30, delta: 0}, // N=11, t=9 (right tail)
		{k: 12, r: 0.50, p: 0.20, delta: 2}, // N=18, t=13
	}
	for _, tc := range cases {
		pc, nSent, err := BlockFailureProb(tc.k, tc.p, tc.r, tc.delta)
		if err != nil {
			t.Fatalf("BlockFailureProb: %v", err)
		}
		want := naiveBinomCDF(int(nSent), int(tc.k+tc.delta-1), tc.p)
		if math.Abs(pc-want) > 1e-12 {
			t.Fatalf("k=%d r=%.2f p=%.2f delta=%d: got %.15f, want %.15f", tc.k, tc.r, tc.p, tc.delta, pc, want)
		}
	}
}

func TestLargeKNoOverflow(t *testing.T) {
	for _, k := range []uint32{749, 20000} {
		res, err := CalculateOptimalRedundancy(CalcRequest{
			ChunkSymbols:    k,
			NumBlocks:       100,
			LossRate:        0.10,
			TargetFailProb:  1e-6,
			OverheadSymbols: 0,
		})
		if err != nil {
			t.Fatalf("CalculateOptimalRedundancy K=%d: %v", k, err)
		}
		if math.IsNaN(res.MinRedundancyRatio) || math.IsInf(res.MinRedundancyRatio, 0) {
			t.Fatalf("K=%d produced NaN/Inf ratio: %+v", k, res)
		}
		if res.FileFailProb > 1e-6 || res.FileFailProb <= 0 {
			t.Fatalf("K=%d unexpected FileFailProb=%g", k, res.FileFailProb)
		}
		// Verify one fewer symbol violates TargetFailProb
		prevPf, _ := blockAndFileProbForN(k, 100, 0.10, res.TotalSymbolsPerBlock-1, 0)
		if prevPf <= 1e-6 {
			t.Fatalf("K=%d N=%d is not minimal: N-1 already has pf=%g <= 1e-6", k, res.TotalSymbolsPerBlock, prevPf)
		}
		t.Logf("K=%d, M=100, p=0.10, target=1e-6 -> r=%.4f (1+r=%.4f), N=%d, Pf=%.3e",
			k, res.MinRedundancyRatio, res.MinTotalRatio, res.TotalSymbolsPerBlock, res.FileFailProb)
	}
}

func TestScenarioLoss10Target1e6(t *testing.T) {
	// Scenario: 1 GiB file, 1024B symbols, K=749 symbols/block, p=0.10, target Pf=1e-6
	res, err := CalculateOptimalRedundancy(CalcRequest{
		FileSize:         1024 * 1024 * 1024,
		SymbolSize:       1024,
		ChunkSymbols:     749,
		LossRate:         0.10,
		TargetFailProb:   1e-6,
		OverheadSymbols:  0,
		ActualTotalRatio: 1.25,
	})
	if err != nil {
		t.Fatalf("CalculateOptimalRedundancy: %v", err)
	}
	if res.FileFailProb > 1e-6 {
		t.Fatalf("FileFailProb %g exceeds target 1e-6", res.FileFailProb)
	}
	if res.MinRedundancyRatio <= 0.15 || res.MinRedundancyRatio >= 0.25 {
		t.Fatalf("unexpected MinRedundancyRatio for p=0.10: %.4f", res.MinRedundancyRatio)
	}
	// Roundtrip check with FileFailureProb
	pfRT, pcRT, nRT, err := FileFailureProb(res.SourceSymbolsPerBlock, res.NumBlocks, 0.10, res.MinRedundancyRatio, 0)
	if err != nil {
		t.Fatalf("FileFailureProb roundtrip: %v", err)
	}
	if nRT != res.TotalSymbolsPerBlock {
		t.Fatalf("roundtrip symbol count mismatch: got %d, want %d", nRT, res.TotalSymbolsPerBlock)
	}
	if math.Abs(pfRT-res.FileFailProb) > 1e-12 || math.Abs(pcRT-res.BlockFailProb) > 1e-12 {
		t.Fatalf("roundtrip prob mismatch: got (%g,%g), want (%g,%g)", pfRT, pcRT, res.FileFailProb, res.BlockFailProb)
	}
	if res.BandwidthWasteRatio <= 0 || res.RedundancyInsufficient {
		t.Fatalf("expected positive waste and sufficient redundancy at 1.25, got %+v", res)
	}
	t.Logf("1GiB K=749 (M=%d) p=0.10 -> minRatio=%.4f (r=%.2f%%), singleBlockRatio=%.4f, singleBlockDeployedPf=%.3e, wasteAt1.25=%.2f%%",
		res.NumBlocks, res.MinTotalRatio, res.MinRedundancyRatio*100, res.SingleBlockMinTotalRatio, res.FileFailProbAtSingleBlock, res.BandwidthWastePercent)
}

func TestSingleBlockVsMultiBlockDifference(t *testing.T) {
	single, err := CalculateOptimalRedundancy(CalcRequest{
		ChunkSymbols:   749,
		NumBlocks:      1,
		LossRate:       0.10,
		TargetFailProb: 1e-6,
	})
	if err != nil {
		t.Fatalf("single block: %v", err)
	}
	multi, err := CalculateOptimalRedundancy(CalcRequest{
		ChunkSymbols:   749,
		NumBlocks:      1000,
		LossRate:       0.10,
		TargetFailProb: 1e-6,
	})
	if err != nil {
		t.Fatalf("multi block: %v", err)
	}
	if multi.MinRedundancyRatio <= single.MinRedundancyRatio {
		t.Fatalf("expected multi-block redundancy (%f) > single-block (%f)",
			multi.MinRedundancyRatio, single.MinRedundancyRatio)
	}
	if multi.FileFailProbAtSingleBlock <= 1e-6 {
		t.Fatalf("expected naive single-block ratio on M=1000 to exceed target 1e-6, got %g",
			multi.FileFailProbAtSingleBlock)
	}
}

func TestMonotonicity(t *testing.T) {
	// 1. P_f decreases monotonically as r increases
	prevPf := 1.0
	for _, r := range []float64{0.05, 0.10, 0.15, 0.18, 0.20, 0.25} {
		pf, _, _, err := FileFailureProb(749, 500, 0.10, r, 0)
		if err != nil {
			t.Fatalf("FileFailureProb r=%.2f: %v", r, err)
		}
		if pf > prevPf {
			t.Fatalf("P_f not monotonically non-increasing: at r=%.2f pf=%g > prev=%g", r, pf, prevPf)
		}
		prevPf = pf
	}

	// 2. Optimal r increases monotonically as lossRate increases
	prevR := 0.0
	for _, p := range []float64{0.01, 0.05, 0.10, 0.20, 0.30} {
		res, err := CalculateOptimalRedundancy(CalcRequest{
			ChunkSymbols:   749,
			NumBlocks:      200,
			LossRate:       p,
			TargetFailProb: 1e-6,
		})
		if err != nil {
			t.Fatalf("p=%.2f: %v", p, err)
		}
		if res.MinRedundancyRatio < prevR {
			t.Fatalf("optimal r decreased as p increased: p=%.2f r=%f < prev=%f", p, res.MinRedundancyRatio, prevR)
		}
		prevR = res.MinRedundancyRatio
	}

	// 3. Optimal r increases (non-decreasing) as M increases
	prevRM := 0.0
	for _, m := range []uint64{1, 10, 100, 1000, 10000} {
		res, err := CalculateOptimalRedundancy(CalcRequest{
			ChunkSymbols:   749,
			NumBlocks:      m,
			LossRate:       0.10,
			TargetFailProb: 1e-6,
		})
		if err != nil {
			t.Fatalf("m=%d: %v", m, err)
		}
		if res.MinRedundancyRatio < prevRM {
			t.Fatalf("optimal r decreased as M increased: M=%d r=%f < prev=%f", m, res.MinRedundancyRatio, prevRM)
		}
		prevRM = res.MinRedundancyRatio
	}
}

func TestDeltaOverheadAndBandwidthWaste(t *testing.T) {
	r0, err := CalculateOptimalRedundancy(CalcRequest{
		ChunkSymbols:    256,
		NumBlocks:       100,
		LossRate:        0.05,
		TargetFailProb:  1e-6,
		OverheadSymbols: 0,
	})
	if err != nil {
		t.Fatalf("delta=0: %v", err)
	}
	r2, err := CalculateOptimalRedundancy(CalcRequest{
		ChunkSymbols:    256,
		NumBlocks:       100,
		LossRate:        0.05,
		TargetFailProb:  1e-6,
		OverheadSymbols: 2,
	})
	if err != nil {
		t.Fatalf("delta=2: %v", err)
	}
	if r2.TotalSymbolsPerBlock <= r0.TotalSymbolsPerBlock {
		t.Fatalf("expected delta=2 symbols (%d) > delta=0 symbols (%d)", r2.TotalSymbolsPerBlock, r0.TotalSymbolsPerBlock)
	}

	if w := BandwidthWaste(1.50, 1.20); math.Abs(w-0.20) > 1e-12 {
		t.Fatalf("BandwidthWaste(1.50, 1.20) = %v, want 0.20", w)
	}
	if w := BandwidthWaste(1.10, 1.20); w != 0 {
		t.Fatalf("BandwidthWaste(1.10, 1.20) = %v, want 0", w)
	}
	if w := BandwidthWaste(0, 1.20); w != 0 {
		t.Fatalf("BandwidthWaste(0, 1.20) = %v, want 0", w)
	}
}
