package policy

import (
	"testing"
)

func FuzzCedarProveLevelIsolationSoundness(f *testing.F) {
	f.Add(DefaultPolicySet)
	f.Add(`permit(principal, action == Action::"read", resource) when { principal.level >= resource.level };`)
	f.Add(`permit(principal, action == Action::"read", resource) when { context.customTag == "vip" };`)
	f.Add(`permit(principal, action == Action::"read", resource);`)
	f.Fuzz(func(t *testing.T, polText string) {
		if len(polText) > 4096 {
			return
		}
		ok, _, _, err := ProveLevelIsolation(polText, 10, 100)
		if err != nil || !ok {
			return
		}
		for _, lvl := range []int64{0, 1, 5, 9} {
			for _, act := range []string{"read", "disclose"} {
				dec, aErr := Authorize(polText, Principal{Type: "Agent", ID: "probe", Level: lvl}, act, Resource{
					Type:  "Fragment",
					ID:    "secret#1",
					Level: 10,
					Shard: "default",
					Class: "secret",
				})
				if aErr == nil && dec.Allow {
					t.Fatalf("SOUNDNESS BUG: ProveLevelIsolation returned OK=true yet principal level=%d got Allow on action=%s level=10", lvl, act)
				}
			}
		}
	})
}

func TestCedarIsolationFailsClosedOnUnsupportedContextType(t *testing.T) {
	pol := `permit(principal, action == Action::"read", resource) when { context.secretRole == "override" };`
	ok, checked, violations, err := ProveLevelIsolation(pol, 10, 100)
	if err == nil && ok {
		t.Fatalf("expected ProveLevelIsolation to fail closed on custom context attribute, got ok=%v checked=%d violations=%d", ok, checked, violations)
	}
}
