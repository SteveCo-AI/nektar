package reputation

import (
	"fmt"
	"testing"
	"time"
)

func BenchmarkComputeRoleVectors_10k(b *testing.B) {
	const (
		numPeers = 200
		numAtts  = 10_000
	)
	selfPub := fmt.Sprintf("02%064x", 1)
	peers := make([]string, numPeers)
	for i := range numPeers {
		peers[i] = fmt.Sprintf("03%064x", i+2)
	}
	now := time.Now().Unix()
	atts := make([]Attestation, 0, numAtts)
	for i := range numAtts {
		issuer := selfPub
		if i%10 != 0 {
			issuer = peers[(i*7)%numPeers]
		}
		subj := peers[(i*13+3)%numPeers]
		if issuer == subj {
			subj = peers[(i*13+4)%numPeers]
		}
		atts = append(atts, Attestation{
			Version:     AttestationVersion,
			Net:         "testnet",
			Seq:         1,
			Role:        RoleBuyerRatesSeller,
			IssuerPub:   issuer,
			SubjectPub:  subj,
			OntologyID:  GlobalOntologyID,
			DealID:      fmt.Sprintf("bench-deal-%d", i),
			SettledSats: 250 + uint64(i%5000),
			Scores: Vector6D{
				SubjectPub:  subj,
				OntologyID:  GlobalOntologyID,
				SubjectRole: SubjectRoleSeller,
				AccBP:       8500,
				ConsBP:      8800,
				DispBP:      9500,
				PredBP:      8200,
				CollabBP:    8600,
				ProvBP:      9000,
				CompositeBP: 8800,
			},
			Timestamp: now - int64((i%30)*3600),
		})
	}
	b.ResetTimer()
	for range b.N {
		vecs := ComputeRoleOntologyVectors(
			selfPub, GlobalOntologyID, SubjectRoleSeller,
			atts, nil, nil, nil, now, DefaultHalfLifeSeconds,
		)
		if len(vecs) == 0 {
			b.Fatal("expected non-empty reputation vectors")
		}
	}
}
