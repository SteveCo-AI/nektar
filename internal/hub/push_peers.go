package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightwebinc/overlay-bridge/uptunnel"
	"github.com/lightwebinc/shard-common/objfmt"
)

const (
	// PushHopHeader marks an inter-Hub push submission so the receiving replica
	// admits and fans out locally without bouncing it back to sibling peers.
	PushHopHeader = "X-Nektar-Push-Hop"

	defaultPeerPushQueueDepth = 2048
	defaultPeerPushMaxBytes   = 32 << 20 // 32 MiB bounded async push backlog
	defaultPeerPushWorkers    = 16
	maxPeerPushWorkers        = 64
	defaultPeerPushTimeout    = 8 * time.Second
)

func parsePeerPushWorkers(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultPeerPushWorkers
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return defaultPeerPushWorkers
	}
	if n > maxPeerPushWorkers {
		return maxPeerPushWorkers
	}
	return n
}

type pushHopCtxKey struct{}

func withPushHop(ctx context.Context) context.Context {
	return context.WithValue(ctx, pushHopCtxKey{}, true)
}

func isPushHop(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(pushHopCtxKey{}).(bool)
	return v
}

// PeerPushStats snapshots instantaneous Hub-to-Hub push & BRC-149 uptunnel telemetry.
type PeerPushStats struct {
	Sent         uint64
	Errors       uint64
	Shed         uint64
	UptunnelSent uint64
	UptunnelShed uint64
}

type peerPushJob struct {
	topics []string
	beef   []byte
}

// peerPushHub forwards newly admitted independent-UTXO carriers asynchronously to:
//  1. Configured BRC-149 TCP fabric uptunnels (`overlay-bridge/uptunnel.Queue`), and
//  2. Sibling HTTPS overlay replicas (`OVERLAY_GASP_PEERS` / `OVERLAY_PUSH_PEERS`)
//     over `POST <peer>/submit` with `X-Nektar-Push-Hop: 1`.
//
// Both paths are strictly bounded and asynchronous so a slow or restarting peer
// never head-of-line blocks the synchronous local `POST /submit` path.
type peerPushHub struct {
	peers   []string
	client  *http.Client
	ch      chan peerPushJob
	bytes   atomic.Int64
	maxByte int64

	utClient *uptunnel.Client
	utQueue  *uptunnel.Queue

	sent   atomic.Uint64
	errs   atomic.Uint64
	shed   atomic.Uint64
	utSent atomic.Uint64
	utShed atomic.Uint64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newPeerPushHub(
	parentCtx context.Context,
	httpsPeers []string,
	uptunnelAddrs []string,
	httpClient *http.Client,
	workers int,
) *peerPushHub {
	if workers <= 0 {
		workers = defaultPeerPushWorkers
	}
	if workers > maxPeerPushWorkers {
		workers = maxPeerPushWorkers
	}
	cleanPeers := make([]string, 0, len(httpsPeers))
	seen := make(map[string]bool, len(httpsPeers))
	for _, raw := range httpsPeers {
		u := strings.TrimRight(strings.TrimSpace(raw), "/")
		if u == "" || seen[u] {
			continue
		}
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			seen[u] = true
			cleanPeers = append(cleanPeers, u)
		}
	}
	cleanUT := make([]string, 0, len(uptunnelAddrs))
	for _, a := range uptunnelAddrs {
		if a = strings.TrimSpace(a); a != "" {
			cleanUT = append(cleanUT, a)
		}
	}
	if len(cleanPeers) == 0 && len(cleanUT) == 0 {
		return nil
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultPeerPushTimeout}
	}
	ctx, cancel := context.WithCancel(parentCtx)
	h := &peerPushHub{
		peers:   cleanPeers,
		client:  httpClient,
		maxByte: defaultPeerPushMaxBytes,
		cancel:  cancel,
	}
	if len(cleanPeers) > 0 {
		h.ch = make(chan peerPushJob, defaultPeerPushQueueDepth)
		for range workers {
			h.wg.Go(func() { h.runHTTPWorker(ctx) })
		}
	}
	if len(cleanUT) > 0 {
		h.utClient = &uptunnel.Client{
			Addrs:       cleanUT,
			Prefer:      30 * time.Second,
			Timeout:     defaultPeerPushTimeout,
			UserTimeout: uptunnel.DefaultUserTimeout,
			Log:         slog.Default(),
		}
		h.utQueue = uptunnel.NewQueue(h.utClient, defaultPeerPushQueueDepth, slog.Default())
		h.utQueue.MaxBytes = defaultPeerPushMaxBytes
		h.wg.Go(func() { _ = h.utQueue.Run(ctx) })
	}
	return h
}

// Offer enqueues an admitted carrier non-blockingly for cross-Hub push replication.
func (h *peerPushHub) Offer(topics []string, atomicBEEF []byte) {
	if h == nil || len(topics) == 0 || len(atomicBEEF) == 0 {
		return
	}
	pushTopics := make([]string, 0, len(topics))
	for _, t := range topics {
		if !isReplayOnlyTopic(t) {
			pushTopics = append(pushTopics, t)
		}
	}
	if len(pushTopics) == 0 {
		return
	}

	if h.utQueue != nil {
		if rec, err := objfmt.EncodeBEEFRecord(pushTopics, atomicBEEF); err == nil {
			if err := h.utQueue.Publish(context.Background(), rec, func() {
				h.utSent.Add(1)
			}); err != nil {
				h.utShed.Add(1)
			}
		}
	}

	if h.ch == nil {
		return
	}
	sz := int64(len(atomicBEEF))
	cur := h.bytes.Load()
	if cur > 0 && cur+sz > h.maxByte {
		h.shed.Add(1)
		return
	}
	cp := append([]byte(nil), atomicBEEF...)
	h.bytes.Add(sz)
	select {
	case h.ch <- peerPushJob{topics: pushTopics, beef: cp}:
	default:
		h.bytes.Add(-sz)
		h.shed.Add(1)
	}
}

func (h *peerPushHub) runHTTPWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-h.ch:
			if !ok {
				return
			}
			h.bytes.Add(-int64(len(job.beef)))
			h.pushJobHTTPS(ctx, job)
		}
	}
}

func (h *peerPushHub) pushJobHTTPS(ctx context.Context, job peerPushJob) {
	topicsHdr, err := json.Marshal(job.topics)
	if err != nil {
		return
	}
	for _, peer := range h.peers {
		reqCtx, cancel := context.WithTimeout(ctx, defaultPeerPushTimeout)
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodPost, peer+"/submit", bytes.NewReader(job.beef))
		if rErr != nil {
			cancel()
			h.errs.Add(1)
			continue
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Topics", string(topicsHdr))
		req.Header.Set(PushHopHeader, "1")
		resp, dErr := h.client.Do(req)
		if dErr != nil {
			cancel()
			h.errs.Add(1)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			h.sent.Add(1)
		} else {
			h.errs.Add(1)
		}
	}
}

func (h *peerPushHub) Stats() PeerPushStats {
	if h == nil {
		return PeerPushStats{}
	}
	st := PeerPushStats{
		Sent:         h.sent.Load(),
		Errors:       h.errs.Load(),
		Shed:         h.shed.Load(),
		UptunnelSent: h.utSent.Load(),
		UptunnelShed: h.utShed.Load(),
	}
	if h.utQueue != nil {
		qs := h.utQueue.Stats()
		if qs.Sent > st.UptunnelSent {
			st.UptunnelSent = qs.Sent
		}
		st.UptunnelShed += qs.Shed
	}
	return st
}

func (h *peerPushHub) Close() {
	if h == nil {
		return
	}
	h.cancel()
	h.wg.Wait()
	if h.utClient != nil {
		_ = h.utClient.Close()
	}
}
