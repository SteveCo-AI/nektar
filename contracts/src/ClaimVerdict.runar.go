// ClaimVerdict — Gear 2 L1 Groth16 settlement verdict UTXO emitted by NektarGrothClaim.SettleValid
// (and NektarAnchor.WitnessSettle). Its OP_RETURN state carries {ReceiptHash, JournalRoot, QueryId, PayeePkh}.
// Downstream consumers (DisclosureSale.BuyGated) pin its outpoint as input[1]; spending it enforces
// output[0] pays PayeePkh >= 1 sat so the settled prover's verdict can never be consumed without payment.
package contracts

import runar "github.com/icellan/runar/packages/runar-go"

type ClaimVerdict struct {
	runar.StatefulSmartContract
	ReceiptHash runar.ByteString
	JournalRoot runar.ByteString
	QueryId     runar.ByteString
	PayeePkh    runar.ByteString
}

// Authorize spends the settled verdict UTXO, requiring output[0] to pay PayeePkh >= 1 sat.
// Rúnar's StatefulSmartContract automatically appends the shared change output (output[1]),
// matching DisclosureSale.BuyGated's [SellerPkh(Price), DepositorPkh(changeSats)] hashOutputs check.
func (c *ClaimVerdict) Authorize(paySats runar.Bigint) {
	runar.Assert(paySats >= 1)
	runar.Assert(runar.Len(c.PayeePkh) == 20)
	c.AddRawOutput(paySats, runar.Cat(runar.HexToBytes("76a914"), runar.Cat(c.PayeePkh, runar.HexToBytes("88ac"))))
}
