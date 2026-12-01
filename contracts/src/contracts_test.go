package contracts

import (
	"testing"

	runar "github.com/icellan/runar/packages/runar-go"
)

func assertPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected runar.Assert panic, but succeeded", name)
		}
	}()
	fn()
}

func TestDisclosureSaleBRC369AndGating(t *testing.T) {
	sellerPKH := runar.Hash160(runar.Alice.PubKey)
	buyerPKH := runar.Hash160(runar.Bob.PubKey)
	wrapped := runar.Sha256("brc369-content-key-32-bytes")
	domain := runar.HexToBytes("6d6574616e6574206b6579656420636f6e74656e7420636f6d6d69746d656e74207631")
	hWrapped := runar.Sha256(runar.Cat(domain, wrapped))

	c := &DisclosureSale{
		SellerPkh:       sellerPKH,
		Price:           1000,
		HWrapped:        hWrapped,
		RefundAfter:     100,
		MaxFee:          500,
		DepositorPkh:    buyerPKH,
		VerdictOutpoint: "",
	}
	expectedOuts := runar.Cat(
		c.out(1000, c.p2pkh(sellerPKH)),
		c.out(8600, c.p2pkh(buyerPKH)),
	)
	preimage := runar.SigHashPreimage(runar.Cat(runar.Hash256(expectedOuts), runar.ByteString(make([]byte, 8))))
	c.Buy(wrapped, 8600, preimage)

	// F-05: wrong BRC-369 content key must fail.
	assertPanics(t, "wrong key", func() {
		c.Buy(runar.Sha256("wrong-key"), 8600, preimage)
	})

	// F-06: Buy() must fail when VerdictOutpoint is set; BuyGated() must succeed.
	verdictOut := runar.ByteString(make([]byte, 36))
	cGated := &DisclosureSale{
		SellerPkh:       sellerPKH,
		Price:           1000,
		HWrapped:        hWrapped,
		RefundAfter:     100,
		MaxFee:          500,
		DepositorPkh:    buyerPKH,
		VerdictOutpoint: verdictOut,
	}
	assertPanics(t, "buy bypass on gated sale", func() {
		cGated.Buy(wrapped, 8600, preimage)
	})
	prevouts := runar.Cat(runar.ExtractOutpoint(preimage), verdictOut)
	cGated.BuyGated(wrapped, 8600, prevouts, preimage)
}

func TestNektarAnchorMethods(t *testing.T) {
	sig := runar.SignTestMessage(runar.Alice.PrivKey)
	pub := runar.Alice.PubKey
	pkh := runar.Hash160(pub)
	r0 := runar.Sha256("r0")
	rp0 := runar.Sha256("rp0")

	c := &NektarAnchor{
		MetaFlag:     runar.HexToBytes("4d455441"),
		GenesisOwner: pub,
		N:            1,
		Size:         10,
		R:            r0,
		Rp:           rp0,
		StateHash:    runar.Sha256("state0"),
		MmrRoot:      runar.Sha256("mmr0"),
		TagRprime:    runar.ByteString("nektar:rprime:v1"),
		OwnerPkh:     pkh,
	}
	c.Append(sig, pub, runar.Sha256("r1"), 20, runar.Sha256("meta1"), runar.Sha256("mmr1"))
	if len(c.Outputs()) != 1 {
		t.Fatalf("Append: expected 1 output, got %d", len(c.Outputs()))
	}

	// F-19: short newOwnerPkh must be rejected in Rotate.
	assertPanics(t, "short pkh rotate", func() {
		c.Rotate(sig, pub, runar.HexToBytes("010203"))
	})
	c.Rotate(sig, pub, runar.Hash160(runar.Bob.PubKey))
}

func TestNektarAgentVaultTwoKeyRules(t *testing.T) {
	opSig := runar.SignTestMessage(runar.Alice.PrivKey)
	opPub := runar.Alice.PubKey
	opPkh := runar.Hash160(opPub)

	agSig := runar.SignTestMessage(runar.Bob.PrivKey)
	agPub := runar.Bob.PubKey
	agPkh := runar.Hash160(agPub)

	c := &NektarAgentVault{
		OperatorPkh:   opPkh,
		AgentPkh:      agPkh,
		PerTxCap:      2000,
		WindowCap:     5000,
		WindowBlocks:  144,
		MaxFee:        500,
		SpentInWindow: 0,
		WindowStart:   0,
		Paused:        0,
	}

	dest := c.p2pkh(agPkh)
	// Valid spend within PerTxCap & WindowCap.
	// Note: in mock Go test mode, ExtractAmount(TxPreimage)=10000, ExtractLocktime=0, ExtractSequence=0.
	c.AgentSpend(agSig, agPub, dest, 1500, 1500, 0, 8200)
	if c.SpentInWindow != 1500 {
		t.Fatalf("expected SpentInWindow=1500, got %d", c.SpentInWindow)
	}

	// Exceeding PerTxCap must panic.
	assertPanics(t, "over PerTxCap", func() {
		c.AgentSpend(agSig, agPub, dest, 2500, 4000, 0, 7200)
	})

	// Exceeding WindowCap across cumulative spends must panic (1500 + 2000 + 2000 = 5500 > 5000).
	c.AgentSpend(agSig, agPub, dest, 2000, 3500, 0, 7700)
	assertPanics(t, "over WindowCap", func() {
		c.AgentSpend(agSig, agPub, dest, 2000, 5500, 0, 7700)
	})

	// Hot agent MUST NOT be able to call OperatorControl or OperatorSweep.
	assertPanics(t, "agent tries OperatorControl", func() {
		c.OperatorControl(agSig, agPub, agPkh, 999999, 999999, 1, 500, 0, 9500)
	})
	assertPanics(t, "agent tries OperatorSweep", func() {
		c.OperatorSweep(agSig, agPub, agPkh, 9500)
	})

	// Cold operator pauses the vault -> hot agent is immediately locked out.
	c.OperatorControl(opSig, opPub, agPkh, 2000, 5000, 144, 500, 1, 9500)
	if c.Paused != 1 {
		t.Fatalf("expected Paused=1, got %d", c.Paused)
	}
	assertPanics(t, "agent spend while paused", func() {
		c.AgentSpend(agSig, agPub, dest, 100, 3600, 0, 9600)
	})

	// Cold operator can unpause, rotate agent key, and sweep.
	c.OperatorControl(opSig, opPub, opPkh, 2000, 5000, 144, 500, 0, 9500)
	if c.Paused != 0 || c.AgentPkh != opPkh {
		t.Fatalf("expected unpaused rotated vault")
	}
	c.OperatorSweep(opSig, opPub, opPkh, 9500)
}

func TestNektarAutomatonMethods(t *testing.T) {
	sig := runar.SignTestMessage(runar.Alice.PrivKey)
	pub := runar.Alice.PubKey
	pkh := runar.Hash160(pub)

	q0 := runar.Sha256("q0")
	q1 := runar.Sha256("q1")
	sym := runar.Sha256("sigma0")
	outH := runar.Sha256("out0")
	zero32 := runar.ByteString(make([]byte, 32))

	deltaTag := runar.HexToBytes("6e656b7461723a6175746f6d61746f6e3a64656c74613a7631")
	finalTag := runar.HexToBytes("6e656b7461723a6175746f6d61746f6e3a66696e616c3a7631")
	dLeaf := runar.Hash256(runar.Cat(deltaTag, runar.Cat(q0, runar.Cat(sym, q1))))
	fLeaf := runar.Hash256(runar.Cat(finalTag, q1))

	// Build single-entry depth-8 tree with sibling zeros on right (dirs = all 0x00).
	buildSingleRootAndPath := func(leaf runar.Sha256Digest) (runar.Sha256Digest, runar.ByteString) {
		cur := leaf
		sibZero := zero32
		var path runar.ByteString = ""
		for range 8 {
			path = runar.Cat(path, sibZero)
			cur = runar.Hash256(runar.Cat(cur, sibZero))
			sibZero = runar.Hash256(runar.Cat(sibZero, sibZero))
		}
		return cur, path
	}
	deltaRoot, deltaPath := buildSingleRootAndPath(dLeaf)
	finalRoot, finalPath := buildSingleRootAndPath(fLeaf)
	dirs := runar.ByteString(make([]byte, 8))

	aut := &NektarAutomaton{
		OwnerPkh:    pkh,
		DeltaRoot:   deltaRoot,
		FinalRoot:   finalRoot,
		StateQ:      q0,
		StepCount:   0,
		HistoryRoot: runar.Sha256Digest(zero32),
		Halted:      0,
	}

	// Halting from non-accepting q0 must panic.
	assertPanics(t, "halt from non-accepting state", func() {
		aut.Halt(sig, pub, finalPath, dirs)
	})

	// Off-delta transition must panic.
	assertPanics(t, "off-delta transition", func() {
		aut.Step(sig, pub, sym, runar.Sha256("forged-q"), outH, deltaPath, dirs)
	})

	// Valid Step transitions q0 -> q1, StepCount = 1.
	aut.Step(sig, pub, sym, q1, outH, deltaPath, dirs)
	if aut.StateQ != q1 || aut.StepCount != 1 || aut.Halted != 0 {
		t.Fatalf("unexpected post-Step state: q=%x steps=%d halted=%d", aut.StateQ, aut.StepCount, aut.Halted)
	}

	// Valid Halt from accepting state q1 succeeds and seals Halted = 1.
	aut.Halt(sig, pub, finalPath, dirs)
	if aut.Halted != 1 {
		t.Fatalf("expected Halted=1, got %d", aut.Halted)
	}

	// Stepping after Halt must panic.
	assertPanics(t, "step after halt", func() {
		aut.Step(sig, pub, sym, q1, outH, deltaPath, dirs)
	})
}
