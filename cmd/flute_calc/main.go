package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"

	"FluteGo/pkg/redundancy"
)

type jsonOutput struct {
	redundancy.CalcResult
	ConfigSnippet struct {
		Sender struct {
			SendRedundancyRatio float64 `json:"sendRedundancyRatio"`
		} `json:"sender"`
	} `json:"configSnippet"`
}

func roundRatio(v float64) float64 {
	return math.Ceil(v*10000.0) / 10000.0
}

func main() {
	fileSize := flag.Uint64("file-size", 1073741824, "File size in bytes (default 1 GiB)")
	symbolSize := flag.Uint("symbol-size", 1024, "Symbol payload size in bytes")
	chunkSymbols := flag.Uint("chunk-symbols", 749, "Source symbols K per chunk/block")
	numBlocks := flag.Uint64("num-blocks", 0, "Explicit block count M (overrides file-size calculation when > 0)")
	lossRate := flag.Float64("loss-rate", 0.10, "Channel packet loss rate p in [0, 1)")
	targetFailProb := flag.Float64("target-fail-prob", 1e-6, "Target file-level decoding failure probability Pf")
	overheadSymbols := flag.Uint("overhead-symbols", 0, "FEC codec overhead symbols delta (e.g. 0 or 2 for RaptorQ)")
	actualRatio := flag.Float64("actual-ratio", 0, "Actual configured total ratio (1+r) to evaluate bandwidth waste")
	jsonFlag := flag.Bool("json", false, "Output full result and config snippet as JSON")
	flag.Parse()

	req := redundancy.CalcRequest{
		FileSize:         *fileSize,
		SymbolSize:       uint32(*symbolSize),
		ChunkSymbols:     uint32(*chunkSymbols),
		NumBlocks:        *numBlocks,
		LossRate:         *lossRate,
		TargetFailProb:   *targetFailProb,
		OverheadSymbols:  uint32(*overheadSymbols),
		ActualTotalRatio: *actualRatio,
	}

	res, err := redundancy.CalculateOptimalRedundancy(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(2)
	}

	recommendedRatio := roundRatio(res.MinTotalRatio)

	if *jsonFlag {
		out := jsonOutput{CalcResult: res}
		out.ConfigSnippet.Sender.SendRedundancyRatio = recommendedRatio
		raw, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error marshaling JSON: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(string(raw))
		return
	}

	fmt.Printf("FluteGo File-Level Redundancy Calculator\n")
	fmt.Printf("========================================\n")
	fmt.Printf("File Size / Blocks (M) : %d bytes (%d blocks)\n", *fileSize, res.NumBlocks)
	fmt.Printf("Block Symbols (K)      : %d (symbolSize=%dB, delta=%d)\n", res.SourceSymbolsPerBlock, *symbolSize, res.OverheadSymbols)
	fmt.Printf("Loss Rate (p)          : %.4f (%.2f%%)\n", res.LossRate, res.LossRate*100)
	fmt.Printf("Target File Fail Prob  : %.3e\n", res.TargetFailProb)

	fmt.Printf("\nFile-Level Optimal Result\n")
	fmt.Printf("-------------------------\n")
	fmt.Printf("Min Redundancy (r)     : %.6f (%.2f%%)\n", res.MinRedundancyRatio, res.MinRedundancyRatio*100)
	fmt.Printf("Min Total Ratio (1+r)  : %.6f (recommended config: %.4f)\n", res.MinTotalRatio, recommendedRatio)
	fmt.Printf("Symbols Sent / Block   : %d / %d\n", res.TotalSymbolsPerBlock, res.SourceSymbolsPerBlock)
	fmt.Printf("Achieved File Pf       : %.3e (single-block Pc=%.3e)\n", res.FileFailProb, res.BlockFailProb)

	fmt.Printf("\nSingle-Block Model Comparison (M=1)\n")
	fmt.Printf("-----------------------------------\n")
	fmt.Printf("Single-Block Ratio     : %.6f (r=%.2f%%, N=%d)\n",
		res.SingleBlockMinTotalRatio, res.SingleBlockMinRedundancyRatio*100, res.SingleBlockSymbolsPerBlock)
	fmt.Printf("File Pf Using Single   : %.3e (vs target %.3e)\n", res.FileFailProbAtSingleBlock, res.TargetFailProb)

	if res.ActualTotalRatio > 0 {
		fmt.Printf("\nConfigured Ratio Evaluation (actual=%.4f)\n", res.ActualTotalRatio)
		fmt.Printf("-------------------------------------------\n")
		fmt.Printf("Achieved File Pf       : %.3e\n", res.FileFailProbAtActual)
		if res.RedundancyInsufficient {
			fmt.Printf("Status                 : INSUFFICIENT (below minimum %.4f)\n", res.MinTotalRatio)
		} else {
			fmt.Printf("Bandwidth Waste        : %.2f%% (ratio=%.4f)\n", res.BandwidthWastePercent, res.BandwidthWasteRatio)
		}
	}

	fmt.Printf("\nConfig Snippet (config_sender.json)\n")
	fmt.Printf("-----------------------------------\n")
	fmt.Printf("{\n  \"sender\": {\n    \"sendRedundancyRatio\": %.4f\n  }\n}\n", recommendedRatio)
}
