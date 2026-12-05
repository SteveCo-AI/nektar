package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/bwallet"
	"github.com/lightwebinc/bcommon/payee"
	"github.com/lightwebinc/bcommon/payeecmd"
	"github.com/lightwebinc/bcommon/purse"

	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type bwalletPayeeAdapter struct {
	purse   *purse.Purse
	rt      *runtimeBundle
	mu      sync.Mutex
	pending map[*purse.Incoming]sdkwallet.InternalizeActionArgs
}

func (a *bwalletPayeeAdapter) Check(ctx context.Context, args sdkwallet.InternalizeActionArgs) (*purse.Incoming, error) {
	in, err := a.purse.Check(ctx, args)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.pending[in] = args
	a.mu.Unlock()
	return in, nil
}

func (a *bwalletPayeeAdapter) Broadcast(ctx context.Context, in *purse.Incoming) error {
	return a.purse.Broadcast(ctx, in)
}

func (a *bwalletPayeeAdapter) Await(ctx context.Context, in *purse.Incoming) error {
	return a.purse.Await(ctx, in)
}

func (a *bwalletPayeeAdapter) Take(in *purse.Incoming) error {
	a.mu.Lock()
	args, ok := a.pending[in]
	delete(a.pending, in)
	a.mu.Unlock()
	if !ok {
		return errors.New("payee settle: unchecked incoming payment")
	}
	intCtx := nwallet.WithAlreadyRelayed(nwallet.WithPreverifiedTx(context.Background(), in.Tx))
	_, err := a.rt.mem.Chain().WalletInterface().InternalizeAction(intCtx, args, "nektar")
	return err
}

type runtimePoolView struct {
	rt *runtimeBundle
}

func (v runtimePoolView) Count() int {
	bal, err := v.rt.mem.Chain().Balance(context.Background())
	if err != nil {
		return 0
	}
	return bal.SpendableCount
}

func (v runtimePoolView) Balance() uint64 {
	return v.rt.mem.Chain().BalanceSats()
}

func cmdPayee(args []string) error {
	var appName, dataDir, netName string
	fs := flag.NewFlagSet("payee", flag.ContinueOnError)
	fs.StringVar(&appName, "app", "nektar", "application prefix for <APP>_PAYEE_KEY (nektar|bbox|borg|bsecret|bstore)")
	fs.StringVar(&dataDir, "data-dir", "", "Nektar data directory override")
	fs.StringVar(&netName, "network", envOr("NEKTAR_NETWORK", "testnet"), "network (testnet|main|regtest)")

	cmd := &payeecmd.Command{
		App:    "nektar",
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
	fs.Usage = func() { fmt.Fprintln(os.Stderr, cmd.Help()) }
	flags := cmd.Bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	app := strings.ToLower(strings.TrimSpace(appName))
	if app == "" {
		app = "nektar"
	}
	dir := strings.TrimSpace(dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(netName)
	}
	walletDir := filepath.Join(dir, "wallet")
	pos := fs.Args()
	if len(pos) == 1 && pos[0] == "key" {
		if _, err := nwallet.LoadOrCreateIdentity(walletDir); err != nil {
			return err
		}
	}

	cmd.App = app
	cmd.KeyDir = walletDir
	cmd.Open = func(ctx context.Context) (*payeecmd.Session, error) {
		rt, err := openRuntime(ctx, netName, dir, "")
		if err != nil {
			return nil, err
		}
		book, err := payee.OpenBookFile(filepath.Join(rt.dataDir, "payee-settled.json"))
		if err != nil {
			rt.closeFn()
			return nil, err
		}
		port := rt.mem.Chain()
		p := &purse.Purse{
			Embedded: &bwallet.Embedded{ProtoWallet: port.Engine().ProtoWallet},
			Settler:  port.AcceptanceSettler(),
			Headers:  port.Tracker(),
		}
		return &payeecmd.Session{
			Payer: &bwalletPayeeAdapter{
				purse:   p,
				rt:      rt,
				pending: make(map[*purse.Incoming]sdkwallet.InternalizeActionArgs),
			},
			Record: book.Record(),
			Pool:   runtimePoolView{rt: rt},
			Close:  rt.closeFn,
		}, nil
	}
	return cmd.Run(context.Background(), flags, pos)
}
