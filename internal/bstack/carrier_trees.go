package bstack

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bcommon/mint"
	"github.com/lightwebinc/bcommon/producer"
	"github.com/lightwebinc/bcommon/publish"
)

const maxCarrierTreeHistory = 16

// PersistedCarrierTrees is the durable JSON state persisted for a CarrierPostage instance,
// directly storing LightBSV's canonical funding.Tree records.
type PersistedCarrierTrees struct {
	Current *funding.Tree  `json:"current,omitempty"`
	Held    []funding.Tree `json:"held,omitempty"`
	History []funding.Tree `json:"history,omitempty"`
}

// CarrierFundFunc funds and broadcasts a carrier funding tree of `count` outputs locked to `fundLock`.
type CarrierFundFunc func(ctx context.Context, fundLock *script.Script, count int) (tx *transaction.Transaction, mp *transaction.MerklePath, height uint32, err error)

// CarrierPostageConfig configures a LightBSV producer.Trees + funding.Tree postage allocator.
type CarrierPostageConfig struct {
	IdentityPubHex string
	Params         carrier.Params
	Topic          string
	Width          int
	OutputSats     uint64
	Ahead          uint32
	Fund        CarrierFundFunc
	LookupProof func(ctx context.Context, txid string) (*transaction.MerklePath, uint32, bool)
	VerifyRoot  func(ctx context.Context, root *chainhash.Hash, height uint32) bool
	LoadState      func() (PersistedCarrierTrees, bool)
	SaveState      func(PersistedCarrierTrees) error
	PublishTree    func(ctx context.Context, topic string, treeBEEF []byte)
	AllocSweepFee  func(ctx context.Context) (feeTx *transaction.Transaction, feeVout uint32, feeUnlocker transaction.UnlockingScriptTemplate, changeLock *script.Script, fees mint.Fees, err error)
}

type postageTreeState struct {
	cur        *funding.Tree
	history    []funding.Tree
	activeLock *script.Script
	save       func()
}

func (s *postageTreeState) Current() *funding.Tree {
	return s.cur
}

func countLeadingMatchingOutputs(tx *transaction.Transaction, lock *script.Script) uint32 {
	if tx == nil || lock == nil || len(*lock) == 0 {
		return 0
	}
	want := []byte(*lock)
	var n uint32
	for _, out := range tx.Outputs {
		if out == nil || out.LockingScript == nil || !bytes.Equal(*out.LockingScript, want) {
			break
		}
		n++
	}
	return n
}

func clampTreeCountToLock(t *funding.Tree, lock *script.Script) bool {
	if t == nil || lock == nil || len(*lock) == 0 || t.RawHex == "" {
		return false
	}
	tx, err := funding.Rebuild(t.RawHex, t.BumpHex, t.BeefHex)
	if err != nil || tx == nil {
		return false
	}
	actual := countLeadingMatchingOutputs(tx, lock)
	changed := false
	if actual < t.Count {
		t.Count = actual
		changed = true
	}
	if t.Next > t.Count {
		t.Next = t.Count
		changed = true
	}
	return changed
}

func (s *postageTreeState) Adopt(t funding.Tree) error {
	cp := t
	clampTreeCountToLock(&cp, s.activeLock)
	s.cur = &cp
	s.history = producer.Index(s.history, &cp)
	if len(s.history) > maxCarrierTreeHistory {
		s.history = append([]funding.Tree(nil), s.history[len(s.history)-maxCarrierTreeHistory:]...)
	}
	if s.save != nil {
		s.save()
	}
	return nil
}

type localTreeFacadeTransport struct {
	publishFn func(ctx context.Context, topic string, treeBEEF []byte)
}

func (rt localTreeFacadeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	topic := strings.TrimSpace(req.Header.Get("x-topics"))
	if topic == "" {
		topic = "tm_carrier"
	}
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		_ = req.Body.Close()
	}
	if rt.publishFn != nil && len(body) > 0 {
		rt.publishFn(req.Context(), topic, body)
	}
	raw, _ := json.Marshal(map[string]any{
		topic: map[string]any{
			"outputsToAdmit": []uint32{0},
			"coinsToRetain":  []uint32{},
		},
	})
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}, nil
}

// CarrierPostage unifies PushDrop carrier funding-tree management across Nektar (market ads,
// bbox envelopes/receipts, blogs batches, bfinger records, and beefcat streams) directly on
// lightwebinc/bcommon/producer.Trees + bcommon/funding.Tree + bcommon/carrier.Mint.
type CarrierPostage struct {
	mu             sync.Mutex
	cfg            CarrierPostageConfig
	state          *postageTreeState
	kept           *producer.Kept
	trees          *producer.Trees
	cachedFundLock *script.Script
	closed         bool
}

// NewCarrierPostage opens a CarrierPostage allocator backed by bcommon/producer.Trees.
func NewCarrierPostage(cfg CarrierPostageConfig) *CarrierPostage {
	if cfg.Width <= 0 {
		cfg.Width = 64
	}
	if cfg.Topic == "" {
		cfg.Topic = "tm_nektar"
	}
	p := &CarrierPostage{
		cfg:   cfg,
		state: &postageTreeState{},
	}
	p.state.save = p.persistLocked
	p.kept = &producer.Kept{
		Load: p.loadTreeTxLocked,
	}
	payer := &producer.Payer{
		Kept: p.kept,
	}
	sats := cfg.OutputSats
	if sats == 0 {
		sats = 1
	}
	p.trees = &producer.Trees{
		Payer:    payer,
		State:    p.state,
		Identity: strings.ToLower(strings.TrimSpace(cfg.IdentityPubHex)),
		Count:    cfg.Width,
		Sats:     sats,
		Ahead:    cfg.Ahead,
		Topic:    cfg.Topic,
		Facade: &publish.Facade{
			Base: "http://127.0.0.1",
			HTTP: &http.Client{Transport: localTreeFacadeTransport{publishFn: cfg.PublishTree}},
		},
	}

	if cfg.LoadState != nil {
		if loaded, ok := cfg.LoadState(); ok {
			if treeMeetsMinSats(loaded.Current, sats) {
				p.state.cur = loaded.Current
			}
			p.state.history = loaded.History
			for _, h := range loaded.Held {
				if treeMeetsMinSats(&h, sats) {
					_ = p.trees.Hold(h)
				}
			}
		}
	}
	return p
}

func treeMeetsMinSats(t *funding.Tree, minSats uint64) bool {
	if t == nil {
		return false
	}
	if minSats <= 1 {
		return true
	}
	tx, err := funding.Rebuild(t.RawHex, t.BumpHex, t.BeefHex)
	if err != nil || tx == nil || len(tx.Outputs) == 0 || tx.Outputs[0] == nil {
		return false
	}
	return tx.Outputs[0].Satoshis >= minSats
}

func (p *CarrierPostage) loadTreeTxLocked(txid string) (*transaction.Transaction, error) {
	if p.state.cur != nil && p.state.cur.Txid == txid {
		return funding.Rebuild(p.state.cur.RawHex, p.state.cur.BumpHex, p.state.cur.BeefHex)
	}
	for i := len(p.state.history) - 1; i >= 0; i-- {
		h := p.state.history[i]
		if h.Txid == txid {
			return funding.Rebuild(h.RawHex, h.BumpHex, h.BeefHex)
		}
	}
	return nil, fmt.Errorf("bstack: funding tree %s not found in postage state", txid)
}

func (p *CarrierPostage) persistLocked() {
	if p.cfg.SaveState == nil {
		return
	}
	snap := PersistedCarrierTrees{
		History: append([]funding.Tree(nil), p.state.history...),
	}
	if p.state.cur != nil {
		cp := *p.state.cur
		snap.Current = &cp
	}
	if err := p.cfg.SaveState(snap); err != nil {
		log.Printf("bstack: persist carrier trees: %v", err)
	}
}

// SpendSlot allocates one 1-sat funding output from the active funding.Tree (minting or switching
// to an Ahead tree via producer.Trees.Spend when exhausted).
func (p *CarrierPostage) SpendSlot(ctx context.Context, protoWallet sdkwallet.Interface) (*transaction.Transaction, uint32, error) {
	if protoWallet == nil {
		return nil, 0, errors.New("bstack: wallet required for carrier postage")
	}

	treeTx, vout, err := p.spendSlotLocked(ctx, protoWallet)
	if err != nil {
		return nil, 0, err
	}
	if treeTx != nil && treeTx.MerklePath == nil && p.cfg.LookupProof != nil {
		txid := treeTx.TxID().String()
		if mp, h, ok := p.cfg.LookupProof(ctx, txid); ok && mp != nil {
			p.OnTxMined(txid, h, mp)
			cp := *treeTx
			cp.MerklePath = mp
			treeTx = &cp
		}
	}
	return stripMinedFundAncestors(treeTx), vout, nil
}

func (p *CarrierPostage) spendSlotLocked(ctx context.Context, protoWallet sdkwallet.Interface) (*transaction.Transaction, uint32, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, 0, errors.New("bstack: carrier postage closed")
	}

	fundLock := p.cachedFundLock
	if fundLock == nil {
		derived, err := carrier.FundingLock(ctx, protoWallet, Originator, p.cfg.Params)
		if err != nil {
			return nil, 0, fmt.Errorf("bstack: derive carrier funding lock: %w", err)
		}
		p.cachedFundLock = derived
		fundLock = derived
	}

	p.state.activeLock = fundLock
	// Self-heal any persisted funding.Tree whose Count exceeds its actual leading fundLock outputs
	// (e.g. when a low-balance Fund callback downsized M=64 -> M=16 plus a trailing P2PKH change output).
	if p.state.cur != nil && clampTreeCountToLock(p.state.cur, fundLock) {
		p.state.history = producer.Index(p.state.history, p.state.cur)
		p.persistLocked()
	}
	if p.state.cur != nil && p.state.cur.Count > 0 && p.trees.Ahead >= p.state.cur.Count {
		p.trees.Ahead = max(uint32(1), p.state.cur.Count/4)
	}

	p.trees.Fund = p.makeFundCallback(fundLock)

	treeTx, vout, err := p.trees.Spend(ctx, 1)
	if err != nil {
		return nil, 0, err
	}
	if int(vout) >= len(treeTx.Outputs) || treeTx.Outputs[vout] == nil || treeTx.Outputs[vout].LockingScript == nil || !bytes.Equal(*treeTx.Outputs[vout].LockingScript, *fundLock) {
		return nil, 0, fmt.Errorf("bstack: carrier slot %s.%d locking script mismatch (refusing to spend non-carrier output)", treeTx.TxID().String(), vout)
	}
	if cur := p.state.Current(); cur != nil {
		cur.Next = vout + 1
		if cur.Count > 0 && p.trees.Ahead >= cur.Count {
			p.trees.Ahead = max(uint32(1), cur.Count/4)
		}
		p.state.history = producer.Index(p.state.history, cur)
	}
	snap := PersistedCarrierTrees{
		Held:    p.trees.Held(),
		History: append([]funding.Tree(nil), p.state.history...),
	}
	if p.state.cur != nil {
		cp := *p.state.cur
		snap.Current = &cp
	}
	if p.cfg.SaveState != nil {
		if err := p.cfg.SaveState(snap); err != nil {
			log.Printf("bstack: persist carrier trees: %v", err)
		}
	}
	return treeTx, vout, nil
}

func (p *CarrierPostage) makeFundCallback(fundLock *script.Script) func(context.Context, int) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
	return func(fCtx context.Context, count int) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
		if p.cfg.Fund == nil {
			return nil, nil, 0, errors.New("bstack: carrier postage Fund callback not configured")
		}
		tx, mp, h, fErr := p.cfg.Fund(fCtx, fundLock, count)
		if fErr != nil {
			return nil, nil, 0, fErr
		}
		if mp != nil && p.cfg.VerifyRoot != nil {
			root, rErr := mp.ComputeRoot(tx.TxID())
			if rErr != nil || root == nil || !p.cfg.VerifyRoot(fCtx, root, mp.BlockHeight) {
				mp = nil
				tx.MerklePath = nil
			}
		}
		if actual := countLeadingMatchingOutputs(tx, fundLock); actual > 0 && p.trees.Ahead >= actual {
			p.trees.Ahead = max(uint32(1), actual/4)
		}
		return tx, mp, h, nil
	}
}

// stripMinedFundAncestors returns a shallow clone of a mined funding-tree tx whose
// MerklePath is minimized to its single txid and whose inputs carry nil SourceTransactions,
// guaranteeing AtomicBEEF encodes strictly 1 BUMP + 2 transactions (LightBSV boxrec Rule 2).
func stripMinedFundAncestors(fundTx *transaction.Transaction) *transaction.Transaction {
	if fundTx == nil || fundTx.MerklePath == nil {
		return fundTx
	}
	mp := fundTx.MerklePath
	if txHash := fundTx.TxID(); txHash != nil && !chaintoken.MinimalPath(mp, *txHash) {
		if m, err := chaintoken.Minimal(mp, *txHash); err == nil && m != nil {
			mp = m
		}
	}
	cp := *fundTx
	cp.MerklePath = mp
	if len(fundTx.Inputs) > 0 {
		cleanIns := make([]*transaction.TransactionInput, len(fundTx.Inputs))
		for i, in := range fundTx.Inputs {
			if in == nil {
				continue
			}
			ic := *in
			ic.SourceTransaction = nil
			cleanIns[i] = &ic
		}
		cp.Inputs = cleanIns
	}
	return &cp
}

// MintCarrier allocates the next funding slot and mints an unmineable bcommon/carrier PushDrop transaction.
func (p *CarrierPostage) MintCarrier(ctx context.Context, protoWallet sdkwallet.Interface, payload []byte) (beef []byte, fundingOutpoint string, carrierTxID string, err error) {
	fundTx, vout, err := p.SpendSlot(ctx, protoWallet)
	if err != nil {
		return nil, "", "", err
	}
	if fundTx.MerklePath == nil && p.cfg.LookupProof != nil {
		txid := fundTx.TxID().String()
		if mp, h, ok := p.cfg.LookupProof(ctx, txid); ok && mp != nil {
			p.OnTxMined(txid, h, mp)
			cp := *fundTx
			cp.MerklePath = mp
			fundTx = &cp
		}
	}
	fundTx = stripMinedFundAncestors(fundTx)
	carrierTx, err := carrier.Mint(ctx, protoWallet, Originator, p.cfg.Params, payload, fundTx, vout)
	if err != nil {
		return nil, "", "", fmt.Errorf("bstack: carrier.Mint: %w", err)
	}
	if len(carrierTx.Inputs) > 0 {
		carrierTx.Inputs[0].SourceTransaction = fundTx
	}
	beef, err = carrierTx.AtomicBEEF(false)
	if err != nil {
		return nil, "", "", fmt.Errorf("bstack: encode carrier AtomicBEEF: %w", err)
	}
	return beef, fmt.Sprintf("%s.%d", fundTx.TxID().String(), vout), carrierTx.TxID().String(), nil
}

// RetractSlot builds and signs a mineable kill-switch sweep spending (treeTxID, vout) on chain via
// LightBSV bcommon/carrier.SweepAt so overlay hosts durably evict the carrier spending that funding output.
func (p *CarrierPostage) RetractSlot(ctx context.Context, protoWallet sdkwallet.Interface, treeTxID string, vout uint32) (string, []byte, error) {
	if protoWallet == nil {
		return "", nil, errors.New("bstack: wallet required for carrier retraction")
	}
	p.mu.Lock()
	fundTx, err := p.loadTreeTxLocked(treeTxID)
	p.mu.Unlock()
	if err != nil || fundTx == nil {
		return "", nil, fmt.Errorf("bstack: funding tree %s not held locally: %w", treeTxID, err)
	}
	if uint64(vout) >= uint64(len(fundTx.Outputs)) {
		return "", nil, fmt.Errorf("bstack: funding vout %d out of range", vout)
	}
	var (
		feeTx       *transaction.Transaction
		feeVout     uint32
		feeUnlocker transaction.UnlockingScriptTemplate
		changeLock  *script.Script
		fees        mint.Fees
	)
	if p.cfg.AllocSweepFee != nil {
		fTx, fVout, fUnl, chg, fPol, fErr := p.cfg.AllocSweepFee(ctx)
		if fErr != nil {
			return "", nil, fmt.Errorf("bstack: allocate sweep fee input: %w", fErr)
		}
		feeTx, feeVout, feeUnlocker, changeLock, fees = fTx, fVout, fUnl, chg, fPol
	}
	if changeLock == nil {
		var lErr error
		changeLock, lErr = carrier.FundingLock(ctx, protoWallet, Originator, p.cfg.Params)
		if lErr != nil {
			return "", nil, lErr
		}
	}
	sweepTx, err := carrier.SweepAt(
		ctx,
		protoWallet,
		Originator,
		p.cfg.Params,
		fundTx,
		[]uint32{vout},
		feeTx,
		feeVout,
		feeUnlocker,
		changeLock,
		fees,
	)
	if err != nil {
		return "", nil, fmt.Errorf("bstack: carrier.SweepAt: %w", err)
	}
	sweepBEEF, err := sweepTx.AtomicBEEF(false)
	if err != nil {
		return "", nil, err
	}
	return sweepTx.TxID().String(), sweepBEEF, nil
}

// OnTxMined upgrades any held funding.Tree matching txid with its minimal verified BUMP.
func (p *CarrierPostage) OnTxMined(txid string, height uint32, mp *transaction.MerklePath) {
	if p == nil || txid == "" || mp == nil {
		return
	}
	txHash, err := chainhash.NewHashFromHex(txid)
	if err != nil {
		return
	}
	if p.cfg.VerifyRoot != nil {
		root, rErr := mp.ComputeRoot(txHash)
		if rErr != nil || root == nil || !p.cfg.VerifyRoot(context.Background(), root, height) {
			return
		}
	}
	if !chaintoken.MinimalPath(mp, *txHash) {
		if m, mErr := chaintoken.Minimal(mp, *txHash); mErr == nil {
			mp = m
		}
	}
	bumpHex := funding.BumpHex(mp)

	p.mu.Lock()
	defer p.mu.Unlock()

	changed := false
	upgrade := func(t *funding.Tree) {
		if t != nil && t.Txid == txid {
			t.BumpHex = bumpHex
			t.BeefHex = ""
			t.Height = height
			changed = true
		}
	}
	upgrade(p.state.cur)
	for i := range p.state.history {
		upgrade(&p.state.history[i])
	}
	if changed {
		p.kept.Prove(txid, mp)
		p.persistLocked()
	}
}

// HandleReorg strips cached BUMPs at or above forkHeight so orphaned proofs are never carried.
func (p *CarrierPostage) HandleReorg(forkHeight uint32) {
	if p == nil || forkHeight == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	changed := false
	downgrade := func(t *funding.Tree) {
		if t == nil || t.BumpHex == "" || t.Height < forkHeight {
			return
		}
		if tx, err := funding.Rebuild(t.RawHex, "", ""); err == nil && tx != nil {
			if b, bErr := tx.AtomicBEEF(false); bErr == nil {
				t.BeefHex = hex.EncodeToString(b)
			}
		}
		t.BumpHex = ""
		t.Height = 0
		changed = true
	}
	downgrade(p.state.cur)
	for i := range p.state.history {
		downgrade(&p.state.history[i])
	}
	if changed {
		p.persistLocked()
	}
}

// DeriveCarrierFundingLock returns the carrier.FundingLock script for params.
func DeriveCarrierFundingLock(ctx context.Context, w sdkwallet.Interface, params carrier.Params) (*script.Script, error) {
	return carrier.FundingLock(ctx, w, Originator, params)
}

// WarmStock pre-mints one funding.Tree when no active slots exist so first NAT messages do not
// wait on a cold funding transaction or block confirmation.
func (p *CarrierPostage) WarmStock(ctx context.Context, protoWallet sdkwallet.Interface) error {
	if p == nil || protoWallet == nil || p.cfg.Fund == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed || (p.state.cur != nil && p.state.cur.Remaining() > 0) {
		p.mu.Unlock()
		return nil
	}
	fundLock := p.cachedFundLock
	width := p.cfg.Width
	p.mu.Unlock()
	if width <= 0 {
		width = 8
	}
	if fundLock == nil {
		derived, err := carrier.FundingLock(ctx, protoWallet, Originator, p.cfg.Params)
		if err != nil {
			return err
		}
		p.mu.Lock()
		p.cachedFundLock = derived
		p.mu.Unlock()
		fundLock = derived
	}
	tx, mp, h, err := p.cfg.Fund(ctx, fundLock, width)
	if err != nil || tx == nil {
		return err
	}
	actual := countLeadingMatchingOutputs(tx, fundLock)
	if actual == 0 {
		return errors.New("bstack: warm funding tree produced 0 matching lock outputs")
	}
	beefHex, err := funding.KeepBEEF(tx, mp)
	if err != nil {
		return err
	}
	sats := p.cfg.OutputSats
	if sats == 0 {
		sats = 1
	}
	rec := funding.Tree{
		IdentityKeyHex: p.cfg.IdentityPubHex,
		Txid:           tx.TxID().String(),
		RawHex:         tx.Hex(),
		BumpHex:        funding.BumpHex(mp),
		BeefHex:        beefHex,
		Height:         h,
		Sats:           sats,
		Count:          actual,
		Next:           0,
		Funder:         "wallet",
	}
	return p.HoldTree(rec)
}

// HoldTree adopts or enqueues a pre-minted funding.Tree into the CarrierPostage state.
func (p *CarrierPostage) HoldTree(rec funding.Tree) error {
	p.mu.Lock()
	if rec.Count > 0 && p.trees.Ahead > max(uint32(1), rec.Count/4) {
		p.trees.Ahead = max(uint32(1), rec.Count/4)
	}
	if p.state.cur == nil || p.state.cur.Remaining() == 0 {
		_ = p.state.Adopt(rec)
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	return p.trees.Hold(rec)
}

// Snapshot returns copies of the current funding.Tree, held Ahead trees, and retired history.
func (p *CarrierPostage) Snapshot() (*funding.Tree, []funding.Tree, []funding.Tree) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var cur *funding.Tree
	if p.state.cur != nil {
		cp := *p.state.cur
		cur = &cp
	}
	return cur, p.trees.Held(), append([]funding.Tree(nil), p.state.history...)
}

// PostageDepth returns the total remaining carrier slots across the active funding tree
// and all pre-warmed Ahead trees (0 when nil or empty).
func (p *CarrierPostage) PostageDepth() int {
	if p == nil {
		return 0
	}
	cur, held, _ := p.Snapshot()
	total := 0
	if cur != nil {
		total += int(cur.Remaining())
	}
	for i := range held {
		total += int(held[i].Remaining())
	}
	return total
}

// HasProvenSlot reports whether the active funding.Tree currently holds at least one unused
// carrier slot backed by a mined BUMP (refreshing via LookupProof once if needed).
func (p *CarrierPostage) HasProvenSlot(ctx context.Context) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	if p.closed || p.state.cur == nil || p.state.cur.Remaining() == 0 {
		p.mu.Unlock()
		return false
	}
	if p.state.cur.BumpHex != "" {
		p.mu.Unlock()
		return true
	}
	txid := p.state.cur.Txid
	lookup := p.cfg.LookupProof
	p.mu.Unlock()

	if lookup == nil || txid == "" {
		return false
	}
	mp, h, ok := lookup(ctx, txid)
	if !ok || mp == nil {
		return false
	}
	p.OnTxMined(txid, h, mp)
	p.mu.Lock()
	proven := p.state.cur != nil && p.state.cur.Remaining() > 0 && p.state.cur.BumpHex != ""
	p.mu.Unlock()
	return proven
}

// Close drains any background Ahead mints cleanly.
func (p *CarrierPostage) Close(ctx context.Context) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	trees := p.trees
	p.mu.Unlock()
	if trees != nil {
		_ = trees.Wait(ctx)
	}
}
