package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"FluteGo/pkg/audit"
)

func main() {
	logPath := flag.String("log", "", "Path to JSONL audit log file")
	jsonOut := flag.Bool("json", false, "Output verification report as JSON")
	details := flag.Bool("details", false, "Print per-entry chunk diagnostics summary")
	flag.Parse()

	path := *logPath
	if path == "" && flag.NArg() > 0 {
		path = flag.Arg(0)
	}
	if path == "" {
		fmt.Fprintln(os.Stderr, "Usage: flute_audit_verify --log <path> [--json] [--details]")
		os.Exit(2)
	}

	res, err := audit.VerifyLog(path)
	if err != nil {
		if *jsonOut {
			out, _ := json.MarshalIndent(map[string]any{
				"logPath": path,
				"valid":   false,
				"error":   err.Error(),
			}, "", "  ")
			fmt.Println(string(out))
		} else {
			fmt.Fprintf(os.Stderr, "Error verifying audit log %s: %v\n", path, err)
		}
		os.Exit(2)
	}

	if *jsonOut {
		out, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error marshaling JSON: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(string(out))
		if !res.Valid {
			os.Exit(1)
		}
		return
	}

	status := "VALID"
	if !res.Valid {
		status = "INVALID"
	}

	fmt.Printf("Audit Log Verification Summary\n")
	fmt.Printf("==============================\n")
	fmt.Printf("Log Path     : %s\n", res.LogPath)
	fmt.Printf("Chain Status : %s\n", status)
	fmt.Printf("Total Entries: %d\n", res.TotalEntries)
	if res.TotalEntries > 0 {
		fmt.Printf("Seq Range    : %d .. %d\n", res.FirstSeq, res.LastSeq)
		fmt.Printf("Last Hash    : %s\n", res.LastHash)
	}

	fmt.Printf("\nChunk Diagnostics Summary\n")
	fmt.Printf("-------------------------\n")
	fmt.Printf("Total Chunks      : %d\n", res.TotalChunks)
	fmt.Printf("Chunks Done       : %d\n", res.ChunksDone)
	fmt.Printf("Chunks Recovered  : %d\n", res.ChunksRecovered)
	fmt.Printf("Unrecovered Chunks: %d\n", res.UnrecoveredChunks)
	fmt.Printf("Diag Entries/Rows : %d entries / %d chunk records\n", res.ChunkDiagEntries, res.ChunkDiagCount)

	if len(res.Errors) > 0 {
		fmt.Printf("\nIntegrity Violations (%d)\n", len(res.Errors))
		fmt.Printf("------------------------\n")
		for _, ve := range res.Errors {
			fmt.Printf("  [line=%d index=%d seq=%d] (%s) %s\n", ve.Line, ve.Index, ve.Seq, ve.Kind, ve.Message)
			if ve.Expected != "" || ve.Actual != "" {
				fmt.Printf("    expected: %s\n    actual  : %s\n", ve.Expected, ve.Actual)
			}
		}
	}

	if *details || res.UnrecoveredChunks > 0 {
		entries, readErr := audit.ReadEntries(path, 0)
		if readErr == nil && len(entries) > 0 {
			printedHeader := false
			for _, e := range entries {
				if !*details && e.ChunksTotal == e.ChunksDone {
					continue
				}
				if len(e.ChunkDetails) == 0 && e.ChunksTotal == 0 {
					continue
				}
				if !printedHeader {
					fmt.Printf("\nPer-Entry Chunk Diagnostics\n")
					fmt.Printf("---------------------------\n")
					printedHeader = true
				}
				fmt.Printf("  seq=%d event=%s toi=%d file=%q chunks=%d/%d recovered=%d sig=%s\n",
					e.Seq, e.EventType, e.TOI, e.FileName, e.ChunksDone, e.ChunksTotal, e.ChunksRecovered, e.SigVerified)
				for _, cd := range e.ChunkDetails {
					if *details || !cd.Decoded {
						fmt.Printf("    chunk=%d expected=%d received=%d recovered=%v decoded=%v\n",
							cd.ChunkIdx, cd.ExpectedSymbols, cd.ReceivedSymbols, cd.Recovered, cd.Decoded)
					}
				}
			}
		}
	}

	if !res.Valid {
		os.Exit(1)
	}
}
