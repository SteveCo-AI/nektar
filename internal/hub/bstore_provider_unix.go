//go:build !windows

package hub

import (
	"context"
	"log"
	"strings"

	bstoreprovider "github.com/lightwebinc/bstore/provider"
)

type hubBstoreProvider = *bstoreprovider.Provider

// BstoreProvider returns the opt-in BRC-178 `bstore/provider.Provider` market front when enabled.
func (n *Node) BstoreProvider() *bstoreprovider.Provider {
	if n == nil {
		return nil
	}
	return n.bstoreProvider
}

// mountOptionalBstoreProvider starts Lightweb's stock BRC-178 `bstore/provider.Provider`
// (race-settled holding bounties, C1-C4 closure verification, 4 KiB proof-of-holding challenges)
// when explicitly enabled via NEKTAR_BSTORE_PROVIDER=1 and NEKTAR_BSTORE_PROVIDER_CONFIG.
func (n *Node) mountOptionalBstoreProvider(getenv func(string) string) error {
	if strings.TrimSpace(getenv("NEKTAR_BSTORE_PROVIDER")) != "1" {
		return nil
	}
	cfgPath := strings.TrimSpace(getenv("NEKTAR_BSTORE_PROVIDER_CONFIG"))
	if cfgPath == "" {
		log.Printf("hub: NEKTAR_BSTORE_PROVIDER=1 ignored (set NEKTAR_BSTORE_PROVIDER_CONFIG=/path/to/provider.json)")
		return nil
	}
	cfg, err := bstoreprovider.LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	ctx := context.Background()
	prov, err := bstoreprovider.New(ctx, cfg, bstoreprovider.Options{})
	if err != nil {
		return err
	}
	if err := prov.Start(ctx); err != nil {
		_ = prov.Close()
		return err
	}
	n.bstoreProvider = prov
	n.modClosers = append(n.modClosers, prov)
	return nil
}
