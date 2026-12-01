//go:build !windows

package bstack

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/lightwebinc/bstore/gateway"
	"github.com/lightwebinc/bweb/challenge"
)

// BstoreGatewayClient embeds Lightweb's in-process `bstore/gateway.Gateway` so Nektar agents
// read >12 KiB `.nkt` capsules with full mined bucket-token & SHA-256 closure verification
// without running a separate S3 HTTP proxy (RFC-005 Phase 1).
type BstoreGatewayClient struct {
	gw *gateway.Gateway
}

// OpenBstoreGateway opens a stock embedded `bstore/gateway.Gateway` from cfgPath.
func OpenBstoreGateway(ctx context.Context, cfgPath string, opts gateway.Options) (*BstoreGatewayClient, error) {
	gw, err := gateway.Open(ctx, cfgPath, opts)
	if err != nil {
		return nil, fmt.Errorf("bstore gateway: open %s: %w", cfgPath, err)
	}
	return &BstoreGatewayClient{gw: gw}, nil
}

// Gateway exposes the underlying stock `bstore/gateway.Gateway`.
func (c *BstoreGatewayClient) Gateway() *gateway.Gateway {
	if c == nil {
		return nil
	}
	return c.gw
}

// AddBucket registers an additional read-only bucket on the embedded gateway without restart.
func (c *BstoreGatewayClient) AddBucket(b gateway.Bucket) (string, error) {
	if c == nil || c.gw == nil {
		return "", errors.New("bstore gateway: not open")
	}
	return c.gw.AddBucket(b)
}

// List lists proven objects in bucket after the optional key cursor.
func (c *BstoreGatewayClient) List(ctx context.Context, bucket, after string) ([]gateway.Object, bool, error) {
	if c == nil || c.gw == nil {
		return nil, false, errors.New("bstore gateway: not open")
	}
	return c.gw.List(ctx, bucket, after)
}

// ReadVerified reads and cryptographically verifies key from bucket against the bucket's latest
// mined token and per-blob SHA-256 hashes, returning the verified bytes and closure root hash.
func (c *BstoreGatewayClient) ReadVerified(ctx context.Context, bucket, key string) ([]byte, [32]byte, error) {
	if c == nil || c.gw == nil {
		return nil, [32]byte{}, errors.New("bstore gateway: not open")
	}
	ans, err := c.gw.Read(ctx, bucket, key, false, http.Header{})
	if err != nil {
		return nil, [32]byte{}, err
	}
	if ans == nil {
		return nil, [32]byte{}, ErrChirpObjectMissing
	}
	defer func() {
		_ = ans.Close()
	}()
	if ans.Status == http.StatusNotFound {
		return nil, [32]byte{}, ErrChirpObjectMissing
	}
	if ans.Status != http.StatusOK && ans.Status != http.StatusPartialContent {
		return nil, [32]byte{}, fmt.Errorf("bstore gateway: read %s/%s returned status %d", bucket, key, ans.Status)
	}
	var buf bytes.Buffer
	if _, err := ans.WriteTo(&buf); err != nil {
		return nil, [32]byte{}, fmt.Errorf("bstore gateway: stream %s/%s: %w", bucket, key, err)
	}
	return buf.Bytes(), ans.Root, nil
}

// ReadAnswer adapts gateway.Gateway.Read directly to bweb/challenge.Answer (preserving Range & conditional headers).
func (c *BstoreGatewayClient) ReadAnswer(ctx context.Context, bucket, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	if c == nil || c.gw == nil {
		return nil, errors.New("bstore gateway: not open")
	}
	ans, err := c.gw.Read(ctx, bucket, key, head, cond)
	if err != nil {
		return nil, err
	}
	if ans == nil {
		return nil, ErrChirpObjectMissing
	}
	defer func() { _ = ans.Close() }()
	var buf bytes.Buffer
	if !head && (ans.Status == http.StatusOK || ans.Status == http.StatusPartialContent) {
		if _, err := ans.WriteTo(&buf); err != nil {
			return nil, err
		}
	}
	return &challenge.Answer{
		Status: ans.Status,
		Header: ans.Header.Clone(),
		Root:   hex.EncodeToString(ans.Root[:]),
		Body:   io.NopCloser(bytes.NewReader(buf.Bytes())),
	}, nil
}

// Close shuts down the embedded bstore gateway cleanly.
func (c *BstoreGatewayClient) Close() error {
	if c == nil || c.gw == nil {
		return nil
	}
	return c.gw.Close()
}
