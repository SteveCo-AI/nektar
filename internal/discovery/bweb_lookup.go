package discovery

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	bclookup "github.com/lightwebinc/bcommon/lookup"
	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
)

// ChainPortMinter adapts Nektar's *chain.Port to bstack.ChainMinter (zero private key leakage outside internal/wallet).
type ChainPortMinter struct {
	Port *chain.Port
}

var _ bstack.ChainMinter = (*ChainPortMinter)(nil)

// NewChainPortMinter wraps port as a bstack.ChainMinter.
func NewChainPortMinter(port *chain.Port) *ChainPortMinter {
	if port == nil {
		return nil
	}
	return &ChainPortMinter{Port: port}
}

func (m *ChainPortMinter) IdentityPubHex() string {
	if m == nil || m.Port == nil {
		return ""
	}
	return m.Port.IdentityPubHex()
}

func (m *ChainPortMinter) BRC100Wallet() sdkwallet.Interface {
	if m == nil || m.Port == nil {
		return nil
	}
	return m.Port.BRC100Wallet()
}

func (m *ChainPortMinter) Tracker() chaintracker.ChainTracker {
	if m == nil || m.Port == nil {
		return nil
	}
	return m.Port.Tracker()
}

func (m *ChainPortMinter) BroadcastOutputs(ctx context.Context, outputs []*transaction.TransactionOutput, desc string, labels []string) (*transaction.Transaction, error) {
	if m == nil || m.Port == nil {
		return nil, errors.New("discovery: chain port unavailable")
	}
	tx, _, feeSats, spendSats, err := m.Port.BuildFundedTxWithMeta(ctx, outputs, desc, labels)
	if err != nil {
		return nil, err
	}
	if _, err := m.Port.Broadcast(ctx, tx, feeSats, spendSats); err != nil {
		return nil, err
	}
	return tx, nil
}

func (m *ChainPortMinter) BroadcastSpendInput(
	ctx context.Context,
	inputTx *transaction.Transaction,
	inputVout uint32,
	outputs []*transaction.TransactionOutput,
	fuelFromWallet bool,
	unlockFn func(tx *transaction.Transaction) (*script.Script, error),
	desc string,
	labels []string,
) (*transaction.Transaction, error) {
	if m == nil || m.Port == nil {
		return nil, errors.New("discovery: chain port unavailable")
	}
	res, err := m.Port.BuildCovenantSpendTx(ctx, chain.CovenantSpendRequest{
		InputTx:               inputTx,
		InputVout:             inputVout,
		Outputs:               outputs,
		UnlockingScriptLength: 108,
		FuelFromWallet:        fuelFromWallet,
		Description:           desc,
		Labels:                labels,
		BuildUnlock: func(tx *transaction.Transaction, _ []byte, _ uint64) (*script.Script, error) {
			return unlockFn(tx)
		},
	})
	if err != nil {
		return nil, err
	}
	if !res.AlreadyBroadcast {
		if _, err := m.Port.Broadcast(ctx, res.Tx, res.FeeSats, res.SpendSats); err != nil {
			return nil, err
		}
	}
	return res.Tx, nil
}

func (m *ChainPortMinter) WaitProof(ctx context.Context, txid string, wait time.Duration) (*transaction.MerklePath, uint32, error) {
	if m == nil || m.Port == nil {
		return nil, 0, errors.New("discovery: chain port unavailable")
	}
	checkOnce := func() (*transaction.MerklePath, uint32, error) {
		if tx := m.Port.Tx(txid); tx != nil && tx.MerklePath != nil {
			return tx.MerklePath, tx.MerklePath.BlockHeight, nil
		}
		mp, h, _, err := m.Port.ProofChecked(ctx, txid)
		if err == nil && mp != nil {
			return mp, h, nil
		}
		return nil, 0, nil
	}
	if mp, h, err := checkOnce(); err == nil && mp != nil {
		return mp, h, nil
	}
	if wait <= 0 {
		return nil, 0, fmt.Errorf("%w: %s", bstack.ErrTxPending, txid)
	}
	deadline := time.Now().Add(wait)
	poll := 250 * time.Millisecond
	for time.Now().Before(deadline) {
		t := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, 0, ctx.Err()
		case <-t.C:
		}
		if mp, h, err := checkOnce(); err == nil && mp != nil {
			return mp, h, nil
		}
		if poll < 3*time.Second {
			poll *= 2
		}
	}
	return nil, 0, fmt.Errorf("%w: %s", bstack.ErrTxPending, txid)
}

func (m *ChainPortMinter) InternalizeBRC29(ctx context.Context, beef []byte, outputIndex uint32, prefix, suffix, senderPubHex, desc string) (uint64, error) {
	if m == nil || m.Port == nil {
		return 0, errors.New("discovery: chain port unavailable")
	}
	return m.Port.InternalizeBRC29(ctx, beef, outputIndex, prefix, suffix, senderPubHex, desc, []string{"bweb", "hosting-settle"})
}

// SetLocalOverlayLookup registers a co-hosted local Hub overlay lookup callback used
// by LookupOverlayOutputs whenever no remote overlay hosts are configured.
func (s *Service) SetLocalOverlayLookup(fn bstack.OverlayLookupFunc) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.localOverlayLookup = fn
	s.mu.Unlock()
}

// LookupOverlayOutputs queries a named lookup service (e.g. "ls_bweb" or "ls_bstore") across active
// overlay hosts (bare-origin POST /lookup, honoring BRC-104/105 termsroute automatically if priced).
func (s *Service) LookupOverlayOutputs(ctx context.Context, hosts []string, service string, query any) ([]bstack.OverlayOutput, error) {
	if s == nil {
		return nil, errors.New("discovery: nil service")
	}
	if len(hosts) == 0 {
		hosts = s.ActiveHosts()
	}
	hosts = normalizeHosts(hosts)
	if len(hosts) == 0 {
		s.mu.RLock()
		localFn := s.localOverlayLookup
		s.mu.RUnlock()
		if localFn != nil {
			return localFn(ctx, service, query)
		}
		return nil, errors.New("discovery: no active overlay hosts configured")
	}
	body, err := json.Marshal(bclookup.Question{
		Service: service,
		Query:   query,
	})
	if err != nil {
		return nil, err
	}

	var lastErr error
	for _, hu := range hosts {
		resp, err := s.PostLookupWithTermsRoute(ctx, hu, "lookup:"+service, body)
		if err != nil {
			lastErr = err
			continue
		}
		raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if rErr != nil {
			lastErr = rErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("overlay %s %s HTTP %d: %s", hu, service, resp.StatusCode, strings.TrimSpace(string(raw)))
			continue
		}
		var ans bclookup.Answer
		if err := json.Unmarshal(raw, &ans); err != nil {
			lastErr = fmt.Errorf("overlay %s %s decode: %w", hu, service, err)
			continue
		}
		if ans.Type != "" && ans.Type != bclookup.TypeOutputList {
			lastErr = fmt.Errorf("overlay %s %s: %w (%q)", hu, service, bclookup.ErrNotOutputList, ans.Type)
			continue
		}
		out := make([]bstack.OverlayOutput, len(ans.Outputs))
		for i, o := range ans.Outputs {
			out[i] = bstack.OverlayOutput{
				Beef:        o.Beef,
				OutputIndex: o.OutputIndex,
				Context:     o.Context,
			}
		}
		return out, nil
	}
	if lastErr == nil {
		lastErr = errors.New("discovery: no overlay host answered lookup")
	}
	return nil, lastErr
}

// VerifiedBwebSite holds an SPV-verified bws\x01 site token read from ls_bweb.
type VerifiedBwebSite struct {
	Site   *siterec.Site
	Tx     *transaction.Transaction
	TxID   string
	Height uint32
}

// VerifiedBwebAd holds an SPV-verified live bwa\x01 serving advertisement read from ls_bweb.
type VerifiedBwebAd struct {
	Ad     *siterec.Advertisement
	Tx     *transaction.Transaction
	TxID   [32]byte
	Vout   uint32
	Height uint32
}

// VerifiedBwebTerms holds an SPV-verified bwt\x01 hosting terms transaction read from ls_bweb.
type VerifiedBwebTerms struct {
	Terms     *siterec.Terms
	Tx        *transaction.Transaction
	TermsVout uint32
	Height    uint32
}

// LookupBwebSite queries ls_bweb `kind: "site"` and SPV-verifies each returned bws\x01 token
// against this node's own headers (bweb/docs/check.md §3). Returns nil, nil if no proven token exists.
func (s *Service) LookupBwebSite(ctx context.Context, hosts []string, siteID [32]byte) (*VerifiedBwebSite, error) {
	tracker := s.chainTracker()
	if tracker == nil {
		return nil, errors.New("bweb lookup: header tracker unavailable")
	}
	outs, err := s.LookupOverlayOutputs(ctx, hosts, siterec.LookupService, map[string]string{
		"kind": "site",
		"site": hex.EncodeToString(siteID[:]),
	})
	if err != nil {
		return nil, err
	}
	var best *VerifiedBwebSite
	for _, o := range outs {
		tx, err := chaintoken.Stored(o.Beef, siterec.DefaultMaxBEEF)
		if err != nil {
			continue
		}
		ok, err := chaintoken.MinedCheck(ctx, tx, tracker)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		rec, _, err := siterec.ReadSite(tx)
		if err != nil || rec.Site != siteID {
			continue
		}
		if best == nil || rec.Seq > best.Site.Seq {
			best = &VerifiedBwebSite{
				Site:   rec,
				Tx:     tx,
				TxID:   tx.TxID().String(),
				Height: tx.MerklePath.BlockHeight,
			}
		}
	}
	return best, nil
}

// LookupBwebSitesByHost queries ls_bweb `kind: "host"` and SPV-verifies every public site claiming hostName.
func (s *Service) LookupBwebSitesByHost(ctx context.Context, hosts []string, hostName string) ([]*VerifiedBwebSite, error) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostName), "."))
	if !siterec.ValidHost(h) {
		return nil, nil
	}
	outs, err := s.LookupOverlayOutputs(ctx, hosts, siterec.LookupService, map[string]string{
		"kind": "host",
		"host": h,
	})
	if err != nil {
		return nil, err
	}
	return s.VerifyBwebSitesByHostOutputs(ctx, h, outs)
}

// VerifyBwebSitesByHostOutputs SPV-verifies ls_bweb `kind: "host"` outputs against this node's ChainTracker.
func (s *Service) VerifyBwebSitesByHostOutputs(ctx context.Context, hostName string, outs []bstack.OverlayOutput) ([]*VerifiedBwebSite, error) {
	tracker := s.chainTracker()
	if tracker == nil {
		return nil, errors.New("bweb lookup: header tracker unavailable")
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostName), "."))
	if !siterec.ValidHost(h) {
		return nil, nil
	}
	bestBySite := make(map[[32]byte]*VerifiedBwebSite)
	for _, o := range outs {
		tx, err := chaintoken.Stored(o.Beef, siterec.DefaultMaxBEEF)
		if err != nil {
			continue
		}
		ok, err := chaintoken.MinedCheck(ctx, tx, tracker)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		rec, _, err := siterec.ReadSite(tx)
		if err != nil || !rec.Public {
			continue
		}
		matchesHost := false
		for _, cand := range rec.Hosts {
			if strings.EqualFold(cand, h) {
				matchesHost = true
				break
			}
		}
		if !matchesHost {
			continue
		}
		if prev, exists := bestBySite[rec.Site]; !exists || rec.Seq > prev.Site.Seq {
			bestBySite[rec.Site] = &VerifiedBwebSite{
				Site:   rec,
				Tx:     tx,
				TxID:   tx.TxID().String(),
				Height: tx.MerklePath.BlockHeight,
			}
		}
	}
	out := make([]*VerifiedBwebSite, 0, len(bestBySite))
	for _, v := range bestBySite {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Height != out[j].Height {
			return out[i].Height < out[j].Height
		}
		return out[i].TxID < out[j].TxID
	})
	return out, nil
}

// LookupBwebAds queries ls_bweb `kind: "ads"`, SPV-verifies each bwa\x01 advertisement against headers,
// filters expired ads, keeps one ad per host (latest expiry, tie earlier block, tie lower txid),
// and ranks by (block height, txid, vout) per bweb/docs/check.md §2–3.
func (s *Service) LookupBwebAds(ctx context.Context, hosts []string, siteID [32]byte) ([]VerifiedBwebAd, error) {
	tracker := s.chainTracker()
	if tracker == nil {
		return nil, errors.New("bweb lookup: header tracker unavailable")
	}
	outs, err := s.LookupOverlayOutputs(ctx, hosts, siterec.LookupService, map[string]string{
		"kind": "ads",
		"site": hex.EncodeToString(siteID[:]),
	})
	if err != nil {
		return nil, err
	}
	nowUnix := uint64(time.Now().Unix())
	bestByHost := make(map[string]VerifiedBwebAd)
	for _, o := range outs {
		tx, err := chaintoken.Stored(o.Beef, siterec.DefaultMaxBEEF)
		if err != nil {
			continue
		}
		ok, err := chaintoken.MinedCheck(ctx, tx, tracker)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		ad, err := siterec.ReadAd(tx, o.OutputIndex)
		if err != nil || ad.Site != siteID || ad.Expiry <= nowUnix {
			continue
		}
		cand := VerifiedBwebAd{
			Ad:     ad,
			Tx:     tx,
			TxID:   [32]byte(*tx.TxID()),
			Vout:   o.OutputIndex,
			Height: tx.MerklePath.BlockHeight,
		}
		hk := hex.EncodeToString(ad.Host)
		if prev, exists := bestByHost[hk]; !exists ||
			ad.Expiry > prev.Ad.Expiry ||
			(ad.Expiry == prev.Ad.Expiry && (cand.Height < prev.Height ||
				(cand.Height == prev.Height && bytes.Compare(cand.TxID[:], prev.TxID[:]) < 0))) {
			bestByHost[hk] = cand
		}
	}
	ranked := make([]VerifiedBwebAd, 0, len(bestByHost))
	for _, v := range bestByHost {
		ranked = append(ranked, v)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Height != ranked[j].Height {
			return ranked[i].Height < ranked[j].Height
		}
		if cmp := bytes.Compare(ranked[i].TxID[:], ranked[j].TxID[:]); cmp != 0 {
			return cmp < 0
		}
		return ranked[i].Vout < ranked[j].Vout
	})
	return ranked, nil
}

// LookupBwebTerms queries ls_bweb `kind: "terms"` and SPV-verifies each open bwt\x01 race.
func (s *Service) LookupBwebTerms(ctx context.Context, hosts []string, siteID [32]byte) ([]VerifiedBwebTerms, error) {
	tracker := s.chainTracker()
	if tracker == nil {
		return nil, errors.New("bweb lookup: header tracker unavailable")
	}
	outs, err := s.LookupOverlayOutputs(ctx, hosts, siterec.LookupService, map[string]string{
		"kind": "terms",
		"site": hex.EncodeToString(siteID[:]),
	})
	if err != nil {
		return nil, err
	}
	var out []VerifiedBwebTerms
	seen := make(map[string]bool)
	for _, o := range outs {
		tx, err := chaintoken.Stored(o.Beef, siterec.DefaultMaxBEEF)
		if err != nil {
			continue
		}
		txidStr := tx.TxID().String()
		if seen[txidStr] {
			continue
		}
		ok, err := chaintoken.MinedCheck(ctx, tx, tracker)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		tRec, tvout, err := siterec.ReadTerms(tx)
		if err != nil || tRec.Site != siteID {
			continue
		}
		seen[txidStr] = true
		out = append(out, VerifiedBwebTerms{
			Terms:     tRec,
			Tx:        tx,
			TermsVout: tvout,
			Height:    tx.MerklePath.BlockHeight,
		})
	}
	return out, nil
}

func (s *Service) chainTracker() chaintracker.ChainTracker {
	if s == nil || s.mem == nil || s.mem.Chain() == nil {
		return nil
	}
	return s.mem.Chain().Tracker()
}
