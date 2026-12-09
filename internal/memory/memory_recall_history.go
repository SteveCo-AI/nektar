package memory

import (
	"context"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
)

func (s *Service) resolveCommitAnchorState(shard, anchorTxID string) string {
	if anchorTxID == "" {
		return "unanchored"
	}
	if anchors, aErr := s.db.ListAnchorSummaries(shard); aErr == nil {
		for _, a := range anchors {
			if a.TxID == anchorTxID && a.Settled {
				return "mined"
			}
		}
	}
	return "broadcast"
}

func resolveEntryLevelAndClass(e memrepo.TreeEntry, b memrepo.BlobObject) (int, string) {
	lvl := max(b.Level, e.Level)
	cls := e.Class
	if cls == "" {
		cls = b.Class
	}
	if cls == "" {
		cls = "repo"
	}
	return lvl, cls
}

// recallAtCommit performs epistemic time-travel recall against the immutable TreeObject & Blobs
// at in.AtCommit (commit SHA/prefix or tag) or in.Branch, enforcing Cedar authorization and CLKA/Borg decryption.
func (s *Service) recallAtCommit(ctx context.Context, in RecallInput) ([]RecalledFragment, error) {
	ref := strings.TrimSpace(in.AtCommit)
	if ref == "" {
		ref = strings.TrimSpace(in.Branch)
	}
	c, tr, blobs, err := s.RepoTree(ctx, in.Shard, in.Branch, ref)
	if err != nil || c == nil || tr == nil {
		return nil, err
	}
	// Paper §6 & §13 Verify-Before-Decrypt on historical commit recall:
	// unanchored commits are skipped unless AllowUnanchoredDraft is explicitly set;
	// anchored commits MUST verify against their persisted NektarAnchor batch before decrypting blobs.
	if c.AnchorN < 0 && strings.TrimSpace(c.AnchorTxID) == "" {
		if !in.AllowUnanchoredDraft {
			return nil, nil
		}
	} else if !s.verifyAnchoredCommitSPV(ctx, in.Shard, *c, in.AllowUnanchoredDraft) {
		return nil, nil
	}
	principal := in.Principal
	if principal.ID == "" {
		principal = policy.Principal{Type: "Agent", ID: "owner", Level: 100}
	}
	action := strings.TrimSpace(in.Action)
	if action == "" {
		action = "read"
	}
	callerPub := in.CallerPub
	if callerPub == "" && !in.DisallowBorg {
		callerPub = s.port.IdentityPubHex()
	}
	s.mu.RLock()
	polText := s.policyText
	s.mu.RUnlock()

	qLower := strings.ToLower(strings.TrimSpace(in.Query))
	anchorState := s.resolveCommitAnchorState(in.Shard, c.AnchorTxID)
	openOpts := openPlaintextOpts{
		principal:       principal,
		callerPub:       callerPub,
		clearance:       in.Clearance,
		disallowBorg:    in.DisallowBorg,
		disallowPrivate: in.DisallowPrivate,
	}

	out := make([]RecalledFragment, 0, len(tr.Entries))
	for idx, e := range tr.Entries {
		b, ok := blobs[e.BlobHash]
		if !ok || b.Forgotten {
			continue
		}
		lvl, cls := resolveEntryLevelAndClass(e, b)
		dec, aErr := policy.Authorize(polText, principal, action, policy.Resource{
			Type:  "Fragment",
			ID:    fmt.Sprintf("%s@%s:%s", in.Shard, c.CommitHash[:min(7, len(c.CommitHash))], e.Path),
			Level: int64(lvl),
			Shard: in.Shard,
			Class: cls,
		})
		if aErr != nil || !dec.Allow {
			s.logAccessEvent(ctx, action, in.Shard, int64(idx+1), principal, false)
			continue
		}
		plaintext, opened := s.openBlobPlaintext(ctx, b, openOpts)
		if !opened {
			if b.Encrypted || b.ChirpURL == "" {
				continue
			}
			plaintext = []byte(fmt.Sprintf("[chirp:%s %d bytes]", b.ChirpURL, b.Size))
		}
		txt := string(plaintext)
		if qLower != "" && !strings.Contains(strings.ToLower(txt), qLower) && !strings.Contains(strings.ToLower(e.Path), qLower) {
			continue
		}
		out = append(out, RecalledFragment{
			Shard:        in.Shard,
			Seq:          int64(idx + 1),
			AORGKind:     "episode",
			Claims:       buildHistoricalRecalledClaims(txt),
			Path:         e.Path,
			CommitHash:   c.CommitHash,
			Text:         txt,
			HDP:          b.ContentSHA256,
			Leaf:         c.FragmentLeaf,
			Level:        lvl,
			Class:        cls,
			Public:       !b.Encrypted,
			LatticeEpoch: b.LatticeEpoch,
			BorgGroup:    b.BorgGroup,
			BorgEpoch:    b.BorgEpoch,
			AnchorTxID:   c.AnchorTxID,
			AnchorState:  anchorState,
			CreatedAt:    c.Timestamp,
		})
		s.logAccessEvent(ctx, action, in.Shard, int64(idx+1), principal, true)
		if in.Limit > 0 && len(out) >= in.Limit {
			break
		}
	}
	return out, nil
}

func (s *Service) verifyAnchoredCommitSPV(ctx context.Context, shard string, c memrepo.CommitObject, allowUnanchoredDraft bool) bool {
	if strings.TrimSpace(c.FragmentLeaf) == "" || c.AnchorN < 0 {
		return false
	}
	frags, err := s.db.ListFragments(shard)
	if err != nil {
		return false
	}
	for _, f := range frags {
		if f.BatchN == c.AnchorN && strings.EqualFold(f.Leaf, c.FragmentLeaf) {
			_, vr, _, pErr := s.proveWithMemo(ctx, shard, f.Seq, ownerPrincipal(), nil)
			if pErr != nil || vr == nil {
				return false
			}
			if vr.OK {
				return true
			}
			return allowUnanchoredDraft && (vr.Reason == "Unsettled" || vr.Reason == "InsufficientDepth" || (vr.Reason == "TrackerUnavailable" && vr.AncestryVerified))
		}
	}
	return false
}
