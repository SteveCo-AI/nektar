package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/kryptokrates/nektar/internal/e2e"
)

func main() {
	e2e.RunCrashAfterBroadcastChildIfRequested()

	jsonOut := flag.Bool("json", false, "Print JSON report instead of Markdown")
	outMD := flag.String("out-md", "", "Optional path to write Markdown report")
	outJSON := flag.String("out-json", "", "Optional path to write JSON report")
	swarmWidth := flag.Int("swarm", 50, "Concurrent paid operations in S4")
	timeout := flag.Duration("timeout", 4*time.Minute, "Maximum total dress rehearsal duration")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	rep, err := e2e.RunDressRehearsal(ctx, e2e.DressRehearsalConfig{
		SwarmWidth: *swarmWidth,
	})
	if rep != nil {
		md := rep.FormatMarkdown()
		rawJSON, _ := json.MarshalIndent(rep, "", "  ")
		if *outMD != "" {
			_ = os.WriteFile(*outMD, []byte(md), 0o600)
		}
		if *outJSON != "" {
			_ = os.WriteFile(*outJSON, rawJSON, 0o600)
		}
		if *jsonOut {
			fmt.Println(string(rawJSON))
		} else {
			fmt.Print(md)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nDRESS REHEARSAL FAILED: %v\n", err)
		os.Exit(1)
	}
}
