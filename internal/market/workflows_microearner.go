package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/distill"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	DefaultMicroEarnerFloatSats uint64 = 2000
	DefaultMicroEarnerMaxTasks         = 4
	MicroEarnerObjectKeyDefault        = "default"
	microEarnerStateKVKey              = "micro_earner_state_v1"
)

// MicroEarnerInput configures a zero-sat background earning pass.
type MicroEarnerInput struct {
	TargetFloatSats uint64   `json:"targetFloatSats,omitempty"`
	MaxTasks        int      `json:"maxTasks,omitempty"`
	HubURLs         []string `json:"hubUrls,omitempty"`
	AllowDesktop    bool     `json:"allowDesktop,omitempty"`
}

// MicroEarnerState tracks durable zero-sat float earning status.
type MicroEarnerState struct {
	Enabled           bool   `json:"enabled"`
	Status            string `json:"status"` // funded_idle | earning | disabled | error
	TargetFloatSats   uint64 `json:"targetFloatSats"`
	BalanceSats       uint64 `json:"balanceSats"`
	EarnedSatsTotal   uint64 `json:"earnedSatsTotal"`
	TasksCompleted    int64  `json:"tasksCompleted"`
	BountiesSubmitted int64  `json:"bountiesSubmitted"`
	LastRunAt         int64  `json:"lastRunAt"`
	LastError         string `json:"lastError,omitempty"`
}

// MicroEarnerToggleInput enables or disables background MicroEarner.
type MicroEarnerToggleInput struct {
	Enabled         bool   `json:"enabled"`
	TargetFloatSats uint64 `json:"targetFloatSats,omitempty"`
}

type microEarnerSession struct {
	st        *MicroEarnerState
	hc        *http.Client
	addr      string
	workerPub string
	target    uint64
	maxTasks  int
	bal       uint64
	completed int
}

// RunMicroEarnerCycle runs one bounded 0-sat cold-start earning cycle across active Hubs:
//   - Track A: verifies & submits 0-sat Hub work bounties (header_witness_audit / spv_pack_audit)
//   - Track B: submits local PII-clean distilled facts to Hub-sponsored 0-sat knowledge bounties
//
// Immediately SPV-imports returned AtomicBEEF into the local wallet and parks at funded_idle once
// SpendableSats >= targetFloatSats.
func (e *Engine) RunMicroEarnerCycle(ctx context.Context, in MicroEarnerInput) (*MicroEarnerState, error) {
	target := in.TargetFloatSats
	if target == 0 {
		target = DefaultMicroEarnerFloatSats
	}
	maxTasks := in.MaxTasks
	if maxTasks <= 0 {
		maxTasks = DefaultMicroEarnerMaxTasks
	}
	st := &MicroEarnerState{
		Enabled:         true,
		TargetFloatSats: target,
		LastRunAt:       time.Now().Unix(),
	}
	if e == nil || e.mem == nil || e.mem.Chain() == nil {
		st.Status = "error"
		st.LastError = "chain port unavailable"
		return st, errors.New(st.LastError)
	}
	if done, err := e.precheckMicroEarner(in, st, target); done || err != nil { //nolint:contextcheck // external non-ctx dependency
		return st, err
	}

	hubs := e.resolveMicroEarnerHubs(in.HubURLs) //nolint:contextcheck // external non-ctx dependency
	if len(hubs) == 0 {
		st.Status = "earning"
		st.LastError = "no active hub configured"
		return st, e.saveMicroEarnerState(st) //nolint:contextcheck // external non-ctx dependency
	}

	addr, err := e.mem.Chain().FundAddress()
	if err != nil || strings.TrimSpace(addr) == "" {
		st.Status = "error"
		st.LastError = fmt.Sprintf("fund address: %v", err)
		return st, err
	}
	netName := e.mem.Chain().Network()
	sess := &microEarnerSession{
		st:        st,
		hc:        core.SafeHTTPClientForNetwork(netName, 15*time.Second),
		addr:      addr,
		workerPub: e.salePubHex(),
		target:    target,
		maxTasks:  maxTasks,
		bal:       st.BalanceSats,
	}

	for _, rawHub := range hubs {
		if sess.bal >= sess.target || sess.completed >= sess.maxTasks {
			break
		}
		hubURL := strings.TrimRight(strings.TrimSpace(rawHub), "/")
		if hubURL == "" {
			continue
		}
		if _, vErr := core.ValidateOutboundURL(hubURL, core.SafeHTTPOpts{
			AllowPrivate: netName == "memory" || netName == "regtest" || netName == "",
			RequireHTTPS: netName == "main",
		}); vErr != nil {
			continue
		}
		e.runHubWorkBounties(ctx, sess, hubURL)
		if sess.bal < sess.target && sess.completed < sess.maxTasks {
			e.runHubSponsoredBounties(ctx, sess, hubURL)
		}
	}

	st.BalanceSats = e.mem.Chain().BalanceSats() //nolint:contextcheck // external non-ctx dependency
	if st.BalanceSats >= target {
		st.Status = "funded_idle"
	} else {
		st.Status = "earning"
	}
	return st, e.saveMicroEarnerState(st) //nolint:contextcheck // external non-ctx dependency
}

func (e *Engine) precheckMicroEarner(in MicroEarnerInput, st *MicroEarnerState, target uint64) (bool, error) {
	if e.mem.DB() != nil {
		var saved MicroEarnerState
		if ok, _ := e.mem.DB().GetJSON(microEarnerStateKVKey, &saved); ok {
			st.EarnedSatsTotal = saved.EarnedSatsTotal
			st.TasksCompleted = saved.TasksCompleted
			st.BountiesSubmitted = saved.BountiesSubmitted
			if !saved.Enabled && saved.LastRunAt > 0 {
				st.Enabled = false
				st.Status = "disabled"
				st.BalanceSats = e.mem.Chain().BalanceSats()
				return true, nil
			}
		}
	}
	if !in.AllowDesktop && e.mem.Chain().WalletMode() == "client" {
		st.Status = "disabled"
		st.BalanceSats = e.mem.Chain().BalanceSats()
		return true, nil
	}
	st.BalanceSats = e.mem.Chain().BalanceSats()
	if st.BalanceSats >= target {
		st.Status = "funded_idle"
		return true, e.saveMicroEarnerState(st)
	}
	return false, nil
}

func (e *Engine) saveMicroEarnerState(st *MicroEarnerState) error {
	if e.mem.DB() == nil {
		return nil
	}
	return e.mem.DB().SetJSON(microEarnerStateKVKey, st)
}

func (e *Engine) resolveMicroEarnerHubs(override []string) []string {
	if len(override) > 0 {
		return override
	}
	if br := e.getBroker(); br != nil && br.Discovery() != nil {
		return br.Discovery().ActiveHosts()
	}
	return nil
}

func (e *Engine) runHubWorkBounties(ctx context.Context, sess *microEarnerSession, hubURL string) {
	tasks, tErr := fetchHubWorkTasks(ctx, sess.hc, hubURL)
	if tErr != nil {
		return
	}
	for _, task := range tasks {
		if sess.bal >= sess.target || sess.completed >= sess.maxTasks {
			break
		}
		digest, count, dErr := hub.ComputeWorkAuditDigest(task.TaskID, task.Kind, task.ChallengeHex, task.Payload)
		if dErr != nil {
			continue
		}
		wSub := hub.WorkSubmission{
			TaskID:        task.TaskID,
			WorkerPub:     sess.workerPub,
			WorkerAddress: sess.addr,
			AuditDigest:   digest,
			VerifiedCount: count,
			TS:            time.Now().Unix(),
		}
		sig, sErr := bstack.SignArtifactWithSigner(e.signer, wSub.Signable())
		if sErr != nil {
			continue
		}
		wSub.Sig = sig
		payout, pErr := submitHubWorkTask(ctx, sess.hc, hubURL, wSub)
		if pErr != nil || payout == nil || !payout.Accepted {
			continue
		}
		e.creditMicroEarnerPayout(ctx, sess, payout.BEEFHex, payout.RewardSats, store.EconomicsEventRow{
			Kind:      "work_earn",
			SatsDelta: int64(payout.RewardSats),
			DealID:    task.TaskID,
			Provider:  hubURL,
			CreatedAt: time.Now().Unix(),
		})
		sess.st.TasksCompleted++
	}
}

func (e *Engine) runHubSponsoredBounties(ctx context.Context, sess *microEarnerSession, hubURL string) {
	bounties, bErr := fetchHubBounties(ctx, sess.hc, hubURL)
	if bErr != nil {
		return
	}
	for _, b := range bounties {
		if !b.Sponsored || !b.Active || b.Filled >= b.MaxFills || sess.bal >= sess.target || sess.completed >= sess.maxTasks {
			continue
		}
		payout, sErr := e.submitSponsoredDistilledBounty(ctx, sess.hc, hubURL, b, sess.addr, sess.workerPub)
		if sErr != nil || payout == nil || !payout.Accepted {
			continue
		}
		e.creditMicroEarnerPayout(ctx, sess, payout.BEEFHex, payout.RewardSats, store.EconomicsEventRow{
			Kind:      "bounty_earn",
			SatsDelta: int64(payout.RewardSats),
			Shard:     payout.Shard,
			DealID:    b.ID,
			Provider:  hubURL,
			CreatedAt: time.Now().Unix(),
		})
		sess.st.BountiesSubmitted++
	}
}

func (e *Engine) creditMicroEarnerPayout(ctx context.Context, sess *microEarnerSession, beefHex string, rewardSats uint64, ev store.EconomicsEventRow) {
	if beefHex != "" {
		if beefBytes, hErr := hex.DecodeString(beefHex); hErr == nil && len(beefBytes) > 0 {
			if _, impErr := e.mem.Chain().ImportBEEF(ctx, beefBytes); impErr != nil {
				log.Printf("market: micro-earner import payout BEEF %s: %v", ev.DealID, impErr)
			}
		}
	}
	sess.completed++
	sess.st.EarnedSatsTotal += rewardSats
	if e.mem.DB() != nil {
		if err := e.mem.DB().RecordEconomicsEvent(ev); err != nil { //nolint:contextcheck // external non-ctx dependency
			log.Printf("market: micro-earner record economics event %s: %v", ev.DealID, err)
		}
	}
	sess.bal = e.mem.Chain().BalanceSats() //nolint:contextcheck // external non-ctx dependency
	if sess.bal < sess.st.BalanceSats+rewardSats {
		sess.bal += rewardSats
	}
}

func (e *Engine) submitSponsoredDistilledBounty(
	ctx context.Context,
	hc *http.Client,
	hubURL string,
	b hub.Bounty,
	sellerAddr string,
	sellerPub string,
) (*hub.BountyPayoutResult, error) {
	if e.mem == nil || e.mem.DB() == nil {
		return nil, errors.New("memory unavailable")
	}
	candShards := e.candidateSponsoredBountyShards(b.Domain) //nolint:contextcheck // external non-ctx dependency
	provPub, err := e.mem.Chain().SigningPubKey(ctx)
	if err != nil {
		return nil, err
	}
	provPubHex := hex.EncodeToString(provPub.Compressed())

	for _, sh := range candShards {
		frags, fErr := e.mem.DB().ListFragments(sh) //nolint:contextcheck // external non-ctx dependency
		if fErr != nil {
			continue
		}
		for _, frag := range slices.Backward(frags) {
			sub, ok := e.buildSignedSponsoredBountySub(ctx, frag, b.ID, sellerPub, provPubHex, sellerAddr)
			if !ok {
				continue
			}
			if out := postSponsoredBountySub(ctx, hc, hubURL, sub); out != nil {
				return out, nil
			}
		}
	}
	return nil, errors.New("no eligible distilled fragment for sponsored bounty")
}

func (e *Engine) candidateSponsoredBountyShards(domain string) []string {
	candShards := []string{"market-" + strings.ToLower(strings.TrimSpace(domain))}
	if all, err := e.mem.DB().ListShards(); err == nil {
		for _, sh := range all {
			if strings.HasPrefix(sh, "market-") && sh != candShards[0] {
				candShards = append(candShards, sh)
			}
		}
	}
	return candShards
}

func (e *Engine) buildSignedSponsoredBountySub(
	ctx context.Context,
	f store.FragmentRecord,
	bountyID, sellerPub, provPubHex, sellerAddr string,
) (hub.BountySubmission, bool) {
	if f.Forgotten || !f.Distilled || !f.Public || f.Level > 0 || f.BorgGroup != "" || len(f.Data) < 12 {
		return hub.BountySubmission{}, false
	}
	txt := string(f.Data)
	if sr := distill.Scrub(txt); sr.Verdict == distill.ScrubBlocked || sr.Verdict == distill.ScrubDroppedLowSignal {
		return hub.BountySubmission{}, false
	}
	hdp := strings.ToLower(strings.TrimSpace(f.HDP))
	sub := hub.BountySubmission{
		BountyID:       bountyID,
		SellerPub:      sellerPub,
		ProvenancePub:  provPubHex,
		SellerAddress:  sellerAddr,
		Shard:          f.Shard,
		Seq:            f.Seq,
		HDP:            hdp,
		MPERoot:        f.MPERoot,
		ContentSHA256:  f.ContentSHA256,
		CommitHash:     f.CommitHash,
		TransitionHash: f.TransitionHash,
		Text:           txt,
		ProvenanceHex:  hex.EncodeToString(f.Provenance),
		TS:             time.Now().Unix(),
	}
	signable := sub.Signable(hdp)
	sig, sErr := bstack.SignArtifactWithSigner(e.signer, signable)
	if sErr != nil {
		return hub.BountySubmission{}, false
	}
	sub.Sig = sig
	ownerDigest, cErr := signable.OwnerSigDigest()
	if cErr != nil {
		return hub.BountySubmission{}, false
	}
	oSig, oErr := e.mem.Chain().SignDigest(ctx, ownerDigest)
	if oErr != nil {
		return hub.BountySubmission{}, false
	}
	sub.OwnerSig = hex.EncodeToString(oSig)
	return sub, true
}

func postSponsoredBountySub(ctx context.Context, hc *http.Client, hubURL string, sub hub.BountySubmission) *hub.BountyPayoutResult {
	body, _ := json.Marshal(sub)
	req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/bounties/submit", bytes.NewReader(body))
	if rErr != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, dErr := hc.Do(req)
	if dErr != nil {
		return nil
	}
	defer resp.Body.Close()
	var out hub.BountyPayoutResult
	decErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out)
	if resp.StatusCode == http.StatusOK && decErr == nil && out.Accepted {
		return &out
	}
	return nil
}

func fetchHubWorkTasks(ctx context.Context, hc *http.Client, hubURL string) ([]hub.WorkTask, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/work-bounties", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("work-bounties HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Tasks []hub.WorkTask `json:"tasks"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Tasks, nil
}

func submitHubWorkTask(ctx context.Context, hc *http.Client, hubURL string, sub hub.WorkSubmission) (*hub.WorkPayoutResult, error) {
	body, _ := json.Marshal(sub)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/work-bounties/submit", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("work-bounties submit HTTP %d", resp.StatusCode)
	}
	var out hub.WorkPayoutResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func fetchHubBounties(ctx context.Context, hc *http.Client, hubURL string) ([]hub.Bounty, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hubURL+"/bounties", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bounties HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Bounties []hub.Bounty `json:"bounties"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.Bounties, nil
}

// LoadMicroEarnerState returns the latest persisted MicroEarner state for dashboard & CLI inspection.
func LoadMicroEarnerState(mem *memory.Service) MicroEarnerState {
	st := MicroEarnerState{
		Enabled:         true,
		Status:          "earning",
		TargetFloatSats: DefaultMicroEarnerFloatSats,
	}
	if mem == nil {
		return st
	}
	if mem.DB() != nil {
		_, _ = mem.DB().GetJSON(microEarnerStateKVKey, &st)
		if st.TargetFloatSats == 0 {
			st.TargetFloatSats = DefaultMicroEarnerFloatSats
		}
	}
	if mem.Chain() != nil {
		st.BalanceSats = mem.Chain().BalanceSats()
		switch {
		case !st.Enabled:
			st.Status = "disabled"
		case st.BalanceSats >= st.TargetFloatSats:
			st.Status = "funded_idle"
		case st.Status == "":
			st.Status = "earning"
		}
	}
	return st
}

// SetMicroEarnerEnabled toggles autonomous zero-sat MicroEarner persistence.
func SetMicroEarnerEnabled(mem *memory.Service, enabled bool, targetFloatSats uint64) MicroEarnerState {
	st := LoadMicroEarnerState(mem)
	st.Enabled = enabled
	if targetFloatSats > 0 {
		st.TargetFloatSats = targetFloatSats
	}
	switch {
	case !enabled:
		st.Status = "disabled"
	case st.BalanceSats >= st.TargetFloatSats:
		st.Status = "funded_idle"
	default:
		st.Status = "earning"
	}
	st.LastRunAt = time.Now().Unix()
	if mem != nil && mem.DB() != nil {
		if err := mem.DB().SetJSON(microEarnerStateKVKey, st); err != nil {
			log.Printf("market: persist micro-earner enabled state: %v", err)
		}
	}
	return st
}
