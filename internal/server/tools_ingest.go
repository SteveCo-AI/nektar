package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/ingest"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/policy"
)

// IngestToolInput is the unified MCP, HTTP /v1/tools/ingest, A2A, and CLI input schema for universal SingularGrit ingestion.
type IngestToolInput struct {
	Source             string                `json:"source,omitempty"`
	Repo               string                `json:"repo,omitempty"`
	Shard              string                `json:"shard,omitempty"` // backward-compatible alias for repo
	Branch             string                `json:"branch,omitempty"`
	Class              string                `json:"class,omitempty"`
	Level              int                   `json:"level,omitempty"`
	Public             bool                  `json:"public,omitempty"`
	ScrubPrivate       bool                  `json:"scrubPrivate,omitempty"`
	Sell               bool                  `json:"sell,omitempty"`
	Domains            []string              `json:"domains,omitempty"`
	Domain             string                `json:"domain,omitempty"`
	PriceSats          uint64                `json:"priceSats,omitempty"`
	Description        string                `json:"description,omitempty"`
	ExportPath         string                `json:"exportPath,omitempty"`
	IncludeRaw         bool                  `json:"includeRaw,omitempty"`
	DryRun             bool                  `json:"dryRun,omitempty"`
	AutoAnchor         *bool                 `json:"autoAnchor,omitempty"`
	Ontology           string                `json:"ontology,omitempty"`
	BorgGroup          string                `json:"borgGroup,omitempty"`
	TargetWords        int                   `json:"targetWords,omitempty"`
	MaxFiles           int                   `json:"maxFiles,omitempty"`
	MaxTotalBytes      int64                 `json:"maxTotalBytes,omitempty"`
	MaxSingleFileBytes int64                 `json:"maxSingleFileBytes,omitempty"`
	ExtractedDocs      []ingest.ExtractedDoc `json:"extractedDocs,omitempty"`
}

// ExecIngest runs SingularGrit-compliant universal file/vault/URL/Docked-AI ingestion,
// with optional 1-call market publishing (sell: true) and .nkt capsule export.
func (tb *Toolbox) ExecIngest(ctx context.Context, in IngestToolInput) (any, error) {
	if tb == nil || tb.mem == nil {
		return nil, errors.New("ingest: memory service is not initialized")
	}
	cc := CallerContextFor(ctx, policy.Principal{})
	allowHostFS := !cc.FromHTTP || cc.IsOperator

	if err := validateIngestToolPermissions(in, cc, allowHostFS); err != nil {
		return nil, err
	}
	if in.Sell && !in.DryRun && tb.broker == nil {
		return nil, errors.New("ingest: market broker is not attached (start your node with `nektar up`)")
	}

	repo := firstNonEmpty(in.Repo, in.Shard)
	doms := normalizeCapsuleDomains(in.Domains, in.Domain)
	cls := strings.TrimSpace(in.Class)
	if cls == "" && in.Sell {
		cls = doms[0]
	}

	var principalPtr *policy.Principal
	if cc.FromHTTP {
		p := cc.Principal
		principalPtr = &p
	}

	autoAnchor := false
	if in.AutoAnchor != nil {
		autoAnchor = *in.AutoAnchor && allowHostFS
	} else if !in.DryRun && in.Sell && allowHostFS {
		autoAnchor = tb.canAutoAnchorCapsule() //nolint:contextcheck // BalanceSats has no ctx
	}

	svc := ingest.NewService(tb.mem)
	res, err := svc.Run(ctx, ingest.Request{
		Source:             in.Source,
		Repo:               repo,
		Branch:             in.Branch,
		Class:              cls,
		Level:              in.Level,
		Public:             in.Public || in.Sell,
		Sell:               in.Sell,
		IncludeRaw:         in.IncludeRaw,
		ScrubPrivate:       in.ScrubPrivate,
		DryRun:             in.DryRun,
		AutoAnchor:         autoAnchor,
		Ontology:           strings.TrimSpace(in.Ontology),
		BorgGroup:          strings.TrimSpace(in.BorgGroup),
		TargetWords:        in.TargetWords,
		MaxFiles:           in.MaxFiles,
		MaxTotalBytes:      in.MaxTotalBytes,
		MaxSingleFileBytes: in.MaxSingleFileBytes,
		ExtractedDocs:      in.ExtractedDocs,
		Principal:          principalPtr,
		HTTPClient:         tb.httpClient,
	})
	if err != nil {
		return nil, err
	}
	if !in.DryRun && res != nil && tb.xray != nil {
		tb.xray.Record(tb.mem.EventBus(), XRayEvent{
			Agent:   CallerLabelFromContext(ctx),
			Action:  "ingest",
			Shard:   res.Repo,
			Count:   res.CreatedFragments,
			Summary: fmt.Sprintf("%d files → %d chunks", res.CommittedFiles, res.CreatedFragments),
		})
	}
	if in.DryRun || (!in.Sell && strings.TrimSpace(in.ExportPath) == "") {
		return res, nil
	}
	return tb.finalizeIngestMarketAndExport(ctx, in, res, doms, allowHostFS, cc)
}

func validateIngestToolPermissions(in IngestToolInput, cc CallerContext, allowHostFS bool) error {
	src := strings.TrimSpace(in.Source)
	isRemoteURL := strings.HasPrefix(strings.ToLower(src), "http://") || strings.HasPrefix(strings.ToLower(src), "https://")
	if src != "" && !isRemoteURL && !allowHostFS {
		return errors.New("ingest: operator token required to read local file/directory paths over HTTP")
	}
	if strings.TrimSpace(in.ExportPath) != "" && !allowHostFS {
		return errors.New("ingest: operator token required to write exportPath on host")
	}
	if cc.FromHTTP && !cc.IsOperator && (in.Sell || (in.AutoAnchor != nil && *in.AutoAnchor)) {
		return errors.New("ingest: operator token required for autoAnchor or market sell")
	}
	return nil
}

func (tb *Toolbox) finalizeIngestMarketAndExport(
	ctx context.Context,
	in IngestToolInput,
	res *ingest.Result,
	doms []string,
	allowHostFS bool,
	cc CallerContext,
) (any, error) {
	rawJSON, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(rawJSON, &out); err != nil {
		return nil, err
	}

	if in.Sell {
		tb.ensureAutoTradingPolicy(allowHostFS) //nolint:contextcheck // policy helpers call non-ctx store/market methods
		price := in.PriceSats
		if price == 0 {
			price = 50
		}
		desc := firstNonEmpty(in.Description, fmt.Sprintf("Verified %s capsule (%s)", doms[0], res.Repo))
		armRes, aErr := tb.broker.ArmSell(ctx, market.SellInput{
			Shard:       res.Repo,
			Domains:     doms,
			PriceSats:   price,
			Description: desc,
			OntologyID:  strings.TrimSpace(in.Ontology),
			AllowRaw:    true,
		})
		if aErr != nil {
			return nil, aErr
		}
		out["domains"] = armRes.Domains
		out["priceSats"] = armRes.PriceSats
		out["quotingReady"] = armRes.QuotingReady
		out["blockedReasons"] = armRes.BlockedReasons
		out["listing"] = armRes
	}
	if in.Sell || strings.TrimSpace(in.ExportPath) != "" {
		if err := tb.attachSellCapsuleAttributionAndExport(ctx, out, res.Repo, in.ExportPath, allowHostFS, cc); err != nil {
			return nil, err
		}
	}
	return out, nil
}
