package reasoning

import (
	"github.com/lightwebinc/bcommon/cbor"

	"github.com/kryptokrates/nektar/internal/core"
)

func fragmentRefToCBOR(ref FragmentRef) cbor.Map {
	m := cbor.Map{
		{Key: uint64(1), Val: ref.Shard},
		{Key: uint64(2), Val: ref.Seq},
	}
	if ref.Claim.HasIndex() {
		m = append(m, cbor.Pair{Key: uint64(3), Val: int64(ref.Claim.Index())})
	}
	if ref.ClaimHash != "" {
		m = append(m, cbor.Pair{Key: uint64(5), Val: ref.ClaimHash})
	}
	return m
}

func fragmentRefsToCBOR(refs []FragmentRef) []cbor.Value {
	arr := make([]cbor.Value, len(refs))
	for i, ref := range refs {
		arr[i] = fragmentRefToCBOR(ref)
	}
	return arr
}

func derivationStepToCBOR(d DerivationStep) cbor.Map {
	dm := cbor.Map{
		{Key: uint64(1), Val: d.DerivedAtom},
		{Key: uint64(3), Val: d.RuleHash},
		{Key: uint64(4), Val: d.RuleText},
	}
	if d.RuleRef != nil {
		dm = append(dm, cbor.Pair{Key: uint64(2), Val: fragmentRefToCBOR(*d.RuleRef)})
	}
	if len(d.Bindings) > 0 {
		dm = append(dm, cbor.Pair{Key: uint64(5), Val: core.CBORStringMapVal(d.Bindings)})
	}
	if len(d.Premises) > 0 {
		ps := make([]cbor.Value, len(d.Premises))
		for i, p := range d.Premises {
			pm := cbor.Map{
				{Key: uint64(1), Val: p.Atom},
			}
			if p.FactRef != nil {
				pm = append(pm, cbor.Pair{Key: uint64(2), Val: fragmentRefToCBOR(*p.FactRef)})
			}
			if p.FactHDP != "" {
				pm = append(pm, cbor.Pair{Key: uint64(3), Val: p.FactHDP})
			}
			if p.Negated {
				pm = append(pm, cbor.Pair{Key: uint64(4), Val: true})
			}
			if p.Step != nil {
				pm = append(pm, cbor.Pair{Key: uint64(5), Val: derivationStepToCBOR(*p.Step)})
			}
			ps[i] = pm
		}
		dm = append(dm, cbor.Pair{Key: uint64(6), Val: ps})
	}
	return dm
}

func zkAttestationToCBOR(att ZKAttestation) cbor.Map {
	zm := cbor.Map{
		{Key: uint64(1), Val: att.CircuitID},
		{Key: uint64(2), Val: att.Scheme},
		{Key: uint64(3), Val: att.ProofCommit},
		{Key: uint64(4), Val: att.PublicInputsHash},
		{Key: uint64(7), Val: att.VerificationTier},
	}
	if att.AnchorCommitTxID != "" {
		zm = append(zm, cbor.Pair{Key: uint64(5), Val: att.AnchorCommitTxID})
	}
	if att.VerdictTxID != "" {
		zm = append(zm, cbor.Pair{Key: uint64(6), Val: att.VerdictTxID})
	}
	return zm
}

func quoteCiteToCBOR(q QuoteCite) cbor.Map {
	m := cbor.Map{
		{Key: uint64(1), Val: q.Quote},
		{Key: uint64(2), Val: q.Shard},
		{Key: uint64(3), Val: q.Seq},
	}
	if q.Claim.HasIndex() {
		m = append(m, cbor.Pair{Key: uint64(5), Val: int64(q.Claim.Index())})
	}
	return m
}

func claimsToCBOR(claims []Claim) []cbor.Value {
	arr := make([]cbor.Value, len(claims))
	for i, c := range claims {
		cm := cbor.Map{
			{Key: uint64(1), Val: c.Text},
		}
		if c.Literal != "" {
			cm = append(cm, cbor.Pair{Key: uint64(2), Val: c.Literal})
		}
		if len(c.Cites) > 0 {
			cm = append(cm, cbor.Pair{Key: uint64(3), Val: fragmentRefsToCBOR(c.Cites)})
		}
		if len(c.Quotes) > 0 {
			qs := make([]cbor.Value, len(c.Quotes))
			for j, q := range c.Quotes {
				qs[j] = quoteCiteToCBOR(q)
			}
			cm = append(cm, cbor.Pair{Key: uint64(4), Val: qs})
		}
		arr[i] = cm
	}
	return arr
}

// EncodeReceiptCBOR encodes r into canonical RFC 8949 CDE CBOR for deterministic hashing and signing.
func EncodeReceiptCBOR(r Receipt) ([]byte, error) {
	if r.TruthNote == "" {
		r.TruthNote = TruthNote
	}
	mid := cbor.Map{
		{Key: uint64(1), Val: r.ModelID.Kind},
	}
	if r.ModelID.Provider != "" {
		mid = append(mid, cbor.Pair{Key: uint64(2), Val: r.ModelID.Provider})
	}
	if r.ModelID.Release != "" {
		mid = append(mid, cbor.Pair{Key: uint64(3), Val: r.ModelID.Release})
	}
	if r.ModelID.WeightsSHA256 != "" {
		mid = append(mid, cbor.Pair{Key: uint64(4), Val: r.ModelID.WeightsSHA256})
	}
	if r.ModelID.Name != "" {
		mid = append(mid, cbor.Pair{Key: uint64(5), Val: r.ModelID.Name})
	}

	m := cbor.Map{
		{Key: uint64(1), Val: r.Answer},
		{Key: uint64(2), Val: fragmentRefsToCBOR(r.FragmentRefs)},
		{Key: uint64(3), Val: r.CheckResult},
		{Key: uint64(4), Val: mid},
		{Key: uint64(5), Val: r.Timestamp},
		{Key: uint64(13), Val: r.TruthNote},
	}
	if r.GroundingReportHash != "" {
		m = append(m, cbor.Pair{Key: uint64(6), Val: r.GroundingReportHash})
	}
	if r.GroundingTier != "" {
		m = append(m, cbor.Pair{Key: uint64(7), Val: r.GroundingTier})
	}
	if r.PolicyCommitHash != "" {
		m = append(m, cbor.Pair{Key: uint64(8), Val: r.PolicyCommitHash})
	}
	if r.PolicyRef != nil {
		m = append(m, cbor.Pair{Key: uint64(9), Val: fragmentRefToCBOR(*r.PolicyRef)})
	}
	if r.OntologyCommitHash != "" {
		m = append(m, cbor.Pair{Key: uint64(10), Val: r.OntologyCommitHash})
	}
	if len(r.RuleRefs) > 0 {
		m = append(m, cbor.Pair{Key: uint64(11), Val: fragmentRefsToCBOR(r.RuleRefs)})
	}
	if len(r.Derivations) > 0 {
		ds := make([]cbor.Value, len(r.Derivations))
		for i, d := range r.Derivations {
			ds[i] = derivationStepToCBOR(d)
		}
		m = append(m, cbor.Pair{Key: uint64(12), Val: ds})
	}
	if len(r.Delegations) > 0 {
		dels := make([]cbor.Value, len(r.Delegations))
		for i, d := range r.Delegations {
			dels[i] = cbor.Map{
				{Key: uint64(1), Val: int64(d.Version)},
				{Key: uint64(2), Val: d.Delegator},
				{Key: uint64(3), Val: d.Decision},
				{Key: uint64(4), Val: d.Signature},
			}
		}
		m = append(m, cbor.Pair{Key: uint64(14), Val: dels})
	}
	if r.Payment != nil {
		pm := cbor.Map{
			{Key: uint64(1), Val: r.Payment.TxID},
			{Key: uint64(2), Val: r.Payment.AmountSats},
			{Key: uint64(3), Val: r.Payment.PayTo},
			{Key: uint64(4), Val: r.Payment.InvoiceID},
		}
		if r.Payment.BEEFHex != "" {
			pm = append(pm, cbor.Pair{Key: uint64(5), Val: r.Payment.BEEFHex})
		}
		m = append(m, cbor.Pair{Key: uint64(15), Val: pm})
	}
	if r.IssuerPub != "" {
		m = append(m, cbor.Pair{Key: uint64(16), Val: r.IssuerPub})
	}
	if r.IssuerSig != "" {
		m = append(m, cbor.Pair{Key: uint64(17), Val: r.IssuerSig})
	}
	if r.ZKAttestation != nil {
		m = append(m, cbor.Pair{Key: uint64(19), Val: zkAttestationToCBOR(*r.ZKAttestation)})
	}
	if len(r.GroundedClaims) > 0 {
		m = append(m, cbor.Pair{Key: uint64(20), Val: claimsToCBOR(r.GroundedClaims)})
	}
	if r.PrivateCitations {
		m = append(m, cbor.Pair{Key: uint64(21), Val: true})
	}
	if len(r.ZKAttestations) > 0 {
		atts := make([]cbor.Value, len(r.ZKAttestations))
		for i, a := range r.ZKAttestations {
			atts[i] = zkAttestationToCBOR(a)
		}
		m = append(m, cbor.Pair{Key: uint64(22), Val: atts})
	}
	if r.ConsensusTime > 0 {
		m = append(m, cbor.Pair{Key: uint64(23), Val: r.ConsensusTime})
	}
	if r.Network != "" {
		m = append(m, cbor.Pair{Key: uint64(24), Val: r.Network})
	}
	if len(r.BoxExecutions) > 0 {
		boxes := make([]cbor.Value, len(r.BoxExecutions))
		for i, b := range r.BoxExecutions {
			bm := cbor.Map{
				{Key: uint64(1), Val: b.BoxReceiptToken},
				{Key: uint64(2), Val: b.WasmSHA256},
				{Key: uint64(3), Val: b.InputSHA256},
				{Key: uint64(4), Val: b.OutputSHA256},
				{Key: uint64(5), Val: b.ExecutorPubHex},
			}
			if b.SkillName != "" {
				bm = append(bm, cbor.Pair{Key: uint64(6), Val: b.SkillName})
			}
			if b.ManifestSHA256 != "" {
				bm = append(bm, cbor.Pair{Key: uint64(7), Val: b.ManifestSHA256})
			}
			if len(b.InputFragmentRefs) > 0 {
				bm = append(bm, cbor.Pair{Key: uint64(8), Val: fragmentRefsToCBOR(b.InputFragmentRefs)})
			}
			if b.InputMemoryRoot != "" {
				bm = append(bm, cbor.Pair{Key: uint64(9), Val: b.InputMemoryRoot})
			}
			if b.PaymentTxID != "" {
				bm = append(bm, cbor.Pair{Key: uint64(10), Val: b.PaymentTxID})
			}
			if b.PaidSats > 0 {
				bm = append(bm, cbor.Pair{Key: uint64(11), Val: b.PaidSats})
			}
			if b.TEEMeasurementHex != "" {
				bm = append(bm, cbor.Pair{Key: uint64(12), Val: b.TEEMeasurementHex})
			}
			boxes[i] = bm
		}
		m = append(m, cbor.Pair{Key: uint64(25), Val: boxes})
	}
	if r.DecisionHash != "" {
		m = append(m, cbor.Pair{Key: uint64(26), Val: r.DecisionHash})
	}
	if r.Quorum != nil {
		qm := cbor.Map{
			{Key: uint64(1), Val: r.Quorum.Scheme},
			{Key: uint64(2), Val: int64(r.Quorum.Threshold)},
			{Key: uint64(3), Val: core.CBORStringsVal(r.Quorum.CommitteePubs)},
		}
		if r.Quorum.AggXOnlyPub != "" {
			qm = append(qm, cbor.Pair{Key: uint64(4), Val: r.Quorum.AggXOnlyPub})
		}
		if r.Quorum.AggSignature != "" {
			qm = append(qm, cbor.Pair{Key: uint64(5), Val: r.Quorum.AggSignature})
		}
		if len(r.Quorum.MemberSigs) > 0 {
			ms := make([]cbor.Value, len(r.Quorum.MemberSigs))
			for i, s := range r.Quorum.MemberSigs {
				ms[i] = cbor.Map{
					{Key: uint64(1), Val: s.SignerPub},
					{Key: uint64(2), Val: s.Signature},
				}
			}
			qm = append(qm, cbor.Pair{Key: uint64(6), Val: ms})
		}
		m = append(m, cbor.Pair{Key: uint64(27), Val: qm})
	}
	return core.EncodeCBOR(m)
}
