package memory

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

const (
	blogsAuditStateKVKey   = "blogs_audit_state_v1"
	blogsAuditPostageKVKey = "blogs_audit_postage_v1"
)

// SetAuditPublish wires an overlay publisher (e.g. Hub or remote Spine `/submit`) so `blogs`
// funding trees, `blb\x01` batches, and `bla\x01` interval anchors propagate onto `tm_log_<stream>`.
func (s *Service) SetAuditPublish(fn func(ctx context.Context, topic string, beef []byte) error) {
	if s == nil {
		return
	}
	s.auditMu.Lock()
	s.auditPublish = fn
	s.auditMu.Unlock()
}

// SetAuditStream overrides the LightBSV `blogs` stream name used by AuditStream
// (for example, aligning with a Hub's advertised `DefaultBlogsStream()`).
func (s *Service) SetAuditStream(stream string) {
	if s == nil {
		return
	}
	norm := bstack.NormalizeBlogsStream(stream)
	s.auditMu.Lock()
	if s.auditStreamName != norm {
		s.auditStreamName = norm
		s.auditStream = nil
	}
	s.auditMu.Unlock()
}

// AuditStream lazily opens and returns the node's LightBSV `blogs` audit stream producer.
func (s *Service) AuditStream() (*bstack.BlogsStreamProducer, error) {
	if s == nil || s.port == nil || s.db == nil {
		return nil, errors.New("memory: chain port and store required for blogs audit stream")
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	if s.auditStream != nil {
		return s.auditStream, nil
	}
	streamName := s.auditStreamName
	if streamName == "" {
		streamName = bstack.NormalizeBlogsStream("nektar")
	}
	prod, err := bstack.NewBlogsStreamProducer(bstack.BlogsStreamConfig{
		Stream:         streamName,
		IdentityPubHex: s.port.IdentityPubHex(),
		Wallet:         s.port.WalletInterface(),
		FundTree: func(ctx context.Context, fundLock *script.Script, count int) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
			if count <= 0 {
				count = bstack.DefaultBlogsTreeWidth
			}
			outs := bstack.BuildCarrierTreeOutputs(fundLock, count, bstack.DefaultBlogsFundingSats)
			spec := &nwallet.OutputTagSpec{
				Basket:             nwallet.BasketCarriers,
				Tags:               []string{"blogs", "slot"},
				CustomInstructions: fmt.Sprintf(`{"v":1,"kind":"blogs-slot","width":%d}`, count),
				ApplyToAll:         true,
			}
			tx, _, feeSats, spendSats, fErr := s.port.BuildFundedTxWithBasket(ctx, outs, "nektar blogs audit funding tree", []string{"blogs", "audit"}, spec)
			if fErr != nil {
				return nil, nil, 0, fErr
			}
			if _, fErr = s.port.Broadcast(ctx, tx, feeSats, spendSats); fErr != nil {
				return nil, nil, 0, fErr
			}
			var mp *transaction.MerklePath
			var h uint32
			if tx.MerklePath != nil {
				mp = tx.MerklePath
				h = mp.BlockHeight
			}
			return tx, mp, h, nil
		},
		FundAndSettleAnchor: func(
			ctx context.Context,
			prevTx *transaction.Transaction,
			prevVout uint32,
			anchorLock *script.Script,
			unlocker transaction.UnlockingScriptTemplate,
		) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
			return s.fundAndSettleBlogsAnchor(ctx, prevTx, prevVout, anchorLock, unlocker)
		},
		SettleAnchor: func(ctx context.Context, tx *transaction.Transaction) (*transaction.MerklePath, uint32, error) {
			var inSats uint64
			for _, in := range tx.Inputs {
				if src := in.SourceTxOutput(); src != nil {
					inSats += src.Satoshis
				}
			}
			var outSats uint64
			for _, out := range tx.Outputs {
				if out != nil {
					outSats += out.Satoshis
				}
			}
			var feeSats uint64
			if inSats > outSats {
				feeSats = inSats - outSats
			}
			if _, bErr := s.port.Broadcast(ctx, tx, feeSats, inSats); bErr != nil {
				return nil, 0, bErr
			}
			if tx.MerklePath == nil {
				return nil, 0, errors.New("memory: blogs interval anchor awaits mined MerklePath")
			}
			return tx.MerklePath, tx.MerklePath.BlockHeight, nil
		},
		VerifyRoot: func(ctx context.Context, root *chainhash.Hash, height uint32) bool {
			if s.port.Tracker() == nil {
				return true
			}
			ok, vErr := s.port.Tracker().IsValidRootForHeight(ctx, root, height)
			return vErr == nil && ok
		},
		PublishTopic: func(ctx context.Context, topic string, beef []byte) error {
			s.auditMu.RLock()
			pubFn := s.auditPublish
			s.auditMu.RUnlock()
			if pubFn == nil {
				return nil
			}
			return pubFn(ctx, topic, beef)
		},
		LoadState: func() (bstack.PersistedBlogsStreamState, bool) {
			var st bstack.PersistedBlogsStreamState
			ok, lErr := s.db.GetJSON(blogsAuditStateKVKey, &st)
			return st, lErr == nil && ok
		},
		SaveState: func(st bstack.PersistedBlogsStreamState) error {
			return s.db.SetJSON(blogsAuditStateKVKey, st)
		},
		LoadPostage: func() (bstack.PersistedCarrierTrees, bool) {
			var st bstack.PersistedCarrierTrees
			ok, lErr := s.db.GetJSON(blogsAuditPostageKVKey, &st)
			return st, lErr == nil && ok
		},
		SavePostage: func(st bstack.PersistedCarrierTrees) error {
			return s.db.SetJSON(blogsAuditPostageKVKey, st)
		},
	})
	if err != nil {
		return nil, err
	}
	s.auditStream = prod
	return prod, nil
}

// AppendAuditEvent appends a canonical JSONL audit record onto the node's LightBSV `blogs` stream
// (`blb\x01` carrier batch on `tm_log_nektar_nektarlogs`) and optionally flushes a mined `bla\x01`
// RFC 6962 interval anchor token (`flushAnchor == true`).
func (s *Service) AppendAuditEvent(ctx context.Context, payload any, flushAnchor bool) (*bstack.BlogsBatchResult, *bstack.BlogsAnchorResult, error) {
	prod, err := s.AuditStream()
	if err != nil {
		return nil, nil, err
	}
	batchRes, err := prod.AppendJSONLine(ctx, payload)
	if err != nil {
		return nil, nil, err
	}
	if !flushAnchor {
		return batchRes, nil, nil
	}
	anchorRes, err := prod.FlushAnchor(ctx)
	if err != nil {
		return batchRes, nil, err
	}
	return batchRes, anchorRes, nil
}

// CommitSystemAuditRecord commits a signed canonical JSON law/receipt record into a reserved
// Memory-as-Law shard (__policies__, __ontology__, or __receipts__), preserving per-fragment
// prev_leaf/chain_hash lineage and optional NektarAnchor.Append() singleton anchoring.
func (s *Service) CommitSystemAuditRecord(
	ctx context.Context,
	shard string,
	class string,
	payload any,
	autoAnchor bool,
) (*store.FragmentRecord, *store.BatchAnchor, error) {
	if s == nil || s.db == nil {
		return nil, nil, errors.New("memory: nil service or store")
	}
	if !IsSystemShard(shard) {
		return nil, nil, fmt.Errorf("memory: %q is not a reserved Memory-as-Law shard", shard)
	}
	if class == "" {
		class = "audit"
	}
	data, err := core.CanonicalJSON(payload)
	if err != nil {
		return nil, nil, fmt.Errorf("memory: canonicalize system shard payload: %w", err)
	}

	now := time.Now().Unix()
	prov := core.Provenance{
		Source:  "system:" + shard + ":" + class,
		Time:    now,
		ModelID: s.modelID.Provider + "/" + s.modelID.Release,
	}
	if s.port != nil {
		if sigBytes, sErr := s.port.SignDigest(ctx, core.ProvenanceDigest(data, prov)); sErr == nil {
			prov.Signature = sigBytes
		}
	}
	provBytes := core.SerializeProvenance(prov)
	hdp := core.ComputeHDPV2(data, prov)
	hdpHex := core.ToHex(hdp)
	mpe, mErr := buildCommittedFragmentMPE(fragmentMPESpec{
		shard:       shard,
		hdpHex:      hdpHex,
		prov:        prov,
		level:       0,
		class:       class,
		dataHashHex: core.ToHex(core.SHA256(data)),
	})
	if mErr != nil || mpe == nil {
		return nil, nil, fmt.Errorf("memory: build %s MPE: %w", shard, mErr)
	}
	leaf := core.ComputeLeaf(core.Fragment{
		Data:       data,
		Provenance: prov,
		HDP:        hdp,
		MPERoot:    mpe.Root,
	})
	rec := store.FragmentRecord{
		Shard:      shard,
		HDP:        hdpHex,
		Leaf:       core.ToHex(leaf),
		MPERoot:    mpe.RootHex,
		Data:       data,
		Provenance: provBytes,
		Class:      class,
		Public:     true,
		BatchN:     -1,
		LeafIndex:  -1,
		CreatedAt:  now,
	}
	stored, _, err := s.db.AppendFragment(rec)
	if err != nil {
		return nil, nil, fmt.Errorf("memory: append %s fragment: %w", shard, err)
	}
	var batch *store.BatchAnchor
	if autoAnchor && s.port != nil {
		batch, err = s.AnchorShard(ctx, shard)
		if err != nil {
			return &stored, nil, err
		}
	}
	return &stored, batch, nil
}

func (s *Service) fundAndSettleBlogsAnchor(
	ctx context.Context,
	prevTx *transaction.Transaction,
	prevVout uint32,
	anchorLock *script.Script,
	unlocker transaction.UnlockingScriptTemplate,
) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
	anchOut := []*transaction.TransactionOutput{{Satoshis: 1, LockingScript: anchorLock}}
	tx, err := s.broadcastBlogsAnchorTx(ctx, prevTx, prevVout, anchOut, unlocker)
	if err != nil {
		return nil, nil, 0, err
	}
	if tx.MerklePath == nil {
		return tx, nil, 0, errors.New("memory: blogs interval anchor awaits mined MerklePath")
	}
	return tx, tx.MerklePath, tx.MerklePath.BlockHeight, nil
}

func (s *Service) broadcastBlogsAnchorTx(
	ctx context.Context,
	prevTx *transaction.Transaction,
	prevVout uint32,
	anchOut []*transaction.TransactionOutput,
	unlocker transaction.UnlockingScriptTemplate,
) (*transaction.Transaction, error) {
	if prevTx == nil {
		tx, _, feeSats, spendSats, bErr := s.port.BuildFundedTxWithBasket(ctx, anchOut, "nektar blogs interval anchor", []string{"blogs", "audit"}, nil)
		if bErr != nil {
			return nil, bErr
		}
		if _, brErr := s.port.Broadcast(ctx, tx, feeSats, spendSats); brErr != nil {
			return nil, brErr
		}
		return tx, nil
	}
	prevBEEF, _ := prevTx.AtomicBEEF(false)
	cRes, cErr := s.port.BuildCovenantSpendTx(ctx, chain.CovenantSpendRequest{
		InputTx:               prevTx,
		InputBEEF:             prevBEEF,
		InputVout:             prevVout,
		Outputs:               anchOut,
		UnlockingScriptLength: 108,
		FuelFromWallet:        true,
		Description:           "nektar blogs interval anchor update",
		Labels:                []string{"blogs", "audit"},
		BuildUnlock: func(t *transaction.Transaction, _ []byte, _ uint64) (*script.Script, error) {
			return unlocker.Sign(t, 0)
		},
	})
	if cErr != nil {
		return nil, cErr
	}
	if !cRes.AlreadyBroadcast {
		if _, brErr := s.port.Broadcast(ctx, cRes.Tx, cRes.FeeSats, cRes.SpendSats); brErr != nil {
			return nil, brErr
		}
	}
	return cRes.Tx, nil
}
