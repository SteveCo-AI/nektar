package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // green | amber | red
	Detail string `json:"detail"`
}

type doctorWalletSummary struct {
	addr             string
	spendable        uint64
	confirmed        uint64
	unproven         uint64
	spendableCount   int
	provenFuel       int
	unprovenFuel     int
	maxUnprovenDepth int
}

func doctorWalletCheck(ws doctorWalletSummary, balErr error) (DoctorCheck, string) {
	switch {
	case balErr != nil:
		return DoctorCheck{Name: "wallet", Status: "red", Detail: fmt.Sprintf("wallet balance query failed: %v", balErr)}, ""
	case ws.spendable > 0 && ws.spendableCount >= 2:
		st := "green"
		detail := fmt.Sprintf("%d sats (%d confirmed / %d unproven) across %d UTXO(s); fuel=%d proven/%d unproven; maxUnprovenDepth=%d (%s)",
			ws.spendable, ws.confirmed, ws.unproven, ws.spendableCount, ws.provenFuel, ws.unprovenFuel, ws.maxUnprovenDepth, ws.addr)
		if ws.maxUnprovenDepth >= 15 {
			st = "amber"
			detail += " — unproven chain depth at cap; waiting for block confirmation"
		}
		return DoctorCheck{Name: "wallet", Status: st, Detail: detail}, ""
	case ws.spendable > 0:
		return DoctorCheck{
			Name:   "wallet",
			Status: "amber",
			Detail: fmt.Sprintf("%d sats (%d confirmed / %d unproven) on %d UTXO(s) — fuel=%d proven/%d unproven", ws.spendable, ws.confirmed, ws.unproven, ws.spendableCount, ws.provenFuel, ws.unprovenFuel),
		}, ""
	default:
		return DoctorCheck{Name: "wallet", Status: "amber", Detail: fmt.Sprintf("0 sats at %s", ws.addr)},
			"Fund wallet via 1-click Testnet Faucet or `nektar serve` dashboard"
	}
}

func doctorDesktopCheck(walletMode string, desktopProbe nwallet.DesktopProbeStatus, spendableSats uint64) (DoctorCheck, string) {
	switch {
	case walletMode == "client" && desktopProbe.Available:
		return DoctorCheck{
			Name:   "bsv_desktop",
			Status: "green",
			Detail: fmt.Sprintf("direct BSV Desktop BRC-100 custody active on %s (%s) — zero spending keys in Nektar", desktopProbe.WireURL, desktopProbe.Network),
		}, ""
	case walletMode == "client":
		return DoctorCheck{
			Name:   "bsv_desktop",
			Status: "red",
			Detail: fmt.Sprintf("client custody mode configured but BSV Desktop not reachable on %s", desktopProbe.WireURL),
		}, "Open and unlock BSV Desktop / Metanet Desktop on 127.0.0.1:3321"
	case desktopProbe.Available:
		next := ""
		if spendableSats == 0 {
			next = "Fund from BSV Desktop in 1 click: `nektar wallet fund --from-desktop --sats 25000` (or restart with `nektar up --wallet client`)"
		}
		return DoctorCheck{
			Name:   "bsv_desktop",
			Status: "green",
			Detail: fmt.Sprintf("BSV Desktop detected on %s (%s) — 1-click BRC-29 bridge ready (`nektar wallet fund --from-desktop --sats 25000` | `sweep --to-desktop`, or `--wallet client` for direct custody)", desktopProbe.WireURL, desktopProbe.Network),
		}, next
	default:
		return DoctorCheck{
			Name:   "bsv_desktop",
			Status: "green",
			Detail: "embedded full BRC-100 wallet active (BSV Desktop not detected on 127.0.0.1:3321)",
		}, ""
	}
}

func (tb *Toolbox) doctorWorkflowsCheck() (DoctorCheck, bool) {
	workflowsAttached := tb.broker != nil && tb.broker.WorkflowClient() != nil && tb.broker.WorkflowClient().IsRunning() && tb.isWorkflowAlive()
	switch {
	case tb.mem.Chain().Network() == "memory":
		return DoctorCheck{Name: "workflows", Status: "green", Detail: "memory network — embedded go-workflows SQLite execution active"}, workflowsAttached
	case workflowsAttached:
		return DoctorCheck{Name: "workflows", Status: "green", Detail: "embedded pure-Go go-workflows SQLite WAL active (zero sidecar)"}, workflowsAttached
	default:
		return DoctorCheck{Name: "workflows", Status: "amber", Detail: "embedded go-workflows worker not started yet"}, workflowsAttached
	}
}

func (tb *Toolbox) doctorPolicyCheck() (DoctorCheck, string) {
	policies, _ := tb.mem.DB().ListOperatorPolicies() //nolint:contextcheck // store.DB has no ctx
	activePols := 0
	for _, p := range policies {
		if p.Active {
			activePols++
		}
	}
	switch {
	case tb.mkt != nil && tb.mkt.Policy().TamperedPoliciesCount() > 0:
		return DoctorCheck{
			Name:   "policy",
			Status: "red",
			Detail: fmt.Sprintf("%d active operator policy row(s) rejected for hash/signature tamper (fail-closed)", tb.mkt.Policy().TamperedPoliciesCount()),
		}, ""
	case activePols > 0:
		return DoctorCheck{Name: "policy", Status: "green", Detail: fmt.Sprintf("%d active operator market policy(ies)", activePols)}, ""
	default:
		return DoctorCheck{Name: "policy", Status: "amber", Detail: "no market policy approved yet (trades will pause for approval)"},
			"Run `nektar policy approve --preset both` to enable autonomous buying & selling"
	}
}

func doctorMatcherCheck(mm market.MatcherMetrics) DoctorCheck {
	st := "green"
	ep, model := "", ""
	if mm.ClientHealth != nil {
		ep = mm.ClientHealth.Endpoint
		model = mm.ClientHealth.Model
	}
	detail := fmt.Sprintf("provider=openweight endpoint=%s model=%s mode=%s requests=%d rejections=%d escalations=%d fallbacks=%d inputTokens=%d",
		ep, model, mm.DefaultMode, mm.Requests, mm.Rejections, mm.Escalations, mm.Fallbacks, mm.InputTokens)
	if mm.ClientHealth != nil && mm.ClientHealth.CircuitOpen {
		st = "amber"
		detail += " (circuit breaker open)"
	}
	return DoctorCheck{Name: "jev_matcher", Status: st, Detail: detail}
}

func (tb *Toolbox) doctorNetworkChecks() ([]DoctorCheck, []string, []discovery.WithholdingWarning) {
	var checks []DoctorCheck
	var nextSteps []string
	var hosts []string
	var peers []discovery.PeerInfo
	if tb.disc != nil {
		hosts = tb.disc.ActiveHosts() //nolint:contextcheck // ActiveHosts has no ctx
		peers = tb.disc.Peers()
	}
	if len(hosts) > 0 {
		checks = append(checks, DoctorCheck{Name: "network", Status: "green", Detail: fmt.Sprintf("%d active hub host(s), %d verified peer(s)", len(hosts), len(peers))})
	} else {
		checks = append(checks, DoctorCheck{Name: "network", Status: "amber", Detail: "single-player mode (no hub hosts configured)"})
		nextSteps = append(nextSteps, "Start a local Hub (`nektar serve --hub`) or join a Hub in Dashboard -> Network")
	}
	if tb.broker != nil {
		liq := tb.broker.LiquidityMetrics() //nolint:contextcheck // LiquidityMetrics has no ctx
		checks = append(checks, DoctorCheck{
			Name:   "market_stream",
			Status: "green",
			Detail: fmt.Sprintf("sseWakes=%v pollWakes=%v bboxWakes=%v", liq["sseWakes"], liq["pollWakes"], liq["bboxWakes"]),
		})
		if mm := tb.broker.MatcherMetrics(); mm.Enabled {
			checks = append(checks, doctorMatcherCheck(mm))
		}
	}
	var withholdings []discovery.WithholdingWarning
	if tb.disc != nil {
		withholdings = tb.disc.Withholdings()
		if len(withholdings) > 0 {
			checks = append(checks, DoctorCheck{
				Name:   "host_integrity",
				Status: "amber",
				Detail: fmt.Sprintf("%d host withholding event(s) detected across directory quorum", len(withholdings)),
			})
		}
	}
	return checks, nextSteps, withholdings
}

func (tb *Toolbox) doctorShardIntegrityCheck() (DoctorCheck, bool) {
	reports, iErr := tb.mem.VerifyAllShardsIntegrity() //nolint:contextcheck // VerifyAllShardsIntegrity has no ctx
	if iErr != nil {
		return DoctorCheck{}, false
	}
	for _, r := range reports {
		if !r.OK {
			return DoctorCheck{
				Name:   "shard_integrity",
				Status: "red",
				Detail: fmt.Sprintf("shard %s broken at seq %d: %s", r.Shard, r.BrokenSeq, r.Reason),
			}, true
		}
	}
	return DoctorCheck{
		Name:   "shard_integrity",
		Status: "green",
		Detail: fmt.Sprintf("%d user shard(s) hash-chain verified", len(reports)),
	}, true
}

func (tb *Toolbox) doctorIntegrityAndBooksChecks() []DoctorCheck {
	var checks []DoctorCheck
	if chk, ok := tb.doctorShardIntegrityCheck(); ok {
		checks = append(checks, chk)
	}
	if openOb, overdueOb, oErr := tb.mem.DB().CountObligations(); oErr == nil { //nolint:contextcheck // store.DB has no ctx
		st := "green"
		if overdueOb > 0 {
			st = "amber"
		}
		checks = append(checks, DoctorCheck{
			Name:   "obligations",
			Status: st,
			Detail: fmt.Sprintf("open=%d overdue=%d surviving commercial obligations", openOb, overdueOb),
		})
	}
	if bookRep, bErr := market.ReconcileBooks(tb.mem.DB(), tb.mem.Chain().SpendGuard(), time.Now()); bErr == nil { //nolint:contextcheck // ReconcileBooks has no ctx
		st := "green"
		detail := fmt.Sprintf("buyerDeals=%d (%d sats) sellerDeals=%d (%d sats) bilateralReceipts=%d",
			bookRep.SettledBuyerDeals, bookRep.SettledBuyerSats, bookRep.SettledSellerDeals, bookRep.SettledSellerSats, bookRep.BilateralReceipts)
		if !bookRep.OK {
			st = "amber"
			if bookRep.InvalidReceipts > 0 {
				st = "red"
			}
			detail += fmt.Sprintf(" anomalies=%d (%s)", len(bookRep.Anomalies), bookRep.Anomalies[0])
		}
		checks = append(checks, DoctorCheck{Name: "book_reconciliation", Status: st, Detail: detail})
	}
	return checks
}

func (tb *Toolbox) doctorSemanticCheck(_ context.Context) (DoctorCheck, string) {
	return DoctorCheck{
		Name:   "fts5_search",
		Status: "green",
		Detail: "deterministic SQLite FTS5 + Okapi BM25 + Mangle Datalog recall active (zero neural sidecars)",
	}, ""
}

type doctorMemorySummary struct {
	shards   []string
	total    int
	anchored int
}

func (tb *Toolbox) doctorMemoryAndSemanticChecks(ctx context.Context) (doctorMemorySummary, []DoctorCheck, []string) {
	shards, _ := tb.mem.ListUserShards()                //nolint:contextcheck // ListUserShards has no ctx
	total, anchored, _ := tb.mem.DB().CountFragments()  //nolint:contextcheck // store.DB has no ctx
	var checks []DoctorCheck
	var steps []string
	if total > 0 {
		checks = append(checks, DoctorCheck{Name: "memory", Status: "green", Detail: fmt.Sprintf("%d fragment(s) across %d shard(s), %d anchored", total, len(shards), anchored)})
	} else {
		checks = append(checks, DoctorCheck{Name: "memory", Status: "amber", Detail: "no user fragments yet"})
		steps = append(steps, "Run `nektar remember -shard notes -text \"...\"`")
	}
	semChk, semStep := tb.doctorSemanticCheck(ctx)
	checks = append(checks, semChk)
	if semStep != "" {
		steps = append(steps, semStep)
	}
	return doctorMemorySummary{shards: shards, total: total, anchored: anchored}, checks, steps
}

func (tb *Toolbox) doctorRuntimeAndBackupChecks() ([]DoctorCheck, []string) {
	var checks []DoctorCheck
	var nextSteps []string
	if wd := tb.currentWatchdog(); wd != nil {
		wst := wd.Status()
		clkStatus := "green"
		switch wst.ClockStatus {
		case "warn", "degraded-http-date":
			clkStatus = "amber"
		case "tripped":
			clkStatus = "red"
			nextSteps = append(nextSteps, "Sync your host OS clock (chrony/systemd-timesyncd/w32tm) so local time aligns with witnessed BSV PoW MedianTimePast/tip (NEKTAR_MAX_MTP_DRIFT_MIN, default 150m), then run POST /v1/autonomy/reset.")
		}
		checks = append(checks, DoctorCheck{
			Name:   "clock_skew_guard",
			Status: clkStatus,
			Detail: fmt.Sprintf("status=%s offsetMs=%d server=%s", wst.ClockStatus, wst.ClockOffsetMs, wst.ClockServer),
		})
		brkStatus := "green"
		brkDetail := fmt.Sprintf("breaker=%s slashesInWindow=%d isolatedPeers=%d", wst.SpendBreakerState, wst.SlashEventsWindow, len(wst.IsolatedPeers))
		if wst.SpendPaused {
			brkStatus = "red"
			brkDetail += " pausedReason=" + wst.PausedReason
			nextSteps = append(nextSteps, "Autonomous spend is paused by Watchdog ("+wst.PausedReason+"). Inspect recent deals/clock and reset via POST /v1/autonomy/reset when resolved.")
		} else if len(wst.IsolatedPeers) > 0 || wst.SlashEventsWindow > 0 {
			brkStatus = "amber"
		}
		checks = append(checks, DoctorCheck{Name: "autonomy_watchdog", Status: brkStatus, Detail: brkDetail})
	}
	if tb.broker != nil && tb.broker.Subscriptions() != nil {
		sst := tb.broker.Subscriptions().Status()
		checks = append(checks, DoctorCheck{
			Name:   "grade_s_subscriptions",
			Status: "green",
			Detail: fmt.Sprintf("running=%v active=%d events=%d slashes=%d", sst.Running, sst.ActiveCount, sst.EventsTotal, sst.SlashesTotal),
		})
	}
	if bm := tb.currentBackup(); bm != nil {
		bst := bm.Status()
		st := "green"
		detail := fmt.Sprintf("configured=%v target=%s total=%d lastBytes=%d", bst.Configured, bst.Target, bst.TotalBackups, bst.LastSizeBytes)
		switch {
		case !bst.Configured:
			if tb.mem.Chain().Network() == "main" {
				st = "amber"
				nextSteps = append(nextSteps, "Set NEKTAR_BACKUP_DIR or NEKTAR_BACKUP_BSTORE_URL to enable scheduled BRC-42 encrypted SQLite state backups.")
			}
			detail = "disabled (set NEKTAR_BACKUP_DIR or NEKTAR_BACKUP_BSTORE_URL)"
		case bst.LastError != "":
			st = "red"
			detail += " lastError=" + bst.LastError
			nextSteps = append(nextSteps, "Automated encrypted backup failed ("+bst.LastError+"). Run `nektar backup now` to verify target credentials/disk space.")
		case bst.LastBackupAt > 0 && bst.IntervalSec > 0 && time.Now().Unix()-bst.LastBackupAt > bst.IntervalSec*2:
			st = "amber"
			detail += fmt.Sprintf(" staleAgeSec=%d", time.Now().Unix()-bst.LastBackupAt)
		}
		checks = append(checks, DoctorCheck{Name: "encrypted_backup", Status: st, Detail: detail})
	}
	if tb.mem != nil && tb.mem.Chain() != nil && tb.mem.Chain().Network() == "main" {
		if strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_PUBKEY")) == "" {
			checks = append(checks, DoctorCheck{
				Name:   "operator_custody",
				Status: "amber",
				Detail: "NEKTAR_OPERATOR_PUBKEY unset on mainnet (hot node can self-sign policy changes)",
			})
			nextSteps = append(nextSteps, "Set NEKTAR_OPERATOR_PUBKEY=<02/03 66-hex cold operator pubkey> to require off-box cold signatures on mainnet spend policy updates.")
		} else {
			checks = append(checks, DoctorCheck{
				Name:   "operator_custody",
				Status: "green",
				Detail: "NEKTAR_OPERATOR_PUBKEY pinned for cold-key policy enforcement",
			})
		}
	}
	return checks, nextSteps
}

func (tb *Toolbox) doctorZKCheck() (DoctorCheck, string, bool) {
	zkEng := tb.mem.ZKEngine()
	if zkEng == nil {
		return DoctorCheck{}, "", false
	}
	zst := zkEng.Status()
	st := "green"
	detail := fmt.Sprintf("network=%s compiled=%d groth16Prod=%v", zst.Network, len(zst.CompiledCircuits), zst.Groth16Production)
	if zst.SRSProvenance != "" {
		prov := zst.SRSProvenance
		if len(prov) > 12 {
			prov = prov[:12]
		}
		detail += fmt.Sprintf(" srs=%s synthetic=%v", prov, zst.SRSSynthetic)
	} else {
		detail += " srs=lazy-on-demand"
	}
	var step string
	if tb.mem.Chain().Network() == "main" && zst.SRSSynthetic {
		st = "red"
		step = "Configure a verified universal BN254 KZG SRS via NEKTAR_ZK_SRS_PATH or `nektar zk init` before mainnet ZK proving."
	}
	return DoctorCheck{Name: "zk_prover", Status: st, Detail: detail}, step, true
}

func (tb *Toolbox) ExecDoctor(ctx context.Context) map[string]any {
	checks := []DoctorCheck{}
	nextSteps := []string{}
	addStep := func(s string) {
		if s != "" {
			nextSteps = append(nextSteps, s)
		}
	}

	memSum, memChecks, memSteps := tb.doctorMemoryAndSemanticChecks(ctx)
	shards, total, anchored := memSum.shards, memSum.total, memSum.anchored
	checks = append(checks, memChecks...)
	nextSteps = append(nextSteps, memSteps...)

	bal, balErr := tb.mem.Chain().Balance(ctx)
	addr, _ := tb.mem.Chain().FundAddress()
	pendingAnchors, _ := tb.mem.DB().CountPendingAnchors()     //nolint:contextcheck // store.DB has no ctx
	unsettledAnchors, _ := tb.mem.DB().CountUnsettledAnchors() //nolint:contextcheck // store.DB has no ctx
	zcSats, zcCount := tb.mem.Chain().ZeroConfWatch().Exposure()
	wChk, wStep := doctorWalletCheck(doctorWalletSummary{
		addr:             addr,
		spendable:        bal.SpendableSats,
		confirmed:        bal.ConfirmedSats,
		unproven:         bal.UnprovenSats,
		spendableCount:   bal.SpendableCount,
		provenFuel:       bal.ProvenFuelCount,
		unprovenFuel:     bal.UnprovenFuelCount,
		maxUnprovenDepth: bal.MaxUnprovenDepth,
	}, balErr)
	checks = append(checks, wChk)
	addStep(wStep)
	if pendingAnchors > 0 || unsettledAnchors > 0 {
		checks = append(checks, DoctorCheck{
			Name:   "anchors",
			Status: "amber",
			Detail: fmt.Sprintf("%d pending anchor(s), %d broadcast anchor(s) awaiting mined BUMP (settleDepth=%d)", pendingAnchors, unsettledAnchors, tb.mem.Chain().SettleDepth()),
		})
	}

	walletMode := tb.mem.Chain().WalletMode()
	desktopProbe := nwallet.DesktopProbeStatus{WireURL: nwallet.DefaultDesktopWireURL}
	if tb.mem.Chain().Network() != "memory" && !IsContainerEnv() {
		desktopProbe = nwallet.ProbeDesktopWallet(ctx, nwallet.DefaultDesktopWireURL)
	}
	dChk, dStep := doctorDesktopCheck(walletMode, desktopProbe, bal.SpendableSats)
	checks = append(checks, dChk)
	addStep(dStep)

	wfChk, workflowsAttached := tb.doctorWorkflowsCheck()
	checks = append(checks, wfChk)

	pChk, pStep := tb.doctorPolicyCheck() //nolint:contextcheck // calls non-ctx store.DB helper
	checks = append(checks, pChk)
	addStep(pStep)

	netChecks, netSteps, withholdings := tb.doctorNetworkChecks() //nolint:contextcheck // calls non-ctx discovery/broker helpers
	checks = append(checks, netChecks...)
	nextSteps = append(nextSteps, netSteps...)

	checks = append(checks, tb.doctorIntegrityAndBooksChecks()...) //nolint:contextcheck // calls non-ctx memory/store/market helpers

	rtChecks, rtSteps := tb.doctorRuntimeAndBackupChecks()
	checks = append(checks, rtChecks...)
	nextSteps = append(nextSteps, rtSteps...)

	if zkChk, zkStep, ok := tb.doctorZKCheck(); ok {
		checks = append(checks, zkChk)
		addStep(zkStep)
	}

	overall := "green"
	for _, c := range checks {
		if c.Status == "red" {
			overall = "red"
			break
		}
		if c.Status == "amber" && overall == "green" {
			overall = "amber"
		}
	}
	return map[string]any{
		"ok":                   overall != "red",
		"verdict":              overall,
		"network":              tb.mem.Chain().Network(),
		"walletMode":           walletMode,
		"desktopWallet":        desktopProbe,
		"workflowsAttached":    workflowsAttached,
		"shardNames":           shards,
		"records":              total,
		"anchoredRecords":      anchored,
		"confirmedSats":        bal.ConfirmedSats,
		"unprovenSats":         bal.UnprovenSats,
		"provenFuelCount":      bal.ProvenFuelCount,
		"unprovenFuelCount":    bal.UnprovenFuelCount,
		"maxUnprovenDepth":     bal.MaxUnprovenDepth,
		"pendingAnchors":       pendingAnchors,
		"unsettledAnchors":     unsettledAnchors,
		"zeroConfExposureSats": zcSats,
		"zeroConfCount":        zcCount,
		"settleDepth":          tb.mem.Chain().SettleDepth(),
		"checks":               checks,
		"withholdings":         withholdings,
		"nextSteps":            nextSteps,
		"hints":                nextSteps,
		"truthNote":            reasoning.TruthNote,
	}
}

// PeersToolInput drives the `peers` discovery & LightBSV Hub join tool across MCP, REST, and CLI.
type PeersToolInput struct {
	Refresh  bool   `json:"refresh,omitempty"`
	JoinHub  string `json:"joinHub,omitempty"`
	LeaveHub string `json:"leaveHub,omitempty"`
}

func (tb *Toolbox) ExecPeers(ctx context.Context, refresh bool) map[string]any {
	res, _ := tb.ExecPeersWithInput(ctx, PeersToolInput{Refresh: refresh})
	return res
}

func (tb *Toolbox) ExecPeersWithInput(ctx context.Context, in PeersToolInput) (map[string]any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	var joinedURL string
	var joinedDiscovered []string
	if strings.TrimSpace(in.JoinHub) != "" {
		if cc.FromHTTP && !cc.IsOperator {
			return nil, fmt.Errorf("operator token required to join a Hub over HTTP")
		}
		if tb.disc == nil {
			return nil, fmt.Errorf("discovery service unavailable")
		}
		u, disc, err := tb.disc.JoinHost(ctx, strings.TrimSpace(in.JoinHub))
		if err != nil {
			return nil, err
		}
		joinedURL = u
		joinedDiscovered = disc
		if tb.broker != nil {
			_, _ = tb.broker.AnnounceSelf(ctx)
		}
		in.Refresh = true
	}
	if strings.TrimSpace(in.LeaveHub) != "" {
		if cc.FromHTTP && !cc.IsOperator {
			return nil, fmt.Errorf("operator token required to leave a Hub over HTTP")
		}
		if tb.disc == nil {
			return nil, fmt.Errorf("discovery service unavailable")
		}
		if err := tb.disc.LeaveHost(strings.TrimSpace(in.LeaveHub)); err != nil { //nolint:contextcheck // LeaveHost has no ctx
			return nil, err
		}
		in.Refresh = true
	}

	var peers []discovery.PeerInfo
	var hosts []string
	var hubs []discovery.HubCatalogEntry
	if tb.disc != nil {
		hosts = tb.disc.ActiveHosts() //nolint:contextcheck // ActiveHosts has no ctx
		if in.Refresh {
			peers, _ = tb.disc.DiscoverPeers(ctx, hosts)
		} else {
			peers = tb.disc.Peers()
			if len(peers) == 0 && len(hosts) > 0 {
				peers, _ = tb.disc.DiscoverPeers(ctx, hosts)
			}
		}
		hubs = tb.disc.ProbeHubCatalog(ctx, in.Refresh)
	}
	bounties := tb.fetchHubBounties(ctx, hosts)
	out := map[string]any{
		"hosts":    hosts,
		"hubs":     hubs,
		"peers":    peers,
		"bounties": bounties,
	}
	if joinedURL != "" {
		out["joinedHub"] = joinedURL
		out["discoveredHubs"] = joinedDiscovered
	}
	return out, nil
}

func (tb *Toolbox) fetchHubBounties(ctx context.Context, hosts []string) []hub.Bounty {
	if tb.hubNode != nil {
		if b, err := tb.hubNode.Store().ListBounties(true); err == nil { //nolint:contextcheck // hub.Store has no ctx
			return b
		}
	}
	var out []hub.Bounty
	seen := make(map[string]bool)
	for _, h := range hosts {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(h, "/")+"/bounties", nil)
		if err != nil {
			continue
		}
		resp, err := tb.httpClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		var parsed struct {
			Bounties []hub.Bounty `json:"bounties"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed)
		resp.Body.Close()
		for _, b := range parsed.Bounties {
			if !seen[b.ID] {
				seen[b.ID] = true
				out = append(out, b)
			}
		}
	}
	return out
}
