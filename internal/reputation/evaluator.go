package reputation

import "strings"

// BuyerEvalInput captures deterministic post-purchase signals observed by a buyer after settling a deal.
type BuyerEvalInput struct {
	SellerPub             string
	OntologyID            string
	SPVVerified           bool
	MPEVerified           bool
	HasEvidenceSpans      bool
	HasPinnedOntology     bool
	SellerBonded          bool
	SellerBondSlashed     bool
	ContradictionDetected bool
	PriorContradictions   int
	PriorCleanDeals       int
	RefundOrTimeout       bool
	DeliveryLatencyMs     int64
	GroundedTriples       int
	GradeMismatch         bool  // NMU-1 post-reveal grade/unit shortfall or expiry violation
	SlashAccCapBP         int64 // optional cap for AccBP when GradeMismatch is true (default 2000)
	SlashDispCapBP        int64 // optional cap for DispBP when GradeMismatch is true (default 2500)
	SlashProvCapBP        int64 // optional cap for ProvBP when GradeMismatch is true (default 2500)
	FeedDroppedEarly      bool  // Grade S subscription feed returned 404/410/5xx or dropped before expires_at
}

// EvaluatePurchasedFragment deterministically scores a seller across all 6 reputation dimensions
// based solely on locally verifiable post-purchase cryptographic, Mangle, and settlement evidence.
func EvaluatePurchasedFragment(in BuyerEvalInput) Vector6D {
	acc := scoreAccuracy(in)
	cons := scoreConsistency(in)
	disp := scoreDisputeHygiene(in)
	pred := scorePredictiveUtility(in)
	collab := scoreCollaboration(in)
	prov := scoreProvenance(in)

	applyGradeMismatchSlash(in, &acc, &disp, &prov, &collab, &pred)
	if in.FeedDroppedEarly {
		disp = min(disp, 2500)
		collab = min(collab, 3500)
	}

	return Vector6D{
		SubjectPub:  strings.ToLower(strings.TrimSpace(in.SellerPub)),
		OntologyID:  NormalizeOntologyID(in.OntologyID),
		SubjectRole: SubjectRoleSeller,
		AccBP:       ClampBP(acc),
		ConsBP:      ClampBP(cons),
		DispBP:      ClampBP(disp),
		PredBP:      ClampBP(pred),
		CollabBP:    ClampBP(collab),
		ProvBP:      ClampBP(prov),
		CompositeBP: ComputeComposite6D(acc, cons, disp, pred, collab, prov),
	}
}

// BoxEvalInput captures deterministic post-execution signals observed by a buyer calling a paid WASM Box (`nektarx1.*`).
type BoxEvalInput struct {
	SellerPub           string
	OntologyID          string
	ReceiptVerified     bool
	SchemaValid         bool
	DeterministicMatch  bool
	ExecutionFailed     bool
	TimedOut            bool
	TEEAttested         bool // Mode 3 AMD SEV-SNP measurement verified
	ElapsedMs           int64
	PriorCleanCalls     int
}

// EvaluateBoxExecution deterministically scores a WASM Box seller across all 6 dimensions (`buyer_rates_box_seller`).
func EvaluateBoxExecution(in BoxEvalInput) Vector6D {
	acc := int64(9200)
	if !in.SchemaValid || in.ExecutionFailed {
		acc = 1000
	} else if !in.ReceiptVerified {
		acc = 3000
	}

	cons := int64(8800)
	if in.PriorCleanCalls >= 5 {
		cons = 9500
	}
	if !in.DeterministicMatch {
		cons = 1000
	}

	disp := int64(10000)
	if in.TimedOut || in.ExecutionFailed {
		disp = 1500
	} else if !in.ReceiptVerified {
		disp = 2500
	}

	pred := int64(8500)
	if in.ExecutionFailed || !in.SchemaValid || in.TimedOut {
		pred = 1500
	}

	collab := int64(8500)
	switch {
	case in.TimedOut || in.ExecutionFailed:
		collab = 1500
	case in.ElapsedMs > 0 && in.ElapsedMs <= 1000:
		collab = 9600
	case in.ElapsedMs > 5000:
		collab = 6000
	}

	prov := int64(7500)
	if !in.ReceiptVerified {
		prov = 2000
	} else if in.TEEAttested {
		prov = 10000
	}

	return Vector6D{
		SubjectPub:  strings.ToLower(strings.TrimSpace(in.SellerPub)),
		OntologyID:  NormalizeOntologyID(in.OntologyID),
		SubjectRole: SubjectRoleSeller,
		AccBP:       ClampBP(acc),
		ConsBP:      ClampBP(cons),
		DispBP:      ClampBP(disp),
		PredBP:      ClampBP(pred),
		CollabBP:    ClampBP(collab),
		ProvBP:      ClampBP(prov),
		CompositeBP: ComputeComposite6D(acc, cons, disp, pred, collab, prov),
	}
}

// EvaluateUnilateralFault deterministically scores a unilateral SPV-proven seller non-delivery or corrupt payload.
func EvaluateUnilateralFault(sellerPub, ontologyID, faultKind string) Vector6D {
	acc := int64(1000)
	if faultKind == FaultCorruptPayload {
		acc = 500
	}
	cons := int64(1500)
	disp := int64(500)
	pred := int64(1000)
	collab := int64(500)
	prov := int64(1000)
	return Vector6D{
		SubjectPub:  strings.ToLower(strings.TrimSpace(sellerPub)),
		OntologyID:  NormalizeOntologyID(ontologyID),
		SubjectRole: SubjectRoleSeller,
		AccBP:       acc,
		ConsBP:      cons,
		DispBP:      disp,
		PredBP:      pred,
		CollabBP:    collab,
		ProvBP:      prov,
		CompositeBP: ComputeComposite6D(acc, cons, disp, pred, collab, prov),
	}
}

func scoreAccuracy(in BuyerEvalInput) int64 {
	if in.ContradictionDetected {
		return 1000
	}
	if in.SPVVerified && in.MPEVerified {
		if in.GroundedTriples > 0 {
			return 9500
		}
		return 8500
	}
	if in.SPVVerified || in.MPEVerified {
		return 6500
	}
	return 5000
}

func scoreConsistency(in BuyerEvalInput) int64 {
	cons := int64(8500)
	if in.PriorCleanDeals >= 3 {
		cons = 9200
	}
	if in.ContradictionDetected {
		cons -= 4000
	}
	cons = ClampBP(cons - int64(in.PriorContradictions)*1500)
	if cons < 500 && in.ContradictionDetected {
		return 500
	}
	return cons
}

func scoreDisputeHygiene(in BuyerEvalInput) int64 {
	if in.SellerBondSlashed {
		return 500
	}
	if in.RefundOrTimeout {
		return 1500
	}
	if in.DeliveryLatencyMs > 15000 {
		return 7500
	}
	return 10000
}

func scorePredictiveUtility(in BuyerEvalInput) int64 {
	if in.ContradictionDetected || in.RefundOrTimeout {
		return 2000
	}
	return 7000
}

func scoreCollaboration(in BuyerEvalInput) int64 {
	if in.RefundOrTimeout {
		return 2000
	}
	if in.DeliveryLatencyMs > 0 && in.DeliveryLatencyMs <= 3000 {
		return 9500
	}
	if in.DeliveryLatencyMs > 15000 {
		return 5500
	}
	return 8500
}

func scoreProvenance(in BuyerEvalInput) int64 {
	prov := int64(4000)
	if in.HasEvidenceSpans {
		prov += 2000
	}
	if in.SPVVerified {
		prov += 2000
	}
	if in.HasPinnedOntology {
		prov += 1000
	}
	if in.SellerBonded && !in.SellerBondSlashed {
		prov += 1000
	}
	return ClampBP(prov)
}

func applyGradeMismatchSlash(in BuyerEvalInput, acc, disp, prov, collab, pred *int64) {
	if !in.GradeMismatch {
		return
	}
	accCap := in.SlashAccCapBP
	if accCap <= 0 {
		accCap = 2000
	}
	dispCap := in.SlashDispCapBP
	if dispCap <= 0 {
		dispCap = 2500
	}
	provCap := in.SlashProvCapBP
	if provCap <= 0 {
		provCap = 2500
	}
	*acc = min(*acc, accCap)
	*disp = min(*disp, dispCap)
	*prov = min(*prov, provCap)
	*collab = min(*collab, 3000)
	*pred = min(*pred, 3000)
}

// SellerEvalInput captures deterministic bilateral signals observed by a seller about a buyer.
type SellerEvalInput struct {
	BuyerPub           string
	OntologyID         string
	HasPinnedOntology  bool
	CleanFirstPay      bool
	PaymentTimedOut    bool
	SpuriousDispute    bool
	MalformedWantQuery bool
}

// EvaluateBuyerCollaboration scores a buyer bilaterally (`seller_rates_buyer`), strictly scoped to SubjectRoleBuyer.
func EvaluateBuyerCollaboration(in SellerEvalInput) Vector6D {
	collab := int64(5500)
	if in.HasPinnedOntology {
		collab += 2000
	}
	if in.CleanFirstPay {
		collab += 1500
	}
	if !in.PaymentTimedOut && !in.SpuriousDispute {
		collab += 1000
	}
	if in.MalformedWantQuery {
		collab -= 3000
	}
	if in.PaymentTimedOut {
		collab -= 3500
	}
	if in.SpuriousDispute {
		collab -= 4500
	}
	collab = ClampBP(collab)

	disp := int64(10000)
	if in.PaymentTimedOut {
		disp = 3500
	}
	if in.SpuriousDispute {
		disp = 1000
	}

	acc := int64(8000)
	if in.MalformedWantQuery {
		acc = 3000
	}
	cons := int64(8000)
	pred := int64(7500)
	prov := int64(7500)
	if in.HasPinnedOntology {
		prov = 9000
	}

	return Vector6D{
		SubjectPub:  strings.ToLower(strings.TrimSpace(in.BuyerPub)),
		OntologyID:  NormalizeOntologyID(in.OntologyID),
		SubjectRole: SubjectRoleBuyer,
		AccBP:       ClampBP(acc),
		ConsBP:      ClampBP(cons),
		DispBP:      ClampBP(disp),
		PredBP:      ClampBP(pred),
		CollabBP:    ClampBP(collab),
		ProvBP:      ClampBP(prov),
		CompositeBP: ComputeComposite6D(acc, cons, disp, pred, collab, prov),
	}
}

// ApplyTaskOutcome updates r_pred (and recalculates CompositeBP) on a per-deal Vector6D.
func ApplyTaskOutcome(prev Vector6D, exitCode int) Vector6D {
	out := prev
	if exitCode == 0 {
		out.PredBP = 9500
	} else {
		out.PredBP = 2000
	}
	out.CompositeBP = ComputeComposite6D(out.AccBP, out.ConsBP, out.DispBP, out.PredBP, out.CollabBP, out.ProvBP)
	return out
}
