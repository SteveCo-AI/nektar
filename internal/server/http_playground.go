package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

// PurchaseProvenance describes the settled BSV market deal that imported a bought memory.
type PurchaseProvenance struct {
	SellerHandle string `json:"sellerHandle"`
	SellerPub    string `json:"sellerPub"`
	HubName      string `json:"hubName"`
	HubURL       string `json:"hubUrl"`
	PriceSats    uint64 `json:"priceSats"`
	DealTxID     string `json:"dealTxid"`
	PurchasedAt  int64  `json:"purchasedAt"`
	OfferTitle   string `json:"offerTitle"`
}

// PlaygroundToolTrace records one timed tool step executed during a Playground turn.
type PlaygroundToolTrace struct {
	Tool   string `json:"tool"`
	Ms     int64  `json:"ms"`
	Detail string `json:"detail"`
}

// PlaygroundRecalledFragment summarizes one memory fragment recalled for a Playground turn.
type PlaygroundRecalledFragment struct {
	Shard    string              `json:"shard"`
	Seq      int64               `json:"seq"`
	Text     string              `json:"text"`
	Origin   string              `json:"origin"`
	Purchase *PurchaseProvenance `json:"purchase,omitempty"`
	Settled  bool                `json:"settled"`
	Branch   string              `json:"branch,omitempty"`
	Rev      int                 `json:"rev,omitempty"`
	Level    int                 `json:"level,omitempty"`
	AORGKind core.AORGKind       `json:"aorgKind,omitempty"`
}

// PlaygroundCitedSource extends memory.CitedSource with market purchase provenance for SEP-1865 popovers.
type PlaygroundCitedSource struct {
	memory.CitedSource
	Origin      string              `json:"origin,omitempty"`
	Purchase    *PurchaseProvenance `json:"purchase,omitempty"`
	BlockHeight int64               `json:"blockHeight,omitempty"`
	Branch      string              `json:"branch,omitempty"`
	Rev         int                 `json:"rev,omitempty"`
}

// PlaygroundMCPAppMeta points MCP App hosts to the inline SEP-1865 grounded-answer view.
type PlaygroundMCPAppMeta struct {
	ResourceURI string `json:"resourceUri"`
	MimeType    string `json:"mimeType"`
	ToolName    string `json:"toolName"`
}

// PlaygroundResult is the canonical structured response returned by `/v1/playground/ask`
// and question-mode MCP `groundedAnswer`.
type PlaygroundResult struct {
	OK                bool                         `json:"ok"`
	Mode              string                       `json:"mode"`
	ModelLabel        string                       `json:"modelLabel"`
	McpApp            PlaygroundMCPAppMeta         `json:"mcpApp"`
	Question          string                       `json:"question"`
	Scope             string                       `json:"scope"`
	Grounded          bool                         `json:"grounded"`
	Verdict           string                       `json:"verdict"`
	Answer            string                       `json:"answer"`
	LinkedAnswer      string                       `json:"linkedAnswer,omitempty"`
	RefLinkedAnswer   string                       `json:"refLinkedAnswer,omitempty"`
	Footer            string                       `json:"footer,omitempty"`
	ReceiptToken      string                       `json:"receiptToken,omitempty"`
	VerifyURL         string                       `json:"verifyUrl,omitempty"`
	VerifiedSpans     []memory.VerifiedSpan        `json:"verifiedSpans,omitempty"`
	Sources           []PlaygroundCitedSource      `json:"sources,omitempty"`
	CitationsChecked  int                          `json:"citationsChecked,omitempty"`
	CitationsMined    int                          `json:"citationsMined,omitempty"`
	TruthNote         string                       `json:"truthNote"`
	DerivedVertex     *memory.RememberResult       `json:"derivedVertex,omitempty"`
	CallerClearance   *int                         `json:"callerClearance,omitempty"`
	AllowUnanchored   *bool                        `json:"allowUnanchored,omitempty"`
	HiddenByClearance int                          `json:"hiddenByClearance,omitempty"`
	BlockedUnanchored int                          `json:"blockedUnanchored,omitempty"`
	ProofMode         string                       `json:"proofMode,omitempty"`
	PinnedSnapshot    *bool                        `json:"pinnedSnapshot,omitempty"`
	RecalledFragments []PlaygroundRecalledFragment `json:"recalledFragments"`
	ToolTrace         []PlaygroundToolTrace        `json:"toolTrace"`
}

type playgroundGateOpts struct {
	callerClearance *int
	allowUnanchored *bool
}

type playgroundGateResult struct {
	hiddenByClearance int
	blockedUnanchored int
	traceSteps        []PlaygroundToolTrace
}

func defaultPlaygroundMCPApp() PlaygroundMCPAppMeta {
	return PlaygroundMCPAppMeta{
		ResourceURI: MCPAppGroundedAnswerURI,
		MimeType:    MCPAppMIMEType,
		ToolName:    "groundedAnswer",
	}
}

func normalizePlaygroundScope(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "mine":
		return "mine"
	case "bought":
		return "bought"
	default:
		return "all"
	}
}

func isInternalSkillShard(shard, text string) bool {
	sh := strings.ToLower(strings.TrimSpace(shard))
	if sh == "skills" || strings.HasPrefix(sh, "skills/") {
		return true
	}
	raw := strings.TrimSpace(text)
	return strings.Contains(raw, `"nektar-skill`) || strings.HasPrefix(strings.ToLower(raw), "[file:skills/")
}

func buildBoughtProvenanceMap(db *store.DB) map[string]*PurchaseProvenance {
	out := make(map[string]*PurchaseProvenance)
	if db == nil {
		return out
	}
	deals, err := db.ListDeals(200)
	if err != nil {
		return out
	}
	for _, d := range deals {
		if d.Role != "buyer" || d.Status != "settled" || strings.TrimSpace(d.Shard) == "" {
			continue
		}
		if _, exists := out[d.Shard]; exists {
			continue
		}
		handle := shortStr(d.CounterpartyPub, 14)
		if handle == "" {
			handle = "market-seller"
		}
		out[d.Shard] = &PurchaseProvenance{
			SellerHandle: handle,
			SellerPub:    d.CounterpartyPub,
			HubName:      "Connected Hub",
			HubURL:       "",
			PriceSats:    d.PriceSats,
			DealTxID:     d.PaymentTxID,
			PurchasedAt:  d.UpdatedAt,
			OfferTitle:   strings.ReplaceAll(d.Shard, "-", " "),
		}
	}
	return out
}

func fragmentOriginAndPurchase(shard, originTier string, boughtMap map[string]*PurchaseProvenance) (string, *PurchaseProvenance) {
	if p := boughtMap[shard]; p != nil {
		return "bought", p
	}
	low := strings.ToLower(strings.TrimSpace(shard))
	if originTier == "purchased" || strings.HasPrefix(low, "bought-") || strings.HasPrefix(low, "bought/") || strings.HasPrefix(low, "market-") {
		return "bought", nil
	}
	return "authored", nil
}

func (tb *Toolbox) recallForPlayground(ctx context.Context, question, scope, notebook string) ([]memory.RecalledFragment, map[string]*PurchaseProvenance, int64, error) {
	t0 := time.Now()
	cc := CallerContextFor(ctx, policy.Principal{})
	in := memory.RecallInput{
		Memory:               strings.TrimSpace(notebook),
		Query:                strings.TrimSpace(question),
		Limit:                18,
		VerifySPV:            true,
		AllowUnanchoredDraft: true,
	}
	if cc.FromHTTP {
		in.Principal = cc.Principal
		in.DisallowBorg = cc.DisallowBorg
	}
	_, rawItems, err := tb.mem.RecallAllShards(ctx, in)
	if err != nil {
		return nil, nil, max(int64(1), time.Since(t0).Milliseconds()), err
	}
	boughtMap := buildBoughtProvenanceMap(tb.mem.DB())
	queryTerms := extractPlaygroundQueryTerms(question)
	filtered := make([]memory.RecalledFragment, 0, len(rawItems))
	for _, item := range rawItems {
		if isInternalSkillShard(item.Shard, item.Text) || strings.TrimSpace(item.Text) == "" {
			continue
		}
		if len(queryTerms) > 0 && !playgroundFragmentMatchesTerms(queryTerms, item) {
			continue
		}
		origin, _ := fragmentOriginAndPurchase(item.Shard, item.OriginTier, boughtMap)
		if scope == "bought" && origin != "bought" {
			continue
		}
		if scope == "mine" && origin == "bought" {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered, boughtMap, max(int64(1), time.Since(t0).Milliseconds()), nil
}

var playgroundStopwords = map[string]bool{
	"about": true, "after": true, "also": true, "and": true, "any": true, "are": true,
	"before": true, "been": true, "being": true, "both": true, "but": true, "can": true,
	"could": true, "did": true, "does": true, "done": true, "for": true, "from": true,
	"get": true, "give": true, "had": true, "has": true, "have": true, "her": true,
	"here": true, "him": true, "his": true, "how": true, "into": true, "its": true,
	"just": true, "know": true, "let": true, "like": true, "may": true, "memories": true,
	"memory": true, "more": true, "most": true, "not": true, "now": true, "off": true,
	"one": true, "only": true, "our": true, "out": true, "over": true, "please": true,
	"saved": true, "say": true, "see": true, "she": true, "should": true, "show": true,
	"some": true, "tell": true, "than": true, "that": true, "the": true, "their": true,
	"them": true, "then": true, "there": true, "these": true, "they": true, "this": true,
	"those": true, "through": true, "too": true, "under": true, "use": true, "very": true,
	"was": true, "were": true, "what": true, "when": true, "where": true, "which": true,
	"while": true, "who": true, "why": true, "will": true, "with": true, "would": true,
	"you": true, "your": true,
}

func extractPlaygroundQueryTerms(question string) []string {
	var out []string
	seen := make(map[string]bool)
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		tok := cur.String()
		cur.Reset()
		if len(tok) < 3 || playgroundStopwords[tok] || seen[tok] {
			return
		}
		seen[tok] = true
		out = append(out, tok)
	}
	for _, r := range strings.ToLower(question) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func playgroundFragmentMatchesTerms(terms []string, item memory.RecalledFragment) bool {
	haystack := strings.ToLower(item.Shard + " " + item.Path + " " + item.Text)
	for _, tok := range terms {
		if strings.Contains(haystack, tok) {
			return true
		}
	}
	return false
}

func appendOverrideFragmentCitations(h memory.RecalledFragment, overrideAnswer string, cites *[]reasoning.FragmentRef, quotes *[]reasoning.QuoteCite) {
	matchedAnyClaim := false
	for _, cl := range h.Claims {
		if !cl.Active || strings.TrimSpace(cl.Text) == "" {
			continue
		}
		q := firstClauseQuote(cl.Text, overrideAnswer)
		if q != "" && strings.Contains(strings.ToLower(overrideAnswer), strings.ToLower(q)) {
			sel := reasoning.ClaimAt(cl.Index)
			*cites = append(*cites, reasoning.FragmentRef{Shard: h.Shard, Seq: h.Seq, Claim: sel, ClaimHash: cl.ClaimHash})
			*quotes = append(*quotes, reasoning.QuoteCite{Shard: h.Shard, Seq: h.Seq, Claim: sel, Quote: q})
			matchedAnyClaim = true
		}
	}
	if matchedAnyClaim {
		return
	}
	*cites = append(*cites, reasoning.FragmentRef{Shard: h.Shard, Seq: h.Seq})
	if q := firstClauseQuote(h.Text, overrideAnswer); q != "" {
		*quotes = append(*quotes, reasoning.QuoteCite{Shard: h.Shard, Seq: h.Seq, Quote: q})
	}
}

func buildPlaygroundClaimsFromFragments(top []memory.RecalledFragment, overrideAnswer string) []reasoning.Claim {
	if strings.TrimSpace(overrideAnswer) != "" {
		cites := make([]reasoning.FragmentRef, 0, len(top))
		quotes := make([]reasoning.QuoteCite, 0, len(top))
		for _, h := range top {
			appendOverrideFragmentCitations(h, overrideAnswer, &cites, &quotes)
		}
		return []reasoning.Claim{{
			Text:   strings.TrimSpace(overrideAnswer),
			Cites:  cites,
			Quotes: quotes,
		}}
	}
	const maxPlaygroundAtomicClaims = 16
	claims := make([]reasoning.Claim, 0, len(top)*2)
	for _, h := range top {
		if len(h.Claims) > 0 {
			for _, cl := range h.Claims {
				if !cl.Active {
					continue
				}
				ct := strings.TrimSpace(cl.Text)
				if ct == "" {
					continue
				}
				sel := reasoning.ClaimAt(cl.Index)
				claims = append(claims, reasoning.Claim{
					Text:    ct,
					Literal: cl.Literal,
					Cites:   []reasoning.FragmentRef{{Shard: h.Shard, Seq: h.Seq, Claim: sel, ClaimHash: cl.ClaimHash}},
					Quotes:  []reasoning.QuoteCite{{Shard: h.Shard, Seq: h.Seq, Claim: sel, Quote: shortStr(ct, 160)}},
				})
				if len(claims) >= maxPlaygroundAtomicClaims {
					return claims
				}
			}
			continue
		}
		txt := strings.TrimSpace(h.Text)
		if txt == "" {
			continue
		}
		quote := shortStr(txt, 160)
		claims = append(claims, reasoning.Claim{
			Text:   txt,
			Cites:  []reasoning.FragmentRef{{Shard: h.Shard, Seq: h.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: h.Shard, Seq: h.Seq, Quote: quote}},
		})
		if len(claims) >= maxPlaygroundAtomicClaims {
			return claims
		}
	}
	return claims
}

func firstClauseQuote(srcText, draftAnswer string) string {
	srcLow := strings.ToLower(srcText)
	words := strings.Fields(draftAnswer)
	for n := min(len(words), 6); n >= 2; n-- {
		for i := 0; i+n <= len(words); i++ {
			cand := strings.Trim(strings.Join(words[i:i+n], " "), ".,;:!?\"'()[]{}")
			if len(cand) >= 6 && strings.Contains(srcLow, strings.ToLower(cand)) {
				return cand
			}
		}
	}
	return shortStr(strings.TrimSpace(srcText), 120)
}

func (tb *Toolbox) enrichPlaygroundSources(sources []memory.CitedSource, boughtMap map[string]*PurchaseProvenance) []PlaygroundCitedSource {
	out := make([]PlaygroundCitedSource, 0, len(sources))
	for _, src := range sources {
		origin, purch := fragmentOriginAndPurchase(src.Shard, "", boughtMap)
		branch := "main"
		if tb.mem != nil && tb.mem.DB() != nil {
			branch = readActiveBranchKV(tb.mem.DB(), src.Shard)
		}
		out = append(out, PlaygroundCitedSource{
			CitedSource: src,
			Origin:      origin,
			Purchase:    purch,
			Branch:      branch,
			Rev:         max(1, src.HistoryCount),
		})
	}
	return out
}

func applyPlaygroundGates(items []memory.RecalledFragment, gates playgroundGateOpts) ([]memory.RecalledFragment, playgroundGateResult) {
	if gates.callerClearance == nil && gates.allowUnanchored == nil {
		return items, playgroundGateResult{}
	}
	maxClearance := 100
	if gates.callerClearance != nil {
		maxClearance = *gates.callerClearance
	}
	allowDrafts := true
	if gates.allowUnanchored != nil {
		allowDrafts = *gates.allowUnanchored
	}
	kept := make([]memory.RecalledFragment, 0, len(items))
	var gr playgroundGateResult
	for _, item := range items {
		if gates.callerClearance != nil && item.Level > maxClearance {
			gr.hiddenByClearance++
			continue
		}
		if !allowDrafts && item.AnchorState != "mined" {
			gr.blockedUnanchored++
			continue
		}
		kept = append(kept, item)
	}
	if gr.hiddenByClearance > 0 {
		gr.traceSteps = append(gr.traceSteps, PlaygroundToolTrace{
			Tool:   "clearance-gate",
			Ms:     1,
			Detail: fmt.Sprintf("%d fragment(s) hidden above L%d clearance", gr.hiddenByClearance, maxClearance),
		})
	}
	if gr.blockedUnanchored > 0 {
		gr.traceSteps = append(gr.traceSteps, PlaygroundToolTrace{
			Tool:   "spv-gate",
			Ms:     1,
			Detail: fmt.Sprintf("%d unsealed draft(s) blocked before decrypt", gr.blockedUnanchored),
		})
	}
	return kept, gr
}

func buildPlaygroundRecalledList(db *store.DB, top []memory.RecalledFragment, boughtMap map[string]*PurchaseProvenance) []PlaygroundRecalledFragment {
	out := make([]PlaygroundRecalledFragment, 0, len(top))
	for _, h := range top {
		origin, purch := fragmentOriginAndPurchase(h.Shard, h.OriginTier, boughtMap)
		branch := "main"
		if db != nil {
			branch = readActiveBranchKV(db, h.Shard)
		}
		out = append(out, PlaygroundRecalledFragment{
			Shard:    h.Shard,
			Seq:      h.Seq,
			Text:     h.Text,
			Origin:   origin,
			Purchase: purch,
			Settled:  h.AnchorState == "mined",
			Branch:   branch,
			Rev:      1,
			Level:    h.Level,
			AORGKind: h.AORGKind,
		})
	}
	return out
}

// RunPlaygroundLocal executes Recall -> GroundedAnswer -> VerifyReceipt using real local Nektar storage.
func (tb *Toolbox) RunPlaygroundLocal(ctx context.Context, question, scope, notebook string) (*PlaygroundResult, error) {
	return tb.RunPlaygroundLocalWithGates(ctx, question, scope, notebook, playgroundGateOpts{})
}

// RunPlaygroundLocalWithGates runs local Playground recall + grounding with optional clearance and SPV gates.
func (tb *Toolbox) RunPlaygroundLocalWithGates(ctx context.Context, question, scope, notebook string, gates playgroundGateOpts) (*PlaygroundResult, error) {
	q := strings.TrimSpace(question)
	if q == "" {
		return nil, errors.New("question is required")
	}
	cleanScope := normalizePlaygroundScope(scope)
	rawHits, boughtMap, recallMs, err := tb.recallForPlayground(ctx, q, cleanScope, notebook)
	if err != nil {
		return nil, err
	}
	hits, gateRes := applyPlaygroundGates(rawHits, gates)
	if len(hits) == 0 {
		trace := []PlaygroundToolTrace{
			{Tool: "recall", Ms: recallMs, Detail: fmt.Sprintf("0 fragments passed gates (scope: %s)", cleanScope)},
		}
		trace = append(trace, gateRes.traceSteps...)
		return &PlaygroundResult{
			OK:                true,
			Mode:              "local",
			ModelLabel:        "Nektar Local Recall",
			McpApp:            defaultPlaygroundMCPApp(),
			Question:          q,
			Scope:             cleanScope,
			Grounded:          false,
			Verdict:           "ungrounded",
			Answer:            fmt.Sprintf("No readable memory matched %q under current clearance and SPV settings. Under Nektar's grounding rules, no unverified answer or receipt was generated.", q),
			TruthNote:         reasoning.TruthNote,
			CallerClearance:   gates.callerClearance,
			AllowUnanchored:   gates.allowUnanchored,
			HiddenByClearance: gateRes.hiddenByClearance,
			BlockedUnanchored: gateRes.blockedUnanchored,
			RecalledFragments: []PlaygroundRecalledFragment{},
			ToolTrace:         trace,
		}, nil
	}
	top := hits
	if len(top) > 3 {
		top = top[:3]
	}
	res, err := tb.groundAndVerifyPlayground(ctx, playgroundGroundOpts{
		question:   q,
		scope:      cleanScope,
		mode:       "local",
		modelLabel: "Nektar Local Recall",
		hitsCount:  len(hits),
		top:        top,
		boughtMap:  boughtMap,
		recallMs:   recallMs,
		extraTrace: gateRes.traceSteps,
	})
	if res != nil {
		res.CallerClearance = gates.callerClearance
		res.AllowUnanchored = gates.allowUnanchored
		res.HiddenByClearance = gateRes.hiddenByClearance
		res.BlockedUnanchored = gateRes.blockedUnanchored
	}
	return res, err
}

type playgroundGroundOpts struct {
	question    string
	scope       string
	mode        string
	modelLabel  string
	draftAnswer string
	hitsCount   int
	top         []memory.RecalledFragment
	boughtMap   map[string]*PurchaseProvenance
	recallMs    int64
	extraTrace  []PlaygroundToolTrace
}

func (tb *Toolbox) groundAndVerifyPlayground(ctx context.Context, opts playgroundGroundOpts) (*PlaygroundResult, error) {
	tGround := time.Now()
	claims := buildPlaygroundClaimsFromFragments(opts.top, opts.draftAnswer)
	gaRes, err := tb.ExecGroundedAnswer(ctx, memory.GroundedAnswerInput{
		Claims:               claims,
		Mode:                 "remove",
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		return nil, err
	}
	groundMs := max(int64(1), time.Since(tGround).Milliseconds())
	trace := []PlaygroundToolTrace{
		{Tool: "recall", Ms: opts.recallMs, Detail: fmt.Sprintf("%d fragment(s) matched (scope: %s)", opts.hitsCount, opts.scope)},
	}
	trace = append(trace, opts.extraTrace...)

	if gaRes == nil || strings.TrimSpace(gaRes.ReceiptToken) == "" {
		return &PlaygroundResult{
			OK:                true,
			Mode:              opts.mode,
			ModelLabel:        opts.modelLabel,
			McpApp:            defaultPlaygroundMCPApp(),
			Question:          opts.question,
			Scope:             opts.scope,
			Grounded:          false,
			Verdict:           "ungrounded",
			Answer:            fmt.Sprintf("Recalled memories did not support a verifiable grounded answer for %q. Under Nektar's honesty rules, no receipt was issued.", opts.question),
			TruthNote:         reasoning.TruthNote,
			RecalledFragments: buildPlaygroundRecalledList(tb.mem.DB(), opts.top, opts.boughtMap),
			ToolTrace:         trace,
		}, nil
	}

	ver, _ := tb.mem.VerifyReceipt(ctx, gaRes.ReceiptToken)
	verdict := "amber"
	var spans []memory.VerifiedSpan
	var cited []PlaygroundCitedSource
	checked, mined := len(opts.top), 0
	answer := strings.TrimSpace(gaRes.Answer)
	if ver != nil {
		if ver.Verdict != "" {
			verdict = ver.Verdict
		}
		spans = ver.VerifiedSpans
		cited = tb.enrichPlaygroundSources(ver.Sources, opts.boughtMap)
		checked = ver.CitationsChecked
		mined = ver.CitationsMined
		if ver.Receipt != nil && strings.TrimSpace(ver.Receipt.Answer) != "" {
			answer = ver.Receipt.Answer
		}
	}
	trace = append(trace, PlaygroundToolTrace{
		Tool:   "groundedAnswer",
		Ms:     groundMs,
		Detail: fmt.Sprintf("Signed %s… (%d cited)", shortStr(gaRes.ReceiptToken, 22), checked),
	})

	verifyURL := strings.TrimSpace(gaRes.VerifyURL)
	if verifyURL == "" {
		verifyURL = "/verify#" + url.PathEscape(gaRes.ReceiptToken)
	}
	rawSources := gaRes.Sources
	if ver != nil && len(ver.Sources) > 0 {
		rawSources = ver.Sources
	}
	if len(spans) == 0 && len(gaRes.VerifiedSpans) > 0 {
		spans = gaRes.VerifiedSpans
	}
	linkedAnswer := memory.BuildLinkedAnswerWithSources(answer, spans, rawSources, verifyURL)
	refLinkedAnswer := memory.BuildReferenceLinkedAnswer(answer, spans, rawSources, verifyURL)
	footer := gaRes.Footer
	if footer == "" {
		footer = fmt.Sprintf("receipt: %s\nverify: %s", gaRes.ReceiptToken, verifyURL)
	}

	return &PlaygroundResult{
		OK:                true,
		Mode:              opts.mode,
		ModelLabel:        opts.modelLabel,
		McpApp:            defaultPlaygroundMCPApp(),
		Question:          opts.question,
		Scope:             opts.scope,
		Grounded:          true,
		Verdict:           verdict,
		Answer:            answer,
		LinkedAnswer:      linkedAnswer,
		RefLinkedAnswer:   refLinkedAnswer,
		Footer:            footer,
		ReceiptToken:      gaRes.ReceiptToken,
		VerifyURL:         verifyURL,
		VerifiedSpans:     spans,
		Sources:           cited,
		CitationsChecked:  checked,
		CitationsMined:    mined,
		TruthNote:         reasoning.TruthNote,
		RecalledFragments: buildPlaygroundRecalledList(tb.mem.DB(), opts.top, opts.boughtMap),
		ToolTrace:         trace,
	}, nil
}

func (a *App) handlePlaygroundAsk(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Question        string `json:"question"`
		Mode            string `json:"mode"`
		Scope           string `json:"scope"`
		Notebook        string `json:"notebook"`
		ClientLabel     string `json:"clientLabel"`
		CallerClearance *int   `json:"callerClearance,omitempty"`
		AllowUnanchored *bool  `json:"allowUnanchored,omitempty"`
		ProofMode       string `json:"proofMode,omitempty"`
		PinnedSnapshot  *bool  `json:"pinnedSnapshot,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	q := strings.TrimSpace(in.Question)
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Please enter a question to test your memory."})
		return
	}
	mode := "local"
	if strings.EqualFold(strings.TrimSpace(in.Mode), "live-llm") {
		mode = "live-llm"
	}
	cleanScope := normalizePlaygroundScope(in.Scope)
	ctx := r.Context()
	if strings.TrimSpace(in.ClientLabel) != "" {
		ctx = WithCallerLabel(ctx, in.ClientLabel)
	}
	gates := playgroundGateOpts{
		callerClearance: in.CallerClearance,
		allowUnanchored: in.AllowUnanchored,
	}

	if mode == "local" {
		res, err := a.toolbox.RunPlaygroundLocalWithGates(ctx, q, cleanScope, in.Notebook, gates)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if res != nil {
			if strings.TrimSpace(in.ProofMode) != "" {
				res.ProofMode = strings.TrimSpace(in.ProofMode)
			}
			res.PinnedSnapshot = in.PinnedSnapshot
		}
		a.auditPlaygroundResult(in.ClientLabel, in.Notebook, gates, res)
		if res.Grounded && res.ReceiptToken != "" {
			a.recordTTFV()
			a.BroadcastDashboardEvent("grounded")
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	a.handlePlaygroundLiveLLM(ctx, w, playgroundLiveLLMReq{
		question:    q,
		scope:       cleanScope,
		notebook:    in.Notebook,
		clientLabel: in.ClientLabel,
		gates:       gates,
	})
}

type playgroundLiveLLMReq struct {
	question    string
	scope       string
	notebook    string
	clientLabel string
	gates       playgroundGateOpts
}

func (a *App) auditPlaygroundResult(clientLabel, notebook string, gates playgroundGateOpts, res *PlaygroundResult) {
	if res == nil {
		return
	}
	actor := firstNonEmpty(strings.TrimSpace(clientLabel), "Playground")
	callerClr := 100
	if gates.callerClearance != nil {
		callerClr = *gates.callerClearance
	}
	shard := firstNonEmpty(strings.TrimSpace(notebook), "all")
	var seq int64
	reqClr := 0
	if len(res.RecalledFragments) > 0 {
		shard = res.RecalledFragments[0].Shard
		seq = res.RecalledFragments[0].Seq
		reqClr = res.RecalledFragments[0].Level
	}
	outcome := "allowed"
	detail := fmt.Sprintf("%d fragment(s) recalled", len(res.RecalledFragments))
	if res.HiddenByClearance > 0 && len(res.RecalledFragments) == 0 {
		outcome = "blocked_clearance"
		detail = fmt.Sprintf("%d fragment(s) hidden above L%d", res.HiddenByClearance, callerClr)
	} else if res.BlockedUnanchored > 0 && len(res.RecalledFragments) == 0 {
		outcome = "blocked_spv"
		detail = fmt.Sprintf("%d unsealed draft(s) blocked", res.BlockedUnanchored)
	}
	a.recordAccessAudit(AccessAuditEntry{
		Actor:             actor,
		Action:            "groundedAnswer",
		Shard:             shard,
		Seq:               seq,
		CallerClearance:   callerClr,
		RequiredClearance: reqClr,
		Outcome:           outcome,
		SPVVerified:       res.Grounded && res.BlockedUnanchored == 0,
		Detail:            detail,
	})
	autoState := "q_accept"
	if !res.Grounded {
		autoState = "q_reject"
	}
	a.recordDecisionChain(DecisionChainEntry{
		Kind:           "ground",
		AutomatonState: autoState,
		Actor:          actor,
		Summary:        shortStr(res.Question, 96),
		PolicyHash:     a.buildGovernanceConfig().CombinedPolicyHash,
		ReceiptToken:   res.ReceiptToken,
		Shard:          shard,
	})
}

func (a *App) handlePlaygroundLiveLLM(ctx context.Context, w http.ResponseWriter, req playgroundLiveLLMReq) {
	q, scope, notebook, clientLabel, gates := req.question, req.scope, req.notebook, req.clientLabel, req.gates
	geminiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	openaiKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	if geminiKey == "" && openaiKey == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error": "Live LLM requires GEMINI_API_KEY or OPENAI_API_KEY in the daemon environment. Switch to Local Recall for offline grounded testing.",
		})
		return
	}
	rawHits, boughtMap, recallMs, err := a.toolbox.recallForPlayground(ctx, q, scope, notebook)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hits, gateRes := applyPlaygroundGates(rawHits, gates)
	if len(hits) == 0 {
		trace := []PlaygroundToolTrace{{Tool: "recall", Ms: recallMs, Detail: fmt.Sprintf("0 fragments matched (scope: %s)", scope)}}
		trace = append(trace, gateRes.traceSteps...)
		res := &PlaygroundResult{
			OK:                true,
			Mode:              "live-llm",
			ModelLabel:        liveLLMModelLabel(geminiKey),
			McpApp:            defaultPlaygroundMCPApp(),
			Question:          q,
			Scope:             scope,
			Grounded:          false,
			Verdict:           "ungrounded",
			Answer:            fmt.Sprintf("No readable memory matched %q under current clearance and SPV settings. Under Nektar's grounding rules, no unverified answer or receipt was generated.", q),
			TruthNote:         reasoning.TruthNote,
			CallerClearance:   gates.callerClearance,
			AllowUnanchored:   gates.allowUnanchored,
			HiddenByClearance: gateRes.hiddenByClearance,
			BlockedUnanchored: gateRes.blockedUnanchored,
			RecalledFragments: []PlaygroundRecalledFragment{},
			ToolTrace:         trace,
		}
		a.auditPlaygroundResult(clientLabel, notebook, gates, res)
		writeJSON(w, http.StatusOK, res)
		return
	}
	top := hits
	if len(top) > 3 {
		top = top[:3]
	}
	tLLM := time.Now()
	llmText, modelName, llmErr := a.callPlaygroundLLM(ctx, geminiKey, openaiKey, q, top)
	if llmErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": llmErr.Error()})
		return
	}
	llmMs := max(int64(1), time.Since(tLLM).Milliseconds())
	lbl := strings.TrimSpace(clientLabel)
	if lbl == "" {
		lbl = "Playground"
	}
	extraTrace := append([]PlaygroundToolTrace{}, gateRes.traceSteps...)
	extraTrace = append(extraTrace, PlaygroundToolTrace{Tool: modelName, Ms: llmMs, Detail: fmt.Sprintf("Synthesized grounded reply via %s", lbl)})
	res, err := a.toolbox.groundAndVerifyPlayground(ctx, playgroundGroundOpts{
		question:    q,
		scope:       scope,
		mode:        "live-llm",
		modelLabel:  modelName,
		draftAnswer: llmText,
		hitsCount:   len(hits),
		top:         top,
		boughtMap:   boughtMap,
		recallMs:    recallMs,
		extraTrace:  extraTrace,
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res.CallerClearance = gates.callerClearance
	res.AllowUnanchored = gates.allowUnanchored
	res.HiddenByClearance = gateRes.hiddenByClearance
	res.BlockedUnanchored = gateRes.blockedUnanchored
	a.auditPlaygroundResult(clientLabel, notebook, gates, res)
	if res.Grounded && res.ReceiptToken != "" {
		a.recordTTFV()
		a.BroadcastDashboardEvent("grounded")
	}
	writeJSON(w, http.StatusOK, res)
}

func liveLLMModelLabel(geminiKey string) string {
	if geminiKey != "" {
		if m := strings.TrimSpace(os.Getenv("NEKTAR_GEMINI_MODEL")); m != "" {
			return m
		}
		return "gemini-2.5-flash"
	}
	if m := strings.TrimSpace(os.Getenv("NEKTAR_OPENAI_MODEL")); m != "" {
		return m
	}
	return "gpt-4o-mini"
}

func (a *App) callPlaygroundLLM(ctx context.Context, geminiKey, openaiKey, question string, top []memory.RecalledFragment) (string, string, error) {
	var ctxBuf strings.Builder
	for i, h := range top {
		fmt.Fprintf(&ctxBuf, "[Memory %d | %s#%d]\n%s\n\n", i+1, h.Shard, h.Seq, strings.TrimSpace(h.Text))
	}
	sysPrompt := "You are a Nektar grounded-memory assistant. Answer concisely in 1-3 clear sentences using ONLY facts explicitly present in the provided Recalled Nektar Memories. Reuse exact terms, figures, and identifiers from the memories so cryptographic span verification can match every factual claim. Do not invent facts."
	userPrompt := fmt.Sprintf("Question: %s\n\nRecalled Nektar Memories:\n%s", question, ctxBuf.String())

	if geminiKey != "" {
		model := liveLLMModelLabel(geminiKey)
		text, err := a.callGeminiGenerateContent(ctx, geminiKey, model, sysPrompt, userPrompt)
		return text, model, err
	}
	model := liveLLMModelLabel("")
	text, err := a.callOpenAIChatCompletion(ctx, openaiKey, model, sysPrompt, userPrompt)
	return text, model, err
}

func (a *App) callGeminiGenerateContent(ctx context.Context, apiKey, model, sysPrompt, userPrompt string) (string, error) {
	endpoint := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent", url.PathEscape(model))
	bodyBytes, _ := json.Marshal(map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": sysPrompt}},
		},
		"contents": []map[string]any{{
			"role":  "user",
			"parts": []map[string]string{{"text": userPrompt}},
		}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", apiKey)
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("gemini API returned HTTP %d: %s", resp.StatusCode, shortStr(string(raw), 180))
	}
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", errors.New("live LLM returned an empty response")
	}
	return strings.TrimSpace(parsed.Candidates[0].Content.Parts[0].Text), nil
}

func (a *App) callOpenAIChatCompletion(ctx context.Context, apiKey, model, sysPrompt, userPrompt string) (string, error) {
	base := strings.TrimRight(a.cfg.OpenAIUpstream, "/")
	if base == "" {
		base = "https://api.openai.com"
	}
	bodyBytes, _ := json.Marshal(map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userPrompt},
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/chat/completions", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("openai API returned HTTP %d: %s", resp.StatusCode, shortStr(string(raw), 180))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("live LLM returned an empty response")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}
