package reputation

import (
	"sort"
	"strings"
)

const (
	eigenIterations = 16
	eigenScale      = int64(1_000_000)
	eigenAlphaBP    = int64(8500) // 0.85 damping toward local trust graph; 0.15 return to self pre-trust
)

// fracHalfLifeTableBP holds round(10000 * 2^(-i/16)) for i = 0..16.
// Pure deterministic integer math — zero floating-point variance across architectures.
var fracHalfLifeTableBP = [17]int64{
	10000, 9576, 9170, 8781, 8409, 8052, 7711, 7384,
	7071, 6771, 6484, 6209, 5946, 5694, 5453, 5221, 5000,
}

// DecayWeightBP computes a deterministic integer exponential decay weight in [0, 10000]
// with half-life halfLifeSec: weight(age) = 10000 * 2^(-age / halfLifeSec).
func DecayWeightBP(ageSeconds, halfLifeSec int64) int64 {
	if ageSeconds <= 0 {
		return MaxBP
	}
	if halfLifeSec <= 0 {
		halfLifeSec = DefaultHalfLifeSeconds
	}
	fullHalves := ageSeconds / halfLifeSec
	if fullHalves >= 14 {
		// 10000 / 2^14 < 1 bp
		return 0
	}
	rem := ageSeconds % halfLifeSec
	// Bucket index in [0, 15] plus linear interpolation to next bucket for <1 bp precision.
	pos16 := (rem * 16) / halfLifeSec
	if pos16 > 15 {
		pos16 = 15
	}
	bucketStart := (pos16 * halfLifeSec) / 16
	bucketLen := halfLifeSec / 16
	if bucketLen <= 0 {
		bucketLen = 1
	}
	hi := fracHalfLifeTableBP[pos16]
	lo := fracHalfLifeTableBP[pos16+1]
	fracWeight := hi - ((hi - lo) * (rem - bucketStart) / bucketLen)
	w := fracWeight >> uint(fullHalves)
	if w < 0 {
		return 0
	}
	if w > MaxBP {
		return MaxBP
	}
	return w
}

// ComputeOntologyVectors computes deterministic Personalized EigenTrust weights and
// trust-weighted 6D reputation vectors for every subject in ontologyID.
//
// Sybil Guarantee:
//   - The pre-trust vector p is supported STRICTLY on peers that selfPub has directly
//     rated positively in verified bilateral deals plus explicit operator-pinned peers.
//   - Disconnected sockpuppet clusters (even 100+ peers rating each other 10,000 bps)
//     are mathematically unreachable from p and receive EigenTrustBP == 0 AND contribute
//     0 weight to any peer's 6D score.
func ComputeOntologyVectors(
	selfPub string,
	ontologyID string,
	attestations []Attestation,
	pinnedPeers map[string]bool,
	nowUnix int64,
	halfLifeSec int64,
) map[string]Vector6D {
	self := strings.ToLower(strings.TrimSpace(selfPub))
	targetOnt := NormalizeOntologyID(ontologyID)
	if halfLifeSec <= 0 {
		halfLifeSec = DefaultHalfLifeSeconds
	}

	rel, peers, idx := collectOntologyPeers(self, targetOnt, attestations, pinnedPeers)
	if len(peers) == 0 {
		return map[string]Vector6D{}
	}

	rawPos := buildPositiveTrustMatrix(rel, idx, len(peers), nowUnix, halfLifeSec)
	preTrust, preSum := buildPersonalizedPreTrust(self, pinnedPeers, idx, rawPos, len(peers))
	cMat := rowNormalizeTrustMatrix(rawPos, len(peers))
	tVec := powerIterateEigenTrust(preTrust, preSum, cMat, len(peers))
	eigenBP := normalizeEigenTrustBP(self, peers, idx, tVec)

	agg := &eigenTrustAggregator{
		self:        self,
		targetOnt:   targetOnt,
		pinnedPeers: pinnedPeers,
		idx:         idx,
		eigenBP:     eigenBP,
		nowUnix:     nowUnix,
		halfLifeSec: halfLifeSec,
	}
	return agg.aggregate(rel)
}

func collectOntologyPeers(
	self, targetOnt string,
	attestations []Attestation,
	pinnedPeers map[string]bool,
) ([]Attestation, []string, map[string]int) {
	var rel []Attestation
	peerSet := make(map[string]bool)
	if self != "" {
		peerSet[self] = true
	}
	for p, ok := range pinnedPeers {
		if !ok {
			continue
		}
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp != "" && lp != self {
			peerSet[lp] = true
		}
	}
	for _, a := range attestations {
		if targetOnt != GlobalOntologyID && NormalizeOntologyID(a.OntologyID) != targetOnt {
			continue
		}
		iss := strings.ToLower(strings.TrimSpace(a.IssuerPub))
		sub := strings.ToLower(strings.TrimSpace(a.SubjectPub))
		if iss == "" || sub == "" || iss == sub {
			continue
		}
		a.IssuerPub = iss
		a.SubjectPub = sub
		a.OntologyID = NormalizeOntologyID(a.OntologyID)
		a.Scores.CompositeBP = ComputeComposite6D(
			a.Scores.AccBP, a.Scores.ConsBP, a.Scores.DispBP,
			a.Scores.PredBP, a.Scores.CollabBP, a.Scores.ProvBP,
		)
		rel = append(rel, a)
		peerSet[iss] = true
		peerSet[sub] = true
	}

	peers := make([]string, 0, len(peerSet))
	for p := range peerSet {
		peers = append(peers, p)
	}
	sort.Strings(peers)
	idx := make(map[string]int, len(peers))
	for i, p := range peers {
		idx[p] = i
	}
	return rel, peers, idx
}

func buildPositiveTrustMatrix(rel []Attestation, idx map[string]int, n int, nowUnix, halfLifeSec int64) []map[int]int64 {
	// Only positive ratings above neutral floor (CompositeBP > 4000 and DispBP >= 4000) carry trust flow.
	rawPos := make([]map[int]int64, n)
	for _, a := range rel {
		decay := DecayWeightBP(max(0, nowUnix-a.Timestamp), halfLifeSec)
		pos := a.Scores.CompositeBP - 4000
		if decay == 0 || pos <= 0 || a.Scores.DispBP < 4000 {
			continue
		}
		w := (pos * decay) / MaxBP
		if w <= 0 {
			continue
		}
		i := idx[a.IssuerPub]
		j := idx[a.SubjectPub]
		if rawPos[i] == nil {
			rawPos[i] = make(map[int]int64)
		}
		rawPos[i][j] += w
	}
	return rawPos
}

func buildPersonalizedPreTrust(self string, pinnedPeers map[string]bool, idx map[string]int, rawPos []map[int]int64, n int) ([]int64, int64) {
	preRaw := make([]int64, n)
	var preSum int64
	if selfIdx, ok := idx[self]; ok {
		for j, w := range rawPos[selfIdx] {
			if j != selfIdx && w > 0 {
				preRaw[j] += w
				preSum += w
			}
		}
	}
	for p, ok := range pinnedPeers {
		if !ok {
			continue
		}
		lp := strings.ToLower(strings.TrimSpace(p))
		if j, exists := idx[lp]; exists && lp != self {
			// Pinned operator peer receives anchor pre-trust mass equivalent to a fresh high-trust deal.
			const pinnedSeed int64 = 6000
			preRaw[j] += pinnedSeed
			preSum += pinnedSeed
		}
	}
	preTrust := make([]int64, n)
	if preSum > 0 {
		for i := 0; i < n; i++ {
			if preRaw[i] > 0 {
				preTrust[i] = (preRaw[i] * eigenScale) / preSum
			}
		}
	}
	return preTrust, preSum
}

func rowNormalizeTrustMatrix(rawPos []map[int]int64, n int) []map[int]int64 {
	// Rows with zero outgoing positive edges stay empty (their mass returns to p, never to strangers).
	cMat := make([]map[int]int64, n)
	for i := 0; i < n; i++ {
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
		cMat[i] = make(map[int]int64, len(rawPos[i]))
		for j, w := range rawPos[i] {
			cMat[i][j] = (w * eigenScale) / rowSum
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
	for iter := 0; iter < eigenIterations; iter++ {
		next, transferred := eigenTrustStep(tVec, cMat, n)
		// Combine damped graph walk with personalized restart vector p (including dangling mass).
		dangling := max(0, eigenScale-transferred)
		for j := 0; j < n; j++ {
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
	for i := 0; i < n; i++ {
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

func normalizeEigenTrustBP(self string, peers []string, idx map[string]int, tVec []int64) []int64 {
	var maxT int64
	for i := range peers {
		if peers[i] != self && tVec[i] > maxT {
			maxT = tVec[i]
		}
	}
	eigenBP := make([]int64, len(peers))
	if maxT <= 0 {
		if selfIdx, ok := idx[self]; ok {
			eigenBP[selfIdx] = MaxBP
		}
		return eigenBP
	}
	for i := range peers {
		if peers[i] == self {
			eigenBP[i] = MaxBP
			continue
		}
		if tVec[i] > 0 {
			eigenBP[i] = ClampBP(max(1, (tVec[i]*MaxBP)/maxT))
		}
	}
	return eigenBP
}

type vectorAccum struct {
	accNum, consNum, dispNum, predNum, collabNum, provNum int64
	weightSum                                             int64
	directDeals                                           int64
	attestCount                                           int64
	latestTS                                              int64
}

type eigenTrustAggregator struct {
	self        string
	targetOnt   string
	pinnedPeers map[string]bool
	idx         map[string]int
	eigenBP     []int64
	nowUnix     int64
	halfLifeSec int64
}

func (e *eigenTrustAggregator) aggregate(rel []Attestation) map[string]Vector6D {
	// Direct attestations from selfPub carry full weight 10000; third-party attestations carry
	// weight == issuer's EigenTrustBP (so Sybil clusters with EigenTrustBP == 0 carry ZERO weight).
	bySubject := make(map[string]*vectorAccum)
	for _, a := range rel {
		decay := DecayWeightBP(max(0, e.nowUnix-a.Timestamp), e.halfLifeSec)
		if decay == 0 {
			continue
		}
		ac := bySubject[a.SubjectPub]
		if ac == nil {
			ac = &vectorAccum{}
			bySubject[a.SubjectPub] = ac
		}
		ac.attestCount++
		ac.latestTS = max(ac.latestTS, a.Timestamp)
		issuerWeight := e.resolveIssuerWeight(a.IssuerPub, ac)
		w := (issuerWeight * decay) / MaxBP
		if w <= 0 {
			continue
		}
		ac.accNum += a.Scores.AccBP * w
		ac.consNum += a.Scores.ConsBP * w
		ac.dispNum += a.Scores.DispBP * w
		ac.predNum += a.Scores.PredBP * w
		ac.collabNum += a.Scores.CollabBP * w
		ac.provNum += a.Scores.ProvBP * w
		ac.weightSum += w
	}

	out := e.finalizeSubjectVectors(bySubject)
	e.addPinnedPeerPlaceholders(out)
	return out
}

func (e *eigenTrustAggregator) resolveIssuerWeight(issuer string, ac *vectorAccum) int64 {
	if issuer == e.self {
		ac.directDeals++
		return MaxBP
	}
	if iIdx, ok := e.idx[issuer]; ok {
		return e.eigenBP[iIdx]
	}
	return 0
}

func (e *eigenTrustAggregator) finalizeSubjectVectors(bySubject map[string]*vectorAccum) map[string]Vector6D {
	out := make(map[string]Vector6D, len(bySubject))
	for sub, ac := range bySubject {
		var eBP int64
		if j, ok := e.idx[sub]; ok {
			eBP = e.eigenBP[j]
		}
		v := Vector6D{
			SubjectPub:   sub,
			OntologyID:   e.targetOnt,
			EigenTrustBP: eBP,
			DirectDeals:  ac.directDeals,
			AttestCount:  ac.attestCount,
			UpdatedAt:    ac.latestTS,
		}
		if ac.weightSum > 0 {
			v.AccBP = ClampBP(ac.accNum / ac.weightSum)
			v.ConsBP = ClampBP(ac.consNum / ac.weightSum)
			v.DispBP = ClampBP(ac.dispNum / ac.weightSum)
			v.PredBP = ClampBP(ac.predNum / ac.weightSum)
			v.CollabBP = ClampBP(ac.collabNum / ac.weightSum)
			v.ProvBP = ClampBP(ac.provNum / ac.weightSum)
			v.CompositeBP = ComputeComposite6D(v.AccBP, v.ConsBP, v.DispBP, v.PredBP, v.CollabBP, v.ProvBP)
		}
		out[sub] = v
	}
	return out
}

func (e *eigenTrustAggregator) addPinnedPeerPlaceholders(out map[string]Vector6D) {
	// Also emit entries for operator-pinned peers that have no attestations yet so EigenTrustBP is visible.
	for p, ok := range e.pinnedPeers {
		if !ok {
			continue
		}
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "" || lp == e.self {
			continue
		}
		if _, exists := out[lp]; exists {
			continue
		}
		var eBP int64
		if j, existsIdx := e.idx[lp]; existsIdx {
			eBP = e.eigenBP[j]
		}
		out[lp] = Vector6D{
			SubjectPub:   lp,
			OntologyID:   e.targetOnt,
			EigenTrustBP: eBP,
			UpdatedAt:    e.nowUnix,
		}
	}
}
