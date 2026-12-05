package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightwebinc/bcommon/knownkeys"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/hub"
)

func TestHandleClaimAndResolveEndToEnd(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	hNode, err := hub.NewNode(hub.Config{
		Network:      "memory",
		ChainTracker: shared,
		EnableFinger: true,
		EnableBbox:   true,
	})
	if err != nil {
		t.Fatalf("hub.NewNode: %v", err)
	}
	defer hNode.Close()
	hubTS := httptest.NewServer(hNode.Handler())
	defer hubTS.Close()

	// Spine/Registry node exposing BRC-169 /.well-known/metanet-handles/{register,resolve}
	spineMem := newSharedNodeMem(t, shared)
	spineDisc := New(spineMem, []string{hubTS.URL}, nil)
	var spineDomain string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /.well-known/metanet-handles/register", func(w http.ResponseWriter, r *http.Request) {
		spineDisc.WellKnownHandleRegisterHandler(spineDomain, "nektar", nil)(w, r)
	})
	mux.HandleFunc("GET /.well-known/metanet-handles/resolve", func(w http.ResponseWriter, r *http.Request) {
		spineDisc.WellKnownHandleHandler(spineDomain, "nektar")(w, r)
	})
	spineTS := httptest.NewServer(mux)
	defer spineTS.Close()
	parsedSpine, _ := url.Parse(spineTS.URL)
	spineDomain = parsedSpine.Host

	// 1. Alice claims `alice@<spineDomain>` in 1 call (publishes SPV-proven bfinger -> registers via HTTP -> persists locally)!
	aliceMem := newSharedNodeMem(t, shared)
	aliceDisc := New(aliceMem, []string{hubTS.URL}, nil)
	claimRes, err := aliceDisc.ClaimHandleCtx(ctx, "alice", ClaimHandleOptions{
		Domain:      spineDomain,
		RegisterURL: spineTS.URL,
		Messagebox:  "nektar",
	})
	if err != nil {
		t.Fatalf("Alice ClaimHandleCtx: %v", err)
	}
	if !claimRes.OK || claimRes.Acct != "alice@"+spineDomain || claimRes.FingerTokenTx == "" {
		t.Fatalf("unexpected claim result: %+v", claimRes)
	}
	if localRec, ok := aliceDisc.LocalClaimedHandle(); !ok || localRec.Acct != claimRes.Acct {
		t.Fatalf("expected persisted local claimed handle %q, got ok=%v rec=%+v", claimRes.Acct, ok, localRec)
	}

	// 2. Bob resolves `alice@<spineDomain>` over BRC-169 AND syncs TOFU pin to `known_keys` file on disk!
	kkPath := filepath.Join(t.TempDir(), "known_keys")
	t.Setenv("NEKTAR_KNOWN_KEYS_PATH", kkPath)
	bobMem := newSharedNodeMem(t, shared)
	bobDisc := New(bobMem, []string{hubTS.URL}, nil)
	peer, err := bobDisc.ResolveAgentCtx(ctx, "alice@"+spineDomain)
	if err != nil {
		t.Fatalf("Bob ResolveAgentCtx(alice): %v", err)
	}
	if !strings.EqualFold(peer.Pub, aliceMem.Chain().IdentityPubHex()) {
		t.Fatalf("resolved pub mismatch: got %s want %s", peer.Pub, aliceMem.Chain().IdentityPubHex())
	}
	diskRecs, err := loadKnownKeysFile(kkPath)
	if err != nil {
		t.Fatalf("loadKnownKeysFile(%s): %v", kkPath, err)
	}
	if active, ok := knownkeys.ActiveFor(diskRecs, "alice@"+spineDomain); !ok || !strings.EqualFold(active.KeyHex, peer.Pub) {
		t.Fatalf("expected disk known_keys TOFU pin for alice, got ok=%v active=%+v", ok, active)
	}

	// 3. Mallory tries to squat/hijack `alice@<spineDomain>` -> MUST fail closed (409 Conflict)!
	malloryMem := newSharedNodeMem(t, shared)
	malloryDisc := New(malloryMem, []string{hubTS.URL}, nil)
	if _, err := malloryDisc.ClaimHandleCtx(ctx, "alice", ClaimHandleOptions{
		Domain:      spineDomain,
		RegisterURL: spineTS.URL,
	}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "already claimed") {
		t.Fatalf("expected 409 already claimed when Mallory squats alice, got: %v", err)
	}
}
