// NektarAnchor — stateful Rúnar Merkle Automaton covenant enforcing the nektar
// successor rule on-chain (OP_PUSH_TX continuation):
// carries Wright's batch commitments (n, size, R_n, R'_n), the consensus-enforced
// epistemic automaton state hash Q_n (StateHash), and the O(log N) MMR accumulator
// root (MmrRoot) over all anchored batch roots R_0..R_n.
//
//	shard = hash160(genesisOwner) — immutable, embedded in state.
//	META flag 0x4D455441 ("META") is required as the first state push.
//	append(sig, pubKey, newR, newSize, batchMetaHash, newMmrRoot):
//	  hash160(pubKey) == ownerPkh AND checkSig(sig, pubKey) AND continuation
//	  carries n+1, size=newSize, R=newR,
//	  Rp' = hash256(TAG‖Rp‖newR‖size_le8),
//	  StateHash' = hash256(StateHash‖newR‖batchMetaHash‖newMmrRoot),
//	  MmrRoot' = newMmrRoot, same ownerPkh.
//	rotate(sig, pubKey, newOwnerPkh):
//	  same checks; continuation changes ONLY ownerPkh -> newOwnerPkh.
package contracts

import runar "github.com/icellan/runar/packages/runar-go"

type NektarAnchor struct {
	runar.StatefulSmartContract
	MetaFlag     runar.ByteString
	GenesisOwner runar.PubKey
	N            runar.Bigint
	Size         runar.Bigint
	R            runar.Sha256Digest
	Rp           runar.Sha256Digest
	StateHash    runar.Sha256Digest // Q_n: rolling epistemic automaton state hash
	MmrRoot      runar.Sha256Digest // O(log N) MMR accumulator root over R_0..R_n
	TagRprime    runar.ByteString
	OwnerPkh     runar.ByteString // 20B = hash160(current owner pubkey)
}

func (c *NektarAnchor) Append(
	sig runar.Sig,
	pubKey runar.PubKey,
	newR runar.Sha256Digest,
	newSize runar.Bigint,
	batchMetaHash runar.Sha256Digest,
	newMmrRoot runar.Sha256Digest,
) {
	runar.Assert(runar.Hash160(pubKey) == c.OwnerPkh)
	runar.Assert(runar.CheckSig(sig, pubKey))
	newRp := runar.Hash256(runar.Cat(c.TagRprime, runar.Cat(c.Rp, runar.Cat(newR, runar.Num2Bin(newSize, 8)))))
	newState := runar.Hash256(runar.Cat(c.StateHash, runar.Cat(newR, runar.Cat(batchMetaHash, newMmrRoot))))
	c.AddOutput(1, c.MetaFlag, c.GenesisOwner, c.N+1, newSize, newR, newRp, newState, newMmrRoot, c.TagRprime, c.OwnerPkh)
}

func (c *NektarAnchor) Rotate(sig runar.Sig, pubKey runar.PubKey, newOwnerPkh runar.ByteString) {
	runar.Assert(runar.Hash160(pubKey) == c.OwnerPkh)
	runar.Assert(runar.CheckSig(sig, pubKey))
	runar.Assert(runar.Len(newOwnerPkh) == 20)
	c.AddOutput(1, c.MetaFlag, c.GenesisOwner, c.N, c.Size, c.R, c.Rp, c.StateHash, c.MmrRoot, c.TagRprime, newOwnerPkh)
}
