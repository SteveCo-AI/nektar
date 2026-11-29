package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
)

type ingestedFileState struct {
	SourceSHA256  string  `json:"sourceSha256"`
	FragmentSeqs  []int64 `json:"fragmentSeqs,omitempty"`
	PendingRich   bool    `json:"pendingRich,omitempty"`
	TreeCommitted bool    `json:"treeCommitted,omitempty"`
}

type plannedFileOp struct {
	normPath      string
	absPath       string
	sourceURI     string
	mediaType     string
	size          int64
	sourceSHA256  string
	isRichPending bool
	richReason    string
	storeRawTree  bool
	preserveTree  bool
	rawTreeBytes  []byte
	chunks        []string
	redactions    int
	modelOverride string
	sourceTag     string
}

// prepareIngestPlan validates, diffs, scrubs (fail-closed before any DB write), and chunks all inputs.
func prepareIngestPlan(
	req Request,
	scanned []ScannedItem,
	stateMap map[string]ingestedFileState,
	mustScrub bool,
) ([]plannedFileOp, []BlockedFile) {
	var ops []plannedFileOp
	var blocked []BlockedFile

	for _, item := range scanned {
		op, blk, skip := planScannedItem(req, item, stateMap, mustScrub)
		if blk != nil {
			blocked = append(blocked, *blk)
			continue
		}
		if skip {
			continue
		}
		ops = append(ops, op)
	}

	for _, doc := range req.ExtractedDocs {
		op, blk, skip := planExtractedDoc(req, doc, stateMap, mustScrub)
		if blk != nil {
			blocked = append(blocked, *blk)
			continue
		}
		if skip {
			continue
		}
		ops = append(ops, op)
	}
	return ops, blocked
}

func planScannedItem(
	req Request,
	item ScannedItem,
	stateMap map[string]ingestedFileState,
	mustScrub bool,
) (plannedFileOp, *BlockedFile, bool) {
	normPath, err := memrepo.NormalizePath(item.RelPath)
	if err != nil {
		return plannedFileOp{}, nil, true
	}
	prev, hasPrev := stateMap[normPath]
	if hasPrev && prev.SourceSHA256 == item.ContentSHA256 && !prev.PendingRich {
		return plannedFileOp{normPath: normPath, sourceSHA256: item.ContentSHA256}, nil, false // marked unchanged during execution
	}

	if item.Kind == KindRichBinary {
		storeRaw := (!req.Public && !req.Sell) || req.IncludeRaw
		return plannedFileOp{
			normPath:      normPath,
			absPath:       item.AbsPath,
			sourceURI:     item.SourceURI,
			mediaType:     item.MediaType,
			size:          item.Size,
			sourceSHA256:  item.ContentSHA256,
			isRichPending: true,
			richReason:    item.RichReason,
			storeRawTree:  storeRaw,
			rawTreeBytes:  item.RawBytes,
			sourceTag:     "ingest:raw:" + shortSHA(item.ContentSHA256),
		}, nil, false
	}

	fullText := item.Text
	totalRedactions := 0
	if mustScrub {
		cleanText, redCount, blk := scrubIngestText(normPath, fullText)
		if blk != nil {
			return plannedFileOp{}, blk, false
		}
		if cleanText == "" {
			return plannedFileOp{}, nil, true
		}
		fullText = cleanText
		totalRedactions += redCount
	}

	chunks := ChunkDocument(normPath, item.MediaType, fullText, req.TargetWords)
	if len(chunks) == 0 {
		return plannedFileOp{}, nil, true
	}
	chunkTexts, extraRed, blk := finalizeChunks(normPath, chunks, mustScrub)
	if blk != nil {
		return plannedFileOp{}, blk, false
	}
	if len(chunkTexts) == 0 {
		return plannedFileOp{}, nil, true
	}

	treeBytes := item.RawBytes
	if mustScrub || item.Kind == KindStaticHTML {
		treeBytes = []byte(fullText)
	}
	return plannedFileOp{
		normPath:     normPath,
		sourceURI:    item.SourceURI,
		mediaType:    item.MediaType,
		size:         item.Size,
		sourceSHA256: item.ContentSHA256,
		rawTreeBytes: treeBytes,
		chunks:       chunkTexts,
		redactions:   totalRedactions + extraRed,
		sourceTag:    "ingest:utf8:" + shortSHA(item.ContentSHA256),
	}, nil, false
}

func planExtractedDoc(
	req Request,
	doc ExtractedDoc,
	stateMap map[string]ingestedFileState,
	mustScrub bool,
) (plannedFileOp, *BlockedFile, bool) {
	normPath, err := memrepo.NormalizePath(doc.Path)
	if err != nil || strings.TrimSpace(doc.Markdown) == "" {
		return plannedFileOp{}, nil, true
	}
	prev := stateMap[normPath]
	srcSHA := strings.ToLower(strings.TrimSpace(doc.SourceSHA256))
	if srcSHA == "" {
		srcSHA = prev.SourceSHA256
	}
	if srcSHA == "" {
		sum := sha256.Sum256([]byte(doc.Markdown))
		srcSHA = hex.EncodeToString(sum[:])
	}

	md := doc.Markdown
	if doc.Title != "" && !strings.HasPrefix(strings.TrimSpace(md), "# ") {
		md = "# " + strings.TrimSpace(doc.Title) + "\n\n" + md
	}
	totalRedactions := 0
	if mustScrub {
		cleanMD, redCount, blk := scrubIngestText(normPath, md)
		if blk != nil {
			return plannedFileOp{}, blk, false
		}
		if cleanMD == "" {
			return plannedFileOp{}, nil, true
		}
		md = cleanMD
		totalRedactions += redCount
	}

	mt := strings.TrimSpace(doc.MediaType)
	if mt == "" {
		mt = "text/markdown"
	}
	chunks := ChunkDocument(normPath, "text/markdown", md, req.TargetWords)
	chunkTexts, extraRed, blk := finalizeChunks(normPath, chunks, mustScrub)
	if blk != nil {
		return plannedFileOp{}, blk, false
	}
	if len(chunkTexts) == 0 {
		return plannedFileOp{}, nil, true
	}

	preserveExistingRawBlob := prev.TreeCommitted && ((!req.Public && !req.Sell) || req.IncludeRaw)
	var treeBytes []byte
	if !preserveExistingRawBlob {
		provHeader := fmt.Sprintf("<!-- nektar-source-sha256: %s -->\n", srcSHA)
		treeBytes = []byte(provHeader + md)
	}
	modelID := strings.TrimSpace(doc.ExtractorModelID)
	if modelID == "" {
		modelID = "docked-ai/declared"
	}
	return plannedFileOp{
		normPath:      normPath,
		mediaType:     mt,
		sourceSHA256:  srcSHA,
		preserveTree:  preserveExistingRawBlob,
		rawTreeBytes:  treeBytes,
		chunks:        chunkTexts,
		redactions:    totalRedactions + extraRed,
		modelOverride: modelID,
		sourceTag:     "ingest:ai:" + shortSHA(srcSHA),
	}, nil, false
}

func scrubIngestText(normPath, text string) (string, int, *BlockedFile) {
	sr := policy.Scrub(text)
	switch sr.Verdict {
	case policy.ScrubBlocked:
		return "", 0, &BlockedFile{
			Path:         normPath,
			BlockedRules: sr.BlockedRules,
			Reason:       sr.Reason,
		}
	case policy.ScrubDroppedLowSignal:
		return "", 0, nil
	default:
		return sr.SanitizedText, len(sr.Redactions), nil
	}
}

func finalizeChunks(normPath string, chunks []Chunk, mustScrub bool) ([]string, int, *BlockedFile) {
	out := make([]string, 0, len(chunks))
	extraRed := 0
	for _, c := range chunks {
		txt := c.Text
		if mustScrub {
			sr := policy.Scrub(txt)
			if sr.Verdict == policy.ScrubBlocked {
				return nil, 0, &BlockedFile{Path: normPath, BlockedRules: sr.BlockedRules, Reason: sr.Reason}
			}
			if sr.Verdict == policy.ScrubDroppedLowSignal {
				continue
			}
			txt = sr.SanitizedText
			extraRed += len(sr.Redactions)
		}
		out = append(out, txt)
	}
	return out, extraRed, nil
}

func (s *Service) executeIngestPlan(
	ctx context.Context,
	req Request,
	ops []plannedFileOp,
	stateMap map[string]ingestedFileState,
	res *Result,
) error {
	repo, branch := res.Repo, res.Branch
	activeByPath := s.collectActiveSeqsByPath(repo)
	cls := strings.TrimSpace(req.Class)
	if cls == "" {
		cls = "general"
	}
	distilled := req.Public || req.Sell || req.ScrubPrivate

	for _, op := range ops {
		prev, hasPrev := stateMap[op.normPath]
		if !op.isRichPending && len(op.chunks) == 0 && hasPrev && prev.SourceSHA256 == op.sourceSHA256 && !prev.PendingRich {
			res.SkippedUnchanged++
			continue
		}

		if op.isRichPending {
			treeCommitted := prev.TreeCommitted && prev.SourceSHA256 == op.sourceSHA256
			if op.storeRawTree && !treeCommitted {
				remRes, err := s.mem.Remember(ctx, memory.RememberInput{
					Shard:         repo,
					Branch:        branch,
					Path:          op.normPath,
					MediaType:     op.mediaType,
					Blob:          op.rawTreeBytes,
					CommitMessage: fmt.Sprintf("ingest: attach raw %s (%s)", op.normPath, shortSHA(op.sourceSHA256)),
					Source:        op.sourceTag,
					Level:         req.Level,
					Class:         cls,
					Public:        req.Public,
					BorgGroup:     req.BorgGroup,
					Principal:     req.Principal,
					AutoAnchor:    false,
				})
				if err != nil {
					return err
				}
				res.HeadCommit = remRes.CommitHash
				res.CommittedFiles++
				res.CreatedFragments++
				treeCommitted = true
			}
			stateMap[op.normPath] = ingestedFileState{
				SourceSHA256:  op.sourceSHA256,
				FragmentSeqs:  prev.FragmentSeqs,
				PendingRich:   true,
				TreeCommitted: treeCommitted,
			}
			res.PendingRichFiles = append(res.PendingRichFiles, PendingRichFile{
				Path:          op.normPath,
				AbsPath:       op.absPath,
				SourceURI:     op.sourceURI,
				MediaType:     op.mediaType,
				Size:          op.size,
				SourceSHA256:  op.sourceSHA256,
				Reason:        op.richReason,
				TreeCommitted: treeCommitted,
			})
			continue
		}

		oldSeqs := collectPriorSeqs(op.normPath, prev, activeByPath)
		refines := buildSupersedesEdges(repo, oldSeqs)
		newSeqs, headHash, err := s.commitFileChunks(ctx, commitFileChunksSpec{
			req:      req,
			repo:     repo,
			branch:   branch,
			class:    cls,
			distill:  distilled,
			op:       op,
			refines:  refines,
		})
		if err != nil {
			return err
		}
		if headHash != "" {
			res.HeadCommit = headHash
		}
		res.CommittedFiles++
		res.CreatedFragments += len(newSeqs)
		res.SupersededFragments += len(refines)
		res.RedactedPII += op.redactions
		stateMap[op.normPath] = ingestedFileState{
			SourceSHA256:  op.sourceSHA256,
			FragmentSeqs:  newSeqs,
			PendingRich:   false,
			TreeCommitted: true,
		}
		activeByPath[op.normPath] = newSeqs
	}
	return nil
}

type commitFileChunksSpec struct {
	req     Request
	repo    string
	branch  string
	class   string
	distill bool
	op      plannedFileOp
	refines []core.RefinementEdge
}

func (s *Service) commitFileChunks(ctx context.Context, spec commitFileChunksSpec) ([]int64, string, error) {
	newSeqs := make([]int64, 0, len(spec.op.chunks))
	var headHash string
	for idx, chunkText := range spec.op.chunks {
		in := memory.RememberInput{
			Shard:           spec.repo,
			Branch:          spec.branch,
			Path:            spec.op.normPath,
			MediaType:       "text/markdown",
			Text:            chunkText,
			Source:          spec.op.sourceTag,
			Level:           spec.req.Level,
			Class:           spec.class,
			Public:          spec.req.Public,
			BorgGroup:       spec.req.BorgGroup,
			Distilled:       spec.distill,
			Ontology:        spec.req.Ontology,
			Principal:       spec.req.Principal,
			AutoAnchor:      false,
			ModelIDOverride: spec.op.modelOverride,
		}
		if idx == 0 {
			in.Refines = spec.refines
			in.CommitMessage = fmt.Sprintf("ingest: %s (%d section(s))", spec.op.normPath, len(spec.op.chunks))
			if spec.op.preserveTree {
				in.PreserveTree = true
			} else if len(spec.op.chunks) > 1 || string(spec.op.rawTreeBytes) != chunkText {
				in.TreeFileBytes = spec.op.rawTreeBytes
				in.TreeFileMediaType = spec.op.mediaType
			}
		} else {
			in.PreserveTree = true
			in.CommitMessage = fmt.Sprintf("ingest: %s [section %d/%d]", spec.op.normPath, idx+1, len(spec.op.chunks))
		}
		remRes, err := s.mem.Remember(ctx, in)
		if err != nil {
			return nil, headHash, err
		}
		newSeqs = append(newSeqs, remRes.Seq)
		if remRes.CommitHash != "" {
			headHash = remRes.CommitHash
		}
	}
	return newSeqs, headHash, nil
}

func (s *Service) collectActiveSeqsByPath(repo string) map[string][]int64 {
	out := make(map[string][]int64)
	if s.mem.DB() == nil {
		return out
	}
	frags, err := s.mem.DB().ListFragments(repo)
	if err != nil {
		return out
	}
	superseded := make(map[int64]bool)
	for _, f := range frags {
		if f.Forgotten {
			continue
		}
		prov, pErr := core.ParseProvenance(f.Provenance)
		if pErr != nil {
			continue
		}
		for _, r := range prov.Refines {
			if r.Kind == core.RefinementSupersedes && (r.TargetShard == "" || r.TargetShard == repo) {
				superseded[r.TargetSeq] = true
			}
		}
	}
	for _, f := range frags {
		if f.Forgotten || superseded[f.Seq] || f.Path == "" {
			continue
		}
		out[f.Path] = append(out[f.Path], f.Seq)
	}
	return out
}

func collectPriorSeqs(normPath string, prev ingestedFileState, activeByPath map[string][]int64) []int64 {
	seen := make(map[int64]bool)
	var out []int64
	for _, seq := range prev.FragmentSeqs {
		if seq > 0 && !seen[seq] {
			seen[seq] = true
			out = append(out, seq)
		}
	}
	for _, seq := range activeByPath[normPath] {
		if seq > 0 && !seen[seq] {
			seen[seq] = true
			out = append(out, seq)
		}
	}
	return out
}

func buildSupersedesEdges(repo string, oldSeqs []int64) []core.RefinementEdge {
	if len(oldSeqs) == 0 {
		return nil
	}
	edges := make([]core.RefinementEdge, 0, len(oldSeqs))
	for _, seq := range oldSeqs {
		edges = append(edges, core.RefinementEdge{
			Kind:        core.RefinementSupersedes,
			TargetShard: repo,
			TargetSeq:   seq,
			Reason:      "ingest:revised",
		})
	}
	return edges
}

func (s *Service) loadRepoIngestState(repo, branch string) map[string]ingestedFileState {
	out := make(map[string]ingestedFileState)
	if s.mem.DB() == nil {
		return out
	}
	_, _ = s.mem.DB().GetJSON("ingest_state_v1:"+repo+":"+branch, &out)
	return out
}

func (s *Service) saveRepoIngestState(repo, branch string, st map[string]ingestedFileState) {
	if s.mem.DB() == nil || len(st) == 0 {
		return
	}
	_ = s.mem.DB().SetJSON("ingest_state_v1:"+repo+":"+branch, st)
}

func shortSHA(shaHex string) string {
	if len(shaHex) > 12 {
		return shaHex[:12]
	}
	return shaHex
}
