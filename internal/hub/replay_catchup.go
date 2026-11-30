package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/teranode-bridge/registry"

	"github.com/kryptokrates/nektar/internal/bstack"
)

// CatchUpResult summarizes one bounded BRC-24 /lookup backfill pass from an explicit sibling Hub
// (strictly separated from live BRC-149 propagation, per 1BSV Paper 008 §6 & bcommon/replay).
type CatchUpResult struct {
	Peer     string `json:"peer"`
	Fetched  int    `json:"fetched"`
	Admitted int    `json:"admitted"`
	Skipped  int    `json:"skipped"`
	LastSeq  int64  `json:"lastSeq"`
}

// CatchUpFromPeer runs a bounded, cursor-resumable BRC-24 POST /lookup catch-up walk against
// an explicit sibling peer Hub (NEKTAR_CATCHUP_PEERS). Used on startup or after an outage
// so offline Hubs converge cleanly via bcommon/replay-style lookup pagination.
func (n *Node) CatchUpFromPeer(ctx context.Context, peerURL string, maxPages int) (CatchUpResult, error) {
	peer := strings.TrimRight(strings.TrimSpace(peerURL), "/")
	res := CatchUpResult{Peer: peer}
	if peer == "" {
		return res, nil
	}
	if maxPages <= 0 {
		maxPages = 20
	}
	cursorKey := "catchup:" + peer
	cursor := n.store.GetFedCursorCtx(ctx, cursorKey)
	res.LastSeq = cursor

	for page := 0; page < maxPages; page++ {
		events, err := n.fetchCatchUpPage(ctx, peer, cursor)
		if err != nil {
			return res, err
		}
		if len(events) == 0 {
			break
		}
		maxSeq, err := n.admitCatchUpEvents(ctx, peer, events, &res)
		if err != nil {
			return res, err
		}
		if maxSeq <= cursor {
			break
		}
		if cErr := n.store.SetFedCursorCtx(ctx, cursorKey, maxSeq); cErr != nil {
			return res, fmt.Errorf("catchup %s persist cursor %d: %w", peer, maxSeq, cErr)
		}
		cursor = maxSeq
		res.LastSeq = cursor
		if len(events) < 200 {
			break
		}
	}
	return res, nil
}

func (n *Node) fetchCatchUpPage(ctx context.Context, peer string, cursor int64) ([]bstack.MarketEvent, error) {
	qBytes, _ := json.Marshal(bstack.MarketQuery{
		SinceSeq: cursor,
		Limit:    200,
	})
	body, _ := json.Marshal(&lookup.LookupQuestion{
		Service: bstack.LookupService,
		Query:   qBytes,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/lookup", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catchup %s: %w", peer, err)
	}
	raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	resp.Body.Close()
	if rErr != nil {
		return nil, rErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catchup %s: HTTP %d: %s", peer, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var ans struct {
		Type   string               `json:"type"`
		Result []bstack.MarketEvent `json:"result"`
	}
	if err := json.Unmarshal(raw, &ans); err != nil {
		return nil, fmt.Errorf("catchup %s: decode lookup answer: %w", peer, err)
	}
	return ans.Result, nil
}

func (n *Node) admitCatchUpEvents(ctx context.Context, peer string, events []bstack.MarketEvent, res *CatchUpResult) (int64, error) {
	var maxSeq int64
	for _, ev := range events {
		res.Fetched++
		if ev.Seq > maxSeq {
			maxSeq = ev.Seq
		}
		if len(ev.BEEF) == 0 || ev.Topic == "" || n.guard.Seen(ev.BEEF, ev.Topic) {
			res.Skipped++
			continue
		}
		_, sErr := n.submitInternal(ctx, ev.BEEF, []string{ev.Topic}, true)
		if sErr == nil {
			res.Admitted++
			continue
		}
		if errors.Is(sErr, ErrHubRefused) {
			n.poisonSkipped.Add(1)
			n.guard.MarkIfUnseen(ev.BEEF, ev.Topic, registry.Delivered)
			res.Skipped++
			continue
		}
		return maxSeq, fmt.Errorf("catchup %s seq=%d: %w", peer, ev.Seq, sErr)
	}
	return maxSeq, nil
}
