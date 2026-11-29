// NektarGrothClaim — Gear 2 watcher-free BN254 Groth16 settlement covenant.
// Replaces the legacy 18-field bisection/challenge game with direct L1 consensus verification
// via Rúnar's witness-assisted BN254 Groth16 verifier with 5-input on-chain MSM public-input binding.
//
// Security invariants enforced under BSV consensus:
//   - Direct VK pinning: OnChainVerdictCircuit VK is baked into the locking script at compile time.
//   - Direct 5-input MSM binding:
//       Groth16PublicInput(0) == StatementHash
//       Groth16PublicInput(1) == HWrappedLo
//       Groth16PublicInput(2) == HWrappedHi
//       Groth16PublicInput(3) == ZKRoot
//       Groth16PublicInput(4) == BatchSize
//   - SettleValid emits output[0] = ClaimVerdict{ReceiptHash, JournalRoot, QueryId, PayeePkh}
//     and output[1] = P2PKH(PayeePkh, payoutSats), enabling atomic DisclosureSale.BuyGated co-spend.
//   - F-02: Refund enforces sequence < 0xffffffff AND matching locktime domain (< or >= 500_000_000).
//   - F-19: unsigned varint script length encoding + strict byte-length & positive-output checks.
package contracts

import runar "github.com/icellan/runar/packages/runar-go"

type NektarGrothClaim struct {
	runar.SmartContract
	StatementHash runar.Bigint     `runar:"readonly"`
	HWrappedLo    runar.Bigint     `runar:"readonly"`
	HWrappedHi    runar.Bigint     `runar:"readonly"`
	ZKRoot        runar.Bigint     `runar:"readonly"`
	BatchSize     runar.Bigint     `runar:"readonly"`
	ReceiptHash   runar.ByteString `runar:"readonly"`
	JournalRoot   runar.ByteString `runar:"readonly"`
	QueryId       runar.ByteString `runar:"readonly"`
	PayeePkh      runar.ByteString `runar:"readonly"`
	DepositorPkh  runar.ByteString `runar:"readonly"`
	VerdictCode   runar.ByteString `runar:"readonly"`
	RefundAfter   runar.Bigint     `runar:"readonly"`
	MaxFee        runar.Bigint     `runar:"readonly"`
}

func (c *NektarGrothClaim) p2pkh(pkh runar.ByteString) runar.ByteString {
	return runar.Cat(runar.HexToBytes("76a914"), runar.Cat(pkh, runar.HexToBytes("88ac")))
}

func (c *NektarGrothClaim) out(sats runar.Bigint, lockScript runar.ByteString) runar.ByteString {
	sl := runar.Len(lockScript)
	var slB runar.ByteString = ""
	if sl < 253 {
		slB = runar.Left(runar.Num2Bin(sl, 2), 1)
	} else {
		slB = runar.Cat(runar.HexToBytes("fd"), runar.Left(runar.Num2Bin(sl, 4), 2))
	}
	return runar.Cat(runar.Num2Bin(sats, 8), runar.Cat(slB, lockScript))
}

func (c *NektarGrothClaim) pushStateBytes(b runar.ByteString) runar.ByteString {
	return runar.Cat(runar.Left(runar.Num2Bin(runar.Len(b), 2), 1), b)
}

// SettleValid verifies a BN254 Groth16 proof of OnChainVerdictCircuit directly under BSV consensus,
// binds all 5 public inputs to this UTXO's readonly parameters, and emits:
//   output[0] = ClaimVerdict{ReceiptHash, JournalRoot, QueryId, PayeePkh} (verdictSats)
//   output[1] = P2PKH(PayeePkh) (payoutSats)
func (c *NektarGrothClaim) SettleValid(verdictSats runar.Bigint, payoutSats runar.Bigint, txPreimage runar.SigHashPreimage) {
	runar.AssertGroth16WitnessAssistedWithMSM()
	runar.Assert(runar.Groth16PublicInput(0) == c.StatementHash)
	runar.Assert(runar.Groth16PublicInput(1) == c.HWrappedLo)
	runar.Assert(runar.Groth16PublicInput(2) == c.HWrappedHi)
	runar.Assert(runar.Groth16PublicInput(3) == c.ZKRoot)
	runar.Assert(runar.Groth16PublicInput(4) == c.BatchSize)

	runar.Assert(runar.CheckPreimage(txPreimage))
	runar.Assert(runar.Len(c.PayeePkh) == 20 && runar.Len(c.DepositorPkh) == 20)
	runar.Assert(runar.Len(c.ReceiptHash) == 32 && runar.Len(c.JournalRoot) == 32 && runar.Len(c.QueryId) <= 75)
	runar.Assert(verdictSats >= 1 && payoutSats >= 1)
	runar.Assert(runar.ExtractAmount(txPreimage)-verdictSats-payoutSats <= c.MaxFee)

	e1 := c.pushStateBytes(c.ReceiptHash)
	e2 := c.pushStateBytes(c.JournalRoot)
	e3 := c.pushStateBytes(c.QueryId)
	e4 := c.pushStateBytes(c.PayeePkh)
	vstate := runar.Cat(e1, runar.Cat(e2, runar.Cat(e3, e4)))
	verdictLock := runar.Cat(c.VerdictCode, runar.Cat(runar.HexToBytes("6a"), vstate))

	runar.Assert(runar.Hash256(runar.Cat(
		c.out(verdictSats, verdictLock),
		c.out(payoutSats, c.p2pkh(c.PayeePkh)),
	)) == runar.ExtractOutputHash(txPreimage))
}

// Refund allows the depositor to reclaim funds after RefundAfter if the prover never settles.
func (c *NektarGrothClaim) Refund(sig runar.Sig, pubKey runar.PubKey, changeSats runar.Bigint, txPreimage runar.SigHashPreimage) {
	runar.Assert(runar.CheckPreimage(txPreimage))
	runar.Assert(runar.Len(c.DepositorPkh) == 20)
	runar.Assert(runar.Hash160(pubKey) == c.DepositorPkh)
	runar.Assert(runar.CheckSig(sig, pubKey))
	lt := runar.ExtractLocktime(txPreimage)
	runar.Assert(runar.ExtractSequence(txPreimage) < 4294967295)
	if c.RefundAfter < 500000000 {
		runar.Assert(lt < 500000000)
		runar.Assert(lt >= c.RefundAfter)
	} else {
		runar.Assert(lt >= 500000000)
		runar.Assert(lt >= c.RefundAfter)
	}
	runar.Assert(changeSats >= 1)
	runar.Assert(runar.ExtractAmount(txPreimage)-changeSats <= c.MaxFee)
	runar.Assert(runar.Hash256(c.out(changeSats, c.p2pkh(c.DepositorPkh))) == runar.ExtractOutputHash(txPreimage))
}
