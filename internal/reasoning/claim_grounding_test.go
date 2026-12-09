package reasoning

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFragmentRefClaimSelectorJSONMapAndGrounding(t *testing.T) {
	// 1. Value-comparability in Go maps (even for claim index 0 constructed independently).
	r1 := FragmentRef{Shard: "vertrag", Seq: 1, Claim: ClaimAt(0)}
	r2 := FragmentRef{Shard: "vertrag", Seq: 1, Claim: ClaimSelectorFromPtr(r1.Claim.IntPtr())}
	m := map[FragmentRef]string{r1: "ok"}
	if m[r2] != "ok" {
		t.Fatal("FragmentRef with ClaimAt(0) failed Go map value equality")
	}

	// 2. JSON round-trip: ClaimAt(0) -> `"claim":0`; unset ClaimSelector -> no `"claim"` field!
	rawWith0, err := json.Marshal(r1)
	if err != nil {
		t.Fatalf("Marshal r1: %v", err)
	}
	if !strings.Contains(string(rawWith0), `"claim":0`) {
		t.Fatalf("expected \"claim\":0 in JSON, got %s", rawWith0)
	}
	var decoded FragmentRef
	if err := json.Unmarshal(rawWith0, &decoded); err != nil {
		t.Fatalf("Unmarshal r1: %v", err)
	}
	if !decoded.Claim.HasIndex() || decoded.Claim.Index() != 0 {
		t.Fatalf("decoded Claim = %+v, want index 0", decoded.Claim)
	}

	rawPlain, err := json.Marshal(FragmentRef{Shard: "vertrag", Seq: 1})
	if err != nil {
		t.Fatalf("Marshal plain: %v", err)
	}
	if strings.Contains(string(rawPlain), "claim") {
		t.Fatalf("expected unset ClaimSelector omitted in JSON, got %s", rawPlain)
	}

	// 3. Claim-level fetch in GroundWithProofs: citing claim 0 succeeds while citing invalidated claim 1 fails closed.
	fetcher := func(ref FragmentRef) (bool, string, string) {
		if ref.Shard == "vertrag" && ref.Seq == 1 {
			if ref.Claim.HasIndex() {
				switch ref.Claim.Index() {
				case 0:
					return true, "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA.", strings.Repeat("a", 64)
				case 1:
					return false, "", "" // e.g. claim 1 superseded/contradicted
				}
			}
		}
		return false, "", ""
	}
	rep, err := GroundWithProofs([]Claim{
		{
			Text:  "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA.",
			Cites: []FragmentRef{{Shard: "vertrag", Seq: 1, Claim: ClaimAt(0)}},
		},
		{
			Text:  "Kontakt ist Max Mustermann.",
			Cites: []FragmentRef{{Shard: "vertrag", Seq: 1, Claim: ClaimAt(1)}},
		},
	}, fetcher, "remove", nil)
	if err != nil {
		t.Fatalf("GroundWithProofs: %v", err)
	}
	if len(rep.Kept) != 1 || rep.Kept[0].Text != "Kunde #42 nutzt Tarif Enterprise mit 99.95% SLA." {
		t.Fatalf("expected only claim 0 kept, got %+v", rep.Kept)
	}
	if len(rep.Flagged) != 1 {
		t.Fatalf("expected claim 1 flagged, got %+v", rep.Flagged)
	}
}
