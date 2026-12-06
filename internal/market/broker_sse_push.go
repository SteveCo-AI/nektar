package market

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
)

func (b *Broker) hasActivePushForHost(hubURL string) bool {
	if b.hasActiveFabricSub() {
		return true
	}
	b.mu.RLock()
	live := b.ssePushLive[hubURL]
	b.mu.RUnlock()
	return live
}

func (b *Broker) setHostSSEPushLive(hubURL string, live bool) {
	b.mu.Lock()
	if b.ssePushLive == nil {
		b.ssePushLive = make(map[string]bool)
	}
	if live {
		b.ssePushLive[hubURL] = true
	} else {
		delete(b.ssePushLive, hubURL)
	}
	b.mu.Unlock()
	if live {
		b.signalSSEConnected()
	}
}

func (b *Broker) isHostPushReady(minHosts int64) bool {
	if minHosts <= 0 || b.hasActiveFabricSub() {
		return true
	}
	if len(b.electedPlaneTopics()) == 0 {
		return true
	}
	b.mu.RLock()
	var ready int64
	for h := range b.planeHosts {
		if b.ssePushLive[h] || b.ssePushUnsupported[h] {
			ready++
		}
	}
	b.mu.RUnlock()
	return ready >= minHosts
}

func (b *Broker) stopAllSSEPushStreams() {
	b.mu.Lock()
	for h, cancel := range b.ssePushCancels {
		cancel()
		delete(b.ssePushCancels, h)
	}
	b.ssePushTopics = make(map[string]string)
	b.ssePushLive = make(map[string]bool)
	b.mu.Unlock()
}

// syncHostSSEPush maintains lightweight HTTP/2 SSE topic push subscriptions (GET /v1/events/topics)
// against active Hubs whenever BRC-223 UDP fabric is unavailable (e.g. WAN/NAT laptops).
func (b *Broker) syncHostSSEPush(ctx context.Context, elected []string) {
	if b == nil || b.disc == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	if b.hasActiveFabricSub() || len(elected) == 0 {
		b.stopAllSSEPushStreams()
		return
	}
	sorted := append([]string(nil), elected...)
	sort.Strings(sorted)
	topicCSV := strings.Join(sorted, ",")

	hosts := b.disc.ActiveHosts()
	activeSet := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		activeSet[h] = true
	}

	b.mu.Lock()
	if b.ssePushCancels == nil {
		b.ssePushCancels = make(map[string]context.CancelFunc)
		b.ssePushTopics = make(map[string]string)
		b.ssePushLive = make(map[string]bool)
		b.ssePushUnsupported = make(map[string]bool)
	}
	for h, cancel := range b.ssePushCancels {
		if !activeSet[h] || b.ssePushTopics[h] != topicCSV {
			cancel()
			delete(b.ssePushCancels, h)
			delete(b.ssePushTopics, h)
			delete(b.ssePushLive, h)
		}
	}
	var toStart []string
	for _, h := range hosts {
		if b.ssePushUnsupported[h] {
			continue
		}
		if _, running := b.ssePushCancels[h]; !running {
			sCtx, cancel := context.WithCancel(ctx)
			b.ssePushCancels[h] = cancel
			b.ssePushTopics[h] = topicCSV
			toStart = append(toStart, h)
			hURL := h
			tCSV := topicCSV
			b.wg.Go(func() {
				b.ssePushHostLoop(sCtx, hURL, tCSV)
			})
		}
	}
	b.mu.Unlock()
	_ = toStart
}

func (b *Broker) ssePushHostLoop(ctx context.Context, hubURL, topicCSV string) {
	defer b.setHostSSEPushLive(hubURL, false)
	streamURL := strings.TrimRight(hubURL, "/") + "/v1/events/topics?topics=" + url.QueryEscape(topicCSV)
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = 500 * time.Millisecond
	bo.MaxInterval = 10 * time.Second
	bo.Reset()

	for {
		if ctx.Err() != nil {
			return
		}
		unsupported, err := b.consumeHostSSEPushOnce(ctx, hubURL, streamURL)
		b.setHostSSEPushLive(hubURL, false)
		if unsupported {
			b.mu.Lock()
			if b.ssePushUnsupported == nil {
				b.ssePushUnsupported = make(map[string]bool)
			}
			b.ssePushUnsupported[hubURL] = true
			b.mu.Unlock()
			b.signalSSEConnected()
			b.WakeLookup()
			return
		}
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			bo.Reset()
		}
		wait := bo.NextBackOff()
		if wait == backoff.Stop {
			wait = 10 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (b *Broker) consumeHostSSEPushOnce(ctx context.Context, hubURL, streamURL string) (bool, error) {
	cli := b.sseClient
	if cli == nil {
		cli = b.httpClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, streamURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := cli.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, http.ErrNotSupported
	}

	b.setHostSSEPushLive(hubURL, true)
	b.setPlaneConnected(hubURL, true)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		rawJSON := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if rawJSON == "" {
			continue
		}
		var ev struct {
			Topics []string `json:"topics"`
			BEEF   string   `json:"beef"`
		}
		if json.Unmarshal([]byte(rawJSON), &ev) != nil || ev.BEEF == "" {
			continue
		}
		beefBytes, dErr := base64.StdEncoding.DecodeString(ev.BEEF)
		if dErr != nil || len(beefBytes) == 0 {
			continue
		}
		b.sseWakes.Add(1)
		for _, t := range ev.Topics {
			_ = b.handlePlaneDelivery(ctx, "", 0, t, beefBytes)
		}
	}
	return false, scanner.Err()
}
