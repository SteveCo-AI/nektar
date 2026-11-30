//go:build windows

package bstack

import (
	"context"
	"errors"
)

// ErrBstoreGatewayUnsupportedOnWindows is returned on Windows because upstream
// lightwebinc/bstore/internal/publish uses POSIX syscall.Flock.
var ErrBstoreGatewayUnsupportedOnWindows = errors.New("bstore gateway: embedded gateway requires Linux/macOS (upstream uses POSIX flock)")

// BstoreGatewayClient is a stub on Windows; Linux/macOS builds embed stock bstore/gateway.Gateway.
type BstoreGatewayClient struct{}

// ReadVerified fails closed on Windows.
func (c *BstoreGatewayClient) ReadVerified(_ context.Context, _, _ string) ([]byte, [32]byte, error) {
	return nil, [32]byte{}, ErrBstoreGatewayUnsupportedOnWindows
}

// Close is a no-op on Windows.
func (c *BstoreGatewayClient) Close() error { return nil }
