package reputation

import (
	"math/bits"
	"sort"
	"strings"
)

const (
	eigenScale     int64 = 1_000_000 // fixed-point 1e6 probability scale (zero floats)
	eigenAlphaBP   int64 = 8500      // 0.85 transitive damping, 0.15 personalized pre-trust restart
	eigenIterCount       = 20

	// AnchorSelfPriorMass anchors personalized pre-trust at self (equivalent to 3 full-weight enterprise deals)
	// so a single tiny 1-sat deal never captures 100% trust mass.
	AnchorSelfPriorMass int64 = 18_000
	// PinnedPeerSeedMass grants operator-pinned sellers baseline pre-trust mass.
	PinnedPeerSeedMass int64 = 6_000
	// PeerRowPriorMass applies Dirichlet row-damping on 1-hop peers so a peer with 1 tiny wash deal
	// forwards only w/(w+6000) of its mass rather than 100%.
	PeerRowPriorMass int64 = 6_000
	// SaturationHalfMassKM is the Michaelis-Menten half-saturation mass for EigenTrustBP calibration.
	SaturationHalfMassKM int64 = 2_000

	// BayesianPriorWeightBP shrinks upside 6D averages toward NeutralPriorBP (5000) so 1-sat wash deals
	// (w=500 -> shrunk < 6000 BP) fail Mangle cutoffs, while clean >=50-sat deals pass and verified slashes
	// (< 5000 BP) are NEVER smoothed upward.
	BayesianPriorWeightBP int64 = 2_500
	NeutralPriorBP        int64 = 5_000

	// MaxPositiveDealsPerPair caps pairwise ping-pong wash-trading between any two identity lineages.
	MaxPositiveDealsPerPair = 16

	// Bipartite Co-Purchase Credibility Bridging parameters (SubjectRoleSeller only):
	// A pure-buyer agent who has independently paid >= CoPurchaseMinSats to >= CoPurchaseMinSharedSellers
	// distinct sellers that self directly trusts (with zero contradictions/slashes against self's trusted
	// sellers) receives bounded observer weight (never seller EigenTrust!) up to MaxCoPurchaseObserverBP.
	CoPurchaseMinSharedSellers = 2
	CoPurchaseMinSats          uint64 = 1_000
	CoPurchaseStepBP           int64  = 1_500
	MaxCoPurchaseObserverBP    int64  = 3_500
)

var fracHalfLifeTable = [9]int64{
	10000, 9170, 8409, 7711, 7071, 6484, 5946, 5453, 5000,
}

// DecayWeightBP computes the deterministic integer basis-point exponential decay weight in [0, 10000]
// with half-life halfLifeSec (zero floats).
func DecayWeightBP(ageSec, halfLifeSec int64) int64 {
	if ageSec <= 0 {
		return MaxBP
	}
	if halfLifeSec <= 0 {
		halfLifeSec = DefaultHalfLifeSeconds
	}
	periods := ageSec / halfLifeSec
	if periods >= 14 {
		return 0
	}
	rem := ageSec % halfLifeSec
	idx := min(max((rem*8)/halfLifeSec, 0), 8)
	base := fracHalfLifeTable[idx]
	return base >> uint(periods)
}

// VolumeWeightBP computes a pure-integer logarithmic settlement weight in [0, 10000] via bits.Len64:
//   - 0 sats         -> 0 BP
//   - 1 sat          -> 500 BP (0.05x)
//   - 50 sats        -> 3141 BP (0.31x)
//   - 1,000 sats     -> 5234 BP (0.52x)
//   - 50,000 sats    -> 7874 BP (0.79x)
//   - >= 1,048,576   -> 10000 BP (1.00x)
func VolumeWeightBP(sats uint64) int64 {
	if sats == 0 {
		return 0
	}
	b := int64(bits.Len64(sats)) - 1
	base := uint64(1) << uint(b)
	var frac int64
	if b <= 50 {
		frac = int64(((sats - base) * 1000) >> uint(b))
	} else {
		frac = int64((((sats - base) >> uint(b-10)) * 1000) >> 10)
	}
	log2Milli := b*1000 + frac
	w := 500 + (log2Milli*9500)/20000
	if w > MaxBP {
		return MaxBP
	}
	return w
}

// PairDampBP applies quadratic counterparty-diversity diminishing returns `10000 / (1 + m^2)`
// for the m-th (0-indexed) positive deal between the same (IssuerLineage, SubjectLineage) pair,
// capping infinite ping-pong collusion at <= 2.015 effective deals.
func PairDampBP(rankZeroBased int) int64 {
	if rankZeroBased < 0 || rankZeroBased >= MaxPositiveDealsPerPair {
		return 0
	}
	return MaxBP / int64(1+rankZeroBased*rankZeroBased)
}

type preparedEdge struct {
	att         Attestation
	issuerRoot  string
	subjectRoot string
	volBP       int64
	decayBP     int64
	pairDampBP  int64
	isSlash     bool
}

// RoleComputeInput configures role-isolated, volume-weighted Personalized EigenTrust computation.
type RoleComputeInput struct {
	SelfPub           string
	TargetOntology    string
	TargetSubjectRole string
	Attestations      []Attestation
	PinnedPeers       map[string]bool
	Lineage           *LineageGraph
	RefutedDeals      map[string]bool
	NowUnix           int64
	HalfLifeSec       int64
}

// ComputeOntologyVectors computes Seller-role Personalized EigenTrust + 6D vectors for targetOntology.
func ComputeOntologyVectors(
	selfPub string,
	targetOntology string,
	attestations []Attestation,
	pinnedPeers map[string]bool,
	nowUnix int64,
	halfLifeSec int64,
) map[string]Vector6D {
	return ComputeRoleVectors(RoleComputeInput{
		SelfPub:           selfPub,
		TargetOntology:    targetOntology,
		TargetSubjectRole: SubjectRoleSeller,
		Attestations:      attestations,
		PinnedPeers:       pinnedPeers,
		NowUnix:           nowUnix,
		HalfLifeSec:       halfLifeSec,
	})
}

// ComputeRoleOntologyVectors computes role-isolated (`seller` vs `buyer`), volume-weighted,
// pair-damped, lineage-projected Personalized EigenTrust + Bayesian 6D reputation vectors.
//
//nolint:revive // explicit parameters preserved alongside RoleComputeInput
func ComputeRoleOntologyVectors(
	selfPub string,
	targetOntology string,
	targetSubjectRole string,
	attestations []Attestation,
	pinnedPeers map[string]bool,
	lineage *LineageGraph,
	refutedDeals map[string]bool,
	nowUnix int64,
	halfLifeSec int64,
) map[string]Vector6D {
	return ComputeRoleVectors(RoleComputeInput{
		SelfPub:           selfPub,
		TargetOntology:    targetOntology,
		TargetSubjectRole: targetSubjectRole,
		Attestations:      attestations,
		PinnedPeers:       pinnedPeers,
		Lineage:           lineage,
		RefutedDeals:      refutedDeals,
		NowUnix:           nowUnix,
		HalfLifeSec:       halfLifeSec,
	})
}

// ComputeRoleVectors executes role-isolated Personalized EigenTrust from a RoleComputeInput struct.
func ComputeRoleVectors(in RoleComputeInput) map[string]Vector6D {
	selfRoot := strings.ToLower(strings.TrimSpace(in.SelfPub))
	if in.Lineage != nil && selfRoot != "" {
		selfRoot = in.Lineage.RootOf(selfRoot)
	}
	in.SelfPub = selfRoot
	in.TargetOntology = NormalizeOntologyID(in.TargetOntology)
	in.TargetSubjectRole = SubjectRoleFor(in.TargetSubjectRole)
	if in.HalfLifeSec <= 0 {
		in.HalfLifeSec = DefaultHalfLifeSeconds
	}

	edges, roots, idx := prepareRoleEdges(in)
	n := len(roots)
	if n == 0 {
		return map[string]Vector6D{}
	}

	rawPos, slashedPairs := buildPositiveTrustMatrix(edges, idx, n)
	preTrust, preSum := buildPersonalizedPreTrust(selfRoot, in.PinnedPeers, in.Lineage, idx, rawPos, slashedPairs, n)
	cMat := rowNormalizeTrustMatrix(selfRoot, idx, rawPos, n)
	tVec := powerIterateEigenTrust(preTrust, preSum, cMat, n)
	eigenBP := calibrateEigenTrustBP(selfRoot, roots, idx, tVec, preSum)

	var coPurchaseBP map[string]int64
	if in.TargetSubjectRole == SubjectRoleSeller && selfRoot != "" {
		coPurchaseBP = computeCoPurchaseObserverWeights(selfRoot, edges, idx, rawPos, slashedPairs)
	}

	agg := eigenTrustAggregator{
		selfRoot:     selfRoot,
		targetOnt:    in.TargetOntology,
		subjectRole:  in.TargetSubjectRole,
		pinnedPeers:  in.PinnedPeers,
		lineage:      in.Lineage,
		idx:          idx,
		eigenBP:      eigenBP,
		coPurchaseBP: coPurchaseBP,
	}
	return agg.aggregate(edges)
}

func seedRootSet(selfRoot string, pinnedPeers map[string]bool, lineage *LineageGraph) map[string]struct{} {
	rootSet := make(map[string]struct{})
	if selfRoot != "" {
		rootSet[selfRoot] = struct{}{}
	}
	for p, ok := range pinnedPeers {
		if !ok {
			continue
		}
		lp := strings.ToLower(strings.TrimSpace(p))
		if lineage != nil {
			lp = lineage.RootOf(lp)
		}
		if lp != "" {
			rootSet[lp] = struct{}{}
		}
	}
	return rootSet
}

func toPreparedEdge(a Attestation, in RoleComputeInput) (preparedEdge, bool) {
	if SubjectRoleFor(a.Role) != in.TargetSubjectRole {
		return preparedEdge{}, false
	}
	if a.EvidenceKind == EvidenceUnilateralFault && in.RefutedDeals[strings.TrimSpace(a.DealID)] {
		return preparedEdge{}, false
	}
	if in.NowUnix > 0 && a.Timestamp > in.NowUnix+MaxClockSkewSec {
		return preparedEdge{}, false
	}
	ont := NormalizeOntologyID(a.OntologyID)
	if in.TargetOntology != GlobalOntologyID && ont != in.TargetOntology && ont != GlobalOntologyID {
		return preparedEdge{}, false
	}
	iss := strings.ToLower(strings.TrimSpace(a.IssuerPub))
	sub := strings.ToLower(strings.TrimSpace(a.SubjectPub))
	if iss == "" || sub == "" || iss == sub {
		return preparedEdge{}, false
	}
	issRoot, subRoot := iss, sub
	if in.Lineage != nil {
		issRoot = in.Lineage.RootOf(iss)
		subRoot = in.Lineage.RootOf(sub)
	}
	if issRoot == subRoot {
		return preparedEdge{}, false
	}
	volBP := VolumeWeightBP(a.SettledSats)
	if volBP <= 0 {
		return preparedEdge{}, false
	}
	age := max(int64(0), in.NowUnix-a.Timestamp)
	decayBP := DecayWeightBP(age, in.HalfLifeSec)
	if decayBP <= 0 {
		return preparedEdge{}, false
	}
	a.Scores.CompositeBP = ComputeComposite6D(
		a.Scores.AccBP, a.Scores.ConsBP, a.Scores.DispBP,
		a.Scores.PredBP, a.Scores.CollabBP, a.Scores.ProvBP,
	)
	isSlash := a.Scores.CompositeBP < 4000 || a.Scores.DispBP < DefaultSlashDisputeBP || a.EvidenceKind == EvidenceUnilateralFault
	return preparedEdge{
		att:         a,
		issuerRoot:  issRoot,
		subjectRoot: subRoot,
		volBP:       volBP,
		decayBP:     decayBP,
		pairDampBP:  MaxBP,
		isSlash:     isSlash,
	}, true
}

func prepareRoleEdges(in RoleComputeInput) ([]preparedEdge, []string, map[string]int) {
	rootSet := seedRootSet(in.SelfPub, in.PinnedPeers, in.Lineage)
	// Deduplicate monotonic Seq revisions per (issuerRoot, dealId, role) so Seq=1 + Seq=2
	// updates (e.g. from `nektar hook outcome`) never double-count deals or volume.
	type revKey struct{ iss, dealID, role string }
	bestByDeal := make(map[revKey]preparedEdge, len(in.Attestations))
	var unkeyed []preparedEdge
	for _, a := range in.Attestations {
		ed, ok := toPreparedEdge(a, in)
		if !ok {
			continue
		}
		dealID := strings.TrimSpace(ed.att.DealID)
		if dealID == "" {
			unkeyed = append(unkeyed, ed)
			continue
		}
		rk := revKey{iss: ed.issuerRoot, dealID: dealID, role: ed.att.Role}
		if prev, exists := bestByDeal[rk]; exists {
			if ed.att.Seq < prev.att.Seq ||
				(ed.att.Seq == prev.att.Seq && (ed.att.Timestamp < prev.att.Timestamp ||
					(ed.att.Timestamp == prev.att.Timestamp && ed.att.AttestHash >= prev.att.AttestHash))) {
				continue
			}
		}
		bestByDeal[rk] = ed
	}
	candidates := make([]preparedEdge, 0, len(bestByDeal)+len(unkeyed))
	for _, ed := range bestByDeal {
		candidates = append(candidates, ed)
		rootSet[ed.issuerRoot] = struct{}{}
		rootSet[ed.subjectRoot] = struct{}{}
	}
	for _, ed := range unkeyed {
		candidates = append(candidates, ed)
		rootSet[ed.issuerRoot] = struct{}{}
		rootSet[ed.subjectRoot] = struct{}{}
	}

	// Sort by decayed economic weight (volBP * decayBP) so ancient expired deals never steal rank=0
	// from fresh deals under quadratic PairDampBP.
	sort.Slice(candidates, func(i, j int) bool {
		wi := candidates[i].volBP * candidates[i].decayBP
		wj := candidates[j].volBP * candidates[j].decayBP
		if wi != wj {
			return wi > wj
		}
		if candidates[i].volBP != candidates[j].volBP {
			return candidates[i].volBP > candidates[j].volBP
		}
		if candidates[i].att.Timestamp != candidates[j].att.Timestamp {
			return candidates[i].att.Timestamp > candidates[j].att.Timestamp
		}
		return candidates[i].att.AttestHash < candidates[j].att.AttestHash
	})

	type pairKey struct{ iss, sub string }
	posRank := make(map[pairKey]int, len(candidates))
	for i := range candidates {
		if candidates[i].isSlash {
			candidates[i].pairDampBP = MaxBP
			continue
		}
		pk := pairKey{iss: candidates[i].issuerRoot, sub: candidates[i].subjectRoot}
		m := posRank[pk]
		posRank[pk] = m + 1
		candidates[i].pairDampBP = PairDampBP(m)
	}

	roots := make([]string, 0, len(rootSet))
	for r := range rootSet {
		roots = append(roots, r)
	}
	sort.Strings(roots)
	idx := make(map[string]int, len(roots))
	for i, r := range roots {
		idx[r] = i
	}
	return candidates, roots, idx
}

func buildPositiveTrustMatrix(edges []preparedEdge, idx map[string]int, n int) ([]map[int]int64, map[[2]int]bool) {
	rawPos := make([]map[int]int64, n)
	slashedPairs := make(map[[2]int]bool)
	for _, e := range edges {
		if e.isSlash {
			i := idx[e.issuerRoot]
			j := idx[e.subjectRoot]
			slashedPairs[[2]int{i, j}] = true
		}
	}
	for _, e := range edges {
		if e.isSlash || e.pairDampBP <= 0 {
			continue
		}
		i := idx[e.issuerRoot]
		j := idx[e.subjectRoot]
		// Exit-scam defense: any unrefuted slash from issuer -> subject revokes positive trust mass
		// on that pair so a scammer cannot coast on prior clean deals to keep preTrust or propagate trust.
		if slashedPairs[[2]int{i, j}] {
			continue
		}
		pos := e.att.Scores.CompositeBP - 4000
		if pos <= 0 || e.att.Scores.DispBP < DefaultSlashDisputeBP {
			continue
		}
		w := (pos * e.decayBP) / MaxBP
		w = (w * e.volBP) / MaxBP
		w = (w * e.pairDampBP) / MaxBP
		if w <= 0 {
			continue
		}
		if rawPos[i] == nil {
			rawPos[i] = make(map[int]int64)
		}
		rawPos[i][j] += w
	}
	return rawPos, slashedPairs
}

func buildPersonalizedPreTrust(
	selfRoot string,
	pinnedPeers map[string]bool,
	lineage *LineageGraph,
	idx map[string]int,
	rawPos []map[int]int64,
	slashedPairs map[[2]int]bool,
	n int,
) ([]int64, int64) {
	preRaw := make([]int64, n)
	var preSum int64
	selfIdx, hasSelf := idx[selfRoot]
	if hasSelf && selfRoot != "" {
		preRaw[selfIdx] = AnchorSelfPriorMass
		preSum += AnchorSelfPriorMass
		for j, w := range rawPos[selfIdx] {
			if j != selfIdx && w > 0 && !slashedPairs[[2]int{selfIdx, j}] {
				preRaw[j] += w
				preSum += w
			}
		}
	}
	pinnedAdded := make(map[int]bool)
	for p, ok := range pinnedPeers {
		if !ok {
			continue
		}
		lp := strings.ToLower(strings.TrimSpace(p))
		if lineage != nil {
			lp = lineage.RootOf(lp)
		}
		if j, exists := idx[lp]; exists && lp != selfRoot && !pinnedAdded[j] {
			if hasSelf && slashedPairs[[2]int{selfIdx, j}] {
				continue
			}
			pinnedAdded[j] = true
			preRaw[j] += PinnedPeerSeedMass
			preSum += PinnedPeerSeedMass
		}
	}

	preTrust := make([]int64, n)
	// Require real non-self seed mass before walking transitive graph.
	var peerSeed int64
	for i := range n {
		if selfIdx, ok := idx[selfRoot]; !ok || i != selfIdx {
			peerSeed += preRaw[i]
		}
	}
	if peerSeed <= 0 || preSum <= 0 {
		return preTrust, 0
	}
	for i := range n {
		if preRaw[i] > 0 {
			preTrust[i] = (preRaw[i] * eigenScale) / preSum
		}
	}
	return preTrust, preSum
}

func rowNormalizeTrustMatrix(selfRoot string, idx map[string]int, rawPos []map[int]int64, n int) []map[int]int64 {
	cMat := make([]map[int]int64, n)
	selfIdx, hasSelf := idx[selfRoot]
	for i := range n {
		// Self is the absorbing pre-trust anchor; its direct experience is already in preTrust.
		if hasSelf && i == selfIdx {
			continue
		}
		if len(rawPos[i]) == 0 {
			continue
		}
		var rowSum int64
		for _, w := range rawPos[i] {
			rowSum += w
		}
		if rowSum <= 0 {
			continue
		}
		denom := rowSum + PeerRowPriorMass
		cMat[i] = make(map[int]int64, len(rawPos[i]))
		for j, w := range rawPos[i] {
			cMat[i][j] = (w * eigenScale) / denom
		}
	}
	return cMat
}

func powerIterateEigenTrust(preTrust []int64, preSum int64, cMat []map[int]int64, n int) []int64 {
	tVec := make([]int64, n)
	copy(tVec, preTrust)
	if preSum <= 0 {
		return tVec
	}
	for range eigenIterCount {
		next, transferred := eigenTrustStep(tVec, cMat, n)
		dangling := max(0, eigenScale-transferred)
		for j := range n {
			walk := (eigenAlphaBP * next[j]) / MaxBP
			restart := ((MaxBP - eigenAlphaBP) * preTrust[j]) / MaxBP
			danglingReturn := (eigenAlphaBP * ((dangling * preTrust[j]) / eigenScale)) / MaxBP
			tVec[j] = walk + restart + danglingReturn
		}
	}
	return tVec
}

func eigenTrustStep(tVec []int64, cMat []map[int]int64, n int) ([]int64, int64) {
	next := make([]int64, n)
	var transferred int64
	for i := range n {
		ti := tVec[i]
		if ti <= 0 || len(cMat[i]) == 0 {
			continue
		}
		for j, cij := range cMat[i] {
			flow := (ti * cij) / eigenScale
			if flow > 0 {
				next[j] += flow
				transferred += flow
			}
		}
	}
	return next, transferred
}

func calibrateEigenTrustBP(selfRoot string, roots []string, idx map[string]int, tVec []int64, preSum int64) []int64 {
	eigenBP := make([]int64, len(roots))
	if selfIdx, ok := idx[selfRoot]; ok && selfRoot != "" {
		eigenBP[selfIdx] = MaxBP
	}
	if preSum <= 0 {
		return eigenBP
	}
	for i, r := range roots {
		if r == selfRoot {
			eigenBP[i] = MaxBP
			continue
		}
		if tVec[i] <= 0 {
			continue
		}
		mass := (tVec[i] * preSum) / eigenScale
		if mass <= 0 {
			continue
		}
		eigenBP[i] = ClampBP((mass * MaxBP) / (mass + SaturationHalfMassKM))
	}
	return eigenBP
}

// computeCoPurchaseObserverWeights bridges bipartite Buyer -> Seller marketplaces where honest buyers
// rarely sell capsules themselves. A third-party buyer who has independently paid >= CoPurchaseMinSats
// to >= CoPurchaseMinSharedSellers distinct sellers that self directly trusts (and never slashed any of
// self's trusted sellers) earns bounded observer weight (<= MaxCoPurchaseObserverBP) for 6D aggregation,
// while NEVER gaining seller EigenTrustBP itself.
func computeCoPurchaseObserverWeights(
	selfRoot string,
	edges []preparedEdge,
	idx map[string]int,
	rawPos []map[int]int64,
	slashedPairs map[[2]int]bool,
) map[string]int64 {
	selfIdx, ok := idx[selfRoot]
	if !ok || len(rawPos[selfIdx]) < CoPurchaseMinSharedSellers {
		return nil
	}
	selfTrustedSellers := make(map[int]bool, len(rawPos[selfIdx]))
	for j, w := range rawPos[selfIdx] {
		if j != selfIdx && w > 0 && !slashedPairs[[2]int{selfIdx, j}] {
			selfTrustedSellers[j] = true
		}
	}
	if len(selfTrustedSellers) < CoPurchaseMinSharedSellers {
		return nil
	}
	sharedByBuyer := make(map[string]map[int]bool)
	disqualified := make(map[string]bool)
	for _, ed := range edges {
		if ed.issuerRoot == selfRoot {
			continue
		}
		sIdx, exists := idx[ed.subjectRoot]
		if !exists || !selfTrustedSellers[sIdx] {
			continue
		}
		if ed.isSlash {
			disqualified[ed.issuerRoot] = true
			continue
		}
		if ed.att.SettledSats < CoPurchaseMinSats || ed.att.Scores.CompositeBP < DefaultMinCompositeBP || ed.att.Scores.DispBP < DefaultMinDisputeBP {
			continue
		}
		bIdx := idx[ed.issuerRoot]
		if slashedPairs[[2]int{bIdx, sIdx}] {
			disqualified[ed.issuerRoot] = true
			continue
		}
		m := sharedByBuyer[ed.issuerRoot]
		if m == nil {
			m = make(map[int]bool, 4)
			sharedByBuyer[ed.issuerRoot] = m
		}
		m[sIdx] = true
	}
	out := make(map[string]int64)
	for buyer, shared := range sharedByBuyer {
		if disqualified[buyer] || len(shared) < CoPurchaseMinSharedSellers {
			continue
		}
		w := min(MaxCoPurchaseObserverBP, int64(len(shared)-1)*CoPurchaseStepBP)
		if w > 0 {
			out[buyer] = w
		}
	}
	return out
}

type vectorAccum struct {
	accNum, consNum, dispNum, predNum, collabNum, provNum int64
	weightSum                                             int64
	directDeals                                           int64
	attestCount                                           int64
	settledVolumeSats                                     uint64
	uniqueIssuers                                         map[string]struct{}
	latestTS                                              int64
	directSlashed                                         bool
	highTrustFaultSlashed                                 bool
}

type eigenTrustAggregator struct {
	selfRoot     string
	targetOnt    string
	subjectRole  string
	pinnedPeers  map[string]bool
	lineage      *LineageGraph
	idx          map[string]int
	eigenBP      []int64
	coPurchaseBP map[string]int64
}

func (e *eigenTrustAggregator) aggregate(edges []preparedEdge) map[string]Vector6D {
	bySubjectRoot := make(map[string]*vectorAccum)
	for _, ed := range edges {
		ac := bySubjectRoot[ed.subjectRoot]
		if ac == nil {
			ac = &vectorAccum{uniqueIssuers: make(map[string]struct{}, 4)}
			bySubjectRoot[ed.subjectRoot] = ac
		}
		ac.attestCount++
		ac.latestTS = max(ac.latestTS, ed.att.Timestamp)

		issuerWeight := e.resolveIssuerWeight(ed.issuerRoot, ac)
		if issuerWeight <= 0 {
			continue
		}
		if ed.isSlash {
			if ed.issuerRoot == e.selfRoot {
				ac.directSlashed = true
			} else if ed.att.EvidenceKind == EvidenceUnilateralFault && issuerWeight >= 5000 {
				ac.highTrustFaultSlashed = true
			}
		}
		w := (issuerWeight * ed.decayBP) / MaxBP
		if ed.isSlash && ed.issuerRoot == e.selfRoot {
			// Direct verified fraud/slash observed by self carries full MaxBP weight regardless of deal size.
			w = ed.decayBP
		} else {
			w = (w * ed.volBP) / MaxBP
			w = (w * ed.pairDampBP) / MaxBP
		}
		if w <= 0 {
			continue
		}
		ac.uniqueIssuers[ed.issuerRoot] = struct{}{}
		ac.settledVolumeSats += ed.att.SettledSats
		ac.accNum += ed.att.Scores.AccBP * w
		ac.consNum += ed.att.Scores.ConsBP * w
		ac.dispNum += ed.att.Scores.DispBP * w
		ac.predNum += ed.att.Scores.PredBP * w
		ac.collabNum += ed.att.Scores.CollabBP * w
		ac.provNum += ed.att.Scores.ProvBP * w
		ac.weightSum += w
	}

	out := e.finalizeVectors(bySubjectRoot)
	e.addPinnedPlaceholders(out)
	return out
}

func (e *eigenTrustAggregator) resolveIssuerWeight(issuerRoot string, ac *vectorAccum) int64 {
	if e.selfRoot != "" && issuerRoot == e.selfRoot {
		ac.directDeals++
		return MaxBP
	}
	var w int64
	if iIdx, ok := e.idx[issuerRoot]; ok {
		w = e.eigenBP[iIdx]
	}
	if cpW := e.coPurchaseBP[issuerRoot]; cpW > w {
		w = cpW
	}
	return w
}

func shrinkUpsideBP(num, weightSum int64) int64 {
	if weightSum <= 0 {
		return 0
	}
	// Asymmetric Bayesian Dirichlet shrinkage: upside > 5000 BP shrinks toward 5000 BP until backed by
	// substantial economic weight; downside/slashes <= 5000 BP are NEVER cushioned upward!
	if num > NeutralPriorBP*weightSum {
		return ClampBP((num + BayesianPriorWeightBP*NeutralPriorBP) / (weightSum + BayesianPriorWeightBP))
	}
	return ClampBP(num / weightSum)
}

func (e *eigenTrustAggregator) finalizeVectors(bySubjectRoot map[string]*vectorAccum) map[string]Vector6D {
	out := make(map[string]Vector6D, len(bySubjectRoot))
	for subRoot, ac := range bySubjectRoot {
		var eBP int64
		if j, ok := e.idx[subRoot]; ok {
			eBP = e.eigenBP[j]
		}
		base := Vector6D{
			SubjectPub:           subRoot,
			OntologyID:           e.targetOnt,
			SubjectRole:          e.subjectRole,
			EigenTrustBP:         eBP,
			DirectDeals:          ac.directDeals,
			AttestCount:          ac.attestCount,
			UniqueCounterparties: int64(len(ac.uniqueIssuers)),
			SettledVolumeSats:    ac.settledVolumeSats,
			UpdatedAt:            ac.latestTS,
		}
		if ac.weightSum > 0 {
			base.AccBP = shrinkUpsideBP(ac.accNum, ac.weightSum)
			base.ConsBP = shrinkUpsideBP(ac.consNum, ac.weightSum)
			base.DispBP = shrinkUpsideBP(ac.dispNum, ac.weightSum)
			base.PredBP = shrinkUpsideBP(ac.predNum, ac.weightSum)
			base.CollabBP = shrinkUpsideBP(ac.collabNum, ac.weightSum)
			base.ProvBP = shrinkUpsideBP(ac.provNum, ac.weightSum)
			if ac.directSlashed || ac.highTrustFaultSlashed {
				// Exit-scam / baited-trust ceiling: prior clean deals cannot wash away a direct or
				// high-trust verified fault above DefaultSlashDisputeBP (4000).
				base.DispBP = min(base.DispBP, 2500)
			}
			base.CompositeBP = ComputeComposite6D(base.AccBP, base.ConsBP, base.DispBP, base.PredBP, base.CollabBP, base.ProvBP)
		}
		members := []string{subRoot}
		if e.lineage != nil {
			members = e.lineage.MembersOf(subRoot)
		}
		for _, m := range members {
			cp := base
			cp.SubjectPub = m
			out[m] = cp
		}
	}
	return out
}

func (e *eigenTrustAggregator) addPinnedPlaceholders(out map[string]Vector6D) {
	if e.subjectRole != SubjectRoleSeller {
		return
	}
	for p, ok := range e.pinnedPeers {
		if !ok {
			continue
		}
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "" || lp == e.selfRoot {
			continue
		}
		root := lp
		if e.lineage != nil {
			root = e.lineage.RootOf(lp)
		}
		j, exists := e.idx[root]
		if !exists {
			continue
		}
		for _, m := range e.membersOrSingle(root, lp) {
			if _, already := out[m]; already {
				continue
			}
			out[m] = Vector6D{
				SubjectPub:   m,
				OntologyID:   e.targetOnt,
				SubjectRole:  e.subjectRole,
				EigenTrustBP: e.eigenBP[j],
			}
		}
	}
}

func (e *eigenTrustAggregator) membersOrSingle(root, raw string) []string {
	if e.lineage != nil {
		if ms := e.lineage.MembersOf(root); len(ms) > 0 {
			return ms
		}
	}
	return []string{raw}
}
