package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func memoryPublishSeedBoxInput(box sandbox.SeedBoxSpec) memory.PublishTEESkillInput {
	return memory.PublishTEESkillInput{
		Shard:         "skills",
		Name:          box.Name,
		Version:       box.Version,
		Description:   box.Description,
		WasmBytes:     box.WasmBytes,
		InputSchema:   box.InputSchema,
		OutputSchema:  box.OutputSchema,
		CallPriceSats: box.PriceSats,
		ExecutionMode: box.ExecutionMode,
		Domains:       box.Domains,
	}
}

func parseLedgerTimeFlag(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC().Unix(), nil
	}
	return 0, fmt.Errorf("invalid timestamp %q (use YYYY-MM-DD or RFC3339)", raw)
}

func collectLedgerMetaFromStore(db *store.DB) map[string]nwallet.LedgerTxContext {
	meta := make(map[string]nwallet.LedgerTxContext)
	if db == nil {
		return meta
	}
	if deals, err := db.ListDeals(5000); err == nil {
		for _, d := range deals {
			txid := strings.ToLower(strings.TrimSpace(d.PaymentTxID))
			if txid == "" {
				continue
			}
			cat := "capsule_buy"
			if strings.EqualFold(d.Role, "seller") {
				cat = "capsule_sell"
			}
			meta[txid] = nwallet.LedgerTxContext{
				Category:        cat,
				ItemName:        d.Shard,
				CounterpartyPub: d.CounterpartyPub,
			}
		}
	}
	if shards, err := db.ListShards(); err == nil {
		for _, sh := range shards {
			if ancs, aErr := db.ListAnchors(sh); aErr == nil {
				for _, a := range ancs {
					txid := strings.ToLower(strings.TrimSpace(a.TxID))
					if txid != "" {
						meta[txid] = nwallet.LedgerTxContext{
							Category: "anchor",
							ItemName: fmt.Sprintf("%s#%d", a.Shard, a.N),
						}
					}
				}
			}
		}
	}
	return meta
}

func walletLedger(args []string) error {
	fs := flag.NewFlagSet("wallet ledger", flag.ContinueOnError)
	format := fs.String("format", "csv", "Export format: csv | json")
	sinceFlag := fs.String("since", "", "Include transactions on/after timestamp (YYYY-MM-DD or RFC3339)")
	untilFlag := fs.String("until", "", "Include transactions on/before timestamp (YYYY-MM-DD or RFC3339)")
	direction := fs.String("direction", "all", "Direction filter: all | in | out | self")
	fiatRate := fs.Float64("fiat-rate", 0, "Optional USD spot rate per 1 BSV for net_fiat_usd valuation")
	outPath := fs.String("out", "", "Optional output file path (defaults to stdout)")
	limit := fs.Int("limit", 10000, "Maximum number of ledger rows")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netFlag := fs.String("network", "", "Network override")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}

	fmtLower := strings.ToLower(strings.TrimSpace(*format))
	if fmtLower != "csv" && fmtLower != "json" {
		return fmt.Errorf("invalid --format %q (want csv or json)", *format)
	}
	sinceUnix, err := parseLedgerTimeFlag(*sinceFlag)
	if err != nil {
		return err
	}
	untilUnix, err := parseLedgerTimeFlag(*untilFlag)
	if err != nil {
		return err
	}

	var outWriter io.Writer = os.Stdout
	var outFile *os.File
	if p := strings.TrimSpace(*outPath); p != "" {
		f, fErr := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if fErr != nil {
			return fErr
		}
		outFile = f
		defer outFile.Close()
		outWriter = outFile
	}

	// Prefer live daemon endpoint so `nektar wallet ledger` never collides on instance.lock while `nektar up` is active.
	if info, ok := detectDaemon(*dataDir, *netFlag); ok {
		q := url.Values{}
		q.Set("format", fmtLower)
		q.Set("direction", strings.ToLower(strings.TrimSpace(*direction)))
		q.Set("limit", strconv.Itoa(*limit))
		if sinceUnix > 0 {
			q.Set("since", strconv.FormatInt(sinceUnix, 10))
		}
		if untilUnix > 0 {
			q.Set("until", strconv.FormatInt(untilUnix, 10))
		}
		if *fiatRate > 0 {
			q.Set("fiat_rate", strconv.FormatFloat(*fiatRate, 'f', 6, 64))
		}
		raw, lErr := callLiveWalletRaw(info, http.MethodGet, "/v1/wallet/ledger?"+q.Encode())
		if lErr == nil {
			_, wErr := outWriter.Write(raw)
			return wErr
		}
		return lErr
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, *netFlag, *dataDir, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	eng := rt.mem.Chain().Engine()
	if eng == nil {
		return errors.New("wallet ledger offline export requires embedded wallet mode (or a running `nektar up` daemon)")
	}
	meta := collectLedgerMetaFromStore(rt.mem.DB())
	entries, err := eng.ExportLedger(ctx, meta, nwallet.LedgerFilter{
		Network:     rt.mem.Chain().Network(),
		SinceUnix:   sinceUnix,
		UntilUnix:   untilUnix,
		Direction:   *direction,
		FiatRateUSD: *fiatRate,
		Limit:       *limit,
	})
	if err != nil {
		return err
	}
	if fmtLower == "json" {
		return nwallet.WriteLedgerJSON(outWriter, entries)
	}
	return nwallet.WriteLedgerCSV(outWriter, entries)
}

func callLiveWalletRaw(info *server.DaemonInfo, method, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(context.Background(), method, strings.TrimRight(info.URL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if info.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+info.AuthToken)
	}
	cli := &http.Client{Timeout: 30 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var errDoc map[string]any
		if json.Unmarshal(body, &errDoc) == nil {
			if msg, ok := errDoc["error"].(string); ok && msg != "" {
				return nil, errors.New(msg)
			}
		}
		return nil, fmt.Errorf("daemon HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bytes.TrimSpace(body))))
	}
	return body, nil
}
