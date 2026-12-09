package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/dock"
)

// SwitchNetworkInput configures an atomic 1-toggle profile switch (`POST /v1/network/switch` or MCP `_app_switch_network`).
type SwitchNetworkInput struct {
	Network    string `json:"network"`
	Confirm    string `json:"confirm,omitempty"`
	Start      *bool  `json:"start,omitempty"` // default true outside isolated tests: spawn target daemon & re-dock
	UICapToken string `json:"uiCapToken,omitempty"`
}

// UpdateSpendGuardInput updates live SpendGuard caps (`POST /v1/wallet/spendguard` or MCP `_app_update_spendguard`).
type UpdateSpendGuardInput struct {
	MaxPerDaySats   uint64 `json:"maxPerDaySats"`
	MaxFeePerTxSats uint64 `json:"maxFeePerTxSats"`
	UICapToken      string `json:"uiCapToken,omitempty"`
}

// FeedbackContradictsInput records a 1-click user contradiction edge (`RefinementContradicts`) via MCP `_app_contradict`.
type FeedbackContradictsInput struct {
	Shard       string `json:"shard"`
	Seq         int64  `json:"seq"`
	TargetClaim *int   `json:"targetClaim,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

func (a *App) registerNetworkRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/network/profile", a.withAuth(http.HandlerFunc(a.handleNetworkProfile)))
	mux.Handle("POST /v1/network/switch", a.withOperatorAuth(http.HandlerFunc(a.handleNetworkSwitch)))
}

func networkBadgeColor(net string) string {
	switch core.NormalizeNetwork(net) {
	case "main":
		return "emerald"
	case "testnet":
		return "amber"
	default:
		return "cyan"
	}
}

func networkDisplayLabel(net string) string {
	switch core.NormalizeNetwork(net) {
	case "main":
		return "MAINNET"
	case "testnet":
		return "TESTNET"
	case "regtest":
		return "REGTEST"
	default:
		return "MEMORY"
	}
}

func siblingNetworkName(net string) string {
	if core.NormalizeNetwork(net) == "main" {
		return "testnet"
	}
	return "main"
}

func probeLocalSiblingHealth(port int, wantNet string) bool {
	if port <= 0 {
		return false
	}
	hc := &http.Client{Timeout: 250 * time.Millisecond}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/health", port), nil)
	if err != nil {
		return false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var body struct {
		OK      bool   `json:"ok"`
		Network string `json:"network"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body) != nil || !body.OK {
		return false
	}
	return core.NormalizeNetwork(body.Network) == core.NormalizeNetwork(wantNet)
}

func (tb *Toolbox) BuildNetworkProfile(ctx context.Context) map[string]any {
	curNet := "testnet"
	if tb.mem != nil && tb.mem.Chain() != nil && tb.mem.Chain().Network() != "" {
		curNet = core.NormalizeNetwork(tb.mem.Chain().Network())
	}
	spec := core.SpecForNetwork(curNet)
	sibNet := siblingNetworkName(curNet)
	sibSpec := core.SpecForNetwork(sibNet)
	sibURL := fmt.Sprintf("http://127.0.0.1:%d", sibSpec.DefaultHTTPPort)
	curURL := fmt.Sprintf("http://127.0.0.1:%d", spec.DefaultHTTPPort)

	activeProf, _ := core.ReadActiveProfile("")
	var sgMap map[string]any
	if tb.mem != nil && tb.mem.Chain() != nil && tb.mem.Chain().SpendGuard() != nil {
		sg := tb.mem.Chain().SpendGuard()
		spent, maxDay, maxFee, txCnt := sg.Stats()
		sgMap = map[string]any{
			"spentToday":    spent,
			"reservedToday": sg.ReservedToday(),
			"maxPerDay":     maxDay,
			"maxFee":        maxFee,
			"txCount":       txCnt,
		}
	}
	var auditRootHex string
	var auditCount int
	if tb.sessionAudit != nil {
		r, c := tb.sessionAudit.SnapshotRoot()
		auditRootHex = hex.EncodeToString(r[:])
		auditCount = c
	}
	var semanticSummary map[string]any
	if tb.mem != nil {
		est := tb.mem.EmbeddingStatus(ctx)
		semanticSummary = map[string]any{
			"active":      est.Active,
			"mode":        est.Mode,
			"model":       est.Model,
			"provider":    est.Provider,
			"privateSafe": est.PrivateSafe,
			"coveragePct": est.CoveragePct,
			"embedded":    est.EmbeddedFragments,
			"eligible":    est.EligibleFragments,
		}
	}
	return map[string]any{
		"ok":            true,
		"network":       curNet,
		"label":         networkDisplayLabel(curNet),
		"badgeColor":    networkBadgeColor(curNet),
		"port":          spec.DefaultHTTPPort,
		"hubPort":       spec.DefaultHTTPPort + 1,
		"url":           curURL,
		"explorerUrl":   spec.WoCBaseURL,
		"activeProfile": activeProf.Network,
		"spendGuard":    sgMap,
		"semantic":      semanticSummary,
		"sessionAudit": map[string]any{
			"rootHex": auditRootHex,
			"events":  auditCount,
		},
		"sibling": map[string]any{
			"network":    sibNet,
			"label":      networkDisplayLabel(sibNet),
			"badgeColor": networkBadgeColor(sibNet),
			"port":       sibSpec.DefaultHTTPPort,
			"url":        sibURL,
			"dataDir":    core.ProfileDataDir("", sibNet),
			"live":       probeLocalSiblingHealth(sibSpec.DefaultHTTPPort, sibNet),
		},
	}
}

func (tb *Toolbox) ExecSwitchNetwork(ctx context.Context, in SwitchNetworkInput) (map[string]any, error) {
	if err := tb.verifyUIOrOperatorAuth(ctx, in.UICapToken); err != nil {
		return nil, err
	}
	raw := strings.ToLower(strings.TrimSpace(in.Network))
	switch raw {
	case "main", "mainnet":
		raw = "main"
	case "test", "testnet":
		raw = "testnet"
	case "regtest":
		raw = "regtest"
	default:
		return nil, fmt.Errorf("network must be main|test|regtest, got %q", in.Network)
	}
	spec := core.SpecForNetwork(raw)
	targetURL := fmt.Sprintf("http://127.0.0.1:%d", spec.DefaultHTTPPort)
	targetDir := core.ProfileDataDir("", raw)
	profRec := core.ActiveProfile{Network: raw, MainnetConfirm: raw == "main"}
	isolated := os.Getenv("NEKTAR_ISOLATED_DAEMON") == "1" || strings.HasPrefix(tb.dataDir, os.TempDir())
	if !isolated {
		if err := core.WriteActiveProfile("", profRec); err != nil {
			return nil, err
		}
	} else if tb.dataDir != "" {
		// Isolated test harness: persist active-profile.json inside parent of dataDir so tests never touch ~/.nektar.
		_ = core.WriteActiveProfile(filepath.Dir(tb.dataDir), profRec)
	}
	daemonLive := probeLocalSiblingHealth(spec.DefaultHTTPPort, raw)
	wantStart := !isolated && (in.Start == nil || *in.Start)
	var startErr string
	if !daemonLive && wantStart {
		daemonLive, startErr = autoStartSiblingDaemon(ctx, raw, spec.DefaultHTTPPort)
	}
	if !isolated {
		targetURL = redockOnNetworkSwitch(targetDir, targetURL)
	}
	if tb.sessionAudit != nil {
		_, _ = tb.sessionAudit.AppendEvent("network_switch", map[string]any{
			"targetNetwork": raw,
			"targetPort":    spec.DefaultHTTPPort,
			"daemonLive":    daemonLive,
		})
	}
	res := map[string]any{
		"ok":          true,
		"switched":    true,
		"network":     raw,
		"label":       networkDisplayLabel(raw),
		"badgeColor":  networkBadgeColor(raw),
		"port":        spec.DefaultHTTPPort,
		"hubPort":     spec.DefaultHTTPPort + 1,
		"url":         targetURL,
		"dataDir":     targetDir,
		"daemonLive":  daemonLive,
		"explorerUrl": spec.WoCBaseURL,
	}
	if startErr != "" {
		res["startError"] = startErr
	}
	return res, nil
}

func autoStartSiblingDaemon(ctx context.Context, raw string, defaultPort int) (bool, string) {
	exePath, eErr := os.Executable()
	if eErr != nil || exePath == "" {
		return false, ""
	}
	upArgs := []string{"up", "--network", raw, "--no-open", "--no-dock", "--json"}
	sCtx, sCancel := context.WithTimeout(ctx, 20*time.Second)
	defer sCancel()
	cmd := exec.CommandContext(sCtx, exePath, upArgs...)
	cmd.Env = os.Environ()
	var startErr string
	if outBytes, runErr := cmd.CombinedOutput(); runErr != nil {
		startErr = strings.TrimSpace(string(outBytes))
		if startErr == "" {
			startErr = runErr.Error()
		}
	}
	return probeLocalSiblingHealth(defaultPort, raw), startErr
}

func redockOnNetworkSwitch(targetDir, targetURL string) string {
	exePath, eErr := os.Executable()
	if eErr != nil || exePath == "" {
		return targetURL
	}
	home, _ := os.UserHomeDir()
	tok, _, _, _ := ResolveOrGenerateTokens(targetDir, EnvAPIToken(), os.Getenv("NEKTAR_OPERATOR_TOKEN"), false)
	if info, ok := DetectLiveDaemon(targetDir); ok && info != nil {
		if info.URL != "" {
			targetURL = info.URL
		}
		if info.AuthToken != "" {
			tok = info.AuthToken
		}
		_ = WriteActiveDaemonPointer("", targetDir, *info)
	}
	mktEnv := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_ENABLE_MARKET")))
	enableMkt := mktEnv != "0" && mktEnv != "false" && mktEnv != "no" && mktEnv != "off"
	_ = dock.Apply(dock.Options{
		Home:         home,
		ExePath:      exePath,
		LiveURL:      targetURL,
		Token:        tok,
		EnableMarket: enableMkt,
	}, []string{"auto"})
	return targetURL
}

func (tb *Toolbox) ExecUpdateSpendGuard(ctx context.Context, in UpdateSpendGuardInput) (map[string]any, error) {
	if err := tb.verifyUIOrOperatorAuth(ctx, in.UICapToken); err != nil {
		return nil, err
	}
	if tb.mem == nil || tb.mem.Chain() == nil || tb.mem.Chain().SpendGuard() == nil {
		return nil, errors.New("spendguard unavailable")
	}
	sg := tb.mem.Chain().SpendGuard()
	_, curDay, curFee, _ := sg.Stats()
	maxDay := in.MaxPerDaySats
	if maxDay == 0 {
		maxDay = curDay
	}
	maxFee := in.MaxFeePerTxSats
	if maxFee == 0 {
		maxFee = curFee
	}
	sg.SetLimits(maxFee, maxDay)
	spent, newDay, newFee, txCnt := sg.Stats()
	if tb.sessionAudit != nil {
		_, _ = tb.sessionAudit.AppendEvent("spendguard_updated", map[string]any{
			"maxPerDaySats":   newDay,
			"maxFeePerTxSats": newFee,
		})
	}
	return map[string]any{
		"ok":            true,
		"spentToday":    spent,
		"reservedToday": sg.ReservedToday(),
		"maxPerDay":     newDay,
		"maxFee":        newFee,
		"txCount":       txCnt,
	}, nil
}

func (tb *Toolbox) ExecFeedbackContradicts(ctx context.Context, in FeedbackContradictsInput) (any, error) {
	shard := strings.TrimSpace(in.Shard)
	if shard == "" || in.Seq <= 0 {
		return nil, errors.New("shard and seq > 0 are required")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = fmt.Sprintf("Operator flagged %s#%d as contradicted", shard, in.Seq)
	}
	res, err := tb.ExecRemember(ctx, RememberToolInput{
		Shard:         shard,
		Text:          reason,
		CommitMessage: fmt.Sprintf("contradicts %s#%d", shard, in.Seq),
		Refines: []core.RefinementEdge{{
			TargetShard: shard,
			TargetSeq:   in.Seq,
			TargetClaim: in.TargetClaim,
			Kind:        "contradicts",
			Reason:      reason,
		}},
	})
	if err != nil {
		return nil, err
	}
	if tb.mkt != nil {
		_, _ = tb.mkt.EmitContradictionReRateForFragment(ctx, shard, in.Seq, reason)
	}
	if tb.sessionAudit != nil {
		_, _ = tb.sessionAudit.AppendEvent("fragment_contradicted", map[string]any{
			"shard": shard,
			"seq":   in.Seq,
		})
	}
	return res, nil
}

func (a *App) handleNetworkProfile(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.toolbox.BuildNetworkProfile(r.Context()))
}

func (a *App) handleNetworkSwitch(w http.ResponseWriter, r *http.Request) {
	var in SwitchNetworkInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecSwitchNetwork(r.Context(), in)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errToolForbidden) {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("network_switched")
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handleUpdateSpendGuard(w http.ResponseWriter, r *http.Request) {
	var in UpdateSpendGuardInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecUpdateSpendGuard(r.Context(), in)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errToolForbidden) {
			status = http.StatusForbidden
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("wallet_updated")
	writeJSON(w, http.StatusOK, res)
}
