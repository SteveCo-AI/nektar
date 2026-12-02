package bstack

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"
)

// BwebSiteChainState persists a publisher's own resumable bweb site chain state (mirroring Lightweb's
// sites.json for seq continuation and crash recovery — NEVER used as a serving or verification fallback).
type BwebSiteChainState struct {
	SiteIDHex        string                  `json:"siteId"`
	Bucket           string                  `json:"bucket"`
	BucketIDHex      string                  `json:"bucketId"`
	OwnerHex         string                  `json:"owner"`
	TreeTx           *ResumableTx            `json:"treeTx,omitempty"`
	TokenTx          *ResumableTx            `json:"tokenTx,omitempty"`
	ParentTx         *ResumableTx            `json:"parentTx,omitempty"`
	Seq              uint64                  `json:"seq"`
	TokenSubmitted   bool                    `json:"tokenSubmitted,omitempty"`
	PendingTokenTx   *ResumableTx            `json:"pendingTokenTx,omitempty"`
	PendingSeq       uint64                  `json:"pendingSeq,omitempty"`
	BucketState      *BstoreBucketChainState `json:"bucketState,omitempty"`
	OutcomeTree      *ResumableTx            `json:"outcomeTree,omitempty"`
	OutcomeTreeNext  uint32                  `json:"outcomeTreeNext,omitempty"`
	OutcomeTreeWidth uint32                  `json:"outcomeTreeWidth,omitempty"`
}

// BwebSiteSettingsInput specifies the settings anchored into a bws\x01 site token.
type BwebSiteSettingsInput struct {
	Bucket   string
	BucketID [32]byte
	Hosts    []string
	Index    string
	ErrorDoc string
	Public   bool
	Headers  []siterec.Rule
}

// BwebSitePublishResult summarizes a real mined bweb site token publication.
type BwebSitePublishResult struct {
	SiteID    [32]byte
	SiteIDHex string
	Topic     string
	BdnsTXT   string
	TokenTxID string
	Seq       uint64
	Site      *siterec.Site
}

// BwebSitePublisher mints real mined bweb site tokens (bws\x01), hosting terms (bwt\x01),
// serving advertisements (bwa\x01), outcome carriers (bwo\x01), and hosting race settlements.
type BwebSitePublisher struct {
	Minter       ChainMinter
	Submit       OverlaySubmitFunc
	Lookup       OverlayLookupFunc
	RegisterSite func(ctx context.Context, siteID [32]byte) error
	SaveState    func(*BwebSiteChainState) error
	HTTPClient   *http.Client
	Now          func() time.Time
}

func (p *BwebSitePublisher) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *BwebSitePublisher) save(st *BwebSiteChainState) {
	if p != nil && p.SaveState != nil && st != nil {
		if err := p.SaveState(st); err != nil {
			log.Printf("bstack: save bweb site state: %v", err)
		}
	}
}

func (p *BwebSitePublisher) httpClient() *http.Client {
	if p != nil && p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// PublishSite mints (or advances to seq+1) a real mined bws\x01 site token on tm_bweb_<site>.
// Fails closed if any mined transaction is refused or the overlay host rejects TokenBEEF.
func (p *BwebSitePublisher) PublishSite(
	ctx context.Context,
	st *BwebSiteChainState,
	in BwebSiteSettingsInput,
	wait time.Duration,
) (*BwebSiteChainState, *BwebSitePublishResult, error) {
	if p == nil || p.Minter == nil || p.Submit == nil {
		return st, nil, errors.New("bweb publish: minter and overlay submitter are required")
	}
	ownerPub, err := hex.DecodeString(strings.TrimSpace(p.Minter.IdentityPubHex()))
	if err != nil || len(ownerPub) != 33 {
		return st, nil, errors.New("bweb publish: invalid compressed owner identity key")
	}
	w := p.Minter.BRC100Wallet()
	if w == nil {
		return st, nil, errors.New("bweb publish: BRC-100 wallet interface required")
	}
	if in.BucketID == ([32]byte{}) {
		return st, nil, errors.New("bweb publish: real mined bstore BucketID is required")
	}
	if err := storerec.CheckBucket(in.Bucket); err != nil {
		return st, nil, fmt.Errorf("bweb publish: invalid bucket %q: %w", in.Bucket, err)
	}

	if st == nil {
		st = &BwebSiteChainState{
			Bucket:      in.Bucket,
			BucketIDHex: hex.EncodeToString(in.BucketID[:]),
			OwnerHex:    hex.EncodeToString(ownerPub),
		}
	}

	// 1. Ensure mined site-chain output (tag 62 77 02) exists; fixes real SiteID = SHA-256("bweb site id v1" || owner || treeTxid || 0).
	if st.TreeTx == nil {
		chainLock, lErr := siterec.SiteChainDerivation.Lock(ctx, w, Originator, [][]byte{siterec.TagFunding}, false)
		if lErr != nil {
			return st, nil, fmt.Errorf("bweb publish: lock site-chain output: %w", lErr)
		}
		treeTx, bErr := p.Minter.BroadcastOutputs(ctx, []*transaction.TransactionOutput{{
			Satoshis:      chainOutputMinSats,
			LockingScript: chainLock,
		}}, "Mint bweb site-chain output", []string{"bweb", "site-chain"})
		if bErr != nil {
			return st, nil, fmt.Errorf("bweb publish: broadcast site-chain output: %w", bErr)
		}
		sid := siterec.SiteID(ownerPub, [32]byte(*treeTx.TxID()), 0)
		st.TreeTx = NewResumableTx(treeTx)
		st.SiteIDHex = hex.EncodeToString(sid[:])
		st.Bucket = in.Bucket
		st.BucketIDHex = hex.EncodeToString(in.BucketID[:])
		p.save(st)
	}
	treeTx, err := ensureResumableMined(ctx, p.Minter, st.TreeTx, wait)
	if err != nil {
		p.save(st)
		return st, nil, fmt.Errorf("bweb publish: wait site-chain output %s: %w", st.TreeTx.Txid, err)
	}
	p.save(st)

	originTxid := [32]byte(*treeTx.TxID())
	siteID := siterec.SiteID(ownerPub, originTxid, 0)
	st.SiteIDHex = hex.EncodeToString(siteID[:])
	topic := siterec.Topic(siteID)

	if p.RegisterSite != nil {
		if rErr := p.RegisterSite(ctx, siteID); rErr != nil {
			return st, nil, fmt.Errorf("bweb publish: register site %s on hub: %w", st.SiteIDHex, rErr)
		}
	}

	// 2. Finish any pending site token from an interrupted run before advancing.
	if st.PendingTokenTx != nil {
		if err := p.finishPendingSiteToken(ctx, st, topic, wait); err != nil {
			p.save(st)
			return st, nil, err
		}
	}

	// 3. Mint seq 0 (spending treeTx:0 alone) or seq N+1 (spending prevTokenTx:0).
	var nextSeq uint64
	var prevHash [32]byte
	var parentTx *transaction.Transaction
	var fuelFromWallet bool
	unlockDeriv := siterec.SiteChainDerivation
	if st.TokenTx == nil {
		nextSeq = 0
		parentTx = treeTx
		fuelFromWallet = false // seq 0 MUST spend exactly one input from treeTx (siterec.Admit)
	} else {
		prevTx, rErr := st.TokenTx.Rebuild()
		if rErr != nil {
			return st, nil, fmt.Errorf("bweb publish: rebuild previous site token: %w", rErr)
		}
		nextSeq = st.Seq + 1
		prevHash = [32]byte(*prevTx.TxID())
		parentTx = prevTx
		fuelFromWallet = true
		unlockDeriv = siterec.SiteDerivation
	}

	siteRec, recBytes, err := BuildBwebSiteRecord(BwebPublishInput{
		Bucket:     st.Bucket,
		BucketID:   in.BucketID,
		OwnerPub:   ownerPub,
		OriginTxid: originTxid,
		OriginVout: 0,
		Seq:        nextSeq,
		Prev:       prevHash,
		Hosts:      in.Hosts,
		Index:      in.Index,
		ErrorDoc:   in.ErrorDoc,
		Public:     in.Public,
		Headers:    in.Headers,
		Created:    uint64(p.now().Unix()),
	})
	if err != nil {
		return st, nil, err
	}
	tokLock, err := SignBwebSiteTokenScript(ctx, w, recBytes)
	if err != nil {
		return st, nil, fmt.Errorf("bweb publish: sign site token script: %w", err)
	}
	unlocker := unlockDeriv.Unlocker(ctx, w, Originator)
	siteTx, err := p.Minter.BroadcastSpendInput(
		ctx,
		parentTx,
		0,
		[]*transaction.TransactionOutput{{Satoshis: 1, LockingScript: tokLock}},
		fuelFromWallet,
		func(tx *transaction.Transaction) (*script.Script, error) {
			return unlocker.Sign(tx, 0)
		},
		fmt.Sprintf("Anchor bweb site %s (seq %d)", st.SiteIDHex[:12], nextSeq),
		[]string{"bweb", "site-token"},
	)
	if err != nil {
		return st, nil, fmt.Errorf("bweb publish: broadcast site token seq %d: %w", nextSeq, err)
	}
	st.PendingTokenTx = NewResumableTx(siteTx)
	st.PendingSeq = nextSeq
	p.save(st)

	if err := p.finishPendingSiteToken(ctx, st, topic, wait); err != nil {
		p.save(st)
		return st, nil, err
	}

	return st, &BwebSitePublishResult{
		SiteID:    siteID,
		SiteIDHex: st.SiteIDHex,
		Topic:     topic,
		BdnsTXT:   BdnsBindingTXT(siteID),
		TokenTxID: st.TokenTx.Txid,
		Seq:       st.Seq,
		Site:      siteRec,
	}, nil
}

func (p *BwebSitePublisher) finishPendingSiteToken(ctx context.Context, st *BwebSiteChainState, topic string, wait time.Duration) error {
	tokTx, err := ensureResumableMined(ctx, p.Minter, st.PendingTokenTx, wait)
	if err != nil {
		return fmt.Errorf("bweb publish: wait site token %s (seq %d): %w", st.PendingTokenTx.Txid, st.PendingSeq, err)
	}
	parentRT := st.TokenTx
	if parentRT == nil {
		parentRT = st.TreeTx
	}
	parentTx, err := parentRT.Rebuild()
	if err != nil {
		return fmt.Errorf("bweb publish: rebuild parent tx: %w", err)
	}
	tokBEEF, err := chaintoken.TokenBEEF(tokTx, parentTx)
	if err != nil {
		return fmt.Errorf("bweb publish: build site TokenBEEF: %w", err)
	}
	if err := p.Submit(ctx, tokBEEF, []string{topic}); err != nil {
		return fmt.Errorf("bweb publish: submit site token seq %d to %s: %w", st.PendingSeq, topic, err)
	}
	st.ParentTx = parentRT
	st.TokenTx = st.PendingTokenTx
	st.Seq = st.PendingSeq
	st.TokenSubmitted = true
	st.PendingTokenTx = nil
	p.save(st)
	return nil
}

// MintHostingTerms mints, mines, and submits a bwt\x01 hosting terms transaction + honor-escrow
// hosting output (tag 62 77 03) to tm_bweb_<site> (bweb/docs/spec.md §3 & §6).
func (p *BwebSitePublisher) MintHostingTerms(
	ctx context.Context,
	siteID [32]byte,
	sats, minPassT, paidK, termSec, deadlineBlocks, checkC, firstByteMs uint64,
	wait time.Duration,
) (*transaction.Transaction, *siterec.Terms, error) {
	if p == nil || p.Minter == nil || p.Submit == nil {
		return nil, nil, errors.New("bweb terms: minter and overlay submitter are required")
	}
	ownerPub, err := hex.DecodeString(strings.TrimSpace(p.Minter.IdentityPubHex()))
	if err != nil || len(ownerPub) != 33 {
		return nil, nil, errors.New("bweb terms: invalid compressed owner identity key")
	}
	w := p.Minter.BRC100Wallet()
	if w == nil {
		return nil, nil, errors.New("bweb terms: BRC-100 wallet interface required")
	}
	// Output 0 is terms record (1 sat), Output 1 is hosting escrow output (sats).
	terms, recBytes, err := BuildBwebHostingTerms(siteID, ownerPub, 1, sats, minPassT, paidK, termSec, deadlineBlocks, checkC, firstByteMs)
	if err != nil {
		return nil, nil, err
	}
	termsLock, err := siterec.TermsDerivation.Lock(ctx, w, Originator, [][]byte{siterec.TagTerms, recBytes}, true)
	if err != nil {
		return nil, nil, fmt.Errorf("bweb terms: lock terms output: %w", err)
	}
	hostKey, err := siterec.LockingKey(siterec.HostingDerivation, ownerPub)
	if err != nil {
		return nil, nil, fmt.Errorf("bweb terms: derive hosting key: %w", err)
	}
	hostLock := script.Script(siterec.HostingScript(hostKey))

	tx, err := p.Minter.BroadcastOutputs(ctx, []*transaction.TransactionOutput{
		{Satoshis: 1, LockingScript: termsLock},
		{Satoshis: sats, LockingScript: &hostLock},
	}, fmt.Sprintf("Mint bweb hosting terms (%d sats)", sats), []string{"bweb", "hosting-terms"})
	if err != nil {
		return nil, nil, fmt.Errorf("bweb terms: broadcast: %w", err)
	}
	rt := NewResumableTx(tx)
	minedTx, err := ensureResumableMined(ctx, p.Minter, rt, wait)
	if err != nil {
		return tx, terms, fmt.Errorf("bweb terms: wait mined %s: %w", rt.Txid, err)
	}
	aloneBEEF, err := AloneBEEF(minedTx)
	if err != nil {
		return minedTx, terms, err
	}
	topic := siterec.Topic(siteID)
	if err := p.Submit(ctx, aloneBEEF, []string{topic}); err != nil {
		return minedTx, terms, fmt.Errorf("bweb terms: submit to %s: %w", topic, err)
	}
	return minedTx, terms, nil
}

// MintAdvertisement mints, mines, and submits a bwa\x01 serving advertisement (or renewal spending prevAdTx:prevAdVout)
// to tm_bweb_<site> (bweb/docs/spec.md §4 & §6).
func (p *BwebSitePublisher) MintAdvertisement(
	ctx context.Context,
	siteID [32]byte,
	adURL, location, country, subdivision string,
	expiryUnix uint64,
	prevAdTx *transaction.Transaction,
	prevAdVout uint32,
	wait time.Duration,
) (*transaction.Transaction, *siterec.Advertisement, error) {
	if p == nil || p.Minter == nil || p.Submit == nil {
		return nil, nil, errors.New("bweb ad: minter and overlay submitter are required")
	}
	hostPub, err := hex.DecodeString(strings.TrimSpace(p.Minter.IdentityPubHex()))
	if err != nil || len(hostPub) != 33 {
		return nil, nil, errors.New("bweb ad: invalid compressed host identity key")
	}
	w := p.Minter.BRC100Wallet()
	if w == nil {
		return nil, nil, errors.New("bweb ad: BRC-100 wallet interface required")
	}
	ad := &siterec.Advertisement{
		Host:        hostPub,
		Site:        siteID,
		URL:         strings.TrimRight(strings.TrimSpace(adURL), "/"),
		Location:    strings.ToUpper(strings.TrimSpace(location)),
		Country:     strings.ToUpper(strings.TrimSpace(country)),
		Subdivision: strings.ToUpper(strings.TrimSpace(subdivision)),
		Expiry:      expiryUnix,
	}
	recBytes, err := ad.Encode()
	if err != nil {
		return nil, nil, fmt.Errorf("bweb ad: encode: %w", err)
	}
	adLock, err := siterec.ServeDerivation.Lock(ctx, w, Originator, [][]byte{siterec.TagServe, recBytes}, true)
	if err != nil {
		return nil, nil, fmt.Errorf("bweb ad: lock serve output: %w", err)
	}
	out := &transaction.TransactionOutput{Satoshis: 1, LockingScript: adLock}

	var tx *transaction.Transaction
	if prevAdTx != nil {
		unlocker := siterec.ServeDerivation.Unlocker(ctx, w, Originator)
		tx, err = p.Minter.BroadcastSpendInput(
			ctx,
			prevAdTx,
			prevAdVout,
			[]*transaction.TransactionOutput{out},
			true,
			func(t *transaction.Transaction) (*script.Script, error) {
				return unlocker.Sign(t, 0)
			},
			"Renew bweb serving advertisement",
			[]string{"bweb", "serve-ad"},
		)
	} else {
		tx, err = p.Minter.BroadcastOutputs(ctx, []*transaction.TransactionOutput{out}, "Mint bweb serving advertisement", []string{"bweb", "serve-ad"})
	}
	if err != nil {
		return nil, nil, fmt.Errorf("bweb ad: broadcast: %w", err)
	}
	rt := NewResumableTx(tx)
	minedTx, err := ensureResumableMined(ctx, p.Minter, rt, wait)
	if err != nil {
		return tx, ad, fmt.Errorf("bweb ad: wait mined %s: %w", rt.Txid, err)
	}
	aloneBEEF, err := AloneBEEF(minedTx)
	if err != nil {
		return minedTx, ad, err
	}
	topic := siterec.Topic(siteID)
	if err := p.Submit(ctx, aloneBEEF, []string{topic}); err != nil {
		return minedTx, ad, fmt.Errorf("bweb ad: submit to %s: %w", topic, err)
	}
	return minedTx, ad, nil
}

// MintOutcomeCarrier mints an unmined bwo\x01 serving-challenge outcome carrier funded by a mined
// siterec.OutcomeDerivation (62 77 02) funding tree and submits it to tm_bweb_<site>.
func (p *BwebSitePublisher) MintOutcomeCarrier(
	ctx context.Context,
	st *BwebSiteChainState,
	outcome *siterec.Outcome,
	wait time.Duration,
) (*transaction.Transaction, error) {
	if p == nil || p.Minter == nil || p.Submit == nil || outcome == nil {
		return nil, errors.New("bweb outcome: minter, submitter, and outcome are required")
	}
	w := p.Minter.BRC100Wallet()
	if w == nil {
		return nil, errors.New("bweb outcome: BRC-100 wallet interface required")
	}
	recBytes, err := outcome.Encode()
	if err != nil {
		return nil, fmt.Errorf("bweb outcome: encode: %w", err)
	}
	outcomeParams := carrier.Params{
		Derivation: siterec.OutcomeDerivation,
		FundingTag: siterec.TagFunding,
	}
	if st == nil {
		st = &BwebSiteChainState{SiteIDHex: hex.EncodeToString(outcome.Site[:])}
	}
	var treeTx *transaction.Transaction
	if st.OutcomeTree == nil || st.OutcomeTreeWidth <= st.OutcomeTreeNext {
		lock, lErr := carrier.FundingLock(ctx, w, Originator, outcomeParams)
		if lErr != nil {
			return nil, fmt.Errorf("bweb outcome: funding lock: %w", lErr)
		}
		const treeWidth = 16
		outs := make([]*transaction.TransactionOutput, treeWidth)
		for i := range outs {
			outs[i] = &transaction.TransactionOutput{Satoshis: 1, LockingScript: lock}
		}
		ftx, bErr := p.Minter.BroadcastOutputs(ctx, outs, "Fund bweb outcome carrier tree", []string{"bweb", "outcome-tree"})
		if bErr != nil {
			return nil, fmt.Errorf("bweb outcome: broadcast outcome funding tree: %w", bErr)
		}
		st.OutcomeTree = NewResumableTx(ftx)
		st.OutcomeTreeNext = 0
		st.OutcomeTreeWidth = treeWidth
		p.save(st)
	}
	treeTx, err = ensureResumableMined(ctx, p.Minter, st.OutcomeTree, wait)
	if err != nil {
		p.save(st)
		return nil, fmt.Errorf("bweb outcome: wait outcome funding tree %s: %w", st.OutcomeTree.Txid, err)
	}
	slot := st.OutcomeTreeNext
	st.OutcomeTreeNext++
	p.save(st)

	carrierTx, err := carrier.Mint(ctx, w, Originator, outcomeParams, recBytes, treeTx, slot)
	if err != nil {
		return nil, fmt.Errorf("bweb outcome: carrier mint: %w", err)
	}
	beef, err := CarrierBEEF(carrierTx, treeTx)
	if err != nil {
		return nil, err
	}
	topic := siterec.Topic(outcome.Site)
	if err := p.Submit(ctx, beef, []string{topic}); err != nil {
		return nil, fmt.Errorf("bweb outcome: submit to %s: %w", topic, err)
	}
	return carrierTx, nil
}

// BwebRacePaidServer records one winning server paid by a hosting race settlement.
type BwebRacePaidServer struct {
	Rank             int    `json:"rank"`
	HostPubHex       string `json:"hostPub"`
	URL              string `json:"url"`
	Satoshis         uint64 `json:"satoshis"`
	OutputIndex      uint32 `json:"outputIndex"`
	RemittanceStatus int    `json:"remittanceStatus"`
}

// BwebRaceResult summarizes one hosting race execution (challenges, outcomes, settlement, remittances).
type BwebRaceResult struct {
	SiteID         string               `json:"siteId"`
	TermsTxID      string               `json:"termsTxid"`
	CommitmentHex  string               `json:"commitment"`
	Challenged     int                  `json:"challenged"`
	Passed         int                  `json:"passed"`
	Settled        bool                 `json:"settled"`
	SettlementTxID string               `json:"settlementTxid,omitempty"`
	Paid           []BwebRacePaidServer `json:"paid,omitempty"`
}

// RunHostingRace executes LightBSV bweb/docs/spec.md §7 end-to-end:
//   - Queries ls_bweb `ads`, SPV-verifies each advertisement against headers, ranks by (blockHeight, TieKey(txid, vout, C)).
//   - Enforces one-address-one-server, runs `bweb/challenge` against `ref`, and emits signed `bwo\x01` outcome carriers.
//   - Once >= T candidates pass (up to K), spends the hosting output paying `storerec.Payouts(satoshis, k)`
//     to BRC-29 P2PKH keys (`derivationPrefix = base64(C)`, `derivationSuffix = base64(uint16be(rank))`),
//     and unicast-POSTs `BwebRemittance` to each winner's `/.well-known/bweb/settle`.
func (p *BwebSitePublisher) RunHostingRace(
	ctx context.Context,
	st *BwebSiteChainState,
	site *siterec.Site,
	ref challenge.Reference,
	bucketTokenTxid [32]byte,
	termsTx *transaction.Transaction,
	terms *siterec.Terms,
	termsVout uint32,
	allowPrivate bool,
	wait time.Duration,
) (*BwebRaceResult, error) {
	if p == nil || p.Minter == nil || p.Lookup == nil || site == nil || ref == nil || termsTx == nil || terms == nil {
		return nil, errors.New("bweb race: minter, lookup, site, ref, and terms are required")
	}
	w := p.Minter.BRC100Wallet()
	headers := p.Minter.Tracker()
	if w == nil || headers == nil {
		return nil, errors.New("bweb race: wallet and header tracker required")
	}
	auditorPub, err := hex.DecodeString(strings.TrimSpace(p.Minter.IdentityPubHex()))
	if err != nil || len(auditorPub) != 33 {
		return nil, errors.New("bweb race: invalid auditor identity key")
	}

	termsTxid := [32]byte(*termsTx.TxID())
	C := siterec.TermsCommitment(termsTxid, termsVout)
	siteHex := hex.EncodeToString(site.Site[:])

	adOuts, err := p.Lookup(ctx, siterec.LookupService, map[string]string{
		"kind": "ads",
		"site": siteHex,
	})
	if err != nil {
		return nil, fmt.Errorf("bweb race: ls_bweb ads: %w", err)
	}

	type verifiedAd struct {
		ad     *siterec.Advertisement
		txid   [32]byte
		vout   uint32
		height uint32
		tie    [32]byte
	}
	nowUnix := uint64(p.now().Unix())
	bestByHost := make(map[string]verifiedAd)
	for _, o := range adOuts {
		tx, err := chaintoken.Stored(o.Beef, siterec.DefaultMaxBEEF)
		if err != nil {
			continue
		}
		ok, err := chaintoken.MinedCheck(ctx, tx, headers)
		if err != nil || !ok {
			continue
		}
		ad, err := siterec.ReadAd(tx, o.OutputIndex)
		if err != nil || ad.Site != site.Site || ad.Expiry <= nowUnix {
			continue
		}
		txid := [32]byte(*tx.TxID())
		cand := verifiedAd{
			ad:     ad,
			txid:   txid,
			vout:   o.OutputIndex,
			height: tx.MerklePath.BlockHeight,
			tie:    storerec.TieKey(txid, o.OutputIndex, C),
		}
		hk := hex.EncodeToString(ad.Host)
		if prev, exists := bestByHost[hk]; !exists || ad.Expiry > prev.ad.Expiry ||
			(ad.Expiry == prev.ad.Expiry && (cand.height < prev.height || (cand.height == prev.height && bytes.Compare(cand.txid[:], prev.txid[:]) < 0))) {
			bestByHost[hk] = cand
		}
	}
	ranked := make([]verifiedAd, 0, len(bestByHost))
	for _, v := range bestByHost {
		ranked = append(ranked, v)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].height != ranked[j].height {
			return ranked[i].height < ranked[j].height
		}
		return bytes.Compare(ranked[i].tie[:], ranked[j].tie[:]) < 0
	})

	ch, err := challenge.New(ref, site, int(terms.CheckC), time.Duration(terms.FirstByte)*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("bweb race: init challenge: %w", err)
	}
	ch.Private = allowPrivate
	if err := ch.Prepare(ctx); err != nil {
		return nil, fmt.Errorf("bweb race: prepare challenge: %w", err)
	}

	res := &BwebRaceResult{
		SiteID:        siteHex,
		TermsTxID:     termsTx.TxID().String(),
		CommitmentHex: hex.EncodeToString(C[:]),
	}
	seenAddr := make(map[string]bool)
	var winners []verifiedAd
	maxTry := int(3*terms.K + 8)
	for _, cand := range ranked {
		if len(winners) >= int(terms.K) || res.Challenged >= maxTry {
			break
		}
		addrKey := normalizeAdOriginKey(cand.ad.URL)
		if addrKey == "" || seenAddr[addrKey] {
			continue
		}
		seenAddr[addrKey] = true
		res.Challenged++

		chRes, cErr := ch.Run(ctx, cand.ad.URL)
		passed := cErr == nil && chRes.Pass()
		samples := uint64(chRes.Samples)
		passedCount := uint64(chRes.Passed)
		if samples == 0 {
			samples = terms.CheckC
			passedCount = 0
		}
		outRec := &siterec.Outcome{
			Site:    site.Site,
			AdTxid:  cand.txid,
			AdVout:  cand.vout,
			Token:   bucketTokenTxid,
			Samples: samples,
			Passed:  passedCount,
			Pass:    passed,
			At:      uint64(p.now().Unix()),
			Auditor: auditorPub,
		}
		if _, oErr := p.MintOutcomeCarrier(ctx, st, outRec, wait); oErr != nil {
			return res, fmt.Errorf("bweb race: publish outcome for %s: %w", cand.ad.URL, oErr)
		}
		if passed {
			res.Passed++
			winners = append(winners, cand)
		}
	}

	if uint64(len(winners)) < terms.T {
		return res, nil
	}

	// Build settlement transaction spending termsTx:terms.Vout -> storerec.Payouts(terms.Satoshis, k) BRC-29 P2PKH outputs!
	payouts := storerec.Payouts(terms.Satoshis, len(winners))
	prefix := storerec.DerivationPrefix(C)
	var outputs []*transaction.TransactionOutput
	var paid []BwebRacePaidServer

	for i, win := range winners {
		amt := payouts[i]
		if amt == 0 {
			continue
		}
		rank := i + 1
		suffix := storerec.DerivationSuffix(rank)
		hostPub, pErr := ec.PublicKeyFromBytes(win.ad.Host)
		if pErr != nil {
			return res, fmt.Errorf("bweb race: winner %d pubkey: %w", rank, pErr)
		}
		pubRes, kErr := w.GetPublicKey(ctx, sdkwallet.GetPublicKeyArgs{
			EncryptionArgs: sdkwallet.EncryptionArgs{
				ProtocolID: storerec.SettleProtocol,
				KeyID:      prefix + " " + suffix,
				Counterparty: sdkwallet.Counterparty{
					Type:         sdkwallet.CounterpartyTypeOther,
					Counterparty: hostPub,
				},
			},
			ForSelf: boolPtr(false),
		}, Originator)
		if kErr != nil || pubRes == nil || pubRes.PublicKey == nil {
			return res, fmt.Errorf("bweb race: derive BRC-29 key for rank %d: %w", rank, kErr)
		}
		addr, aErr := script.NewAddressFromPublicKey(pubRes.PublicKey, true)
		if aErr != nil {
			return res, fmt.Errorf("bweb race: address for rank %d: %w", rank, aErr)
		}
		lock, lErr := p2pkh.Lock(addr)
		if lErr != nil {
			return res, fmt.Errorf("bweb race: p2pkh lock for rank %d: %w", rank, lErr)
		}
		vout := uint32(len(outputs))
		outputs = append(outputs, &transaction.TransactionOutput{Satoshis: amt, LockingScript: lock})
		paid = append(paid, BwebRacePaidServer{
			Rank:        rank,
			HostPubHex:  hex.EncodeToString(win.ad.Host),
			URL:         win.ad.URL,
			Satoshis:    amt,
			OutputIndex: vout,
		})
	}

	hostUnlocker := siterec.HostingDerivation.Unlocker(ctx, w, Originator)
	settleTx, err := p.Minter.BroadcastSpendInput(
		ctx,
		termsTx,
		terms.Vout,
		outputs,
		true,
		func(tx *transaction.Transaction) (*script.Script, error) {
			return hostUnlocker.Sign(tx, 0)
		},
		fmt.Sprintf("Settle bweb hosting race (%d winners)", len(paid)),
		[]string{"bweb", "hosting-settle"},
	)
	if err != nil {
		return res, fmt.Errorf("bweb race: broadcast settlement: %w", err)
	}
	settleRT := NewResumableTx(settleTx)
	minedSettle, err := ensureResumableMined(ctx, p.Minter, settleRT, wait)
	if err != nil {
		res.SettlementTxID = settleRT.Txid
		return res, fmt.Errorf("bweb race: wait settlement %s: %w", settleRT.Txid, err)
	}
	res.Settled = true
	res.SettlementTxID = minedSettle.TxID().String()

	settleBEEF, err := AloneBEEF(minedSettle)
	if err != nil {
		return res, err
	}
	termsBEEF, err := AloneBEEF(termsTx)
	if err != nil {
		return res, err
	}
	senderHex := hex.EncodeToString(terms.Owner)
	raceHex := termsTx.TxID().String()

	for i := range paid {
		rm := BwebRemittance{
			Site:              siteHex,
			Race:              raceHex,
			Rank:              paid[i].Rank,
			Transaction:       base64.StdEncoding.EncodeToString(settleBEEF),
			Terms:             base64.StdEncoding.EncodeToString(termsBEEF),
			OutputIndex:       paid[i].OutputIndex,
			DerivationPrefix:  prefix,
			DerivationSuffix:  storerec.DerivationSuffix(paid[i].Rank),
			SenderIdentityKey: senderHex,
		}
		body, _ := json.Marshal(rm)
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(paid[i].URL, "/")+BwebSettlePath, bytes.NewReader(body))
		if rErr != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, dErr := p.httpClient().Do(req)
		if dErr != nil {
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		paid[i].RemittanceStatus = resp.StatusCode
	}
	res.Paid = paid
	return res, nil
}

func normalizeAdOriginKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		} else {
			port = "80"
		}
	}
	host := strings.ToLower(u.Hostname())
	dnsCtx, dnsCancel := context.WithTimeout(context.Background(), 3*time.Second)
	ips, err := net.DefaultResolver.LookupIPAddr(dnsCtx, host)
	dnsCancel()
	if err == nil && len(ips) > 0 {
		host = ips[0].IP.String()
	}
	return net.JoinHostPort(host, port)
}

func boolPtr(b bool) *bool { return &b }

// TxidHashFromHex parses a display-order txid hex into 32-byte hash order.
func TxidHashFromHex(txidHex string) ([32]byte, error) {
	h, err := chainhash.NewHashFromHex(strings.TrimSpace(txidHex))
	if err != nil {
		return [32]byte{}, err
	}
	return [32]byte(*h), nil
}
