// NektarAutomaton — consensus-enforced deterministic Merkle Automaton covenant
// implementing A = (Q, Sigma, delta, q_0, F) on BSV L1 (arXiv:2506.13246 §3–§4):
//   - Transition table delta and accepting state set F are Merkle-committed (depth 8 = 256 entries)
//     in DeltaRoot and FinalRoot with zero nested-IF table bloat.
//   - Step() verifies owner signature, !Halted, Merkle inclusion of
//     Hash256("nektar:automaton:delta:v1" || StateQ || symDigest || nextQ) in DeltaRoot,
//     folds the transition-event into HistoryRoot, and advances (StateQ, StepCount+1).
//   - Halt() verifies owner signature, !Halted, and Merkle inclusion of
//     Hash256("nektar:automaton:final:v1" || StateQ) in FinalRoot, setting Halted = 1.
package contracts

import runar "github.com/icellan/runar/packages/runar-go"

type NektarAutomaton struct {
	runar.StatefulSmartContract
	OwnerPkh    runar.ByteString   // 20B hash160(owner pubkey)
	DeltaRoot   runar.Sha256Digest // 32B Merkle root of transition function delta
	FinalRoot   runar.Sha256Digest // 32B Merkle root of accepting states F
	StateQ      runar.Sha256Digest // 32B current state q_i (initialized to q_0)
	StepCount   runar.Bigint       // cumulative executed transitions
	HistoryRoot runar.Sha256Digest // 32B chained root over transition-events (q_i, sigma_j, q_k, o_n)
	Halted      runar.Bigint       // 0 = running, 1 = halted in accepting state q in F
}

func (c *NektarAutomaton) merkleLevel(cur runar.Sha256Digest, sib runar.ByteString, dir runar.ByteString) runar.Sha256Digest {
	b0 := runar.HexToBytes("00")
	b1 := runar.HexToBytes("01")
	runar.Assert(dir == b0 || dir == b1)
	var next runar.Sha256Digest = runar.Hash256(runar.Cat(cur, sib))
	if dir == b1 {
		next = runar.Hash256(runar.Cat(sib, cur))
	}
	return next
}

func (c *NektarAutomaton) foldMerkle8(leaf runar.Sha256Digest, path runar.ByteString, dirs runar.ByteString) runar.Sha256Digest {
	runar.Assert(runar.Len(path) == 256)
	runar.Assert(runar.Len(dirs) == 8)

	s0 := runar.Left(path, 32)
	r1 := runar.Right(path, 224)
	d0 := runar.Left(dirs, 1)
	dr1 := runar.Right(dirs, 7)
	h0 := c.merkleLevel(leaf, s0, d0)

	s1 := runar.Left(r1, 32)
	r2 := runar.Right(r1, 192)
	d1 := runar.Left(dr1, 1)
	dr2 := runar.Right(dr1, 6)
	h1 := c.merkleLevel(h0, s1, d1)

	s2 := runar.Left(r2, 32)
	r3 := runar.Right(r2, 160)
	d2 := runar.Left(dr2, 1)
	dr3 := runar.Right(dr2, 5)
	h2 := c.merkleLevel(h1, s2, d2)

	s3 := runar.Left(r3, 32)
	r4 := runar.Right(r3, 128)
	d3 := runar.Left(dr3, 1)
	dr4 := runar.Right(dr3, 4)
	h3 := c.merkleLevel(h2, s3, d3)

	s4 := runar.Left(r4, 32)
	r5 := runar.Right(r4, 96)
	d4 := runar.Left(dr4, 1)
	dr5 := runar.Right(dr4, 3)
	h4 := c.merkleLevel(h3, s4, d4)

	s5 := runar.Left(r5, 32)
	r6 := runar.Right(r5, 64)
	d5 := runar.Left(dr5, 1)
	dr6 := runar.Right(dr5, 2)
	h5 := c.merkleLevel(h4, s5, d5)

	s6 := runar.Left(r6, 32)
	s7 := runar.Right(r6, 32)
	d6 := runar.Left(dr6, 1)
	d7 := runar.Right(dr6, 1)
	h6 := c.merkleLevel(h5, s6, d6)

	return c.merkleLevel(h6, s7, d7)
}

// Step executes one verified transition delta(StateQ, symDigest) = nextQ emitting output digest outHash.
func (c *NektarAutomaton) Step(
	sig runar.Sig,
	pubKey runar.PubKey,
	symDigest runar.Sha256Digest,
	nextQ runar.Sha256Digest,
	outHash runar.Sha256Digest,
	deltaPath runar.ByteString,
	deltaDirs runar.ByteString,
) {
	runar.Assert(c.Halted == 0)
	runar.Assert(runar.Len(c.OwnerPkh) == 20)
	runar.Assert(runar.Hash160(pubKey) == c.OwnerPkh)
	runar.Assert(runar.CheckSig(sig, pubKey))
	runar.Assert(runar.Len(symDigest) == 32 && runar.Len(nextQ) == 32 && runar.Len(outHash) == 32)

	// TagAutomatonDelta = "nektar:automaton:delta:v1" (7665726966696564? exact hex: 6e656b7461723a6175746f6d61746f6e3a64656c74613a7631)
	deltaTag := runar.HexToBytes("6e656b7461723a6175746f6d61746f6e3a64656c74613a7631")
	deltaLeaf := runar.Hash256(runar.Cat(deltaTag, runar.Cat(c.StateQ, runar.Cat(symDigest, nextQ))))
	runar.Assert(c.foldMerkle8(deltaLeaf, deltaPath, deltaDirs) == c.DeltaRoot)

	// TagAutomatonEvent = "nektar:automaton:event:v1" (6e656b7461723a6175746f6d61746f6e3a6576656e743a7631)
	eventTag := runar.HexToBytes("6e656b7461723a6175746f6d61746f6e3a6576656e743a7631")
	eventHash := runar.Hash256(runar.Cat(eventTag, runar.Cat(c.StateQ, runar.Cat(symDigest, runar.Cat(nextQ, outHash)))))
	newHistory := runar.Hash256(runar.Cat(c.HistoryRoot, eventHash))

	c.StateQ = nextQ
	c.StepCount += 1
	c.HistoryRoot = newHistory
	c.AddOutput(1, c.OwnerPkh, c.DeltaRoot, c.FinalRoot, c.StateQ, c.StepCount, c.HistoryRoot, c.Halted)
}

// Halt verifies that current StateQ belongs to the accepting state set F (FinalRoot) and seals Halted = 1.
func (c *NektarAutomaton) Halt(
	sig runar.Sig,
	pubKey runar.PubKey,
	finalPath runar.ByteString,
	finalDirs runar.ByteString,
) {
	runar.Assert(c.Halted == 0)
	runar.Assert(runar.Len(c.OwnerPkh) == 20)
	runar.Assert(runar.Hash160(pubKey) == c.OwnerPkh)
	runar.Assert(runar.CheckSig(sig, pubKey))

	// TagAutomatonFinal = "nektar:automaton:final:v1" (6e656b7461723a6175746f6d61746f6e3a66696e616c3a7631)
	finalTag := runar.HexToBytes("6e656b7461723a6175746f6d61746f6e3a66696e616c3a7631")
	finalLeaf := runar.Hash256(runar.Cat(finalTag, c.StateQ))
	runar.Assert(c.foldMerkle8(finalLeaf, finalPath, finalDirs) == c.FinalRoot)

	c.Halted = 1
	c.AddOutput(1, c.OwnerPkh, c.DeltaRoot, c.FinalRoot, c.StateQ, c.StepCount, c.HistoryRoot, c.Halted)
}
