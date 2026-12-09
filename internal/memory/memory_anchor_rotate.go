package memory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func parseRotateOwnerPKH(newOwnerPubOrPKHHex string) ([]byte, error) {
	newOwnerHex := strings.TrimPrefix(strings.TrimSpace(newOwnerPubOrPKHHex), "0x")
	rawNew, err := hex.DecodeString(newOwnerHex)
	if err != nil {
		return nil, fmt.Errorf("memory: invalid newOwner hex: %w", err)
	}
	switch len(rawNew) {
	case 20:
		return rawNew, nil
	case 33:
		if _, _, pErr := core.ParseStrictCompressedPubKey(newOwnerHex); pErr != nil {
			return nil, fmt.Errorf("memory: invalid newOwner compressed pubkey: %w", pErr)
		}
		return core.Hash160(rawNew), nil
	default:
		return nil, fmt.Errorf("memory: newOwner must be 33-byte compressed pubkey hex or 20-byte PKH hex (got %d bytes)", len(rawNew))
	}
}

func mergeRotationLineageBEEF(beef, lastBeef []byte, tx *transaction.Transaction) []byte {
	if len(lastBeef) == 0 || len(beef) == 0 {
		return beef
	}
	if merged, mErr := contracts.MergeAnchorLineageBEEF(beef, lastBeef, tx.TxID()); mErr == nil && len(merged) > 0 {
		return merged
	}
	return beef
}

// RotateShardOwner executes an on-chain NektarAnchor.Rotate() spend transferring shard anchor
// ownership from the current ownerPkh to newOwnerPubOrPKHHex (33-byte compressed pubkey hex
// or 20-byte PKH hex), preserving n, R, Rp, and immutable GenesisOwner shard identity.
func (s *Service) RotateShardOwner(ctx context.Context, shard string, newOwnerPubOrPKHHex string) (*store.BatchAnchor, error) {
	unlock := s.lockShard(shard)
	defer unlock()

	newOwnerPKH, err := parseRotateOwnerPKH(newOwnerPubOrPKHHex)
	if err != nil {
		return nil, err
	}

	anchors, err := s.db.ListAnchors(shard)
	if err != nil {
		return nil, err
	}
	if len(anchors) == 0 {
		return nil, fmt.Errorf("memory: shard %q has no existing anchor to rotate", shard)
	}
	last := anchors[len(anchors)-1]
	prevTx := s.resolvePriorAnchorTx(last)
	if prevTx == nil || len(prevTx.Outputs) == 0 || prevTx.Outputs[0] == nil || prevTx.Outputs[0].LockingScript == nil {
		return nil, fmt.Errorf("memory: prior anchor tx %s unavailable for Rotate", last.TxID)
	}
	if !contracts.IsSpendableNektarAnchorScript(*prevTx.Outputs[0].LockingScript) {
		return nil, fmt.Errorf("memory: prior anchor %s is a legacy non-spendable anchor (re-anchor a fresh shard)", last.TxID)
	}
	prevSt, err := contracts.DecodeNektarAnchor(*prevTx.Outputs[0].LockingScript)
	if err != nil {
		return nil, err
	}
	rotSt, err := contracts.RotatedAnchorState(*prevSt, newOwnerPKH)
	if err != nil {
		return nil, err
	}
	isCompact := contracts.IsCompactAnchorScript(*prevTx.Outputs[0].LockingScript)
	var rotLock *script.Script
	if isCompact {
		rotLock, err = contracts.EncodeCompactAnchorLockingScript(rotSt)
	} else {
		rotLock, err = contracts.EncodeAnchorLockingScript(rotSt)
	}
	if err != nil {
		return nil, err
	}

	unlockLen := uint32(5200)
	if isCompact {
		unlockLen = 108
	}
	cRes, err := s.port.BuildCovenantSpendTx(ctx, chain.CovenantSpendRequest{
		InputTx:               prevTx,
		InputBEEF:             last.Beef,
		InputVout:             0,
		Outputs:               []*transaction.TransactionOutput{chain.AnchorOutput(rotLock)},
		UnlockingScriptLength: unlockLen,
		FuelFromWallet:        true,
		Description:           fmt.Sprintf("nektar anchor rotate %s#%d", shard, last.N),
		Labels:                []string{"anchor", "rotate"},
		BuildUnlock: func(spendTx *transaction.Transaction, changePKH []byte, changeSats uint64) (*script.Script, error) {
			if isCompact {
				return contracts.BuildCompactAnchorUnlock(ctx, spendTx, 0, prevTx.Outputs[0], s.port.SignCovenantSighash)
			}
			return contracts.BuildAnchorRotateUnlock(
				ctx, spendTx, 0, prevTx.Outputs[0], newOwnerPKH,
				changePKH, changeSats, s.port.SignCovenantSighash,
			)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("memory: NektarAnchor.Rotate: %w", err)
	}
	rotTxID := cRes.Tx.TxID().String()
	preBroadcastBeef := cRes.BEEF
	if len(preBroadcastBeef) == 0 {
		if b, bErr := chain.SafeAtomicBEEF(cRes.Tx); bErr == nil {
			preBroadcastBeef = b
		}
	}
	preBroadcastBeef = mergeRotationLineageBEEF(preBroadcastBeef, last.Beef, cRes.Tx)
	// Persist pending rotation BEFORE broadcast so a crash between Broadcast and UpdateAnchorHead
	// is cleanly recovered on restart by ReconcilePendingAnchors (never bricking subsequent Appends!).
	if err := s.db.SavePendingAnchor(store.PendingAnchor{
		Shard:      shard,
		N:          last.N,
		Kind:       "rotate",
		RootHex:    last.RootHex,
		ChainedHex: last.ChainedHex,
		StateHash:  last.StateHash,
		MmrRoot:    last.MmrRoot,
		TxID:       rotTxID,
		Beef:       preBroadcastBeef,
		CreatedAt:  time.Now().Unix(),
	}); err != nil {
		return nil, fmt.Errorf("memory: persist pending anchor rotation: %w", err)
	}
	txid, err := s.port.Broadcast(ctx, cRes.Tx, cRes.FeeSats, cRes.SpendSats)
	if err != nil {
		if errors.Is(err, nwallet.ErrSpendRejected) {
			if dErr := s.db.DeletePendingAnchor(shard, last.N); dErr != nil {
				return nil, errors.Join(err, fmt.Errorf("memory: delete pending anchor rotation (%s, n=%d): %w", shard, last.N, dErr))
			}
		}
		return nil, err
	}
	beef, settled, height, err := s.finalizeAnchorBEEF(ctx, txid, preBroadcastBeef, cRes.Tx)
	if err != nil {
		return nil, err
	}
	// Preserve same-batch pre-rotation anchor tx(es) inside the rotated AtomicBEEF so offline
	// verifiers can execute the post-Chronicle Script VM across every Rotate() hop back to n-1.
	beef = mergeRotationLineageBEEF(beef, last.Beef, cRes.Tx)
	refreshedMeta := s.attachAnchorBlockHeaderMeta(ctx, last.BatchMetaJSON, beef, settled, height)
	if err := s.db.UpdateAnchorHeadWithOpts(store.AnchorHeadUpdate{
		Shard:         shard,
		N:             last.N,
		NewTxID:       txid,
		NewBeef:       beef,
		BatchMetaJSON: refreshedMeta,
		Settled:       settled,
		BlockHeight:   height,
	}); err != nil {
		return nil, err
	}
	_, _, _ = s.CommitSystemAuditRecord(ctx, IdentityShard, "shard-owner-rotation", map[string]any{
		"kind":        "shard_owner_rotation",
		"shard":       shard,
		"batchN":      last.N,
		"prevOwner":   hex.EncodeToString(prevSt.OwnerPKH),
		"newOwnerPkh": hex.EncodeToString(newOwnerPKH),
		"rotateTxid":  txid,
		"timestamp":   time.Now().Unix(),
	}, false)
	updated := last
	updated.TxID = txid
	updated.Beef = beef
	updated.BatchMetaJSON = refreshedMeta
	updated.Settled = settled
	updated.BlockHeight = height
	return &updated, nil
}
