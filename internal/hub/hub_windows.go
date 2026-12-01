//go:build windows

package hub

import (
	"context"
	"net/http"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/fabric"
)

// OverlayStore is the Windows compile-time stub for the Unix-only overlay-engine/pkg/store host backend (D7).
type OverlayStore struct {
	Blobs BlobStore
}

// OpenOverlayStore returns ErrHubRequiresUnix on Windows; LightBSV overlay-engine/pkg/store uses POSIX stat/flock.
func OpenOverlayStore(_ context.Context, _, _ string) (*OverlayStore, error) {
	return nil, ErrHubRequiresUnix
}

// Node is the Windows compile-time stub for the Unix-only LightBSV overlay-engine host replica (D7).
type Node struct{}

// NewNode returns ErrHubRequiresUnix on Windows; run `nektar hub` on Linux, macOS, WSL2, or Docker.
func NewNode(_ Config) (*Node, error) {
	return nil, ErrHubRequiresUnix
}

func (n *Node) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, ErrHubRequiresUnix.Error(), http.StatusServiceUnavailable)
	})
}

func (n *Node) Submit(_ context.Context, _ []byte, _ []string) (overlay.Steak, error) {
	return nil, ErrHubRequiresUnix
}

func (n *Node) Lookup(_ context.Context, _ *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return nil, ErrHubRequiresUnix
}

func (n *Node) SyncFromPeer(_ context.Context, peerOrigin string) (SyncResult, error) {
	return SyncResult{Peer: peerOrigin}, ErrHubRequiresUnix
}

func (n *Node) Hold() func()                                             { return func() {} }
func (n *Node) Checkpoint(_ context.Context, _ string, _ bool) error     { return ErrHubRequiresUnix }
func (n *Node) RegisterBdnsZone(_ context.Context, _ [32]byte) (string, error) {
	return "", ErrHubRequiresUnix
}
func (n *Node) RegisterBwebSite(_ context.Context, _ [32]byte) (string, error) {
	return "", ErrHubRequiresUnix
}
func (n *Node) RegisterBstoreBucket(_ context.Context, _ string, _ []byte, _ [32]byte) error {
	return ErrHubRequiresUnix
}
func (n *Node) ReconcileMerkleRoot(_ context.Context, _ uint32, _ *chainhash.Hash) error {
	return nil
}
func (n *Node) HandleReorg(_ context.Context, _ uint32) error { return nil }
func (n *Node) ManifestObject(domainOrigin, overlayOrigin string) map[string]any {
	if overlayOrigin == "" {
		overlayOrigin = domainOrigin
	}
	return map[string]any{"metanet": map[string]any{"overlays": map[string]string{}}}
}
func (n *Node) Topics() []string                           { return nil }
func (n *Node) Lookups() []string                          { return nil }
func (n *Node) OverlayEngine() *engine.Engine              { return nil }
func (n *Node) Store() *OverlayStore                       { return nil }
func (n *Node) DataDir() string                            { return "" }
func (n *Node) MarketLookup() *bstack.MarketLookupService  { return nil }
func (n *Node) FabricServer() *fabric.HubInterestServer    { return nil }
func (n *Node) LanRelayServer() *fabric.LanRelayServer     { return nil }
func (n *Node) PoisonFramesSkipped() uint64                { return 0 }
func (n *Node) Ready() bool                                { return false }
func (n *Node) DefaultBboxOffice() string                  { return "" }
func (n *Node) DefaultBstoreBucket() string                { return "" }
func (n *Node) DefaultBorgHall() string                    { return "" }
func (n *Node) DefaultBsecretCrypt() string                { return "" }
func (n *Node) DefaultBlogsStream() string                 { return "" }
func (n *Node) SetEventBus(_ *eventbus.Bus)                {}
func (n *Node) SetHandleResolver(_ http.HandlerFunc)       {}
func (n *Node) Close() error                               { return nil }
