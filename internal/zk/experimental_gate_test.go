package zk

import (
	"context"
	"errors"
	"testing"

	"github.com/kryptokrates/nektar/internal/zk/circuits"
)

func TestExperimentalZKDisabledGate(t *testing.T) {
	eng := NewEngine(EngineConfig{
		DataDir:  t.TempDir(),
		Network:  "testnet",
		Disabled: true,
	})
	if eng.Enabled() {
		t.Fatal("expected engine with Disabled=true to report Enabled() == false")
	}
	st := eng.Status()
	if st.Enabled || !st.Experimental {
		t.Fatalf("unexpected Status for disabled engine: %+v", st)
	}

	ctx := context.Background()
	if err := eng.WarmPLONK(ctx, CircuitBlindSaleCompact); !errors.Is(err, ErrZKExperimentalDisabled) {
		t.Fatalf("WarmPLONK err = %v, want ErrZKExperimentalDisabled", err)
	}
	if _, err := eng.ProvePLONK(ctx, CircuitBlindSaleCompact, &circuits.BlindCapsuleSaleCompactCircuit{}); !errors.Is(err, ErrZKExperimentalDisabled) {
		t.Fatalf("ProvePLONK err = %v, want ErrZKExperimentalDisabled", err)
	}
	if _, err := eng.ProveBlindSale(ctx, BlindSaleProveRequest{}); !errors.Is(err, ErrZKExperimentalDisabled) {
		t.Fatalf("ProveBlindSale err = %v, want ErrZKExperimentalDisabled", err)
	}
	if _, _, err := eng.ProveMembershipClearance(ctx, MembershipClearanceProveRequest{}); !errors.Is(err, ErrZKExperimentalDisabled) {
		t.Fatalf("ProveMembershipClearance err = %v, want ErrZKExperimentalDisabled", err)
	}
	if _, err := eng.ProvePrivateDerivation(ctx, &circuits.PrivateDerivationCircuit{}); !errors.Is(err, ErrZKExperimentalDisabled) {
		t.Fatalf("ProvePrivateDerivation err = %v, want ErrZKExperimentalDisabled", err)
	}
	if _, _, err := eng.ProveOnChainVerdict(ctx, &circuits.OnChainVerdictCircuit{}); !errors.Is(err, ErrZKExperimentalDisabled) {
		t.Fatalf("ProveOnChainVerdict err = %v, want ErrZKExperimentalDisabled", err)
	}

	// Live toggle via SetEnabled(true) flips readiness immediately without restarting.
	eng.SetEnabled(true)
	if !eng.Enabled() || !eng.Status().Enabled || !eng.Status().Experimental {
		t.Fatalf("expected live SetEnabled(true) to enable experimental ZK, status=%+v", eng.Status())
	}
	eng.SetEnabled(false)
	if eng.Enabled() || eng.Status().Enabled {
		t.Fatalf("expected live SetEnabled(false) to disable experimental ZK, status=%+v", eng.Status())
	}
}
