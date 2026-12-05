package main

import (
	"flag"
	"testing"
)

func TestParseInterspersedFlagsPreventsPositionalFlagTraps(t *testing.T) {
	// Trap 1: `nektar dock claude --dry` MUST set dry=true and NOT treat "--dry" as a client name!
	fsDock := flag.NewFlagSet("dock", flag.ContinueOnError)
	dry := fsDock.Bool("dry", false, "")
	uninstall := fsDock.Bool("uninstall", false, "")
	pos, err := parseInterspersedFlags(fsDock, []string{"claude", "--dry"})
	if err != nil {
		t.Fatalf("dock parse failed: %v", err)
	}
	if !*dry || *uninstall {
		t.Fatalf("expected dry=true uninstall=false, got dry=%v uninstall=%v", *dry, *uninstall)
	}
	if len(pos) != 1 || pos[0] != "claude" {
		t.Fatalf("expected positional [claude], got %v", pos)
	}

	// Trap 2: `nektar buy "bsv spv" --max 50 --domains ops` MUST parse --max and --domains!
	fsBuy := flag.NewFlagSet("buy", flag.ContinueOnError)
	maxSats := fsBuy.Uint64("max", 100, "")
	domains := fsBuy.String("domains", "general", "")
	posBuy, err := parseInterspersedFlags(fsBuy, []string{"bsv spv", "--max", "50", "--domains", "ops"})
	if err != nil {
		t.Fatalf("buy parse failed: %v", err)
	}
	if *maxSats != 50 || *domains != "ops" {
		t.Fatalf("expected max=50 domains=ops, got max=%d domains=%q", *maxSats, *domains)
	}
	if len(posBuy) != 1 || posBuy[0] != "bsv spv" {
		t.Fatalf("expected positional [bsv spv], got %v", posBuy)
	}

	// Trap 3: `nektar box call --url https://seller my-box --input '{"x":1}'` MUST parse both flags + positional box!
	fsBox := flag.NewFlagSet("box call", flag.ContinueOnError)
	u := fsBox.String("url", "", "")
	in := fsBox.String("input", "{}", "")
	posBox, err := parseInterspersedFlags(fsBox, []string{"--url", "https://seller", "my-box", "--input", `{"x":1}`})
	if err != nil {
		t.Fatalf("box call parse failed: %v", err)
	}
	if *u != "https://seller" || *in != `{"x":1}` || len(posBox) != 1 || posBox[0] != "my-box" {
		t.Fatalf("unexpected box call parse: url=%q input=%q pos=%v", *u, *in, posBox)
	}
}
