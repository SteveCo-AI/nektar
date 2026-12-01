package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/payee"
	"github.com/lightwebinc/bcommon/purse"

	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func cmdPayee(args []string) error {
	fs := flag.NewFlagSet("payee", flag.ContinueOnError)
	var outFile string
	var inFlight int
	var appName string
	var dataDir string
	var netName string
	fs.StringVar(&outFile, "out", "", "key: file to write <APP>_PAYEE_KEY to (mode 0600), or - for stdout")
	fs.IntVar(&inFlight, "in-flight", payee.DefaultInFlight, "settle: max payments broadcast and awaiting confirmation at once")
	fs.StringVar(&appName, "app", "nektar", "application prefix for <APP>_PAYEE_KEY (nektar|bbox|borg|bsecret|bstore)")
	fs.StringVar(&dataDir, "data-dir", "", "Nektar data directory override")
	fs.StringVar(&netName, "network", envOr("NEKTAR_NETWORK", "testnet"), "network (testnet|main|regtest)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pos := fs.Args()
	app := strings.ToLower(strings.TrimSpace(appName))
	if app == "" {
		app = "nektar"
	}
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(netName)
	}
	walletDir := filepath.Join(dir, "wallet")

	switch {
	case len(pos) == 1 && pos[0] == "key":
		return runPayeeKey(walletDir, app, outFile)
	case len(pos) >= 2 && pos[0] == "settle":
		if inFlight < 1 || inFlight > payee.MaxInFlight {
			return fmt.Errorf("payee settle: -in-flight %d is outside 1..%d", inFlight, payee.MaxInFlight)
		}
		return runPayeeSettle(context.Background(), dir, netName, app, pos[1:], inFlight)
	default:
		return errors.New("usage: nektar payee key -out <FILE|-> [-app nektar] | nektar payee settle <payments.jsonl>... [-in-flight N]")
	}
}

func runPayeeKey(walletDir, app, out string) error {
	if out == "" {
		return errors.New("payee key writes a secret: specify -out <FILE> (created at mode 0600) or -out -")
	}
	if _, err := nwallet.LoadOrCreateIdentity(walletDir); err != nil {
		return err
	}
	k, err := payee.HomeKey(walletDir, "nektar")
	if err != nil {
		return err
	}
	env := payee.KeyEnv(app)
	if out == "-" {
		fmt.Fprint(os.Stdout, payee.KeyLine(env, k))
		fmt.Fprintln(os.Stderr, payee.PrintedKeyNote)
		return nil
	}
	note, err := payee.CreateKeyFile(out, env, k)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, note)
	return nil
}

type payeeFileRecord struct {
	mu           sync.Mutex
	path         string
	settled      map[string]bool
	unsettleable map[string]string
}

func openPayeeFileRecord(path string) *payeeFileRecord {
	r := &payeeFileRecord{
		path:         path,
		settled:      make(map[string]bool),
		unsettleable: make(map[string]string),
	}
	if raw, err := os.ReadFile(path); err == nil {
		var disk struct {
			Settled      map[string]bool   `json:"settled"`
			Unsettleable map[string]string `json:"unsettleable"`
		}
		if json.Unmarshal(raw, &disk) == nil {
			if disk.Settled != nil {
				r.settled = disk.Settled
			}
			if disk.Unsettleable != nil {
				r.unsettleable = disk.Unsettleable
			}
		}
	}
	return r
}

func (r *payeeFileRecord) saveLocked() error {
	raw, err := json.MarshalIndent(map[string]any{
		"settled":      r.settled,
		"unsettleable": r.unsettleable,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

func (r *payeeFileRecord) IsSettled(txid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settled[txid]
}

func (r *payeeFileRecord) IsUnsettleable(txid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.unsettleable[txid]
	return ok
}

func (r *payeeFileRecord) RecordSettled(txid string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settled[txid] = true
	return r.saveLocked()
}

func (r *payeeFileRecord) RecordUnsettleable(txid, why string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsettleable[txid] = why
	return r.saveLocked()
}

func runPayeeSettle(ctx context.Context, dataDir, netName, app string, paths []string, inFlight int) error {
	ps, err := payee.ReadLedgers(os.Stderr, paths...)
	if err != nil {
		return err
	}
	rt, err := openRuntime(ctx, netName, dataDir, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	rec := openPayeeFileRecord(filepath.Join(rt.dataDir, "payee-settled.json"))
	w := rt.mem.Chain().WalletInterface()
	if w == nil {
		return errors.New("payee settle: wallet interface unavailable")
	}

	var rep payee.Report
	sem := make(chan struct{}, inFlight)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, p := range ps {
		if rec.IsSettled(p.Txid) {
			rep.Before++
			continue
		}
		if rec.IsUnsettleable(p.Txid) {
			rep.RefusedBefore++
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(pay payee.Payment) {
			defer wg.Done()
			defer func() { <-sem }()
			beef, dErr := base64.StdEncoding.DecodeString(pay.Beef)
			if dErr != nil {
				mu.Lock()
				rep.NotSettled++
				mu.Unlock()
				fmt.Fprintf(os.Stderr, "payment %s: invalid base64 BEEF: %v\n", pay.Txid, dErr)
				return
			}
			rem, rErr := purse.Remittance(pay.DerivationPrefix, pay.DerivationSuffix, pay.SenderIdentityKey)
			if rErr != nil {
				mu.Lock()
				rep.NotSettled++
				mu.Unlock()
				fmt.Fprintf(os.Stderr, "payment %s: invalid remittance: %v\n", pay.Txid, rErr)
				return
			}
			_, iErr := w.InternalizeAction(ctx, sdkwallet.InternalizeActionArgs{
				Tx:          beef,
				Description: app + " priced question " + payee.Field(pay.Class),
				Labels:      []string{app, "payee"},
				Outputs: []sdkwallet.InternalizeOutput{{
					OutputIndex:       pay.OutputIndex,
					Protocol:          sdkwallet.InternalizeProtocolWalletPayment,
					PaymentRemittance: rem,
				}},
			}, "nektar")
			mu.Lock()
			defer mu.Unlock()
			if iErr != nil {
				rep.NotSettled++
				fmt.Fprintf(os.Stderr, "payment %s (%d sat, %s): NOT SETTLED: %s\n", pay.Txid, pay.Satoshis, payee.Field(pay.Class), payee.Field(iErr.Error()))
				return
			}
			if rErr := rec.RecordSettled(pay.Txid); rErr != nil {
				fmt.Fprintf(os.Stderr, "payment %s: failed to record settled ledger entry: %s\n", pay.Txid, payee.Field(rErr.Error()))
			}
			rep.Settled++
			rep.Sats += pay.Satoshis
			fmt.Fprintf(os.Stdout, "settled %s: %d sat for %s\n", pay.Txid, pay.Satoshis, payee.Field(pay.Class))
		}(p)
	}
	wg.Wait()
	bal, _ := rt.mem.Chain().Balance(ctx)
	rep.PoolOutputs = bal.SpendableCount
	rep.PoolSats = bal.SpendableSats
	fmt.Fprintln(os.Stdout, rep.String())
	if problem := rep.Problem(); problem != "" {
		return errors.New(problem)
	}
	return nil
}
