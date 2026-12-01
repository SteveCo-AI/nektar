//go:build !windows

package main

import (
	"context"
	"log"

	bstoreprovider "github.com/lightwebinc/bstore/provider"
)

func initBstoreProviderData(dataDir string) (string, error) {
	return bstoreprovider.Init(dataDir)
}

func runBstoreProvider(ctx context.Context, cfgPath string) error {
	cfg, err := bstoreprovider.LoadConfig(cfgPath)
	if err != nil {
		return err
	}
	prov, err := bstoreprovider.New(ctx, cfg, bstoreprovider.Options{Logf: log.Printf})
	if err != nil {
		return err
	}
	defer func() {
		_ = prov.Close()
	}()
	if err := prov.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}
