//go:build windows

package bstack

import (
	"context"
	"errors"
)

// ErrBstoreGatewayUnsupportedOnWindows is returned on Windows because upstream
// lightwebinc/bstore/internal/publish uses POSIX syscall.Flock.
var ErrBstoreGatewayUnsupportedOnWindows = errors.New("bstore gateway: embedded gateway requires Linux/macOS (upstream uses POSIX flock)")

// BstoreGatewayObject mirrors bstore/gateway.Object on Windows where embedded gateway is unavailable.
type BstoreGatewayObject struct {
	Key  string
	ETag string
	Size int64
}

// BstoreGatewayClient is a stub on Windows; Linux/macOS builds embed stock bstore/gateway.Gateway.
type BstoreGatewayClient struct{}

// List fails closed on Windows.
func (c *BstoreGatewayClient) List(_ context.Context, _, _ string) ([]BstoreGatewayObject, bool, error) {
	return nil, false, ErrBstoreGatewayUnsupportedOnWindows
}

// ReadVerified fails closed on Windows.
func (c *BstoreGatewayClient) ReadVerified(_ context.Context, _, _ string) ([]byte, [32]byte, error) {
	return nil, [32]byte{}, ErrBstoreGatewayUnsupportedOnWindows
}

// Close is a no-op on Windows.
func (c *BstoreGatewayClient) Close() error { return nil }
