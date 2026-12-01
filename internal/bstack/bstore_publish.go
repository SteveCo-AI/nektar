package bstack

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/bsv-blockchain/go-sdk/util"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/funding"
	"github.com/lightwebinc/bstore/storerec"
)

// ErrTxPending is returned when a required mined bstore or bweb transaction has been
// broadcast on a live network and is awaiting block confirmation (resumable via Advance).
var ErrTxPending = errors.New("bstack: transaction broadcast and awaiting block confirmation")

const (
	chainOutputMinSats = uint64(1000)
	beefV1Version      = uint32(0xEFBE0001)
)

// ChainMinter abstracts BRC-100 signing, funding, spending, proof polling, and BRC-29
// internalization for on-chain bstore and bweb token/record publishing without cyclic imports.
type ChainMinter interface {
	IdentityPubHex() string
	BRC100Wallet() sdkwallet.Interface
	Tracker() chaintracker.ChainTracker
	BroadcastOutputs(ctx context.Context, outputs []*transaction.TransactionOutput, desc string, labels []string) (*transaction.Transaction, error)
	BroadcastSpendInput(
		ctx context.Context,
		inputTx *transaction.Transaction,
		inputVout uint32,
		outputs []*transaction.TransactionOutput,
		fuelFromWallet bool,
		unlockFn func(tx *transaction.Transaction) (*script.Script, error),
		desc string,
		labels []string,
	) (*transaction.Transaction, error)
	WaitProof(ctx context.Context, txid string, wait time.Duration) (*transaction.MerklePath, uint32, error)
	InternalizeBRC29(ctx context.Context, beef []byte, outputIndex uint32, prefix, suffix, senderPubHex, desc string) (uint64, error)
}

// OverlaySubmitFunc submits a BEEF payload to an overlay host for topics.
type OverlaySubmitFunc func(ctx context.Context, beef []byte, topics []string) error

// OverlayOutput mirrors bcommon/lookup.Output (hydrated output BEEF, vout, optional CBOR context).
type OverlayOutput struct {
	Beef        []byte
	OutputIndex uint32
	Context     []byte
}

// OverlayLookupFunc queries a named overlay lookup service (e.g. "ls_bstore" or "ls_bweb").
type OverlayLookupFunc func(ctx context.Context, service string, query any) ([]OverlayOutput, error)

// ResumableTx stores a single broadcast transaction and its mined Merkle proof for crash-safe resumption.
type ResumableTx struct {
	Txid    string `json:"txid"`
	RawHex  string `json:"rawHex"`
	BumpHex string `json:"bumpHex,omitempty"`
	Height  uint32 `json:"height,omitempty"`
}

// Rebuild reconstructs the transaction and attaches its stored MerklePath if mined.
func (r *ResumableTx) Rebuild() (*transaction.Transaction, error) {
	if r == nil || strings.TrimSpace(r.RawHex) == "" {
		return nil, errors.New("bstack: empty resumable transaction")
	}
	tx, err := transaction.NewTransactionFromHex(r.RawHex)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(r.BumpHex) != "" {
		mp, mErr := transaction.NewMerklePathFromHex(r.BumpHex)
		if mErr != nil {
			return nil, mErr
		}
		tx.MerklePath = mp
	}
	return tx, nil
}

// NewResumableTx snapshots tx (and its MerklePath when already mined).
func NewResumableTx(tx *transaction.Transaction) *ResumableTx {
	if tx == nil {
		return nil
	}
	out := &ResumableTx{
		Txid:   tx.TxID().String(),
		RawHex: hex.EncodeToString(tx.Bytes()),
	}
	if tx.MerklePath != nil {
		out.BumpHex = funding.BumpHex(tx.MerklePath)
		out.Height = tx.MerklePath.BlockHeight
	}
	return out
}

// AloneBEEF encodes a single mined transaction with its minimal MerklePath in BEEF V1 format
// matching bcommon/chaintoken.Wire.Alone (used for bwt\x01 terms, bwa\x01 ads, and bstore ads).
func AloneBEEF(tx *transaction.Transaction) ([]byte, error) {
	if tx == nil || tx.MerklePath == nil {
		return nil, errors.New("bstack: AloneBEEF requires a mined transaction with MerklePath")
	}
	return writeBEEFV1([]*transaction.MerklePath{tx.MerklePath}, []*transaction.Transaction{tx}, []int{0}), nil
}

// CarrierBEEF encodes an unmined carrier and its mined funding tree in BEEF V1 format
// matching bcommon/chaintoken.Wire.Carrier (used for ste\x01, stp\x01, and bwo\x01).
func CarrierBEEF(carrierTx, fundingTx *transaction.Transaction) ([]byte, error) {
	if carrierTx == nil || fundingTx == nil || fundingTx.MerklePath == nil {
		return nil, errors.New("bstack: CarrierBEEF requires carrier and mined funding transaction")
	}
	return writeBEEFV1(
		[]*transaction.MerklePath{fundingTx.MerklePath},
		[]*transaction.Transaction{fundingTx, carrierTx},
		[]int{0, -1},
	), nil
}

func writeBEEFV1(bumps []*transaction.MerklePath, txs []*transaction.Transaction, bumpOf []int) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, beefV1Version)
	buf.Write(util.VarInt(uint64(len(bumps))).Bytes())
	for _, mp := range bumps {
		buf.Write(mp.Bytes())
	}
	buf.Write(util.VarInt(uint64(len(txs))).Bytes())
	for i, tx := range txs {
		buf.Write(tx.Bytes())
		if bumpOf[i] < 0 {
			buf.WriteByte(0)
			continue
		}
		buf.WriteByte(1)
		buf.Write(util.VarInt(uint64(bumpOf[i])).Bytes())
	}
	return buf.Bytes()
}

// ensureResumableMined populates BumpHex/Height on rt using minter.WaitProof, returning ErrTxPending if unmined.
func ensureResumableMined(ctx context.Context, minter ChainMinter, rt *ResumableTx, wait time.Duration) (*transaction.Transaction, error) {
	if rt == nil {
		return nil, errors.New("bstack: nil resumable tx")
	}
	if rt.BumpHex == "" {
		mp, height, err := minter.WaitProof(ctx, rt.Txid, wait)
		if err != nil {
			return nil, err
		}
		if mp == nil {
			return nil, fmt.Errorf("%w: tx %s", ErrTxPending, rt.Txid)
		}
		rt.BumpHex = funding.BumpHex(mp)
		rt.Height = height
	}
	return rt.Rebuild()
}

// BstoreBucketChainState persists a publisher's own resumable bstore bucket chain state
// (mirroring Lightweb's chain state for advancing seq and crash recovery — never a read fallback).
type BstoreBucketChainState struct {
	Bucket         string            `json:"bucket"`
	BucketIDHex    string            `json:"bucketId"`
	OwnerHex       string            `json:"owner"`
	ChainTx        *ResumableTx      `json:"chainTx,omitempty"`
	TokenTx        *ResumableTx      `json:"tokenTx,omitempty"`
	ParentTx       *ResumableTx      `json:"parentTx,omitempty"`
	Seq            uint64            `json:"seq"`
	TokenSubmitted bool              `json:"tokenSubmitted,omitempty"`
	PendingTokenTx *ResumableTx      `json:"pendingTokenTx,omitempty"`
	PendingSeq     uint64            `json:"pendingSeq,omitempty"`
	PendingMap     map[string]string `json:"pendingMap,omitempty"`
	PendingNamed   []string          `json:"pendingNamed,omitempty"`
	Entries        map[string]string `json:"entries,omitempty"`
	Named          []string          `json:"named,omitempty"`
	EntryTree      *ResumableTx      `json:"entryTree,omitempty"`
	EntryTreeNext  uint32            `json:"entryTreeNext,omitempty"`
	EntryTreeWidth uint32            `json:"entryTreeWidth,omitempty"`
	PieceTree      *ResumableTx      `json:"pieceTree,omitempty"`
	PieceTreeNext  uint32            `json:"pieceTreeNext,omitempty"`
	PieceTreeWidth uint32            `json:"pieceTreeWidth,omitempty"`
}

// BstorePublishResult summarizes a real on-chain bstore bucket publication.
type BstorePublishResult struct {
	Bucket       string
	BucketS3Name string
	BucketID     [32]byte
	TokenTxID    string
	Seq          uint64
	ObjectCount  int
	RootHashes   map[string][32]byte
}

// BstoreBucketPublisher mints real mined bstore bucket tokens (stb\x01), entry carriers (ste\x01),
// and optional piece carriers (stp\x01), submitting them strictly to tm_bstore_<bucket> / tm_bstoreblob_<bucket>.
type BstoreBucketPublisher struct {
	Minter        ChainMinter
	Objects       ObjectStore
	Submit        OverlaySubmitFunc
	RegisterTopic func(ctx context.Context, bucket string, ownerPub []byte, bucketID [32]byte) error
	SaveState     func(*BstoreBucketChainState) error
	Now           func() time.Time
}

func (p *BstoreBucketPublisher) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *BstoreBucketPublisher) save(st *BstoreBucketChainState) {
	if p != nil && p.SaveState != nil && st != nil {
		if err := p.SaveState(st); err != nil {
			log.Printf("bstack: save bstore bucket state: %v", err)
		}
	}
}

// PublishFiles stages files as BRC-167 CHIRP closures + ste\x01 carriers (and stp\x01 piece carriers
// when publishPieces is true), mints and mines the bucket chain token transition, and submits every
// BEEF to tm_bstore_<bucket>. Fails closed if the overlay host rejects any token or carrier.
func (p *BstoreBucketPublisher) PublishFiles(
	ctx context.Context,
	st *BstoreBucketChainState,
	bucket string,
	files map[string][]byte,
	publishPieces bool,
	wait time.Duration,
) (*BstoreBucketChainState, *BstorePublishResult, error) {
	if p == nil || p.Minter == nil || p.Objects == nil || p.Submit == nil {
		return st, nil, errors.New("bstore publish: minter, objects, and overlay submitter are required")
	}
	if len(files) == 0 {
		return st, nil, errors.New("bstore publish: at least one file is required")
	}
	ownerPub, err := hex.DecodeString(strings.TrimSpace(p.Minter.IdentityPubHex()))
	if err != nil || len(ownerPub) != 33 {
		return st, nil, errors.New("bstore publish: invalid compressed owner identity key")
	}
	w := p.Minter.BRC100Wallet()
	if w == nil {
		return st, nil, errors.New("bstore publish: BRC-100 wallet interface required")
	}

	if st == nil {
		normBucket := NormalizeBstoreBucket(bucket)
		if storerec.CheckBucket(normBucket) != nil {
			normBucket = NewBstoreBucket("bweb")
		}
		st = &BstoreBucketChainState{
			Bucket:   normBucket,
			OwnerHex: hex.EncodeToString(ownerPub),
			Entries:  make(map[string]string),
		}
	}
	if st.Entries == nil {
		st.Entries = make(map[string]string)
	}
	recordsTopic := storerec.RecordsTopic(st.Bucket)
	blobTopic := storerec.BlobTopic(st.Bucket)

	// 1. Ensure mined bucket chain output (parent of seq 0) exists so bucketID = storerec.BucketID(chainTxid, 0).
	if st.ChainTx == nil {
		chainLock, lErr := storerec.ChainDerivation.Lock(ctx, w, Originator, [][]byte{storerec.TagFunding}, false)
		if lErr != nil {
			return st, nil, fmt.Errorf("bstore publish: lock chain output: %w", lErr)
		}
		chainTx, bErr := p.Minter.BroadcastOutputs(ctx, []*transaction.TransactionOutput{{
			Satoshis:      chainOutputMinSats,
			LockingScript: chainLock,
		}}, "Mint bstore bucket chain output", []string{"bstore", "bucket-chain"})
		if bErr != nil {
			return st, nil, fmt.Errorf("bstore publish: broadcast chain output: %w", bErr)
		}
		bid := storerec.BucketID([32]byte(*chainTx.TxID()), 0)
		st.ChainTx = NewResumableTx(chainTx)
		st.BucketIDHex = hex.EncodeToString(bid[:])
		p.save(st)
	}
	chainTx, err := ensureResumableMined(ctx, p.Minter, st.ChainTx, wait)
	if err != nil {
		p.save(st)
		return st, nil, fmt.Errorf("bstore publish: wait chain output %s: %w", st.ChainTx.Txid, err)
	}
	p.save(st)

	bucketID := storerec.BucketID([32]byte(*chainTx.TxID()), 0)
	st.BucketIDHex = hex.EncodeToString(bucketID[:])

	if p.RegisterTopic != nil {
		if rErr := p.RegisterTopic(ctx, st.Bucket, ownerPub, bucketID); rErr != nil {
			return st, nil, fmt.Errorf("bstore publish: register bucket %s on hub: %w", st.Bucket, rErr)
		}
	}

	// 2. Finish any pending bucket token from a prior interrupted publish.
	if st.PendingTokenTx != nil {
		if err := p.finishPendingBucketToken(ctx, st, recordsTopic, wait); err != nil {
			p.save(st)
			return st, nil, err
		}
	}

	// 3. Ensure genesis seq-0 bucket token exists, is mined, and is admitted on tm_bstore_<bucket>.
	if st.TokenTx == nil {
		tok0Rec := &storerec.Bucket{
			Bucket:   st.Bucket,
			Owner:    ownerPub,
			ID:       bucketID,
			Seq:      0,
			Prev:     [32]byte{},
			Writers:  nil,
			Changes:  nil,
			Count:    0,
			MapRoot:  storerec.EmptyHash,
			Created:  uint64(p.now().UnixMilli()),
			Consumed: nil,
		}
		tok0Bytes, encErr := tok0Rec.Encode()
		if encErr != nil {
			return st, nil, fmt.Errorf("bstore publish: encode seq 0 bucket token: %w", encErr)
		}
		tok0Lock, lErr := storerec.BucketDerivation.Lock(ctx, w, Originator, [][]byte{storerec.TagToken, tok0Bytes}, true)
		if lErr != nil {
			return st, nil, fmt.Errorf("bstore publish: lock seq 0 bucket token: %w", lErr)
		}
		unlocker := storerec.ChainDerivation.Unlocker(ctx, w, Originator)
		tok0Tx, sErr := p.Minter.BroadcastSpendInput(
			ctx,
			chainTx,
			0,
			[]*transaction.TransactionOutput{{Satoshis: 1, LockingScript: tok0Lock}},
			false, // self-funded 1-input spend so seq 0 spends chainTx:0 exclusively
			func(tx *transaction.Transaction) (*script.Script, error) {
				return unlocker.Sign(tx, 0)
			},
			"Mint bstore genesis bucket token (seq 0)",
			[]string{"bstore", "bucket-token"},
		)
		if sErr != nil {
			return st, nil, fmt.Errorf("bstore publish: broadcast seq 0 bucket token: %w", sErr)
		}
		st.PendingTokenTx = NewResumableTx(tok0Tx)
		st.PendingSeq = 0
		st.PendingMap = map[string]string{}
		st.PendingNamed = nil
		p.save(st)
		if err := p.finishPendingBucketToken(ctx, st, recordsTopic, wait); err != nil {
			p.save(st)
			return st, nil, err
		}
	} else if !st.TokenSubmitted {
		if err := p.submitCurrentBucketToken(ctx, st, recordsTopic); err != nil {
			return st, nil, err
		}
	}

	// 4. Sort and validate all files first before spending any carrier slots.
	cleanFiles := make(map[string][]byte, len(files))
	keys := make([]string, 0, len(files))
	for rawKey, data := range files {
		cleanKey := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(rawKey)), "/")
		if err := storerec.CheckObjectKey(cleanKey); err != nil {
			return st, nil, fmt.Errorf("bstore publish: invalid key %q: %w", rawKey, err)
		}
		cleanFiles[cleanKey] = data
		keys = append(keys, cleanKey)
	}
	sort.Strings(keys)

	// 5. Ensure mined entry carrier funding tree has enough slots for every file.
	entryTreeTx, err := p.ensureCarrierTree(ctx, st, false, uint32(len(keys)), wait)
	if err != nil {
		p.save(st)
		return st, nil, err
	}

	// 6. Write CHIRP closures, mint ste\x01 entry carriers (and optional stp\x01 piece carriers), submit to overlay.
	entryParams := carrier.Params{
		Derivation: storerec.EntryDerivation,
		FundingTag: storerec.TagFunding,
	}
	pieceParams := carrier.Params{
		Derivation: storerec.PieceDerivation,
		FundingTag: storerec.TagFunding,
	}
	createdMs := uint64(p.now().UnixMilli())
	batch := make([]storerec.Applicable, 0, len(keys))
	rootHashes := make(map[string][32]byte, len(keys))

	for _, k := range keys {
		data := cleanFiles[k]
		ct := detectBwebContentType(k, data)
		_, entry, entryCBOR, hashes, bErr := BuildBstoreEntryForData(p.Objects, st.Bucket, bucketID, ownerPub, k, ct, data, createdMs)
		if bErr != nil {
			return st, nil, fmt.Errorf("bstore publish: build entry %q: %w", k, bErr)
		}
		rootHashes[k] = entry.Root

		slot := st.EntryTreeNext
		st.EntryTreeNext++
		p.save(st)

		entryTx, mErr := carrier.Mint(ctx, w, Originator, entryParams, entryCBOR, entryTreeTx, slot)
		if mErr != nil {
			return st, nil, fmt.Errorf("bstore publish: mint entry carrier %q: %w", k, mErr)
		}
		entryBEEF, cErr := CarrierBEEF(entryTx, entryTreeTx)
		if cErr != nil {
			return st, nil, fmt.Errorf("bstore publish: encode entry carrier BEEF %q: %w", k, cErr)
		}
		if sErr := p.Submit(ctx, entryBEEF, []string{recordsTopic}); sErr != nil {
			return st, nil, fmt.Errorf("bstore publish: submit entry carrier %q to %s: %w", k, recordsTopic, sErr)
		}

		if publishPieces && len(hashes) > 0 {
			pieceTreeTx, ptErr := p.ensureCarrierTree(ctx, st, true, uint32(len(hashes)), wait)
			if ptErr != nil {
				p.save(st)
				return st, nil, ptErr
			}
			for _, h := range hashes {
				blobBytes, gErr := p.Objects.GetObject(h)
				if gErr != nil {
					return st, nil, fmt.Errorf("bstore publish: load piece blob %x: %w", h, gErr)
				}
				pieceRec := &storerec.Piece{
					Bucket: st.Bucket,
					Writer: ownerPub,
					Root:   entry.Root,
					Piece:  blobBytes,
				}
				pieceCBOR, peErr := pieceRec.Encode()
				if peErr != nil {
					return st, nil, fmt.Errorf("bstore publish: encode piece %x: %w", h, peErr)
				}
				pSlot := st.PieceTreeNext
				st.PieceTreeNext++
				p.save(st)
				pieceTx, pmErr := carrier.Mint(ctx, w, Originator, pieceParams, pieceCBOR, pieceTreeTx, pSlot)
				if pmErr != nil {
					return st, nil, fmt.Errorf("bstore publish: mint piece carrier %x: %w", h, pmErr)
				}
				pieceBEEF, pcErr := CarrierBEEF(pieceTx, pieceTreeTx)
				if pcErr != nil {
					return st, nil, fmt.Errorf("bstore publish: encode piece carrier BEEF %x: %w", h, pcErr)
				}
				if psErr := p.Submit(ctx, pieceBEEF, []string{blobTopic}); psErr != nil {
					return st, nil, fmt.Errorf("bstore publish: submit piece carrier %x to %s: %w", h, blobTopic, psErr)
				}
			}
		}

		batch = append(batch, storerec.Applicable{
			C:       carrier.Commitment(entryTx),
			Key:     k,
			Kind:    storerec.KindPut,
			Created: entry.Created,
		})
	}

	// 7. Fold changes into storerec.Map and mint & mine the next stb\x01 bucket token (seq N+1).
	curMap := decodeHexMap(st.Entries)
	namedSet := decodeHexSet(st.Named)
	changes, consumed := storerec.ResolveBatch(curMap, namedSet, batch)
	if len(changes) > 0 || len(consumed) > 0 {
		nextMap := curMap.Clone()
		nextNamed := make(map[[32]byte]bool, len(namedSet)+len(changes)+len(consumed))
		for c := range namedSet {
			nextNamed[c] = true
		}
		for _, ch := range changes {
			nextNamed[ch.C] = true
			if ch.Removal {
				delete(nextMap, ch.Key)
			} else {
				nextMap[ch.Key] = ch.C
			}
		}
		for _, c := range consumed {
			nextNamed[c] = true
		}
		prevTx, rErr := st.TokenTx.Rebuild()
		if rErr != nil {
			return st, nil, fmt.Errorf("bstore publish: rebuild previous bucket token: %w", rErr)
		}
		prevTxid := [32]byte(*prevTx.TxID())
		nextSeq := st.Seq + 1
		nextRec := &storerec.Bucket{
			Bucket:   st.Bucket,
			Owner:    ownerPub,
			ID:       bucketID,
			Seq:      nextSeq,
			Prev:     prevTxid,
			Writers:  nil,
			Changes:  changes,
			Count:    uint64(len(nextMap)),
			MapRoot:  nextMap.Root(),
			Created:  uint64(p.now().UnixMilli()),
			Consumed: consumed,
		}
		nextRecBytes, eErr := nextRec.Encode()
		if eErr != nil {
			return st, nil, fmt.Errorf("bstore publish: encode bucket token seq %d: %w", nextSeq, eErr)
		}
		nextLock, lErr := storerec.BucketDerivation.Lock(ctx, w, Originator, [][]byte{storerec.TagToken, nextRecBytes}, true)
		if lErr != nil {
			return st, nil, fmt.Errorf("bstore publish: lock bucket token seq %d: %w", nextSeq, lErr)
		}
		unlocker := storerec.BucketDerivation.Unlocker(ctx, w, Originator)
		nextTx, sErr := p.Minter.BroadcastSpendInput(
			ctx,
			prevTx,
			0,
			[]*transaction.TransactionOutput{{Satoshis: 1, LockingScript: nextLock}},
			true,
			func(tx *transaction.Transaction) (*script.Script, error) {
				return unlocker.Sign(tx, 0)
			},
			fmt.Sprintf("Anchor bstore bucket %s (seq %d)", st.Bucket, nextSeq),
			[]string{"bstore", "bucket-token"},
		)
		if sErr != nil {
			return st, nil, fmt.Errorf("bstore publish: broadcast bucket token seq %d: %w", nextSeq, sErr)
		}
		st.PendingTokenTx = NewResumableTx(nextTx)
		st.PendingSeq = nextSeq
		st.PendingMap = encodeHexMap(nextMap)
		st.PendingNamed = encodeHexSet(nextNamed)
		p.save(st)
		if err := p.finishPendingBucketToken(ctx, st, recordsTopic, wait); err != nil {
			p.save(st)
			return st, nil, err
		}
	}

	s3Name, _ := storerec.S3Name(st.Bucket)
	return st, &BstorePublishResult{
		Bucket:       st.Bucket,
		BucketS3Name: s3Name,
		BucketID:     bucketID,
		TokenTxID:    st.TokenTx.Txid,
		Seq:          st.Seq,
		ObjectCount:  len(st.Entries),
		RootHashes:   rootHashes,
	}, nil
}

func (p *BstoreBucketPublisher) finishPendingBucketToken(ctx context.Context, st *BstoreBucketChainState, recordsTopic string, wait time.Duration) error {
	tokTx, err := ensureResumableMined(ctx, p.Minter, st.PendingTokenTx, wait)
	if err != nil {
		return fmt.Errorf("bstore publish: wait bucket token %s (seq %d): %w", st.PendingTokenTx.Txid, st.PendingSeq, err)
	}
	parentRT := st.TokenTx
	if parentRT == nil {
		parentRT = st.ChainTx
	}
	parentTx, err := parentRT.Rebuild()
	if err != nil {
		return fmt.Errorf("bstore publish: rebuild parent tx: %w", err)
	}
	tokBEEF, err := chaintoken.TokenBEEF(tokTx, parentTx)
	if err != nil {
		return fmt.Errorf("bstore publish: build TokenBEEF: %w", err)
	}
	if err := p.Submit(ctx, tokBEEF, []string{recordsTopic}); err != nil {
		return fmt.Errorf("bstore publish: submit bucket token seq %d to %s: %w", st.PendingSeq, recordsTopic, err)
	}
	st.ParentTx = parentRT
	st.TokenTx = st.PendingTokenTx
	st.Seq = st.PendingSeq
	st.TokenSubmitted = true
	if st.PendingMap != nil {
		st.Entries = st.PendingMap
	}
	if st.PendingNamed != nil {
		st.Named = st.PendingNamed
	}
	st.PendingTokenTx = nil
	st.PendingMap = nil
	st.PendingNamed = nil
	p.save(st)
	return nil
}

func (p *BstoreBucketPublisher) submitCurrentBucketToken(ctx context.Context, st *BstoreBucketChainState, recordsTopic string) error {
	tokTx, err := st.TokenTx.Rebuild()
	if err != nil {
		return err
	}
	parentRT := st.ParentTx
	if parentRT == nil {
		parentRT = st.ChainTx
	}
	parentTx, err := parentRT.Rebuild()
	if err != nil {
		return err
	}
	tokBEEF, err := chaintoken.TokenBEEF(tokTx, parentTx)
	if err != nil {
		return err
	}
	if err := p.Submit(ctx, tokBEEF, []string{recordsTopic}); err != nil {
		return fmt.Errorf("bstore publish: submit current bucket token to %s: %w", recordsTopic, err)
	}
	st.TokenSubmitted = true
	p.save(st)
	return nil
}

func (p *BstoreBucketPublisher) ensureCarrierTree(ctx context.Context, st *BstoreBucketChainState, isPiece bool, needed uint32, wait time.Duration) (*transaction.Transaction, error) {
	if needed == 0 {
		needed = 1
	}
	var tree **ResumableTx
	var next *uint32
	var width *uint32
	var deriv = storerec.EntryDerivation
	desc := "Fund bstore entry carrier tree"
	if isPiece {
		tree = &st.PieceTree
		next = &st.PieceTreeNext
		width = &st.PieceTreeWidth
		deriv = storerec.PieceDerivation
		desc = "Fund bstore piece carrier tree"
	} else {
		tree = &st.EntryTree
		next = &st.EntryTreeNext
		width = &st.EntryTreeWidth
	}
	if *tree != nil && *width >= *next+needed {
		return ensureResumableMined(ctx, p.Minter, *tree, wait)
	}
	count := needed
	if count < 16 {
		count = 16
	}
	if count > 1023 {
		return nil, fmt.Errorf("bstore publish: batch of %d exceeds max carrier tree width 1023", needed)
	}
	lock, err := carrier.FundingLock(ctx, p.Minter.BRC100Wallet(), Originator, carrier.Params{
		Derivation: deriv,
		FundingTag: storerec.TagFunding,
	})
	if err != nil {
		return nil, fmt.Errorf("bstore publish: derive carrier funding lock: %w", err)
	}
	outs := make([]*transaction.TransactionOutput, count)
	for i := range outs {
		outs[i] = &transaction.TransactionOutput{Satoshis: 1, LockingScript: lock}
	}
	tx, err := p.Minter.BroadcastOutputs(ctx, outs, desc, []string{"bstore", "carrier-tree"})
	if err != nil {
		return nil, fmt.Errorf("bstore publish: broadcast carrier funding tree: %w", err)
	}
	*tree = NewResumableTx(tx)
	*next = 0
	*width = count
	p.save(st)
	return ensureResumableMined(ctx, p.Minter, *tree, wait)
}

func decodeHexMap(in map[string]string) storerec.Map {
	out := make(storerec.Map, len(in))
	for k, v := range in {
		raw, err := hex.DecodeString(v)
		if err == nil && len(raw) == 32 {
			out[k] = [32]byte(raw)
		}
	}
	return out
}

func encodeHexMap(in storerec.Map) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = hex.EncodeToString(v[:])
	}
	return out
}

func decodeHexSet(in []string) map[[32]byte]bool {
	out := make(map[[32]byte]bool, len(in))
	for _, s := range in {
		raw, err := hex.DecodeString(s)
		if err == nil && len(raw) == 32 {
			out[[32]byte(raw)] = true
		}
	}
	return out
}

func encodeHexSet(in map[[32]byte]bool) []string {
	out := make([]string, 0, len(in))
	for c := range in {
		out = append(out, hex.EncodeToString(c[:]))
	}
	sort.Strings(out)
	return out
}
