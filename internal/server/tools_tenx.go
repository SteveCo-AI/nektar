package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/store"
)

// RunPipelineToolInput executes a composable Memory -> WASM Box -> GroundedAnswer pipeline.
type RunPipelineToolInput struct {
	Query                string         `json:"query"`
	Memory               string         `json:"memory,omitempty"`
	Shard                string         `json:"shard,omitempty"`
	RecallLimit          int            `json:"recallLimit,omitempty"`
	Box                  string         `json:"box"`
	Seller               string         `json:"seller,omitempty"` // optional handle@domain or URL for remote pay-per-call Box
	MaxSats              uint64         `json:"maxSats,omitempty"`
	BoxInputExtra        map[string]any `json:"boxInputExtra,omitempty"`
	AllowUnanchoredDraft bool           `json:"allowUnanchoredDraft,omitempty"`
	AutoAnchor           bool           `json:"autoAnchor,omitempty"`
}

// DecideApprovalInput resolves a pending SpendPolicy approval or toggles the SpendPolicy KILL switch.
type DecideApprovalInput struct {
	ApprovalID    string `json:"approvalId,omitempty"`
	Approve       bool   `json:"approve"`
	SetKillSwitch *bool  `json:"setKillSwitch,omitempty"`
	UICapToken    string `json:"uiCapToken,omitempty"`
}

// MintUIApprovalCapabilityToken derives a per-process HMAC capability token embedded exclusively
// into the `ui://nektar/wallet-switchboard` SEP-1865 resource (never returned in LLM tool JSON)
// so prompt-injected models cannot self-approve their own blocked out-of-policy SpendPolicy deals.
func (tb *Toolbox) MintUIApprovalCapabilityToken() string {
	salt := core.ProcessHMACSalt()
	mac := hmac.New(sha256.New, salt[:])
	_, _ = mac.Write([]byte("nektar-ui-wallet-approval-v1:"))
	if tb != nil && tb.mem != nil && tb.mem.Chain() != nil {
		_, _ = mac.Write([]byte(tb.mem.Chain().Network()))
		_, _ = mac.Write([]byte(":"))
		_, _ = mac.Write([]byte(tb.mem.Chain().IdentityPubHex()))
	}
	return hex.EncodeToString(mac.Sum(nil)[:20])
}

func (tb *Toolbox) verifyUIApprovalAuth(_ context.Context, uiCapToken string) error {
	want := tb.MintUIApprovalCapabilityToken()
	got := strings.TrimSpace(uiCapToken)
	if len(got) > 0 && len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
		return nil
	}
	return errors.New("spend approval requires verified ui://nektar/wallet-switchboard capability token")
}

func (tb *Toolbox) verifyUIOrOperatorAuth(ctx context.Context, uiCapToken string) error {
	if auth, ok := CallerAuthFromContext(ctx); ok && auth.IsOperator {
		return nil
	}
	return tb.verifyUIApprovalAuth(ctx, uiCapToken)
}

// ExecSearchMarket performs a zero-spend read-only ranked search across active Hubs for Capsules,
// local & remote WASM Boxes, and active Standing Orders.
func (tb *Toolbox) ExecSearchMarket(ctx context.Context, in market.SearchMarketInput) (*market.SearchMarketResult, error) {
	if tb.broker != nil {
		return tb.broker.SearchAndRankMarket(ctx, in)
	}
	res := &market.SearchMarketResult{Query: in.Query}
	if tb.mem != nil {
		if skills, err := tb.mem.ListPublishedTEESkills(); err == nil {
			for _, sk := range skills {
				mode := sk.Manifest.ExecutionMode
				if mode == "" {
					mode = "hosted"
				}
				res.Boxes = append(res.Boxes, market.MarketBoxListing{
					Name:          sk.Manifest.Name,
					Version:       sk.Manifest.Version,
					Description:   sk.Manifest.Description,
					PriceSats:     sk.Manifest.CallPriceSats,
					ExecutionMode: mode,
					WasmSHA256:    sk.Manifest.WasmSHA256,
				})
			}
		}
		if tb.mem.DB() != nil {
			res.StandingOrders = market.LoadStandingOrderIndex(tb.mem.DB())
		}
	}
	return res, nil
}

// ExecRunPipeline chains Recall -> WASM Box (local runBox or remote pay-per-call callBox) -> GroundedAnswer,
// returning a single composite `nektarr1.*` receipt binding both recalled facts and the signed `nektarx1.*` execution.
func (tb *Toolbox) ExecRunPipeline(ctx context.Context, in RunPipelineToolInput) (*memory.PipelineResult, error) {
	if tb.mem == nil {
		return nil, errors.New("memory service unavailable")
	}
	shard := strings.TrimSpace(firstNonEmpty(in.Memory, in.Shard))
	boxName := strings.TrimSpace(in.Box)
	if boxName == "" {
		return nil, errors.New("box is required")
	}
	cc := CallerContextFor(ctx, policy.Principal{})
	execFn := func(eCtx context.Context, name string, inputJSON []byte, _ string, _ []string) (*memory.PipelineBoxExecOutput, error) {
		useRemote := strings.TrimSpace(in.Seller) != "" || strings.Contains(name, "@")
		if !useRemote {
			runRes, rErr := tb.mem.RunSkill(eCtx, memory.RunSkillInput{
				SkillName: name,
				Input:     inputJSON,
				Principal: cc.Principal,
			})
			if rErr == nil && runRes != nil {
				return &memory.PipelineBoxExecOutput{
					SkillName:      name,
					WasmSHA256:     runRes.Receipt.WasmSHA256,
					ManifestSHA256: runRes.Receipt.ManifestSHA256,
					InputJSON:      inputJSON,
					OutputJSON:     runRes.Output,
					ReceiptToken:   runRes.ReceiptToken,
					ExecutorPubHex: runRes.Receipt.ExecutorPubHex,
				}, nil
			}
			useRemote = tb.broker != nil
		}
		if useRemote && tb.broker != nil {
			callRes, cErr := tb.broker.CallTEESkill(eCtx, market.CallTEESkillRequest{
				Skill:     name,
				SellerURL: strings.TrimSpace(in.Seller),
				Input:     inputJSON,
				MaxSats:   in.MaxSats,
			})
			if cErr != nil {
				return nil, cErr
			}
			var wasmSHA, manSHA, execPub, teeMeas string
			if callRes.Receipt != nil {
				wasmSHA = callRes.Receipt.WasmSHA256
				manSHA = callRes.Receipt.ManifestSHA256
				execPub = callRes.Receipt.ExecutorPubHex
				teeMeas = callRes.Receipt.TEEMeasurementHex
			}
			return &memory.PipelineBoxExecOutput{
				SkillName:         name,
				WasmSHA256:        wasmSHA,
				ManifestSHA256:    manSHA,
				InputJSON:         inputJSON,
				OutputJSON:        []byte(callRes.Output),
				ReceiptToken:      callRes.ReceiptToken,
				ExecutorPubHex:    execPub,
				PaymentTxID:       callRes.PaymentTxID,
				PaidSats:          callRes.PaidSats,
				TEEMeasurementHex: teeMeas,
			}, nil
		}
		return nil, fmt.Errorf("box %q not found locally and market broker is unavailable", name)
	}
	return tb.mem.RunPipeline(ctx, memory.PipelineInput{
		Query:                in.Query,
		Shard:                shard,
		RecallLimit:          in.RecallLimit,
		BoxName:              boxName,
		BoxInputExtra:        in.BoxInputExtra,
		AllowUnanchoredDraft: in.AllowUnanchoredDraft,
		AutoAnchor:           in.AutoAnchor,
	}, execFn)
}

// ExecWalletStatus returns a read-only agent-profile wallet + fuel pool + SpendPolicy + pending approval count snapshot.
func (tb *Toolbox) ExecWalletStatus(ctx context.Context) map[string]any {
	prof := tb.BuildNetworkProfile(ctx)
	pendingCount := 0
	if tb.mem != nil && tb.mem.DB() != nil {
		if list, err := tb.mem.DB().ListPendingApprovals(); err == nil {
			pendingCount = len(list)
		}
	}
	killSwitch := false
	if tb.mkt != nil {
		killSwitch = tb.mkt.Policy().KillSwitch
	}
	prof["pendingApprovalsCount"] = pendingCount
	prof["killSwitch"] = killSwitch
	return prof
}

// ExecListApprovals lists pending SpendPolicy ApprovalRecords for `ui://nektar/wallet-switchboard`.
func (tb *Toolbox) ExecListApprovals(_ context.Context) (map[string]any, error) {
	var pending []store.ApprovalRecord
	if tb.mem != nil && tb.mem.DB() != nil {
		if list, err := tb.mem.DB().ListPendingApprovals(); err == nil {
			pending = list
		}
	}
	if pending == nil {
		pending = []store.ApprovalRecord{}
	}
	killSwitch := false
	var maxDeal, maxDay uint64
	if tb.mkt != nil {
		p := tb.mkt.Policy()
		killSwitch = p.KillSwitch
		maxDeal = p.MaxSatsPerDeal
		maxDay = p.MaxSatsPerDay
	}
	return map[string]any{
		"approvals":      pending,
		"killSwitch":     killSwitch,
		"maxPerDealSats": maxDeal,
		"maxPerDaySats":  maxDay,
	}, nil
}

// ExecDecideApproval approves/denies a pending SpendPolicy approval or toggles the KILL switch,
// strictly requiring operator auth OR the UI-only capability token embedded in `ui://nektar/wallet-switchboard`.
func (tb *Toolbox) ExecDecideApproval(ctx context.Context, in DecideApprovalInput) (map[string]any, error) {
	if err := tb.verifyUIApprovalAuth(ctx, in.UICapToken); err != nil {
		return nil, err
	}
	if in.SetKillSwitch != nil {
		if tb.mkt == nil {
			return nil, errors.New("spend policy unavailable")
		}
		tb.mkt.Policy().SetKillSwitch(*in.SetKillSwitch)
		if tb.sessionAudit != nil {
			_, _ = tb.sessionAudit.AppendEvent("spendpolicy_kill_switch", map[string]any{"killed": *in.SetKillSwitch})
		}
		return map[string]any{"ok": true, "killSwitch": *in.SetKillSwitch}, nil
	}
	id := strings.TrimSpace(in.ApprovalID)
	if id == "" {
		return nil, errors.New("approvalId is required")
	}
	if tb.broker != nil {
		if _, _, err := tb.broker.ApproveAndExecute(ctx, id, in.Approve); err != nil {
			return nil, err
		}
	} else if tb.mem != nil && tb.mem.DB() != nil {
		if _, err := tb.mem.DB().DecideApproval(id, in.Approve); err != nil {
			return nil, err
		}
	} else {
		return nil, errors.New("approval store unavailable")
	}
	if tb.sessionAudit != nil {
		_, _ = tb.sessionAudit.AppendEvent("spendpolicy_approval_decided", map[string]any{
			"approvalId": id,
			"approved":   in.Approve,
		})
	}
	return map[string]any{"ok": true, "approvalId": id, "approved": in.Approve}, nil
}

func (a *App) handleMarketSearch(w http.ResponseWriter, r *http.Request) {
	var in market.SearchMarketInput
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&in)
	}
	res, err := a.toolbox.ExecSearchMarket(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (a *App) handlePipelineRun(w http.ResponseWriter, r *http.Request) {
	var in RunPipelineToolInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 65536)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	res, err := a.toolbox.ExecRunPipeline(r.Context(), in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
