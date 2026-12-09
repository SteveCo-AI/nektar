package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/distill"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

var capsuleSlugRe = regexp.MustCompile(`[^a-z0-9-]+`)

// BuyCapsuleInput drives the 1-call `buyCapsule` verb across MCP, REST, A2A, and CLI (`nektar buy`).
type BuyCapsuleInput struct {
	Question         string   `json:"question,omitempty" jsonschema:"Factual question or runbook topic to buy from active Hubs"`
	Query            string   `json:"query,omitempty" jsonschema:"Alias for question"`
	Domains          []string `json:"domains,omitempty" jsonschema:"Target market domains (e.g. ops, bsv, mcp, debugging)"`
	Domain           string   `json:"domain,omitempty" jsonschema:"Single target market domain"`
	MaxSats          uint64   `json:"maxSats,omitempty" jsonschema:"Maximum satoshis to pay (default 100)"`
	MinGrade         string   `json:"minGrade,omitempty" jsonschema:"Minimum NMU-1 quality grade (S, A, B, or C)"`
	OntologyID       string   `json:"ontologyId,omitempty" jsonschema:"Optional pinned ontology ID"`
	Memory           string   `json:"memory,omitempty" jsonschema:"Target local Memory name to import purchased capsule into"`
	TargetShard      string   `json:"targetShard,omitempty" jsonschema:"Legacy alias for memory"`
	Repo             string   `json:"repo,omitempty" jsonschema:"Legacy alias for memory"`
	PostBounty       *bool    `json:"postBounty,omitempty" jsonschema:"Auto-post a bounded 0%-CPU StandingOrder bounty if 0 offers match immediately (default true)"`
	BountyTTLSeconds int64    `json:"bountyTtlSeconds,omitempty" jsonschema:"StandingOrder bounty lifetime in seconds (default 86400)"`
	RequireZK        bool     `json:"requireZk,omitempty" jsonschema:"[Experimental, disabled by default] Require Gear 1 BN254 PLONK BlindSale ZK proof before payment (requires --enable-zk)"`
	ZKOnChain        bool     `json:"zkOnChain,omitempty" jsonschema:"[Experimental, disabled by default] Require Gear 2 on-chain BN254 Groth16 BuyGated settlement (requires --enable-zk)"`
	ZKMinUnits       uint32   `json:"zkMinUnits,omitempty" jsonschema:"Optional minimum ZK-proven unit count"`
}

// SellCapsuleInput drives the 1-call `sellCapsule` verb across MCP, REST, A2A, and CLI (`nektar sell`).
type SellCapsuleInput struct {
	Text        string   `json:"text,omitempty" jsonschema:"Inline facts/runbook text to scrub, commit, anchor, and list for sale"`
	Data        string   `json:"data,omitempty" jsonschema:"Alias for text"`
	File        string   `json:"file,omitempty" jsonschema:"Local file path to package and sell"`
	Memory      string   `json:"memory,omitempty" jsonschema:"Existing or target Memory name to sell"`
	Shard       string   `json:"shard,omitempty" jsonschema:"Legacy alias for memory"`
	Repo        string   `json:"repo,omitempty" jsonschema:"Legacy alias for memory"`
	Path        string   `json:"path,omitempty" jsonschema:"Optional file path inside the Memory (default CAPSULE.md)"`
	Domains     []string `json:"domains,omitempty" jsonschema:"Market discovery domains"`
	Domain      string   `json:"domain,omitempty" jsonschema:"Single market discovery domain"`
	PriceSats      uint64   `json:"priceSats,omitempty" jsonschema:"Price in satoshis (default 50)"`
	QueryPriceSats uint64   `json:"queryPriceSats,omitempty" jsonschema:"Optional per_query HTTP 402 micro-probe price in satoshis"`
	Description    string   `json:"description,omitempty" jsonschema:"Human-readable OfferAd summary shown to buyers"`
	PreviewSample  string   `json:"previewSample,omitempty" jsonschema:"Optional PII-scrubbed safe public preview or outline (<= 280 chars)"`
	Desc           string   `json:"desc,omitempty" jsonschema:"Alias for description"`
	OntologyID     string   `json:"ontologyId,omitempty" jsonschema:"Optional pinned ontology ID"`
	UsageRights    string   `json:"usageRights,omitempty" jsonschema:"Optional NMU-1 usage rights (inference_only|distill_resellable)"`
	FreshnessClass string   `json:"freshnessClass,omitempty" jsonschema:"Optional NMU-1 freshness class (ephemeral|versioned|evergreen)"`
	Active         *bool    `json:"active,omitempty" jsonschema:"Optional listing active flag (default true)"`
	ExportPath     string   `json:"exportPath,omitempty" jsonschema:"Optional local file path to export a shareable .nkt Capsule"`
}

// ImportCapsuleInput drives the 1-call `importCapsule` verb across MCP, REST, A2A, and CLI (`nektar import`).
type ImportCapsuleInput struct {
	Source         string            `json:"source,omitempty"`
	CapsuleBase64  string            `json:"capsuleBase64,omitempty"`
	Memory         string            `json:"memory,omitempty"`
	Repo           string            `json:"repo,omitempty"`
	Shard          string            `json:"shard,omitempty"`
	Branch         string            `json:"branch,omitempty"`
	Strategy       string            `json:"strategy,omitempty"`
	Resolutions    map[string]string `json:"resolutions,omitempty"`
	CreatorHandle  string            `json:"creatorHandle,omitempty"`
	JoinCreatorHub *bool             `json:"joinCreatorHub,omitempty"`
}

func canonicalizeSellUsageRights(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "distill_resellable", "commercial":
		return "distill_resellable"
	case "inference_only", "internal", "citation_only", "private_use":
		return "inference_only"
	default:
		return strings.TrimSpace(raw)
	}
}

func canonicalizeSellFreshness(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "ephemeral", "live", "realtime":
		return "ephemeral"
	case "versioned", "daily", "weekly":
		return "versioned"
	case "evergreen", "static":
		return "evergreen"
	default:
		return strings.TrimSpace(raw)
	}
}

func normalizeCapsuleDomains(domains []string, single string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(raw string) {
		for part := range strings.SplitSeq(raw, ",") {
			d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "#"))
			if d != "" && !seen[d] {
				seen[d] = true
				out = append(out, d)
			}
		}
	}
	for _, d := range domains {
		add(d)
	}
	if single != "" {
		add(single)
	}
	if len(out) == 0 {
		return []string{"ops"}
	}
	return out
}

func deriveCapsuleRepoName(primaryDomain, text string) string {
	slug := capsuleSlugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(primaryDomain)), "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "ops"
	}
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("capsules/%s-%s", slug, hex.EncodeToString(sum[:])[:8])
}

func (tb *Toolbox) activePolicyRoles() (hasActive, hasBuyer bool) {
	pols, err := tb.mem.DB().ListOperatorPolicies() //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		return false, false
	}
	for _, p := range pols {
		if !p.Active {
			continue
		}
		hasActive = true
		for _, r := range p.Roles {
			if strings.EqualFold(r, "buyer") {
				hasBuyer = true
			}
		}
	}
	return hasActive, hasBuyer
}

func (tb *Toolbox) canAutoBuyMainnet(needBuyer bool) bool {
	if !needBuyer || tb.mem.Chain() == nil {
		return false
	}
	return tb.mem.Chain().BalanceSats() > 0 || tb.mem.Chain().WalletMode() == "client" //nolint:contextcheck // BalanceSats has no ctx
}

func (tb *Toolbox) approveProfilePolicy(profileName, preset, approvedBy string, enableAutonomy bool) {
	prof, ok := market.PolicyProfileDefaults(profileName)
	if !ok {
		return
	}
	ai := prof.AIMatching
	zc := prof.ZeroConfMax
	if _, pErr := market.ApprovePolicyCustom(tb.mem.DB(), tb.mkt.Policy(), preset, nil, &market.PolicyLimitsOverride{ //nolint:contextcheck // ApprovePolicyCustom has no ctx
		MaxPerDeal:  prof.MaxPerDeal,
		MaxPerDay:   prof.MaxPerDay,
		ZeroConfMax: &zc,
	}, approvedBy, &ai); pErr != nil {
		log.Printf("server: auto-approve %s policy (%s): %v", preset, approvedBy, pErr)
		return
	}
	if !enableAutonomy {
		return
	}
	if pol := tb.mkt.Policy(); pol != nil {
		if err := pol.SetAutonomyConfig(market.AutonomyConfig{
			AutoWantOnMiss:        true,
			AutoWantMissThreshold: 3,
			AutoWantMaxPerDay:     3,
			AutoWantBudgetSats:    250,
		}); err != nil {
			log.Printf("server: set bounded autonomy config: %v", err)
		}
	}
}

func (tb *Toolbox) ensureAutoTradingPolicy(allowMainnetSeller bool, wantBuyer ...bool) {
	if tb == nil || tb.mem == nil || tb.mkt == nil || tb.mem.DB() == nil {
		return
	}
	needBuyer := len(wantBuyer) > 0 && wantBuyer[0]
	hasActive, hasBuyer := tb.activePolicyRoles()
	net := ""
	if tb.mem.Chain() != nil {
		net = tb.mem.Chain().Network()
	}
	if hasActive {
		// On Mainnet, auto-upgrade seller-only nodes to bounded "both" once funded and explicitly invoking buyCapsule.
		if net == "main" && !hasBuyer && tb.canAutoBuyMainnet(needBuyer) {
			tb.approveProfilePolicy("standard", "both", "auto-funded-buyer", true)
		}
		return
	}
	switch net {
	case "testnet", "memory", "regtest":
		tb.approveProfilePolicy("easy", "both", "auto-onboard", true)
	case "main":
		canBuyMain := tb.canAutoBuyMainnet(needBuyer)
		if !canBuyMain && !allowMainnetSeller {
			return
		}
		preset, by := "seller", "auto-seller"
		if canBuyMain {
			preset, by = "both", "auto-funded-buyer"
		}
		tb.approveProfilePolicy("standard", preset, by, canBuyMain)
	}
}

func isZeroOffersOutcome(dealErr string, callErr error) bool {
	s := strings.ToLower(dealErr)
	if callErr != nil {
		s += " " + strings.ToLower(callErr.Error())
	}
	return strings.Contains(s, "no verified offers") ||
		strings.Contains(s, "no matching offers") ||
		strings.Contains(s, "no offers") ||
		strings.Contains(s, "0 offers")
}

// ExecBuyCapsule searches active Hubs, settles atomically with SPV verification, and — when 0 offers
// match immediately — automatically posts a bounded 0%-CPU StandingOrder satoshi bounty on the Hub.
func (tb *Toolbox) ExecBuyCapsule(ctx context.Context, in BuyCapsuleInput) (any, error) {
	if tb.broker == nil {
		return nil, errors.New("market broker is not attached (start your node with `nektar up`)")
	}
	question := strings.TrimSpace(in.Question)
	if question == "" {
		question = strings.TrimSpace(in.Query)
	}
	if question == "" {
		return nil, errors.New("buyCapsule: provide `question` (what verified capsule or runbook you want)")
	}
	doms := normalizeCapsuleDomains(in.Domains, in.Domain)
	targetShard := firstNonEmpty(in.Memory, in.TargetShard, in.Repo)
	maxSats := in.MaxSats
	if maxSats == 0 {
		maxSats = 100
	}
	postBounty := true
	if in.PostBounty != nil {
		postBounty = *in.PostBounty
	}
	ttlSec := in.BountyTTLSeconds
	if ttlSec <= 0 {
		ttlSec = 86400
	}

	tb.ensureAutoTradingPolicy(false, true) //nolint:contextcheck // policy helpers call non-ctx store/market methods

	collectTimeout := time.Duration(0)
	if postBounty && tb.mem != nil && tb.mem.Chain() != nil && (tb.mem.Chain().Network() == "main" || tb.mem.Chain().Network() == "testnet") {
		// Fast initial spot probe (8s) before posting a durable 0%-CPU StandingOrder bounty so interactive
		// Claude/Hermes/Codex sessions reliably catch live testnet/mainnet offers without blocking 45s on an empty topic.
		collectTimeout = 8 * time.Second
	}

	deal, err := tb.broker.Want(ctx, market.WantRequest{
		Domains:        doms,
		Question:       question,
		OntologyID:     strings.TrimSpace(in.OntologyID),
		MaxSats:        maxSats,
		MinGrade:       strings.TrimSpace(in.MinGrade),
		TargetShard:    targetShard,
		CollectTimeout: collectTimeout,
		RequireZK:      in.RequireZK,
		ZKOnChain:      in.ZKOnChain,
		ZKMinUnits:     in.ZKMinUnits,
	})
	if err == nil && deal != nil && (deal.Status == "settled" || deal.Status == "awaiting_confirmation" || deal.Status == "paid_awaiting_reveal") {
		resp := map[string]any{
			"ok":            true,
			"mode":          "instant_fill",
			"dealId":        deal.DealID,
			"status":        deal.Status,
			"shard":         deal.Shard,
			"priceSats":     deal.PriceSats,
			"paymentTxid":   deal.PaymentTxID,
			"deliveredText": deal.DeliveredText,
			"truthNote":     reasoning.TruthNote,
		}
		if deal.CounterpartyPub != "" {
			resp["sellerPub"] = deal.CounterpartyPub
		}
		return resp, nil
	}

	dealErr := ""
	if deal != nil {
		dealErr = deal.Error
	}
	if postBounty && (deal != nil && deal.Status == "expired" || isZeroOffersOutcome(dealErr, err)) {
		bountyOrder, bErr := tb.broker.StartStandingOrder(ctx, market.StandingOrderInput{
			Domains:     doms,
			Query:       question,
			OntologyID:  strings.TrimSpace(in.OntologyID),
			MaxSats:     maxSats,
			MinGrade:    strings.TrimSpace(in.MinGrade),
			TargetShard: targetShard,
			TTLSeconds:  ttlSec,
			MaxFills:    1,
			RequireZK:   in.RequireZK,
			ZKOnChain:   in.ZKOnChain,
			ZKMinUnits:  in.ZKMinUnits,
		})
		if bErr == nil {
			return map[string]any{
				"ok":          true,
				"mode":        "bounty_posted",
				"domains":     doms,
				"question":    question,
				"maxSats":     maxSats,
				"ttlSeconds":  ttlSec,
				"bountyOrder": bountyOrder,
				"message":     "No immediate capsule matched — posted a live 0%-CPU StandingOrder satoshi bounty on your active Hub(s). As soon as a seller fulfills it, Nektar will SPV-verify and import the capsule automatically.",
				"truthNote":   reasoning.TruthNote,
			}, nil
		}
	}

	if err != nil {
		return nil, err
	}
	if deal != nil && deal.Error != "" {
		return map[string]any{
			"ok":        false,
			"mode":      deal.Status,
			"deal":      deal,
			"error":     deal.Error,
			"truthNote": reasoning.TruthNote,
		}, nil
	}
	return map[string]any{"ok": false, "deal": deal, "truthNote": reasoning.TruthNote}, nil
}

func (tb *Toolbox) loadSellCapsuleFile(
	ctx context.Context,
	fileArg, repo, docPath string,
	allowHostFS bool,
	principalPtr *policy.Principal,
) (newRepo, newText, newPath string, err error) {
	if !allowHostFS {
		return "", "", "", errors.New("sellCapsule: operator token required to read local files over HTTP")
	}
	rawBytes, rErr := os.ReadFile(fileArg)
	if rErr != nil {
		return "", "", "", fmt.Errorf("sellCapsule: read %s: %w", fileArg, rErr)
	}
	if strings.HasSuffix(strings.ToLower(fileArg), ".nkt") {
		impRes, iErr := tb.mem.ImportCapsuleAuthorized(ctx, rawBytes, "", repo, "", true, principalPtr)
		if iErr != nil {
			return "", "", "", fmt.Errorf("sellCapsule: import .nkt %s: %w", fileArg, iErr)
		}
		if repo == "" {
			repo = impRes.Repo
		}
		return repo, "", docPath, nil
	}
	if docPath == "" {
		docPath = filepath.Base(fileArg)
	}
	return repo, strings.TrimSpace(string(rawBytes)), docPath, nil
}

func scrubCapsuleText(txt string) (string, int, error) {
	sr := distill.Scrub(txt)
	if sr.Verdict == distill.ScrubBlocked {
		rule := "secret-detected"
		if len(sr.BlockedRules) > 0 {
			rule = sr.BlockedRules[0]
		}
		return "", 0, fmt.Errorf("sellCapsule blocked fail-closed by secret scrubber (%s) — remove credentials/keys before publishing", rule)
	}
	psr := policy.Scrub(sr.SanitizedText)
	if psr.Verdict == policy.ScrubBlocked {
		rule := "secret-detected"
		if len(psr.BlockedRules) > 0 {
			rule = psr.BlockedRules[0]
		}
		return "", 0, fmt.Errorf("sellCapsule blocked fail-closed by policy scrubber (%s) — remove credentials/keys before publishing", rule)
	}
	cleanText := psr.SanitizedText
	if cleanText == "" {
		cleanText = sr.SanitizedText
	}
	return cleanText, len(sr.Redactions) + len(psr.Redactions), nil
}

func (tb *Toolbox) canAutoAnchorCapsule() bool {
	ch := tb.mem.Chain()
	return ch.Network() == "memory" || ch.BalanceSats() > 0 || ch.WalletMode() == "client" //nolint:contextcheck // BalanceSats has no ctx
}

func (tb *Toolbox) attachSellCapsuleAttributionAndExport(
	ctx context.Context,
	out map[string]any,
	repo, exportPath string,
	allowHostFS bool,
	cc CallerContext,
) error {
	handle := strings.TrimSpace(os.Getenv("NEKTAR_HANDLE"))
	var activeHubs []string
	if tb.disc != nil {
		activeHubs = tb.disc.ActiveHosts() //nolint:contextcheck // ActiveHosts has no ctx
	}
	if handle == "" && tb.mem != nil && tb.mem.Chain() != nil && len(activeHubs) > 0 {
		if u, uErr := url.Parse(activeHubs[0]); uErr == nil && u.Host != "" {
			handle = fmt.Sprintf("nektar://pub/%s@%s", tb.mem.Chain().IdentityPubHex(), u.Host)
		}
	}
	if handle != "" {
		out["creatorHandle"] = handle
	}
	if len(activeHubs) > 0 {
		out["announcedHubs"] = activeHubs
	}

	if capRes, _, rawNKT, cErr := tb.mem.ExportCapsuleAuthorized(ctx, repo, "", "", cc.Principal, cc.DisallowBorg); cErr == nil && capRes != nil {
		out["capsule"] = map[string]any{
			"chirpUrl":    capRes.ChirpURL,
			"headCommit":  capRes.HeadCommit,
			"sizeBytes":   capRes.SizeBytes,
			"anchorCount": capRes.AnchorCount,
		}
		return writeCapsuleExportFile(out, exportPath, rawNKT, allowHostFS)
	}
	return nil
}

func writeCapsuleExportFile(out map[string]any, exportPath string, rawNKT []byte, allowHostFS bool) error {
	exportDst := strings.TrimSpace(exportPath)
	if exportDst == "" {
		return nil
	}
	if !allowHostFS {
		return errors.New("sellCapsule: operator token required to write exportPath on host")
	}
	if mkErr := os.MkdirAll(filepath.Dir(exportDst), 0o750); mkErr != nil {
		return mkErr
	}
	if wErr := os.WriteFile(exportDst, rawNKT, 0o644); wErr != nil {
		return wErr
	}
	out["exportedFile"] = exportDst
	out["shareCommand"] = fmt.Sprintf("nektar import %s", exportDst)
	return nil
}

// ExecSellCapsule runs the 1-call Hard-Side pipeline: fail-closed PII/secret scrub -> Memory Repo commit ->
// anchor -> auto-arm seller policy -> list & announce OfferAd on active Hubs -> export .nkt metadata/file.
func (tb *Toolbox) ExecSellCapsule(ctx context.Context, in SellCapsuleInput) (any, error) {
	if tb.broker == nil {
		return nil, errors.New("market broker is not attached (start your node with `nektar up`)")
	}
	cc := CallerContextFor(ctx, policy.Principal{})
	allowHostFS := !cc.FromHTTP || cc.IsOperator
	doms := normalizeCapsuleDomains(in.Domains, in.Domain)
	repo := firstNonEmpty(in.Memory, in.Repo, in.Shard)
	txt := firstNonEmpty(in.Text, in.Data)

	var principalPtr *policy.Principal
	if cc.FromHTTP {
		p := cc.Principal
		principalPtr = &p
	}

	if fileArg := strings.TrimSpace(in.File); fileArg != "" {
		fRepo, fTxt, fPath, fErr := tb.loadSellCapsuleFile(ctx, fileArg, repo, in.Path, allowHostFS, principalPtr)
		if fErr != nil {
			return nil, fErr
		}
		repo, in.Path = fRepo, fPath
		if fTxt != "" {
			txt = fTxt
		}
	}

	var committedSeq int64
	var anchorTxID string
	var redactedCount int
	if txt != "" {
		cleanText, redactions, sErr := scrubCapsuleText(txt)
		if sErr != nil {
			return nil, sErr
		}
		redactedCount = redactions
		if repo == "" {
			repo = deriveCapsuleRepoName(doms[0], cleanText)
		}
		docPath := firstNonEmpty(in.Path, "CAPSULE.md")
		remRes, rErr := tb.mem.Remember(ctx, memory.RememberInput{
			Shard:         repo,
			Path:          docPath,
			Text:          cleanText,
			Class:         doms[0],
			Source:        "capsule:sell",
			CommitMessage: firstNonEmpty(in.Description, in.Desc, "Publish verified capsule ("+doms[0]+")"),
			Public:        true,
			Distilled:     true,
			Ontology:      strings.TrimSpace(in.OntologyID),
			Principal:     principalPtr,
			AutoAnchor:    tb.canAutoAnchorCapsule() && allowHostFS, //nolint:contextcheck // BalanceSats has no ctx
		})
		if rErr != nil {
			return nil, rErr
		}
		committedSeq, anchorTxID = remRes.Seq, remRes.AnchorTxID
	}

	if repo == "" {
		return nil, errors.New("sellCapsule: provide `text` (inline runbook/facts to package & sell) or an existing `repo`/`shard`")
	}

	if anchorTxID == "" && allowHostFS && tb.canAutoAnchorCapsule() { //nolint:contextcheck // BalanceSats has no ctx
		if aRes, aErr := tb.mem.AnchorShard(ctx, repo); aErr == nil && aRes != nil {
			anchorTxID = aRes.TxID
		}
	}

	tb.ensureAutoTradingPolicy(allowHostFS) //nolint:contextcheck // policy helpers call non-ctx store/market methods

	price := in.PriceSats
	if price == 0 {
		price = 50
	}
	desc := firstNonEmpty(in.Description, in.Desc, fmt.Sprintf("Verified %s capsule (%s)", doms[0], repo))
	armRes, err := tb.broker.ArmSell(ctx, market.SellInput{
		Shard:          repo,
		Domains:        doms,
		PriceSats:      price,
		QueryPriceSats: in.QueryPriceSats,
		FreshnessClass: canonicalizeSellFreshness(in.FreshnessClass),
		UsageRights:    canonicalizeSellUsageRights(in.UsageRights),
		Description:    desc,
		PreviewSample:  in.PreviewSample,
		OntologyID:     strings.TrimSpace(in.OntologyID),
		AllowRaw:       true,
	})
	if err != nil {
		return nil, err
	}
	if in.Active != nil && !*in.Active {
		_ = tb.mem.DB().SetSellListingActive(repo, false)
		if tb.broker != nil {
			_ = tb.broker.RetireSellListing(ctx, repo)
		}
	}

	out := map[string]any{
		"ok":             true,
		"repo":           repo,
		"shard":          repo,
		"domains":        armRes.Domains,
		"priceSats":      armRes.PriceSats,
		"quotingReady":   armRes.QuotingReady,
		"blockedReasons": armRes.BlockedReasons,
		"redactedPii":    redactedCount,
		"listing":        armRes,
	}
	if committedSeq > 0 {
		out["seq"] = committedSeq
	}
	if anchorTxID != "" {
		out["anchorTxid"] = anchorTxID
	}
	if err := tb.attachSellCapsuleAttributionAndExport(ctx, out, repo, in.ExportPath, allowHostFS, cc); err != nil {
		return nil, err
	}
	return out, nil
}

func (tb *Toolbox) readCapsuleImportSource(ctx context.Context, in ImportCapsuleInput, allowHostFS bool) (raw []byte, chirpURL, sourceOrigin string, err error) {
	src := strings.TrimSpace(in.Source)
	switch {
	case strings.TrimSpace(in.CapsuleBase64) != "":
		dec, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(in.CapsuleBase64))
		if dErr != nil {
			return nil, "", "", fmt.Errorf("importCapsule: invalid capsuleBase64: %w", dErr)
		}
		return dec, "", "", nil
	case strings.HasPrefix(strings.ToLower(src), "chirp://"):
		return nil, src, "", nil
	case strings.HasPrefix(strings.ToLower(src), "http://") || strings.HasPrefix(strings.ToLower(src), "https://"):
		return tb.fetchCapsuleHTTP(ctx, src)
	case src != "":
		if !allowHostFS {
			return nil, "", "", errors.New("importCapsule: operator token required to read local file paths over HTTP")
		}
		body, rErr := os.ReadFile(src)
		if rErr != nil {
			return nil, "", "", fmt.Errorf("importCapsule: read %s: %w", src, rErr)
		}
		return body, "", "", nil
	default:
		return nil, "", "", errors.New("importCapsule: provide `source` (.nkt file path, https:// URL, or chirp:// URI) or `capsuleBase64`")
	}
}

func (tb *Toolbox) fetchCapsuleHTTP(ctx context.Context, src string) ([]byte, string, string, error) {
	sourceOrigin := ""
	if u, uErr := url.Parse(src); uErr == nil && u.Scheme != "" && u.Host != "" {
		sourceOrigin = u.Scheme + "://" + u.Host
	}
	hc := tb.httpClient
	if hc == nil {
		hc = &http.Client{Timeout: 20 * time.Second}
	}
	req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if rErr != nil {
		return nil, "", "", fmt.Errorf("importCapsule: invalid URL %q: %w", src, rErr)
	}
	resp, dErr := hc.Do(req)
	if dErr != nil {
		return nil, "", "", fmt.Errorf("importCapsule: fetch %s: %w", src, dErr)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", fmt.Errorf("importCapsule: fetch %s returned HTTP %d", src, resp.StatusCode)
	}
	body, bErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if bErr != nil {
		return nil, "", "", fmt.Errorf("importCapsule: read %s: %w", src, bErr)
	}
	return body, "", sourceOrigin, nil
}

func (tb *Toolbox) attachCreatorHubDiscovery(ctx context.Context, out map[string]any, in ImportCapsuleInput, sourceOrigin string, allowHostFS bool) {
	if tb.disc == nil {
		return
	}
	candidateHub := sourceOrigin
	verifiedCreator := false
	if handle := strings.TrimSpace(in.CreatorHandle); handle != "" {
		// Require cryptographic bdns / BRC-169 / TOFU-pinned handle verification via ResolveAgentCtx
		// before trusting any creator Hub URL (never unverified AnnounceAd claims or blind @domain slicing).
		if peer, rErr := tb.disc.ResolveAgentCtx(ctx, handle); rErr == nil && len(peer.Hosts) > 0 {
			candidateHub = peer.Hosts[0]
			verifiedCreator = true
			out["creator"] = map[string]any{"handle": handle, "pub": peer.Pub, "hosts": peer.Hosts}
		} else if candidateHub == "" {
			if idx := strings.LastIndex(handle, "@"); idx > 0 && idx+1 < len(handle) {
				out["suggestedHubJoin"] = fmt.Sprintf("nektar hub join https://%s", handle[idx+1:])
			}
			return
		}
	}
	if candidateHub == "" {
		return
	}
	if in.JoinCreatorHub != nil && *in.JoinCreatorHub && allowHostFS && (verifiedCreator || sourceOrigin != "") {
		if joinedURL, _, jErr := tb.disc.JoinHost(ctx, candidateHub); jErr == nil {
			out["joinedHub"] = joinedURL
		}
		return
	}
	out["suggestedHubJoin"] = fmt.Sprintf("nektar hub join %s", candidateHub)
}

// ExecImportCapsule verifies and imports a portable .nkt Memory Capsule from a local path, https:// URL,
// chirp:// URI, or inline base64 payload, and bridges the user to the creator's LightBSV handle / Hub.
func (tb *Toolbox) ExecImportCapsule(ctx context.Context, in ImportCapsuleInput) (any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	allowHostFS := !cc.FromHTTP || cc.IsOperator
	var principalPtr *policy.Principal
	if cc.FromHTTP {
		p := cc.Principal
		principalPtr = &p
	}

	raw, chirpURL, sourceOrigin, err := tb.readCapsuleImportSource(ctx, in, allowHostFS)
	if err != nil {
		return nil, err
	}

	impRes, err := tb.mem.ImportCapsuleWithOpts(ctx, raw, chirpURL, firstNonEmpty(in.Memory, in.Repo, in.Shard), in.Branch, true, &memory.CapsuleImportOpts{
		Principal:     principalPtr,
		MergeStrategy: in.Strategy,
		Resolutions:   in.Resolutions,
	})
	if err != nil {
		return nil, err
	}

	out := map[string]any{
		"ok":        true,
		"imported":  impRes,
		"repo":      impRes.Repo,
		"truthNote": reasoning.TruthNote,
	}
	tb.attachCreatorHubDiscovery(ctx, out, in, sourceOrigin, allowHostFS)
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
