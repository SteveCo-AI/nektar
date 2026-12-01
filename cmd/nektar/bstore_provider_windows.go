//go:build windows

package main

import (
	"context"

	"github.com/kryptokrates/nektar/internal/hub"
)

func initBstoreProviderData(_ string) (string, error) {
	return "", hub.ErrHubRequiresUnix
}

func runBstoreProvider(_ context.Context, _ string) error {
	return hub.ErrHubRequiresUnix
}
