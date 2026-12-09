package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/ceremony"
)

type repeatableStringFlag []string

func (f *repeatableStringFlag) String() string { return strings.Join(*f, ",") }
func (f *repeatableStringFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

// parseCLIAORGEdgeRef parses "<memory>#<seq>[#<claim>][:<kind>]" (or "#<seq>[#<claim>][:<kind>]" using defaultMem).
func parseCLIAORGEdgeRef(raw, defaultMem string, defaultKind core.RefinementKind) (core.RefinementEdge, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return core.RefinementEdge{}, errors.New("empty edge reference")
	}
	kind := defaultKind
	if colon := strings.LastIndexByte(s, ':'); colon > 0 {
		cand := core.RefinementKind(strings.ToLower(strings.TrimSpace(s[colon+1:])))
		if core.ValidRefinementKind(cand) {
			kind = cand
			s = strings.TrimSpace(s[:colon])
		}
	}
	parts := strings.Split(s, "#")
	var memName string
	var seqStr, claimStr string
	switch len(parts) {
	case 2:
		memName = strings.TrimSpace(parts[0])
		seqStr = strings.TrimSpace(parts[1])
	case 3:
		memName = strings.TrimSpace(parts[0])
		seqStr = strings.TrimSpace(parts[1])
		claimStr = strings.TrimSpace(parts[2])
	default:
		return core.RefinementEdge{}, fmt.Errorf("invalid AORG reference %q (want <memory>#<seq>[#<claim>][:<kind>])", raw)
	}
	if memName == "" {
		memName = defaultMem
	}
	seq, err := strconv.ParseInt(seqStr, 10, 64)
	if err != nil || seq <= 0 {
		return core.RefinementEdge{}, fmt.Errorf("invalid seq in %q", raw)
	}
	edge := core.RefinementEdge{
		TargetShard: memName,
		TargetSeq:   seq,
		Kind:        kind,
	}
	if claimStr != "" {
		cIdx, cErr := strconv.Atoi(claimStr)
		if cErr != nil || cIdx < 0 || cIdx >= core.MaxClaimsPerFragment {
			return core.RefinementEdge{}, fmt.Errorf("invalid claim index in %q", raw)
		}
		edge.TargetClaim = core.IntPtr(cIdx)
	}
	return edge, nil
}

func cmdRemember(args []string) error {
	for _, a := range args {
		if a == "-text" || a == "--text" || strings.HasPrefix(a, "-text=") || strings.HasPrefix(a, "--text=") ||
			a == "-file" || a == "--file" || strings.HasPrefix(a, "-file=") || strings.HasPrefix(a, "--file=") {
			return cmdCommit(args)
		}
	}
	fs := flag.NewFlagSet("remember", flag.ContinueOnError)
	memFlag := fs.String("memory", "", "Target memory name (defaults to active HEAD memory)")
	shardAlias := fs.String("shard", "", "Alias for -memory")
	repoAlias := fs.String("repo", "", "Alias for -memory")
	branch := fs.String("branch", "", "Optional target branch (defaults to active HEAD branch)")
	msg := fs.String("m", "", "Commit message")
	treePath := fs.String("path", "", "Optional path inside memory tree (e.g. notes/spec.md)")
	group := fs.String("group", "", "Optional Borg group ID for BRC-369 encryption")
	publicFlag := fs.Bool("public", false, "Opt out of private-by-default CLKA encryption")
	anchor := fs.Bool("anchor", false, "Anchor immediately on BSV")
	fromReceipt := fs.String("from-receipt", "", "Commit verified nektarr1.* receipt as a derived AORG vertex")
	supersedesSeq := fs.Int64("supersedes", 0, "Supersede prior fragment seq in target memory")
	contradictsSeq := fs.Int64("contradicts", 0, "Contradict prior fragment seq in target memory")
	targetClaimIdx := fs.Int("target-claim", -1, "Optional 0-based atomic claim index targeted by -supersedes or -contradicts")
	var explicitClaims repeatableStringFlag
	var derivedFromRefs repeatableStringFlag
	var refineRefs repeatableStringFlag
	fs.Var(&explicitClaims, "claim", "Explicit atomic claim (repeatable; default: deterministic sentence segmentation)")
	fs.Var(&derivedFromRefs, "derived-from", "AORG premise reference <memory>#<seq>[#<claim>] (repeatable)")
	fs.Var(&refineRefs, "refines", "AORG edge reference <memory>#<seq>[#<claim>][:<kind>] (repeatable)")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON output")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	bodyText := strings.TrimSpace(strings.Join(pos, " "))
	if bodyText == "" && strings.TrimSpace(*fromReceipt) == "" && len(explicitClaims) == 0 && *contradictsSeq <= 0 {
		return errors.New("usage: nektar remember \"<fact or decision>\" [-memory <name>] [-claim \"...\"] [-from-receipt nektarr1...] [-derived-from mem#seq[#claim]] [-supersedes <seq>] [-target-claim <idx>] [-public] [-anchor] [--json]")
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := resolveActiveMemory(dir, firstNonEmptyCLI(*memFlag, *shardAlias, *repoAlias))
	targetBr := resolveActiveBranch(dir, *branch)

	var edges []core.RefinementEdge
	for _, rawRef := range derivedFromRefs {
		ed, pErr := parseCLIAORGEdgeRef(rawRef, targetMem, core.RefinementDerivedFrom)
		if pErr != nil {
			return pErr
		}
		edges = append(edges, ed)
	}
	for _, rawRef := range refineRefs {
		ed, pErr := parseCLIAORGEdgeRef(rawRef, targetMem, core.RefinementRefines)
		if pErr != nil {
			return pErr
		}
		edges = append(edges, ed)
	}
	var targetClaimPtr *int
	if *targetClaimIdx >= 0 {
		targetClaimPtr = core.IntPtr(*targetClaimIdx)
	}
	if *contradictsSeq > 0 {
		reason := bodyText
		if reason == "" {
			reason = fmt.Sprintf("Operator flagged %s#%d as contradicted", targetMem, *contradictsSeq)
			bodyText = reason
		}
		edges = append(edges, core.RefinementEdge{
			TargetShard: targetMem,
			TargetSeq:   *contradictsSeq,
			TargetClaim: targetClaimPtr,
			Kind:        core.RefinementContradicts,
			Reason:      reason,
		})
	}
	var claimSpecs []memory.ClaimSpec
	for _, ct := range explicitClaims {
		if trimmed := strings.TrimSpace(ct); trimmed != "" {
			claimSpecs = append(claimSpecs, memory.ClaimSpec{Text: trimmed})
		}
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		payload := map[string]any{
			"memory":        targetMem,
			"shard":         targetMem,
			"branch":        targetBr,
			"path":          strings.TrimSpace(*treePath),
			"text":          bodyText,
			"commitMessage": strings.TrimSpace(*msg),
			"borgGroup":     *group,
			"public":        *publicFlag,
			"autoAnchor":    *anchor,
		}
		if len(claimSpecs) > 0 {
			payload["claims"] = claimSpecs
		}
		if strings.TrimSpace(*fromReceipt) != "" {
			payload["fromReceipt"] = strings.TrimSpace(*fromReceipt)
		}
		if len(edges) > 0 {
			payload["refines"] = edges
		}
		if *supersedesSeq > 0 {
			payload["supersedes"] = *supersedesSeq
		}
		if targetClaimPtr != nil {
			payload["targetClaim"] = *targetClaimPtr
		}
		out, cErr := callLiveTool(info, "remember", payload)
		if cErr != nil {
			return cErr
		}
		if *asJSON {
			return printJSON(out)
		}
		return printRememberHumanSummary(out, targetMem)
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	res, err := rt.mem.Remember(ctx, memory.RememberInput{
		Shard:         targetMem,
		Branch:        targetBr,
		Path:          strings.TrimSpace(*treePath),
		Text:          bodyText,
		Claims:        claimSpecs,
		FromReceipt:   strings.TrimSpace(*fromReceipt),
		Refines:       edges,
		Supersedes:    *supersedesSeq,
		TargetClaim:   targetClaimPtr,
		CommitMessage: strings.TrimSpace(*msg),
		BorgGroup:     *group,
		Public:        *publicFlag,
		AutoAnchor:    *anchor,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(res)
	}
	raw, _ := json.Marshal(res)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return printRememberHumanSummary(m, targetMem)
}

func printRememberHumanSummary(out any, fallbackMem string) error {
	m, ok := out.(map[string]any)
	if !ok {
		return printJSON(out)
	}
	memName, _ := m["shard"].(string)
	if memName == "" {
		memName = fallbackMem
	}
	var seq int64
	if f, ok := m["seq"].(float64); ok {
		seq = int64(f)
	}
	commitHash, _ := m["commitHash"].(string)
	shortCommit := commitHash
	if len(shortCommit) > 12 {
		shortCommit = shortCommit[:12]
	}
	vis := "private"
	if enc, ok := m["encrypted"].(bool); ok && !enc {
		vis = "public"
	}
	anchorNote := "signed · queued for BSV batch anchor"
	if anc, ok := m["anchor"].(map[string]any); ok {
		if txid, _ := anc["txId"].(string); txid != "" {
			anchorNote = "anchored on BSV tx " + txid
		}
	} else if txid, _ := m["anchorTxid"].(string); txid != "" {
		anchorNote = "anchored on BSV tx " + txid
	}
	aorgTag := ""
	if kind, _ := m["aorgKind"].(string); kind != "" {
		aorgTag = ", " + kind
	}
	if claimsArr, ok := m["claims"].([]any); ok && len(claimsArr) > 0 {
		aorgTag += fmt.Sprintf(", %d claim(s)", len(claimsArr))
	}
	fmt.Printf("✓ Remembered %s#%d (commit %s, %s%s, %s)\n", memName, seq, shortCommit, vis, aorgTag, anchorNote)
	return nil
}

func cmdProve(args []string) error {
	fs := flag.NewFlagSet("prove", flag.ContinueOnError)
	outPath := fs.String("o", "", "Write standalone .receipt.json bundle to file path")
	outAlias := fs.String("out", "", "Alias for -o")
	memFlag := fs.String("memory", "", "Restrict query resolution to a specific memory")
	shardAlias := fs.String("shard", "", "Alias for -memory")
	seqFlag := fs.Int64("seq", 0, "Specific fragment sequence number within -memory")
	claimFlag := fs.Int("claim", -1, "Optional 0-based atomic claim index within the matched fragment")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	allowUnanchored := fs.Bool("allow-unanchored", false, "Allow exporting a signed unanchored draft bundle")
	asJSON := fs.Bool("json", false, "Emit JSON metadata summary to stdout")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	target := strings.TrimSpace(strings.Join(pos, " "))
	memFilter := firstNonEmptyCLI(*memFlag, *shardAlias)
	dstPath := firstNonEmptyCLI(*outPath, *outAlias)
	if target == "" && (memFilter == "" || *seqFlag <= 0) {
		return errors.New("usage: nektar prove <query-or-nektarr1-token> [-memory <name>] [-seq <n>] [-o receipt.json]")
	}

	reqInput := server.MCPVerifyInput{
		Action:          "prove",
		Memory:          memFilter,
		Seq:             *seqFlag,
		AllowUnanchored: *allowUnanchored,
	}
	if *claimFlag >= 0 {
		reqInput.Claim = core.IntPtr(*claimFlag)
	}
	if strings.HasPrefix(target, "nektarr1.") {
		reqInput.Token = target
	} else {
		reqInput.Query = target
	}

	bundle, err := resolveProveBundleCLI(*dataDir, *netName, reqInput)
	if err != nil {
		msg := strings.TrimPrefix(err.Error(), "prove: ")
		if dstPath != "" && dstPath != "receipt.json" {
			msg = strings.ReplaceAll(msg, "-o receipt.json", "-o "+dstPath)
		}
		return errors.New(msg)
	}

	encoded, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	if dstPath == "" {
		_, wErr := os.Stdout.Write(encoded)
		return wErr
	}
	if err := os.WriteFile(dstPath, encoded, 0o600); err != nil {
		return err
	}
	effNet := strings.TrimSpace(bundle.Receipt.Network)
	if effNet == "" {
		effNet = strings.TrimSpace(bundle.Network)
	}
	if *asJSON {
		return printJSON(map[string]any{
			"ok":           true,
			"path":         dstPath,
			"receiptToken": bundle.ReceiptToken,
			"bundleHash":   bundle.BundleHash,
			"network":      effNet,
		})
	}
	fmt.Printf("✓ Wrote standalone receipt -> %s\n", dstPath)
	fmt.Printf("  Receipt:  %s\n", bundle.ReceiptToken)
	hasDraft := false
	for _, ref := range bundle.Receipt.FragmentRefs {
		key := fmt.Sprintf("%s#%d", ref.Shard, ref.Seq)
		txNote := "signed draft"
		if ev, ok := bundle.Citations[key]; ok {
			if ev.UnanchoredDraft {
				hasDraft = true
			}
			if ev.Proof != nil && ev.Proof.Anchor.TxID != "" {
				txNote = "tx " + ev.Proof.Anchor.TxID
			}
		}
		fmt.Printf("  Cited:    %s (%s)\n", key, txNote)
	}
	if hasDraft {
		fmt.Printf("  Verify:   nektar verify --offline-structural %s\n", dstPath)
	} else {
		fmt.Printf("  Verify:   nektar verify %s\n", dstPath)
	}
	return nil
}

func cmdCommit(args []string) error {
	fs := flag.NewFlagSet("commit", flag.ContinueOnError)
	memFlag := fs.String("memory", "", "Target memory name (defaults to active HEAD memory)")
	shardAlias := fs.String("shard", "", "Alias for -memory")
	repoAlias := fs.String("repo", "", "Alias for -memory")
	branch := fs.String("branch", "", "Optional target branch (defaults to active HEAD branch)")
	msg := fs.String("m", "", "Commit message")
	text := fs.String("text", "", "Memory fragment text")
	filePath := fs.String("file", "", "Optional local file path to commit as a blob")
	treePath := fs.String("path", "", "Optional path inside memory tree (e.g. notes/spec.md)")
	group := fs.String("group", "", "Optional Borg group ID for BRC-369 encryption")
	publicFlag := fs.Bool("public", false, "Opt out of private-by-default CLKA encryption")
	ontology := fs.String("ontology", "", "Optional committed domain ontology (ont-<domain>) or 64-hex OntologyID")
	ontologyStrict := fs.Bool("ontology-strict", false, "Fail closed on -ontology writes if Jev System One evaluator is offline")
	freshness := fs.String("freshness", "", "Optional NMU-1 freshness class: ephemeral | versioned | evergreen")
	validUntil := fs.Int64("valid-until", 0, "Optional Unix timestamp expiry for ephemeral/versioned facts")
	subjectVersion := fs.String("subject-version", "", "Optional subject version tag (e.g. go-1.27, sdk-v1.7.8)")
	rights := fs.String("rights", "", "Optional NMU-1 usage rights: inference_only | distill_resellable")
	anchor := fs.Bool("anchor", false, "Anchor immediately on BSV")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	explicitMem := firstNonEmptyCLI(*memFlag, *shardAlias, *repoAlias)
	if explicitMem == "" && len(pos) > 0 {
		explicitMem = pos[0]
	}
	targetMem := resolveActiveMemory(dir, explicitMem)
	targetBr := resolveActiveBranch(dir, *branch)

	var blob []byte
	targetPath := strings.TrimSpace(*treePath)
	if strings.TrimSpace(*filePath) != "" {
		raw, rErr := os.ReadFile(*filePath)
		if rErr != nil {
			return rErr
		}
		blob = raw
		if targetPath == "" {
			targetPath = "files/" + filepath.Base(*filePath)
		}
	}
	if strings.TrimSpace(*text) == "" && len(blob) == 0 {
		return errors.New("usage: nektar commit [memory] [-m msg] -text \"...\" | -file <path> [-path notes/file.md] [-branch main] [-anchor]")
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		payload := map[string]any{
			"memory":         targetMem,
			"shard":          targetMem,
			"branch":         targetBr,
			"path":           targetPath,
			"text":           *text,
			"commitMessage":  strings.TrimSpace(*msg),
			"borgGroup":      *group,
			"public":         *publicFlag,
			"ontology":       *ontology,
			"ontologyStrict": *ontologyStrict,
			"freshnessClass": strings.TrimSpace(*freshness),
			"validUntilUnix": *validUntil,
			"subjectVersion": strings.TrimSpace(*subjectVersion),
			"usageRights":    strings.TrimSpace(*rights),
			"autoAnchor":     *anchor,
		}
		if len(blob) > 0 {
			payload["blobBase64"] = base64.StdEncoding.EncodeToString(blob)
		}
		out, cErr := callLiveTool(info, "remember", payload)
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	res, err := rt.mem.Remember(ctx, memory.RememberInput{
		Shard:          targetMem,
		Branch:         targetBr,
		Path:           targetPath,
		Text:           *text,
		Blob:           blob,
		CommitMessage:  strings.TrimSpace(*msg),
		BorgGroup:      *group,
		Public:         *publicFlag,
		Ontology:       *ontology,
		OntologyStrict: *ontologyStrict,
		FreshnessClass: strings.TrimSpace(*freshness),
		ValidUntilUnix: *validUntil,
		SubjectVersion: strings.TrimSpace(*subjectVersion),
		UsageRights:    strings.TrimSpace(*rights),
		AutoAnchor:     *anchor,
	})
	if err != nil {
		return err
	}
	return printJSON(res)
}

func firstNonEmptyCLI(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func cmdRecall(args []string) error {
	fs := flag.NewFlagSet("recall", flag.ContinueOnError)
	memFlag := fs.String("memory", "", "Optional memory name (omit to search across all memories)")
	shard := fs.String("shard", "", "Alias for -memory")
	branch := fs.String("branch", "", "Optional branch name (defaults to main)")
	atRef := fs.String("at", "", "Optional commit hash/prefix or tag (e.g. anchor/0) for deterministic time-travel recall")
	query := fs.String("query", "", "Filter query")
	spv := fs.Bool("spv", true, "Verify SPV proofs offline (always on by default)")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	targetMem := firstNonEmptyCLI(*memFlag, *shard)
	q := strings.TrimSpace(*query)
	if q == "" && len(pos) > 0 {
		q = strings.TrimSpace(strings.Join(pos, " "))
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		payload := map[string]any{
			"memory":    targetMem,
			"shard":     targetMem,
			"query":     q,
			"verifySpv": *spv,
		}
		if strings.TrimSpace(*branch) != "" {
			payload["branch"] = strings.TrimSpace(*branch)
		}
		if strings.TrimSpace(*atRef) != "" {
			payload["atCommit"] = strings.TrimSpace(*atRef)
		}
		out, cErr := callLiveTool(info, "recall", payload)
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}

	dir := resolveMemoryDataDir(*dataDir, *netName)
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	attachOfflineCLIEmbedder(rt)

	_, _ = rt.mem.EnsureWelcome(ctx)
	shards, items, err := rt.mem.RecallAllShards(ctx, memory.RecallInput{
		Memory:    targetMem,
		Shard:     targetMem,
		Branch:    strings.TrimSpace(*branch),
		AtCommit:             strings.TrimSpace(*atRef),
		Query:                q,
		VerifySPV:            *spv,
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		return err
	}
	if shards == nil {
		shards = []string{}
	}
	if items == nil {
		items = []memory.RecalledFragment{}
	}
	return printJSON(map[string]any{"memories": shards, "shards": shards, "items": items, "count": len(items)})
}

func cmdAnchor(args []string) error {
	if len(args) > 0 && args[0] == "rotate" {
		fs := flag.NewFlagSet("anchor rotate", flag.ExitOnError)
		memFlag := fs.String("memory", "", "Target memory name (defaults to active HEAD memory)")
		shard := fs.String("shard", "", "Alias for -memory")
		newOwner := fs.String("new-owner", "", "New owner compressed 33-byte pubkey hex or 20-byte PKH hex")
		netName := fs.String("network", "", "Network override (testnet|main|memory)")
		dataDir := fs.String("data-dir", "", "Data directory override")
		_ = fs.Parse(args[1:])
		if strings.TrimSpace(*newOwner) == "" {
			return errors.New("anchor rotate: -new-owner <pubHex|pkhHex> is required")
		}
		dir := resolveMemoryDataDir(*dataDir, *netName)
		targetMem := resolveActiveMemory(dir, firstNonEmptyCLI(*memFlag, *shard))
		ctx := context.Background()
		rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
		if err != nil {
			return err
		}
		defer rt.closeFn()
		res, err := rt.mem.RotateShardOwner(ctx, targetMem, strings.TrimSpace(*newOwner))
		if err != nil {
			return err
		}
		return printJSON(res)
	}

	fs := flag.NewFlagSet("anchor", flag.ExitOnError)
	memFlag := fs.String("memory", "", "Target memory name (defaults to active HEAD memory)")
	shard := fs.String("shard", "", "Alias for -memory")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	explicit := firstNonEmptyCLI(*memFlag, *shard)
	if explicit == "" && len(pos) > 0 {
		explicit = pos[0]
	}
	targetMem := resolveActiveMemory(dir, explicit)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, cErr := callLiveTool(info, "anchor", map[string]any{"shard": targetMem})
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()

	if rt.mem.Chain().Network() == "testnet" && rt.mem.Chain().BalanceSats() == 0 && rt.disc != nil {
		_, _, _ = rt.disc.EnsureTestnetStarterFuel(ctx)
	}
	res, err := rt.mem.AnchorShard(ctx, targetMem)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func looksLikeLocalArtifactPath(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	return strings.HasSuffix(lower, ".json") ||
		strings.HasSuffix(lower, ".nkt") ||
		strings.ContainsAny(p, `/\`)
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: nektar verify <receipt.json | nektarr1.* | file.nkt> [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}
	token := fs.String("token", "", "Receipt token (nektarr1...., nektarx1...., nektardr2...., or nektarrep2....)")
	bundlePath := fs.String("bundle", "", "Verify a standalone offline §16 AuditBundle JSON file (zero SQLite required)")
	exportBundle := fs.String("export-bundle", "", "Export a self-contained §16 AuditBundle JSON file for -token")
	trustedDAGRoot := fs.String("policy-dag-root", "", "Optional pinned 64-hex PolicyDAG Merkle root for -bundle")
	netName := fs.String("network", "", "Network for SPV verification (testnet|main|memory)")
	offlineStructural := fs.Bool("offline-structural", false, "Skip witnessed PoW header verification on .nkt capsules / bundles")
	dataDir := fs.String("data-dir", "", "Data directory override")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON output")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}

	if bp := strings.TrimSpace(*bundlePath); bp != "" {
		return verifyAuditBundleFileCLI(bp, *netName, *offlineStructural, *trustedDAGRoot, *asJSON)
	}

	target := strings.TrimSpace(*token)
	if target == "" && len(pos) > 0 {
		target = strings.TrimSpace(pos[0])
	}

	if outPath := strings.TrimSpace(*exportBundle); outPath != "" {
		return exportAuditBundleFileCLI(target, outPath, *dataDir)
	}

	// 0. Fail closed if the target looks like a local file path (.json, .nkt, or path separator) that does not exist on disk.
	if looksLikeLocalArtifactPath(target) {
		cleanPath := filepath.Clean(target)
		if _, statErr := os.Stat(cleanPath); statErr != nil { //nolint:gosec // CLI argument path intentionally inspected by operator
			return fmt.Errorf("file not found: %s", target)
		}
	}

	// 0b. Standalone .receipt.json / AuditBundle JSON file on disk (zero daemon / zero SQLite required!)
	if isAuditBundleFileOnDisk(target) {
		return verifyAuditBundleFileCLI(target, *netName, *offlineStructural, *trustedDAGRoot, *asJSON)
	}

	// 1. Box execution receipt token (nektarx1.*)
	if strings.HasPrefix(target, sandbox.ExecutionReceiptPrefix) {
		return verifyBoxReceiptCLI(target)
	}
	// 2. Deal receipt token (nektardr2.*)
	if strings.HasPrefix(target, market.DealReceiptTokenPrefix) {
		rcp, dErr := market.DecodeDealReceiptToken(target)
		if dErr != nil {
			return dErr
		}
		vr := market.VerifyDealReceiptForNetwork(*rcp, *netName, false)
		return printJSON(map[string]any{"verification": vr, "receipt": rcp})
	}
	// 2b. Reputation attestation token (nektarrep2.*), unilateral fault (nektarfault1.*), or seller counter-proof (nektarcounter1.*)
	if strings.HasPrefix(target, reputation.TokenPrefix) {
		att, dErr := reputation.DecodeAttestationToken(target)
		if dErr != nil {
			return dErr
		}
		evFn := func(tok string) (*reputation.DealReceiptBinding, error) {
			return market.VerifyEvidenceForReputation(context.Background(), tok, nil, *netName, false)
		}
		binding, vErr := reputation.VerifyAttestationAt(att, reputation.VerifyOpts{
			ExpectedNet: *netName,
			NowUnix:     time.Now().Unix(),
			VerifyDeal:  evFn,
			VerifyBox:   evFn,
			VerifyFault: evFn,
		})
		if vErr != nil {
			return vErr
		}
		return printJSON(map[string]any{"ok": true, "attestation": att, "settlementBinding": binding})
	}
	if strings.HasPrefix(target, reputation.FaultTokenPrefix) {
		fb, digestHex, dErr := reputation.DecodeUnilateralFaultToken(target)
		if dErr != nil {
			return dErr
		}
		binding, vErr := market.VerifyEvidenceForReputation(context.Background(), target, nil, *netName, false)
		if vErr != nil {
			return vErr
		}
		return printJSON(map[string]any{"ok": true, "kind": "unilateral_fault", "digest": digestHex, "fault": fb, "settlementBinding": binding})
	}
	if strings.HasPrefix(target, reputation.CounterProofTokenPrefix) {
		cp, dErr := reputation.DecodeSellerCounterProofToken(target)
		if dErr != nil {
			return dErr
		}
		dr, drErr := market.DecodeDealReceiptToken(cp.DealReceiptToken)
		if drErr != nil {
			return drErr
		}
		vr := market.VerifyDealReceiptForNetwork(*dr, *netName, true)
		if !vr.OK || !vr.Bilateral {
			return fmt.Errorf("counter-proof bilateral receipt invalid: %s", vr.Error)
		}
		return printJSON(map[string]any{"ok": true, "kind": "seller_counter_proof", "counterProof": cp, "receiptVerification": vr})
	}
	// 3. Grounding receipt token (nektarr1.* or explicit -token)
	if strings.TrimSpace(*token) != "" || strings.HasPrefix(target, "nektarr1.") {
		return verifyReceiptCLI(target, *dataDir, *netName)
	}
	// 3. Portable .nkt Memory Capsule file
	if strings.HasSuffix(strings.ToLower(target), ".nkt") || isCapsuleFileOnDisk(target) {
		return verifyCapsuleFileCLI(target, *netName, *offlineStructural)
	}
	// 4. Local Memory chain & Merkle Automaton verification (defaults to active HEAD memory)
	dir := resolveMemoryDataDir(*dataDir, *netName)
	memName := resolveActiveMemory(dir, target)
	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, cErr := callLiveTool(info, "memory", map[string]any{"action": "verify", "memory": memName})
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	rep, err := mem.VerifyShardChain(memName)
	if err != nil {
		return err
	}
	return printJSON(rep)
}

func verifyBoxReceiptCLI(token string) error {
	rcp, err := sandbox.VerifyExecutionReceipt(token)
	if err != nil {
		return printJSON(map[string]any{
			"ok":           false,
			"verdict":      "red",
			"kind":         "box",
			"reason":       err.Error(),
			"receiptToken": token,
		})
	}
	return printJSON(map[string]any{
		"ok":           true,
		"verdict":      "green",
		"kind":         "box",
		"receipt":      rcp,
		"receiptToken": token,
	})
}

func isCapsuleFileOnDisk(p string) bool {
	if p == "" {
		return false
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [8]byte
	n, _ := f.Read(magic[:])
	return n == len(memrepo.CapsuleMagicHeader) && string(magic[:]) == memrepo.CapsuleMagicHeader
}

func verifyReceiptCLI(tok, dataDir, netName string) error {
	if info, ok := detectDaemon(dataDir, netName); ok && info != nil {
		return verifyReceiptViaLiveDaemon(info, tok, dataDir, netName)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, netName, dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	res, err := rt.mem.VerifyReceipt(ctx, tok)
	if err != nil {
		return err
	}
	return printJSON(res)
}

func verifyReceiptViaLiveDaemon(info *server.DaemonInfo, tok, dataDir, netName string) error {
	out, err := callLiveTool(info, "verifyReceipt", map[string]any{"token": tok})
	used := info
	explicitScope := strings.TrimSpace(dataDir) != "" || strings.TrimSpace(netName) != ""
	allLive := detectAllLiveDaemons()
	if !explicitScope && (err != nil || !verifyResultOK(out)) {
		if altOut, altUsed, ok := verifyReceiptOnSiblingDaemons(allLive, info.URL, tok); ok {
			out, err, used = altOut, nil, altUsed
		}
	}
	if err != nil {
		return err
	}
	annotateVerifyReceiptDaemons(out, used, allLive)
	return printJSON(out)
}

func verifyReceiptOnSiblingDaemons(allLive []*server.DaemonInfo, skipURL, tok string) (any, *server.DaemonInfo, bool) {
	normSkip := strings.TrimRight(skipURL, "/")
	for _, alt := range allLive {
		if alt == nil || strings.EqualFold(strings.TrimRight(alt.URL, "/"), normSkip) {
			continue
		}
		if altOut, altErr := callLiveTool(alt, "verifyReceipt", map[string]any{"token": tok}); altErr == nil && verifyResultOK(altOut) {
			return altOut, alt, true
		}
	}
	return nil, nil, false
}

func annotateVerifyReceiptDaemons(out any, used *server.DaemonInfo, allLive []*server.DaemonInfo) {
	m, isMap := out.(map[string]any)
	if !isMap || used == nil {
		return
	}
	m["verifiedBy"] = map[string]any{
		"network":   used.Network,
		"daemonUrl": used.URL,
		"dataDir":   used.DataDir,
	}
	normUsed := strings.TrimRight(used.URL, "/")
	var others []map[string]any
	for _, d := range allLive {
		if d == nil || strings.EqualFold(strings.TrimRight(d.URL, "/"), normUsed) {
			continue
		}
		others = append(others, map[string]any{
			"network":   d.Network,
			"daemonUrl": d.URL,
			"dataDir":   d.DataDir,
		})
	}
	if len(others) > 0 {
		m["otherRunningDaemons"] = others
	}
}

func verifyResultOK(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	v, _ := m["ok"].(bool)
	return v
}

func verifyCapsuleFileCLI(filePath, netFlag string, offlineStructural bool) error {
	netName := strings.TrimSpace(netFlag)
	if netName == "" {
		netName = envOr("NEKTAR_NETWORK", "main")
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	capObj, err := memrepo.DecodeCapsule(raw)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tracker, memoryMode, err := buildVerifyTracker(netName, offlineStructural)
	if err != nil {
		return err
	}
	rep, err := memrepo.VerifyCapsule(ctx, capObj, nil, tracker, memoryMode)
	if err != nil {
		return err
	}
	if err := printJSON(rep); err != nil {
		return err
	}
	if !rep.OK {
		return fmt.Errorf("capsule verification failed: %s", rep.Reason)
	}
	return nil
}

func resolveProveBundleCLI(dataDir, netName string, reqInput server.MCPVerifyInput) (*memory.AuditBundle, error) {
	if info, ok := detectDaemon(dataDir, netName); ok && info != nil { //nolint:contextcheck // detectDaemon has no ctx
		rawOut, cErr := callLiveTool(info, "verify", map[string]any{ //nolint:contextcheck // callLiveTool uses bounded internal timeout
			"action":          "prove",
			"token":           reqInput.Token,
			"query":           reqInput.Query,
			"memory":          reqInput.Memory,
			"seq":             reqInput.Seq,
			"allowUnanchored": reqInput.AllowUnanchored,
		})
		if cErr != nil {
			return nil, cErr
		}
		enc, mErr := json.Marshal(rawOut)
		if mErr != nil {
			return nil, mErr
		}
		var decoded memory.AuditBundle
		if uErr := json.Unmarshal(enc, &decoded); uErr != nil {
			return nil, fmt.Errorf("prove: decode daemon AuditBundle: %w", uErr)
		}
		return &decoded, nil
	}
	dir := resolveMemoryDataDir(dataDir, netName)
	ctx := context.Background()
	rt, oErr := openRuntime(ctx, netName, dir, DefaultLocalPort)
	if oErr != nil {
		return nil, oErr
	}
	defer rt.closeFn()
	attachOfflineCLIEmbedder(rt)
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "memory")
	return tb.ExecProveBundle(ctx, reqInput)
}

func isAuditBundleFileOnDisk(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	cleanPath := filepath.Clean(p)
	st, err := os.Stat(cleanPath) //nolint:gosec // CLI argument path intentionally inspected by operator
	if err != nil || st.IsDir() || st.Size() == 0 || st.Size() > 16<<20 {
		return false
	}
	if !strings.HasSuffix(strings.ToLower(cleanPath), ".json") {
		return false
	}
	raw, err := os.ReadFile(cleanPath) //nolint:gosec // CLI argument path intentionally read by operator
	if err != nil {
		return false
	}
	var probe struct {
		ReceiptToken string          `json:"receiptToken"`
		BundleHash   string          `json:"bundleHash"`
		Receipt      json.RawMessage `json:"receipt"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return false
	}
	return probe.ReceiptToken != "" || probe.BundleHash != "" || len(probe.Receipt) > 2
}

func verifyAuditBundleFileCLI(filePath, netFlag string, offlineStructural bool, trustedDAGRoot string, asJSON bool) error {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	var bundle memory.AuditBundle
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return fmt.Errorf("parse receipt JSON (%s): %w", filePath, err)
	}
	explicitNet := strings.TrimSpace(netFlag)
	netName := explicitNet
	if netName == "" {
		netName = strings.TrimSpace(os.Getenv("NEKTAR_NETWORK"))
	}
	if netName == "" {
		netName = strings.TrimSpace(bundle.Receipt.Network)
	}
	if netName == "" {
		netName = strings.TrimSpace(bundle.Network)
	}
	if netName == "" {
		netName = "main"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tracker, memoryMode, err := buildVerifyTracker(netName, offlineStructural)
	if err != nil {
		return err
	}
	ver, err := memory.VerifyAuditBundle(ctx, &bundle, memory.AuditVerifyOptions{
		Tracker:              tracker,
		OfflineStructural:    memoryMode,
		AllowUnanchored:      offlineStructural || strings.EqualFold(netName, "memory"),
		ExpectedNetwork:      explicitNet,
		TrustedPolicyDAGRoot: strings.TrimSpace(trustedDAGRoot),
	})
	if err != nil {
		return err
	}
	if asJSON {
		if err := printJSON(ver); err != nil {
			return err
		}
	} else {
		printAuditBundleHumanVerdict(filePath, &bundle, ver)
	}
	if !ver.OK {
		return fmt.Errorf("receipt verification failed: %s", ver.Reason)
	}
	return nil
}

func printAuditBundleHumanVerdict(filePath string, bundle *memory.AuditBundle, ver *memory.AuditBundleVerification) {
	if !ver.OK {
		fmt.Printf("✗ INVALID RECEIPT — %s\n", filePath)
		fmt.Printf("  Reason:  %s\n", ver.Reason)
		return
	}
	effNet := strings.TrimSpace(bundle.Receipt.Network)
	if effNet == "" {
		effNet = strings.TrimSpace(bundle.Network)
	}
	badge := "VERIFIED (MINED BSV SPV)"
	switch {
	case ver.CitationsDraft > 0:
		badge = "VERIFIED (SIGNED DRAFT — UNANCHORED)"
	case ver.CitationsBroadcast > 0:
		badge = "VERIFIED (BROADCAST — SPV INPUT ANCESTRY CONFIRMED)"
	case strings.EqualFold(effNet, "memory"):
		badge = "VERIFIED (LOCAL MEMORY CHAIN)"
	}
	fmt.Printf("✓ %s — %s\n", badge, filePath)
	if effNet != "" {
		fmt.Printf("  Network:    %s\n", effNet)
	}
	if bundle.Receipt.IssuerPub != "" {
		fmt.Printf("  Issuer:     %s\n", bundle.Receipt.IssuerPub)
	}
	if strings.TrimSpace(bundle.Receipt.Answer) != "" {
		fmt.Printf("  Answer:     %s\n", strings.TrimSpace(bundle.Receipt.Answer))
	}
	for _, ref := range bundle.Receipt.FragmentRefs {
		key := fmt.Sprintf("%s#%d", ref.Shard, ref.Seq)
		ev, ok := bundle.Citations[key]
		if !ok {
			continue
		}
		anchorDesc := "unanchored signed draft"
		if ev.Proof != nil && ev.Proof.Anchor.TxID != "" {
			if bh := memory.ExtractBlockHeightFromBEEF(ev.Proof.AnchorBEEF); bh > 0 {
				anchorDesc = fmt.Sprintf("tx %s · block #%d", ev.Proof.Anchor.TxID, bh)
			} else {
				anchorDesc = fmt.Sprintf("tx %s · broadcast", ev.Proof.Anchor.TxID)
			}
		}
		quote := strings.TrimSpace(string(ev.Data))
		if len(quote) > 120 {
			quote = quote[:120] + "…"
		}
		fmt.Printf("  Citation:   %s (%s)\n              %q\n", key, anchorDesc, quote)
	}
	if ver.CitationsDraft > 0 {
		fmt.Printf("  Anchor:     unanchored signed draft (not yet anchored to a Bitcoin block)\n")
	}
	fmt.Printf("  TruthNote:  %s\n", ver.TruthNote)
}

func exportAuditBundleFileCLI(tok, outPath, dataDir string) error {
	if tok == "" {
		return errors.New("verify -export-bundle requires a receipt token (-token nektarr1....)")
	}
	return cmdProve([]string{"-data-dir", dataDir, "-o", outPath, "--json", tok})
}

func buildVerifyTracker(netName string, offlineStructural bool) (chaintracker.ChainTracker, bool, error) {
	memoryMode := offlineStructural || strings.EqualFold(strings.TrimSpace(netName), "memory")
	if offlineStructural {
		fmt.Fprintln(os.Stderr, "WARNING: --offline-structural skips witnessed PoW header verification; anchors are NOT verified against chain headers")
		return nil, true, nil
	}
	if memoryMode {
		return nil, true, nil
	}
	headerSpec := firstNonEmptyCLI(os.Getenv("NEKTAR_HEADERS_SOURCE"), os.Getenv("NEKTAR_HEADER_SOURCES"), chain.DefaultHeaderSources(netName))
	chainSpec := strings.TrimSpace(os.Getenv("NEKTAR_CHAIN_SPEC"))
	if chainSpec == "" {
		if strings.EqualFold(strings.TrimSpace(netName), "main") {
			chainSpec = "woc:main"
		} else {
			chainSpec = "woc:test"
		}
	}
	settleSpec := strings.TrimSpace(os.Getenv("NEKTAR_SETTLE_SPEC"))
	safeClient := core.SafeHTTPClientForNetwork(netName, 12*time.Second)
	wt, wErr := chain.NewWitnessedTrackerFromSpec(netName, headerSpec, chainSpec, settleSpec, safeClient)
	if wErr != nil {
		return nil, false, fmt.Errorf("init witnessed header tracker for %s: %w (pass --offline-structural for structural-only check)", netName, wErr)
	}
	return wt, false, nil
}

func cmdForget(args []string) error {
	fs := flag.NewFlagSet("forget", flag.ExitOnError)
	memFlag := fs.String("memory", "", "Target memory name (defaults to active HEAD memory)")
	shard := fs.String("shard", "", "Alias for -memory")
	seqFlag := fs.Int64("seq", 0, "Fragment sequence number to crypto-shred")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	pos, err := parseMemoryArgs(fs, args)
	if err != nil {
		return err
	}
	dir := resolveMemoryDataDir(*dataDir, *netName)
	targetMem := firstNonEmptyCLI(*memFlag, *shard)
	seq := *seqFlag
	if seq <= 0 && len(pos) > 0 {
		last := pos[len(pos)-1]
		var parsed int64
		if _, sErr := fmt.Sscanf(last, "%d", &parsed); sErr == nil && parsed > 0 {
			seq = parsed
			if targetMem == "" && len(pos) > 1 {
				targetMem = pos[0]
			}
		}
	}
	if seq <= 0 {
		return errors.New("usage: nektar forget [memory] <seq> (or -memory <name> -seq <n>)")
	}
	targetMem = resolveActiveMemory(dir, targetMem)

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		out, cErr := callLiveTool(info, "forget", map[string]any{"shard": targetMem, "seq": seq})
		if cErr != nil {
			return cErr
		}
		return printJSON(out)
	}
	ctx := context.Background()
	mem, cleanup, err := openMemoryNode(ctx, *netName, dir)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := mem.Forget(ctx, targetMem, seq); err != nil {
		return err
	}
	return printJSON(map[string]any{"ok": true, "memory": targetMem, "seq": seq, "shredded": true})
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override (testnet|main|memory)")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if info, ok := detectDaemon(*dataDir, *netName); ok {
		if out, err := callLiveTool(info, "status", map[string]any{}); err == nil {
			if *asJSON {
				return printJSON(out)
			}
			printStatusHuman(info, out)
			return nil
		}
	}
	effectiveNet := resolveEffectiveNetworkForDir(*netName, *dataDir)
	dir := strings.TrimSpace(*dataDir)
	if dir == "" {
		dir = defaultDataDirForNetwork(effectiveNet)
	}
	if effectiveNet != "memory" {
		if _, err := os.Stat(dir + string(os.PathSeparator) + "nektar.sqlite"); os.IsNotExist(err) {
			stopped := map[string]any{
				"running": false,
				"network": effectiveNet,
				"dataDir": dir,
				"next":    "Start your node with `nektar up`",
			}
			if *asJSON {
				return printJSON(stopped)
			}
			fmt.Printf("nektar status: STOPPED (uninitialized · %s · %s)\n  Next: run `nektar up`\n", effectiveNet, dir)
			return nil
		}
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, effectiveNet, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	st := server.BuildStatus(ctx, rt.mem, rt.mkt)
	if *asJSON {
		return printJSON(st)
	}
	printStatusHuman(nil, st)
	return nil
}

func printStatusHuman(daemon *server.DaemonInfo, raw any) {
	m, ok := raw.(map[string]any)
	if !ok {
		_ = printJSON(raw)
		return
	}
	var b strings.Builder
	if daemon != nil {
		fmt.Fprintf(&b, "nektar status: UP at %s (%s · pid %d)\n", daemon.URL, m["network"], daemon.PID)
	} else {
		fmt.Fprintf(&b, "nektar status: STOPPED (offline snapshot · %s)\n", m["network"])
	}
	fmt.Fprintf(&b, "  identity : %v\n", m["identityPub"])
	fmt.Fprintf(&b, "  wallet   : %v (%v sats · %v UTXO(s))\n", m["fundAddress"], m["balanceSats"], m["utxos"])
	fmt.Fprintf(&b, "  shards   : %v\n", m["shards"])
	fmt.Fprintf(&b, "  policy   : %v\n", m["policyHash"])
	if sg, ok := m["spendGuard"].(map[string]any); ok {
		fmt.Fprintf(&b, "  guard    : %v/%v sats today (maxFee=%v, txCount=%v)\n",
			sg["spentToday"], sg["maxPerDay"], sg["maxFee"], sg["txCount"])
	}
	fmt.Print(formatConsoleText(b.String()))
}

func cmdCheckMainnet(args []string) error {
	fs := flag.NewFlagSet("check-mainnet", flag.ContinueOnError)
	live := fs.Bool("live", false, "Actively query configured PoW header witnesses and verify mainnet tip quorum (>800,000)")
	timeout := fs.Duration("timeout", 15*time.Second, "Timeout for --live PoW witness quorum probe")
	if err := fs.Parse(args); err != nil {
		return err
	}

	headerSpec := strings.TrimSpace(os.Getenv("NEKTAR_HEADERS_SOURCE"))
	if headerSpec == "" {
		headerSpec = chain.DefaultHeaderSources("main")
	}
	settleSpec := strings.TrimSpace(os.Getenv("NEKTAR_SETTLE_SPEC"))
	if settleSpec == "" {
		settleSpec = chain.DefaultSettleSpec("main")
	}
	chainSpec := strings.TrimSpace(os.Getenv("NEKTAR_CHAIN_SPEC"))
	if chainSpec == "" {
		chainSpec = "woc:main"
	}
	if err := chain.ValidateHeaderIndependence("main", headerSpec, chainSpec, settleSpec); err != nil {
		return fmt.Errorf("mainnet header independence gate failed: %w", err)
	}
	zkSummary, err := validateMainnetZKGates()
	if err != nil {
		return fmt.Errorf("mainnet ZK gate failed: %w", err)
	}
	if *live {
		wt, err := chain.NewWitnessedTrackerFromSpec("main", headerSpec, chainSpec, settleSpec, nil)
		if err != nil {
			return fmt.Errorf("mainnet live witness tracker init failed: %w", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		defer cancel()
		tip, err := wt.CurrentHeight(ctx)
		if err != nil {
			return fmt.Errorf("mainnet live PoW header quorum probe failed: %w", err)
		}
		if tip < 800_000 {
			return fmt.Errorf("mainnet live PoW header quorum returned implausibly low tip %d (< 800000; verify witnesses point to BSV mainnet)", tip)
		}
		fmt.Printf("live PoW header quorum OK: tip=%d (sources=%s)\n", tip, headerSpec)
	}
	fmt.Printf("mainnet gates OK: confirmation, >=2 independent PoW header witnesses (non-circular), settlement spec, SpendGuard, and ZK (%s) configured\n", zkSummary)
	if strings.TrimSpace(os.Getenv("NEKTAR_OPERATOR_PUBKEY")) == "" {
		fmt.Println("advisory: NEKTAR_OPERATOR_PUBKEY is unset (recommended: pin off-box cold operator pubkey before funding)")
	}
	if strings.TrimSpace(os.Getenv("NEKTAR_BACKUP_DIR")) == "" && strings.TrimSpace(os.Getenv("NEKTAR_BACKUP_BSTORE_URL")) == "" {
		fmt.Println("advisory: neither NEKTAR_BACKUP_DIR nor NEKTAR_BACKUP_BSTORE_URL is set (recommended: enable encrypted WAL backups)")
	}
	return nil
}

func validateMainnetZKGates() (string, error) {
	srsPath := strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_PATH"))
	if srsPath == "" {
		cand := filepath.Join(defaultDataDirForNetwork("main"), "zk", zk.DefaultUniversalSRSFile)
		if _, err := os.Stat(cand); err == nil {
			srsPath = cand
		}
	}
	srsURL := strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_URL"))
	srsSHA := strings.ToLower(strings.TrimSpace(os.Getenv("NEKTAR_ZK_SRS_SHA256")))
	reqZK := strings.EqualFold(strings.TrimSpace(os.Getenv("NEKTAR_REQUIRE_ZK")), "1") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("NEKTAR_REQUIRE_ZK")), "true")

	srsStatus := "lazy (set NEKTAR_ZK_SRS_PATH or run `nektar zk import-ptau` before ZK trades)"
	switch {
	case srsPath != "":
		raw, err := os.ReadFile(srsPath)
		if err != nil {
			return "", fmt.Errorf("read NEKTAR_ZK_SRS_PATH (%s): %w", srsPath, err)
		}
		sum := sha256.Sum256(raw)
		gotHex := hex.EncodeToString(sum[:])
		if srsSHA != "" && !strings.EqualFold(gotHex, srsSHA) {
			return "", fmt.Errorf("%w: %s has sha256=%s, want %s", zk.ErrSRSChecksumMismatch, srsPath, gotHex, srsSHA)
		}
		srsStatus = "universal-srs:" + gotHex[:12]
	case srsURL != "":
		if srsSHA == "" {
			return "", errors.New("NEKTAR_ZK_SRS_URL requires pinned NEKTAR_ZK_SRS_SHA256 on mainnet")
		}
		srsStatus = "remote-pinned:" + srsSHA[:min(12, len(srsSHA))]
	case reqZK:
		return "", zk.ErrMainnetDevSRSDisallowed
	}

	gStatus := "gear2:pending-ceremony"
	if cDir := strings.TrimSpace(os.Getenv("NEKTAR_ZK_GROTH16_CEREMONY_DIR")); cDir != "" {
		m, err := ceremony.LoadManifest(cDir)
		if err != nil {
			return "", fmt.Errorf("load NEKTAR_ZK_GROTH16_CEREMONY_DIR (%s): %w", cDir, err)
		}
		if !m.IsMainnetReady() {
			return "", fmt.Errorf("gear 2 Groth16 ceremony in %s is not mainnet-ready (finalized=%v, phase1=%s, contributors=%d, need >=%d)",
				cDir, m.Finalized, m.Phase1Source, max(0, len(m.Contributions)-1), ceremony.MinMainnetContributors)
		}
		if !contracts.HasMainnetGrothClaimArtifact() {
			return "", fmt.Errorf("%w (ceremony in %s is finalized, recompile Rúnar covenants with -groth16-mainnet-vk and rebuild binary)",
				contracts.ErrMainnetGrothClaimUnavailable, cDir)
		}
		gStatus = fmt.Sprintf("gear2:ceremony-ready(%d-contributors)", len(m.Contributions)-1)
	}
	return srsStatus + ", " + gStatus, nil
}
