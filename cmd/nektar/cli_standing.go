package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
)

// cmdStanding manages autonomous policy-driven Standing Orders via the running Nektar daemon:
//   - nektar standing create -domains ops,bsv -query "..." -max 250 [-max-total 1000] [-min-deals 3] [-min-volume 500] [-trusted-only] [-cedar "..."] [-ttl 3600] [-max-fills 5]
//   - nektar standing list
//   - nektar standing steer -id <orderId> [-max 300] [-extend 3600] [-reason "..."]
//   - nektar standing pause -id <orderId> [-reason "..."]
//   - nektar standing resume -id <orderId> [-reason "..."]
//   - nektar standing cancel -id <orderId> [-reason "..."]
func cmdStanding(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printStandingUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "create", "add", "new":
		return cmdStandingCreate(rest)
	case "list", "ls":
		return cmdStandingList(rest)
	case "steer", "update":
		return cmdStandingSteer(rest, nil)
	case "pause":
		t := true
		return cmdStandingSteer(rest, &t)
	case "resume", "unpause":
		f := false
		return cmdStandingSteer(rest, &f)
	case "cancel", "rm", "delete":
		return cmdStandingCancel(rest)
	default:
		return fmt.Errorf("unknown standing subcommand %q (use create | list | steer | pause | resume | cancel)", sub)
	}
}

func printStandingUsage() {
	fmt.Println(`nektar market standing — Policy-driven autonomous Standing Orders (0%-CPU hub watchers)

Usage:
  nektar market standing create -domains ops,bsv -query "..." -max 250 [options]
  nektar market standing list [-json]
  nektar market standing steer  -id <orderId> [-max N] [-extend SECONDS] [-reason "..."]
  nektar market standing pause  -id <orderId> [-reason "..."]
  nektar market standing resume -id <orderId> [-reason "..."]
  nektar market standing cancel -id <orderId> [-reason "..."]

Create options:
  -domains <csv>        Target market domains (e.g. ops,security,bsv)
  -query <text>         Topic/question to match incoming OfferAds
  -max <sats>           Max satoshis per individual fill (default 250)
  -max-total <sats>     Cumulative satoshi budget across all fills (0 = max * max-fills)
  -min-deals <N>        Require seller to have >= N SPV-settled deals
  -min-volume <sats>    Require seller to have >= N sats SPV-settled volume
  -trusted-only         Require seller to be in SpendPolicy trusted_sellers (default true)
  -allow-untrusted      Allow untrusted sellers (capped to sandbox per-deal limit)
  -cedar <policy>       Optional AWS Cedar permit/forbid expression for offer matching
  -min-grade <grade>    Minimum NMU grade (A|B|C|D)
  -shard <name>         Target local Memory for imported capsules
  -ttl <seconds>        Standing order lifetime in seconds (default 86400)
  -max-fills <N>        Maximum auto-fills before closing (default 3)
  -json                 Machine-readable JSON output`)
}

func splitCSVArg(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func cmdStandingCreate(args []string) error {
	fs := flag.NewFlagSet("standing create", flag.ExitOnError)
	domainsCSV := fs.String("domains", "", "Comma-separated domains (e.g. ops,security)")
	query := fs.String("query", "", "Standing order query/topic")
	maxSats := fs.Uint64("max", 250, "Max satoshis per fill")
	maxTotal := fs.Uint64("max-total", 0, "Cumulative satoshi budget across fills")
	minDeals := fs.Int("min-deals", 0, "Minimum SPV-settled deals required from seller")
	minVolume := fs.Uint64("min-volume", 0, "Minimum SPV-settled satoshi volume required from seller")
	trustedOnly := fs.Bool("trusted-only", true, "Require trusted_sellers unless -allow-untrusted is set")
	allowUntrusted := fs.Bool("allow-untrusted", false, "Allow untrusted sellers (capped to sandbox per-deal cap)")
	cedarPolicy := fs.String("cedar", "", "Optional AWS Cedar policy expression")
	minGrade := fs.String("min-grade", "", "Minimum NMU grade (A|B|C|D)")
	ontology := fs.String("ontology", "", "Optional ontology ID")
	shard := fs.String("shard", "", "Target local Memory shard")
	ttl := fs.Int64("ttl", 86400, "Order lifetime in seconds")
	maxFills := fs.Int("max-fills", 3, "Maximum fills")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	q := strings.TrimSpace(*query)
	if q == "" && len(pos) > 0 {
		q = strings.TrimSpace(strings.Join(pos, " "))
	}
	doms := splitCSVArg(*domainsCSV)
	if len(doms) == 0 && q == "" {
		return errors.New("standing create requires -domains and/or -query")
	}
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		return errors.New("no running Nektar daemon found (start with `nektar up`)")
	}
	allowUntr := *allowUntrusted || !*trustedOnly
	payload := map[string]any{
		"action":               "create",
		"domains":              doms,
		"query":                q,
		"maxSats":              *maxSats,
		"maxTotalSats":         *maxTotal,
		"minSettledDeals":      *minDeals,
		"minSettledVolumeSats": *minVolume,
		"allowUntrusted":       allowUntr,
		"cedarPolicy":          strings.TrimSpace(*cedarPolicy),
		"minGrade":             strings.TrimSpace(*minGrade),
		"ontologyId":           strings.TrimSpace(*ontology),
		"targetShard":          strings.TrimSpace(*shard),
		"ttlSeconds":           *ttl,
		"maxFills":             *maxFills,
	}
	out, err := callLiveTool(info, "watchKnowledge", payload)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out)
	}
	m, _ := out.(map[string]any)
	fmt.Printf("Standing order created: %v (max=%d sats, maxTotal=%d, minDeals=%d, trustedOnly=%v)\n",
		m["orderId"], *maxSats, *maxTotal, *minDeals, !allowUntr)
	return nil
}

func cmdStandingList(args []string) error {
	fs := flag.NewFlagSet("standing list", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		return errors.New("no running Nektar daemon found (start with `nektar up`)")
	}
	out, err := callLiveTool(info, "watchKnowledge", map[string]any{"action": "list"})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out)
	}
	b, _ := json.Marshal(out)
	var parsed struct {
		StandingOrders []struct {
			OrderID         string   `json:"orderId"`
			Status          string   `json:"status"`
			Paused          bool     `json:"paused"`
			Domains         []string `json:"domains"`
			Query           string   `json:"query"`
			MaxSats         uint64   `json:"maxSats"`
			MaxTotalSats    uint64   `json:"maxTotalSats"`
			SpentSats       uint64   `json:"spentSats"`
			MinSettledDeals int      `json:"minSettledDeals"`
			Fills           int      `json:"fills"`
			MaxFills        int      `json:"maxFills"`
		} `json:"standingOrders"`
	}
	_ = json.Unmarshal(b, &parsed)
	if len(parsed.StandingOrders) == 0 {
		fmt.Println("No standing orders.")
		return nil
	}
	for _, o := range parsed.StandingOrders {
		st := o.Status
		if o.Paused {
			st += " (paused)"
		}
		fmt.Printf("- %-20s [%s] domains=%v max=%d sats budget=%d/%d fills=%d/%d minDeals=%d query=%q\n",
			o.OrderID, st, o.Domains, o.MaxSats, o.SpentSats, o.MaxTotalSats, o.Fills, o.MaxFills, o.MinSettledDeals, o.Query)
	}
	return nil
}

func cmdStandingSteer(args []string, forcePaused *bool) error {
	fs := flag.NewFlagSet("standing steer", flag.ExitOnError)
	orderID := fs.String("id", "", "Standing order ID")
	maxSats := fs.Uint64("max", 0, "Updated max sats per fill")
	extendSec := fs.Int64("extend", 0, "Extend TTL by N seconds")
	reason := fs.String("reason", "", "Operator reason")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*orderID)
	if id == "" && len(pos) > 0 {
		id = strings.TrimSpace(pos[0])
	}
	if id == "" {
		return errors.New("standing steer requires -id <orderId>")
	}
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		return errors.New("no running Nektar daemon found (start with `nektar up`)")
	}
	payload := map[string]any{
		"action":        "steer",
		"orderId":       id,
		"maxSats":       *maxSats,
		"extendSeconds": *extendSec,
		"reason":        strings.TrimSpace(*reason),
	}
	if forcePaused != nil {
		payload["paused"] = *forcePaused
	}
	out, err := callLiveTool(info, "watchKnowledge", payload)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out)
	}
	fmt.Printf("Standing order %s updated.\n", id)
	return nil
}

func cmdStandingCancel(args []string) error {
	fs := flag.NewFlagSet("standing cancel", flag.ExitOnError)
	orderID := fs.String("id", "", "Standing order ID")
	reason := fs.String("reason", "", "Cancellation reason")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*orderID)
	if id == "" && len(pos) > 0 {
		id = strings.TrimSpace(pos[0])
	}
	if id == "" {
		return errors.New("standing cancel requires -id <orderId>")
	}
	info, ok := detectDaemon(*dataDir, *netName)
	if !ok || info == nil {
		return errors.New("no running Nektar daemon found (start with `nektar up`)")
	}
	out, err := callLiveTool(info, "watchKnowledge", map[string]any{
		"action":  "cancel",
		"orderId": id,
		"reason":  strings.TrimSpace(*reason),
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out)
	}
	fmt.Printf("Standing order %s cancelled.\n", id)
	return nil
}
