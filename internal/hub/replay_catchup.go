package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/teranode-bridge/registry"
)

// CatchUpResult summarizes one bounded BRC-24 /lookup `bcommon/module.Replayer` backfill pass
// from an explicit sibling Hub (1BSV Paper 008 §6 & Ruling R-o).
type CatchUpResult struct {
	Peer     string `json:"peer"`
	Fetched  int    `json:"fetched"`
	Admitted int    `json:"admitted"`
	Skipped  int    `json:"skipped"`
	LastSeq  int64  `json:"lastSeq"`
}

// CatchUpFromPeer runs LightBSV `bcommon/module.Replayer` (`bcommon/replay.Run`) across both
// `ls_nektar` (with durable `hub_fed_cursors`) and all mounted LightBSV chain/vault modules
// (`ls_borg`, `ls_bsecret`, `ls_bstore`, `ls_log`).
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

	if n.marketLS != nil {
		ask := n.peerLookupAsker(peer)
		var walkCursor any
		for range maxPages {
			ans, maxSeq, err := n.marketLS.ReplaySince(ctx, &module.ReplayRequest{
				Topic:        "tm_nektar_" + n.net + "_0",
				Peer:         peer,
				Ask:          ask,
				Cursor:       walkCursor,
				MaxQuestions: 1,
				MaxObjects:   200,
				Applied: func(_ context.Context, _ chainhash.Hash) (bool, error) {
					return false, nil
				},
			}, cursor)
			if err != nil {
				return res, fmt.Errorf("catchup %s: %w", peer, err)
			}
			if ans == nil || len(ans.Objects) == 0 {
				break
			}
			for _, obj := range ans.Objects {
				res.Fetched++
				topic := obj.Kind
				if len(obj.BEEF) == 0 || topic == "" || n.guard.Seen(obj.BEEF, topic) {
					res.Skipped++
					continue
				}
				_, sErr := n.submitInternal(ctx, obj.BEEF, []string{topic}, true)
				if sErr == nil {
					res.Admitted++
					continue
				}
				if errors.Is(sErr, ErrHubRefused) {
					n.poisonSkipped.Add(1)
					n.guard.MarkIfUnseen(obj.BEEF, topic, registry.Delivered)
					res.Skipped++
					continue
				}
				return res, fmt.Errorf("catchup %s tx=%s: %w", peer, obj.Txid.String(), sErr)
			}
			if maxSeq > cursor {
				if cErr := n.store.SetFedCursorCtx(ctx, cursorKey, maxSeq); cErr != nil {
					return res, fmt.Errorf("catchup %s persist cursor %d: %w", peer, maxSeq, cErr)
				}
				cursor = maxSeq
				res.LastSeq = cursor
			}
			if ans.Done {
				break
			}
			walkCursor = ans.Cursor
		}
	}

	_ = n.ReplayModulesFromPeer(ctx, peer, maxPages*4, maxPages*200, &res)
	return res, nil
}

// ReplayModulesFromPeer executes LightBSV Ruling R-o ordered `bcommon/module.Replayer` catch-up
// across every mounted non-market replayable topic (`tm_borg_*`, `tm_bsecret_*`, `tm_bstore_*`, `tm_log_*`)
// from peerURL, respecting `ReplayObject.After` causal ordering.
func (n *Node) ReplayModulesFromPeer(ctx context.Context, peerURL string, maxQuestions, maxObjects int, res *CatchUpResult) error {
	peer := strings.TrimRight(strings.TrimSpace(peerURL), "/")
	if n == nil || peer == "" {
		return nil
	}
	if maxQuestions <= 0 {
		maxQuestions = 64
	}
	if maxObjects <= 0 {
		maxObjects = 512
	}

	n.mu.RLock()
	topics := make([]string, 0, len(n.replayers))
	replayers := make(map[string]module.Replayer, len(n.replayers))
	for t, r := range n.replayers {
		if strings.HasPrefix(t, "tm_nektar_") {
			continue
		}
		topics = append(topics, t)
		replayers[t] = r
	}
	n.mu.RUnlock()
	sort.Strings(topics)

	ask := n.peerLookupAsker(peer)
	for _, topic := range topics {
		r := replayers[topic]
		cursorKey := topic + "@" + peer
		n.replayWalkMu.Lock()
		cur := n.replayCursors[cursorKey]
		n.replayWalkMu.Unlock()

		ans, err := r.Replay(ctx, &module.ReplayRequest{
			Topic:        topic,
			Peer:         peer,
			Ask:          ask,
			Cursor:       cur,
			MaxQuestions: maxQuestions,
			MaxObjects:   maxObjects,
			Applied: func(aCtx context.Context, txid chainhash.Hash) (bool, error) {
				if n.oeStore != nil {
					return n.oeStore.DoesAppliedTransactionExist(aCtx, &overlay.AppliedTransaction{Txid: &txid, Topic: topic})
				}
				return false, nil
			},
		})
		if err != nil {
			if errors.Is(err, module.ErrNoReplay) {
				continue
			}
			return err
		}
		admittedSet := make(map[chainhash.Hash]bool, len(ans.Objects))
		for _, obj := range ans.Objects {
			if res != nil {
				res.Fetched++
			}
			if slices.ContainsFunc(obj.After, func(dep chainhash.Hash) bool { return !admittedSet[dep] }) {
				if res != nil {
					res.Skipped++
				}
				continue
			}
			if len(obj.BEEF) == 0 {
				continue
			}
			if _, sErr := n.submitInternal(ctx, obj.BEEF, []string{topic}, true); sErr == nil {
				admittedSet[obj.Txid] = true
				if res != nil {
					res.Admitted++
				}
			} else if errors.Is(sErr, ErrHubRefused) {
				n.poisonSkipped.Add(1)
				if res != nil {
					res.Skipped++
				}
			}
		}
		n.replayWalkMu.Lock()
		if ans.Done {
			delete(n.replayCursors, cursorKey)
		} else {
			n.replayCursors[cursorKey] = ans.Cursor
		}
		n.replayWalkMu.Unlock()
	}
	return nil
}

func (n *Node) peerLookupAsker(peer string) module.Ask {
	return func(ctx context.Context, q *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
		body, err := json.Marshal(q)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer+"/lookup", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := n.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		resp.Body.Close()
		if rErr != nil {
			return nil, rErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("peer lookup %s HTTP %d: %s", peer, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var ans lookup.LookupAnswer
		if err := json.Unmarshal(raw, &ans); err != nil {
			return nil, err
		}
		return &ans, nil
	}
}
