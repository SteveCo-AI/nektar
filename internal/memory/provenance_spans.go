package memory

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/store"
)

// VerifiedSpan marks an exact byte range [Start:End] inside Answer whose words
// were deterministically verified against Sources[SourceIndex-1].
type VerifiedSpan struct {
	Start       int    `json:"start"`
	End         int    `json:"end"`
	Text        string `json:"text"`
	SourceIndex int    `json:"sourceIndex"`
	Kind        string `json:"kind"` // verbatim | derived
}

// CitedSource carries human-readable provenance for one cited memory fragment.
type CitedSource struct {
	Index          int    `json:"index"`
	Shard          string `json:"shard"`
	Seq            int64  `json:"seq"`
	Label          string `json:"label,omitempty"`
	Path           string `json:"path,omitempty"`
	Snippet        string `json:"snippet,omitempty"`
	MatchedText    string `json:"matchedText,omitempty"`
	Author         string `json:"author,omitempty"`
	AuthorPub      string `json:"authorPub,omitempty"`
	AuthorVerified bool   `json:"authorVerified,omitempty"`
	HDP            string `json:"hdp,omitempty"`
	Leaf           string `json:"leaf,omitempty"`
	CommitHash     string `json:"commitHash,omitempty"`
	TransitionHash string `json:"transitionHash,omitempty"`
	Level          int    `json:"level,omitempty"`
	Class          string `json:"class,omitempty"`
	AnchorTxID     string `json:"anchorTxid,omitempty"`
	Settled        bool   `json:"settled,omitempty"`
	SupersededBy   int64  `json:"supersededBy,omitempty"`
	HistoryCount   int    `json:"historyCount,omitempty"`
	VerifyAnchor   string `json:"verifyAnchor,omitempty"`
	MemoryURL      string `json:"memoryUrl,omitempty"`
	CommitURL      string `json:"commitUrl,omitempty"`
	TrustTier      string `json:"trustTier,omitempty"`
	EigenTrustBP   int64  `json:"eigenTrustBp,omitempty"`
}

type wordToken struct {
	start int
	end   int
	raw   string
	norm  string
}

var spanStopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "has": true, "have": true,
	"in": true, "is": true, "it": true, "its": true, "of": true, "on": true,
	"or": true, "that": true, "the": true, "this": true, "to": true, "was": true,
	"were": true, "will": true, "with": true, "your": true, "our": true,
	"not": true, "but": true, "so": true, "if": true, "then": true, "can": true,
}

func friendlySourceLabel(shard string, seq int64, filePath string) string {
	if p := strings.TrimSpace(filePath); p != "" {
		base := path.Base(strings.ReplaceAll(p, "\\", "/"))
		if ext := path.Ext(base); ext != "" && len(ext) < len(base) {
			base = strings.TrimSuffix(base, ext)
		}
		if base != "" && base != "." && base != "/" {
			return base
		}
	}
	return fmt.Sprintf("%s#%d", shard, seq)
}

func shortCommitSHA(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

func isTokenRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case '$', '%', '_', '-', '=', '.', ',', '/', ':':
		return true
	default:
		return false
	}
}

func trimTokenEdges(s string, start int) (int, int, string) {
	bStart, bEnd := start, start+len(s)
	for len(s) > 0 {
		first := s[0]
		if first == '.' || first == ',' || first == ':' || first == '-' || first == '/' {
			s = s[1:]
			bStart++
			continue
		}
		break
	}
	for len(s) > 0 {
		last := s[len(s)-1]
		if last == '.' || last == ',' || last == ':' || last == '-' || last == '/' {
			s = s[:len(s)-1]
			bEnd--
			continue
		}
		break
	}
	return bStart, bEnd, s
}

func scanWordTokens(s string) []wordToken {
	var out []wordToken
	inTok := false
	tokStart := 0
	for i, r := range s {
		if isTokenRune(r) {
			if !inTok {
				inTok = true
				tokStart = i
			}
		} else if inTok {
			st, en, raw := trimTokenEdges(s[tokStart:i], tokStart)
			if raw != "" {
				out = append(out, wordToken{start: st, end: en, raw: raw, norm: strings.ToLower(raw)})
			}
			inTok = false
		}
	}
	if inTok {
		st, en, raw := trimTokenEdges(s[tokStart:], tokStart)
		if raw != "" {
			out = append(out, wordToken{start: st, end: en, raw: raw, norm: strings.ToLower(raw)})
		}
	}
	return out
}

func isSignificantToken(norm string) bool {
	if norm == "" || spanStopwords[norm] {
		return false
	}
	// Two UTF-8 code points occupy at most eight bytes.
	if len(norm) > 8 {
		return true
	}
	count := 0
	for _, r := range norm {
		count++
		if count == 3 || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func buildSourceTokenSet(text string) map[string]bool {
	toks := scanWordTokens(text)
	set := make(map[string]bool, len(toks)*2)
	for _, tk := range toks {
		if !isSignificantToken(tk.norm) {
			continue
		}
		set[tk.norm] = true
		// Also index sub-parts split on '=' or ':' so key=value matches either full or part.
		if strings.ContainsAny(tk.norm, "=:") {
			for part := range strings.FieldsFuncSeq(tk.norm, func(r rune) bool { return r == '=' || r == ':' }) {
				if isSignificantToken(part) {
					set[part] = true
				}
			}
		}
	}
	return set
}

// ComputeVerifiedSpans deterministically computes exact byte ranges inside answer
// whose words came strictly from verified cited memory fragments.
func ComputeVerifiedSpans(
	answer string,
	claims []reasoning.Claim,
	sources []CitedSource,
	privateMode bool,
) []VerifiedSpan {
	if privateMode || strings.TrimSpace(answer) == "" || len(sources) == 0 {
		return nil
	}
	srcByRef := make(map[reasoning.FragmentRef]CitedSource, len(sources))
	tokSets := make(map[int]map[string]bool, len(sources))
	lowerSnips := make(map[int]string, len(sources))
	for _, s := range sources {
		if s.Snippet == "" {
			continue
		}
		srcByRef[reasoning.FragmentRef{Shard: s.Shard, Seq: s.Seq}] = s
		tokSets[s.Index] = buildSourceTokenSet(s.Snippet)
		lowerSnips[s.Index] = strings.ToLower(s.Snippet)
	}
	if len(tokSets) == 0 {
		return nil
	}

	var spans []VerifiedSpan
	if len(claims) == 0 {
		allIdxs := make([]int, 0, len(sources))
		for _, s := range sources {
			if s.Snippet != "" {
				allIdxs = append(allIdxs, s.Index)
			}
		}
		spans = matchSegmentSpans(answer, 0, allIdxs, nil, tokSets, lowerSnips)
		return dedupeAndSortSpans(spans)
	}

	cursor := 0
	lowerAns := strings.ToLower(answer)
	for _, c := range claims {
		ct := strings.TrimSpace(c.Text)
		if ct == "" {
			continue
		}
		off := strings.Index(lowerAns[cursor:], strings.ToLower(ct))
		segStart := cursor
		if off >= 0 {
			segStart = cursor + off
			cursor = segStart + len(ct)
		} else {
			off = strings.Index(lowerAns, strings.ToLower(ct))
			if off < 0 {
				continue
			}
			segStart = off
		}
		segEnd := min(segStart+len(ct), len(answer))
		citedIdxs := resolveClaimSourceIndices(c, srcByRef, sources)
		claimSpans := matchSegmentSpans(answer[segStart:segEnd], segStart, citedIdxs, c.Quotes, tokSets, lowerSnips)
		if len(claimSpans) == 0 && c.Literal != "" && len(citedIdxs) > 0 {
			claimSpans = matchDerivedLiteralSpans(answer[segStart:segEnd], segStart, c.Literal, citedIdxs[0])
		}
		spans = append(spans, claimSpans...)
	}
	return dedupeAndSortSpans(spans)
}

func resolveClaimSourceIndices(c reasoning.Claim, srcByRef map[reasoning.FragmentRef]CitedSource, all []CitedSource) []int {
	seen := make(map[int]bool)
	var out []int
	add := func(ref reasoning.FragmentRef) {
		if s, ok := srcByRef[ref]; ok && !seen[s.Index] {
			seen[s.Index] = true
			out = append(out, s.Index)
		}
	}
	for _, q := range c.Quotes {
		add(reasoning.FragmentRef{Shard: q.Shard, Seq: q.Seq})
	}
	for _, r := range c.Cites {
		add(r)
	}
	if len(out) == 0 {
		for _, s := range all {
			if s.Snippet != "" && !seen[s.Index] {
				seen[s.Index] = true
				out = append(out, s.Index)
			}
		}
	}
	return out
}

func matchSegmentSpans(
	seg string,
	baseOff int,
	sourceIdxs []int,
	quotes []reasoning.QuoteCite,
	tokSets map[int]map[string]bool,
	lowerSnips map[int]string,
) []VerifiedSpan {
	if len(sourceIdxs) == 0 {
		return nil
	}
	var out []VerifiedSpan
	lowerSeg := strings.ToLower(seg)

	// 1. Explicit verified verbatim quotes appearing directly inside seg.
	for _, q := range quotes {
		qt := strings.TrimSpace(q.Quote)
		if len(qt) < 3 {
			continue
		}
		lq := strings.ToLower(qt)
		pos := strings.Index(lowerSeg, lq)
		if pos < 0 {
			continue
		}
		for _, idx := range sourceIdxs {
			if strings.Contains(lowerSnips[idx], lq) {
				out = append(out, VerifiedSpan{
					Start:       baseOff + pos,
					End:         baseOff + pos + len(qt),
					Text:        seg[pos : pos+len(qt)],
					SourceIndex: idx,
					Kind:        "verbatim",
				})
				break
			}
		}
	}

	// 2. Deterministic token-run matching against cited source fragments.
	toks := scanWordTokens(seg)
	matched := make([]int, len(toks)) // 0 = unmatched, else SourceIndex
	for i, tk := range toks {
		if !isSignificantToken(tk.norm) {
			continue
		}
		for _, idx := range sourceIdxs {
			if tokSets[idx][tk.norm] {
				matched[i] = idx
				break
			}
		}
	}

	// Merge contiguous matched tokens belonging to the same source when separated only by spaces
	// (or by a single short connector if the joined phrase also appears verbatim in that source).
	for i := 0; i < len(toks); {
		srcIdx := matched[i]
		if srcIdx == 0 {
			i++
			continue
		}
		j := i
		for j+1 < len(toks) {
			gap := seg[toks[j].end:toks[j+1].start]
			if matched[j+1] == srcIdx && strings.TrimSpace(gap) == "" {
				j++
				continue
			}
			// Bridge a single stopword (e.g. "port of 5439") only if the whole phrase is verbatim in source.
			if j+2 < len(toks) && matched[j+1] == 0 && matched[j+2] == srcIdx && spanStopwords[toks[j+1].norm] {
				joined := strings.ToLower(seg[toks[i].start:toks[j+2].end])
				if strings.Contains(lowerSnips[srcIdx], joined) {
					j += 2
					continue
				}
			}
			break
		}
		st, en := toks[i].start, toks[j].end
		out = append(out, VerifiedSpan{
			Start:       baseOff + st,
			End:         baseOff + en,
			Text:        seg[st:en],
			SourceIndex: srcIdx,
			Kind:        "verbatim",
		})
		i = j + 1
	}
	return out
}

func matchDerivedLiteralSpans(seg string, baseOff int, literal string, srcIdx int) []VerifiedSpan {
	// Extract string constants inside a Mangle literal such as safe_dinner("Safe Tokyo Ramen").
	var out []VerifiedSpan
	lowerSeg := strings.ToLower(seg)
	rest := literal
	for {
		q1 := strings.IndexByte(rest, '"')
		if q1 < 0 {
			break
		}
		rest = rest[q1+1:]
		q2 := strings.IndexByte(rest, '"')
		if q2 < 0 {
			break
		}
		term := strings.TrimSpace(rest[:q2])
		rest = rest[q2+1:]
		if len(term) < 2 {
			continue
		}
		if pos := strings.Index(lowerSeg, strings.ToLower(term)); pos >= 0 {
			out = append(out, VerifiedSpan{
				Start:       baseOff + pos,
				End:         baseOff + pos + len(term),
				Text:        seg[pos : pos+len(term)],
				SourceIndex: srcIdx,
				Kind:        "derived",
			})
		}
	}
	return out
}

func dedupeAndSortSpans(spans []VerifiedSpan) []VerifiedSpan {
	if len(spans) <= 1 {
		return spans
	}
	slices.SortFunc(spans, func(a, b VerifiedSpan) int {
		if a.Start != b.Start {
			if a.Start < b.Start {
				return -1
			}
			return 1
		}
		// Prefer longer span on identical start.
		if a.End != b.End {
			if a.End > b.End {
				return -1
			}
			return 1
		}
		if a.SourceIndex < b.SourceIndex {
			return -1
		}
		if a.SourceIndex > b.SourceIndex {
			return 1
		}
		return 0
	})
	out := make([]VerifiedSpan, 0, len(spans))
	lastEnd := -1
	for _, sp := range spans {
		if sp.Start < lastEnd || sp.End <= sp.Start {
			continue
		}
		out = append(out, sp)
		lastEnd = sp.End
	}
	return out
}

func attachMatchedTextToSources(sources []CitedSource, spans []VerifiedSpan) {
	firstMatch := make(map[int]string, len(sources))
	for _, sp := range spans {
		if cur, ok := firstMatch[sp.SourceIndex]; !ok || len(sp.Text) > len(cur) {
			firstMatch[sp.SourceIndex] = sp.Text
		}
	}
	for i := range sources {
		if m := firstMatch[sources[i].Index]; m != "" {
			sources[i].MatchedText = m
		}
	}
}

// FormatCiteURL builds a single-hash citation deep link for sourceIndex.
// Path-based verify URLs (`.../v1/verify/<tok>`) receive `#cite-<N>`, while fragment-preserving
// verify URLs (`.../verify#<tok>` or `https://verify.nektar.run/#<tok>`) place `cite=<N>` in
// the query string (`...?cite=<N>#<tok>`) so the receipt token remains in the zero-referrer
// fragment without producing an invalid double-hash URL.
func FormatCiteURL(verifyURL string, sourceIndex int) string {
	verifyURL = strings.TrimSpace(verifyURL)
	if verifyURL == "" || sourceIndex <= 0 {
		return verifyURL
	}
	if before, frag, hasHash := strings.Cut(verifyURL, "#"); hasHash {
		sep := "?"
		if strings.Contains(before, "?") {
			sep = "&"
		}
		return fmt.Sprintf("%s%scite=%d#%s", before, sep, sourceIndex, frag)
	}
	return fmt.Sprintf("%s#cite-%d", verifyURL, sourceIndex)
}

// OriginFromVerifyURL returns the scheme+host origin (e.g. "http://127.0.0.1:18420")
// from an absolute verifyURL, or "" for relative / invalid URLs.
func OriginFromVerifyURL(verifyURL string) string {
	u, err := url.Parse(strings.TrimSpace(verifyURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// IsLocalOrigin reports whether origin points at a local loopback daemon (127.0.0.1, localhost, ::1)
// where Memory Hyperlinks (`/m/<shard>/<seq>`) can open the local Nektar Dashboard directly.
func IsLocalOrigin(origin string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Host == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

// ExtractReceiptTokenFromVerifyURL extracts the nektarr1.* (or nektarx1.*) receipt token
// from either path-based (`.../v1/verify/<tok>`) or fragment-based (`.../#<tok>`) verify URLs.
func ExtractReceiptTokenFromVerifyURL(verifyURL string) string {
	raw := strings.TrimSpace(verifyURL)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil {
		frag := strings.TrimSpace(u.Fragment)
		if strings.HasPrefix(frag, "nektarr1.") || strings.HasPrefix(frag, "nektarx1.") {
			return frag
		}
		if _, after, ok := strings.Cut(u.Path, "/verify/"); ok {
			tok := strings.Trim(after, "/")
			if tok != "" {
				return tok
			}
		}
	}
	return ""
}

// escapeShardPath URL-escapes each slash-delimited segment of a shard name while preserving `/`
// separators (e.g. "bought/mainnet-v1" -> "bought/mainnet-v1", "my memory" -> "my%20memory").
func escapeShardPath(shard string) string {
	parts := strings.Split(strings.Trim(strings.TrimSpace(shard), "/"), "/")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		out = append(out, url.PathEscape(p))
	}
	return strings.Join(out, "/")
}

// FormatMemoryURL builds a canonical Memory Hyperlink (`/m/<shard>/<seq>`) with optional
// citation context (`?receipt=<tok>&cite=<N>`) or pinned commit (`?rev=<sha>`).
// If baseOrigin is empty, a root-relative path (`/m/...`) is returned.
func FormatMemoryURL(baseOrigin, shard string, seq int64, receiptToken string, citeIdx int, commitHash string) string {
	escShard := escapeShardPath(shard)
	if escShard == "" {
		return ""
	}
	prefix := strings.TrimRight(strings.TrimSpace(baseOrigin), "/")
	p := prefix + "/m/" + escShard
	if seq > 0 {
		p += "/" + strconv.FormatInt(seq, 10)
	}
	q := url.Values{}
	if tok := strings.TrimSpace(receiptToken); tok != "" {
		q.Set("receipt", tok)
	}
	if citeIdx > 0 {
		q.Set("cite", strconv.Itoa(citeIdx))
	}
	if rev := strings.TrimSpace(commitHash); rev != "" {
		q.Set("rev", rev)
	}
	if encoded := q.Encode(); encoded != "" {
		return p + "?" + encoded
	}
	return p
}

// ResolveSpanLinkURL chooses the best click destination for a verified phrase span:
// on local origins (`127.0.0.1` / `localhost` / relative local links) it returns the direct
// Memory Hyperlink (`cs.MemoryURL`) so clicking lands immediately on the exact Memory fragment
// with citation context; on remote/public origins it preserves FormatCiteURL(verifyURL, sourceIndex)
// so public shares never leak loopback links.
func ResolveSpanLinkURL(verifyURL string, sourceIndex int, srcByIdx map[int]CitedSource) string {
	if cs, ok := srcByIdx[sourceIndex]; ok && strings.TrimSpace(cs.MemoryURL) != "" {
		origin := OriginFromVerifyURL(verifyURL)
		if origin == "" || IsLocalOrigin(origin) {
			return cs.MemoryURL
		}
	}
	return FormatCiteURL(verifyURL, sourceIndex)
}

// BuildLinkedAnswer formats answer as clean standard Markdown where ONLY strictly verified spans
// become clickable inline links pointing to FormatCiteURL(verifyURL, sourceIndex). Zero HTML tags.
func BuildLinkedAnswer(answer string, spans []VerifiedSpan, verifyURL string) string {
	return BuildLinkedAnswerWithSources(answer, spans, nil, verifyURL)
}

// BuildLinkedAnswerWithSources formats answer as standard Markdown where verified spans link
// directly to local Memory Hyperlinks (`cs.MemoryURL`) on loopback daemons and fall back to
// FormatCiteURL(verifyURL, sourceIndex) on public/remote verifiers or when sources are absent.
func BuildLinkedAnswerWithSources(answer string, spans []VerifiedSpan, sources []CitedSource, verifyURL string) string {
	if verifyURL == "" || len(spans) == 0 || answer == "" {
		return answer
	}
	srcByIdx := make(map[int]CitedSource, len(sources))
	for _, s := range sources {
		srcByIdx[s.Index] = s
	}
	var sb strings.Builder
	sb.Grow(len(answer) + len(spans)*(len(verifyURL)+24))
	pos := 0
	for _, sp := range spans {
		if sp.Start < pos || sp.End > len(answer) {
			continue
		}
		sb.WriteString(answer[pos:sp.Start])
		label := strings.ReplaceAll(strings.ReplaceAll(answer[sp.Start:sp.End], "[", `\[`), "]", `\]`)
		fmt.Fprintf(&sb, "[%s](%s)", label, ResolveSpanLinkURL(verifyURL, sp.SourceIndex, srcByIdx))
		pos = sp.End
	}
	sb.WriteString(answer[pos:])
	return sb.String()
}

// BuildReferenceLinkedAnswer formats answer as clean reference-style Markdown (`[verified phrase][1]`
// plus `[1]: <targetURL> "<title>"` definitions at the bottom). In rich CLI TUIs (Claude Code, Codex,
// Gemini CLI, OpenCode), reference links render as underlined clickable phrases without inline URL
// clutter; on local daemons phrases link directly to the cited Memory Hyperlink while the footer
// `verify:` URL preserves standalone receipt verification.
func BuildReferenceLinkedAnswer(answer string, spans []VerifiedSpan, sources []CitedSource, verifyURL string) string {
	if verifyURL == "" || len(spans) == 0 || answer == "" {
		return answer
	}
	srcByIdx := make(map[int]CitedSource, len(sources))
	for _, s := range sources {
		srcByIdx[s.Index] = s
	}
	var sb strings.Builder
	sb.Grow(len(answer) + len(spans)*12 + len(sources)*(len(verifyURL)+40))
	pos := 0
	usedOrder := make([]int, 0, len(sources))
	usedSeen := make(map[int]bool, len(sources))
	for _, sp := range spans {
		if sp.Start < pos || sp.End > len(answer) || sp.SourceIndex <= 0 {
			continue
		}
		sb.WriteString(answer[pos:sp.Start])
		label := strings.ReplaceAll(strings.ReplaceAll(answer[sp.Start:sp.End], "[", `\[`), "]", `\]`)
		fmt.Fprintf(&sb, "[%s][%d]", label, sp.SourceIndex)
		if !usedSeen[sp.SourceIndex] {
			usedSeen[sp.SourceIndex] = true
			usedOrder = append(usedOrder, sp.SourceIndex)
		}
		pos = sp.End
	}
	sb.WriteString(answer[pos:])
	if len(usedOrder) == 0 {
		return answer
	}
	sb.WriteString("\n\n")
	for i, idx := range usedOrder {
		if i > 0 {
			sb.WriteByte('\n')
		}
		citeURL := ResolveSpanLinkURL(verifyURL, idx, srcByIdx)
		title := ""
		if cs, ok := srcByIdx[idx]; ok {
			title = fmt.Sprintf("%s#%d", cs.Shard, cs.Seq)
			switch {
			case cs.Settled:
				title += " · anchored"
			case cs.AnchorTxID != "":
				title += " · broadcast"
			default:
				title += " · signed"
			}
			title = strings.ReplaceAll(title, `"`, `'`)
		}
		if title != "" {
			fmt.Fprintf(&sb, "[%d]: %s %q", idx, citeURL, title)
		} else {
			fmt.Fprintf(&sb, "[%d]: %s", idx, citeURL)
		}
	}
	return sb.String()
}

// BuildReasoningTraceText creates a concise, plain-text provenance summary ideal for
// DeepSeek-compatible reasoning_content drawers in Nektar's L0 OpenAI proxy.
func BuildReasoningTraceText(report *reasoning.GroundingReport, sources []CitedSource, verifyURL string, privateMode bool) string {
	if len(sources) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Nektar verified memory trace (%d source", len(sources))
	if len(sources) != 1 {
		sb.WriteByte('s')
	}
	sb.WriteString("):\n")
	for _, s := range sources {
		if privateMode || s.Snippet == "" {
			fmt.Fprintf(&sb, "- [%d] %s#%d (private ZK-verified source)\n", s.Index, s.Shard, s.Seq)
			continue
		}
		snip := strings.TrimSpace(s.Snippet)
		if len(snip) > 140 {
			snip = snip[:137] + "..."
		}
		meta := s.CommitHash
		if meta != "" {
			meta = " · commit " + meta
		}
		fmt.Fprintf(&sb, "- [%d] %s#%d (%s%s): %q\n", s.Index, s.Shard, s.Seq, s.Label, meta, snip)
	}
	if report != nil && len(report.Flagged) > 0 {
		fmt.Fprintf(&sb, "Stripped %d unverified claim(s) not supported by committed memory.\n", len(report.Flagged))
	}
	if verifyURL != "" {
		fmt.Fprintf(&sb, "Verify: %s\n", verifyURL)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (s *Service) buildCitedSources(
	ctx context.Context,
	refs []reasoning.FragmentRef,
	texts map[reasoning.FragmentRef]string,
	verifyURL string,
	privateMode bool,
	supByShard map[string]map[int64]int64,
	settledByRef map[reasoning.FragmentRef]bool,
) []CitedSource {
	if len(refs) == 0 {
		return nil
	}
	out := make([]CitedSource, 0, len(refs))
	for i, ref := range refs {
		idx := i + 1
		cs := CitedSource{
			Index: idx,
			Shard: ref.Shard,
			Seq:   ref.Seq,
			Label: fmt.Sprintf("%s#%d", ref.Shard, ref.Seq),
		}
		if verifyURL != "" {
			cs.VerifyAnchor = FormatCiteURL(verifyURL, idx)
			origin := OriginFromVerifyURL(verifyURL)
			if origin == "" || IsLocalOrigin(origin) {
				tok := ExtractReceiptTokenFromVerifyURL(verifyURL)
				cs.MemoryURL = FormatMemoryURL(origin, ref.Shard, ref.Seq, tok, idx, "")
			}
		}
		if f, err := s.db.GetFragment(ref.Shard, ref.Seq); err == nil {
			cs.Path = f.Path
			cs.Label = friendlySourceLabel(ref.Shard, ref.Seq, f.Path)
			if cs.Path == "" && ref.Seq > 0 {
				cs.Path = fmt.Sprintf("facts/%04d.md", ref.Seq)
			}
			cs.HDP = f.HDP
			cs.Leaf = f.Leaf
			cs.CommitHash = shortCommitSHA(f.CommitHash)
			if cs.CommitHash != "" && verifyURL != "" {
				origin := OriginFromVerifyURL(verifyURL)
				if origin == "" || IsLocalOrigin(origin) {
					cs.CommitURL = FormatMemoryURL(origin, ref.Shard, ref.Seq, "", 0, cs.CommitHash)
				}
			}
			cs.TransitionHash = shortCommitSHA(f.TransitionHash)
			cs.Level = f.Level
			cs.Class = f.Class
			cs.AnchorTxID = f.AnchorTxID
			if len(f.Provenance) > 0 {
				if prov, pErr := core.ParseProvenance(f.Provenance); pErr == nil {
					localIDPub := ""
					if s.port != nil {
						localIDPub = strings.ToLower(strings.TrimSpace(s.port.IdentityPubHex()))
					}
					localCommitPub := strings.ToLower(strings.TrimSpace(s.commitAuthorPubHex(ctx)))
					signerPub := strings.ToLower(strings.TrimSpace(prov.SignerPub))
					srcHandle := extractAuthorHandle(prov.Source)
					isSelfSigner := signerPub != "" && (signerPub == localIDPub || signerPub == localCommitPub)
					isExternalSigner := signerPub != "" && !isSelfSigner && (localIDPub != "" || localCommitPub != "")
					if srcHandle != "" || isExternalSigner {
						cs.Author = srcHandle
						if cs.Author == "" && len(signerPub) >= 12 {
							cs.Author = signerPub[:12] + "…"
						}
						cs.AuthorPub = prov.SignerPub
						cs.AuthorVerified = len(prov.Signature) > 0 && signerPub != ""
					}
					sellerPub := ""
					if kvSeller, ok, _ := s.db.GetKV(fmt.Sprintf("frag_seller:%s:%d", ref.Shard, ref.Seq)); ok {
						sellerPub = strings.ToLower(strings.TrimSpace(kvSeller))
					}
					if sellerPub == "" && isExternalSigner {
						sellerPub = signerPub
					}
					if sellerPub != "" {
						s.populateCitedSourceTrust(&cs, sellerPub, f.OntologyID)
					}
				}
			}
			if settledByRef != nil {
				cs.Settled = settledByRef[ref]
			}
			if supByShard != nil {
				if m, ok := supByShard[ref.Shard]; ok {
					cs.SupersededBy = m[ref.Seq]
				}
			}
		}
		if !privateMode && texts != nil {
			cs.Snippet = strings.TrimSpace(stripConsensusTimeAtoms(texts[ref]))
		}
		if rep, lErr := s.LineageAuthorized(ctx, ref.Shard, ref.Seq, ownerPrincipal()); lErr == nil && rep != nil {
			cs.HistoryCount = 1 + len(rep.Ancestors) + len(rep.Descendants)
		}
		out = append(out, cs)
	}
	return out
}

func (s *Service) populateCitedSourceTrust(cs *CitedSource, sellerPub, ontologyID string) {
	if s == nil || s.db == nil || cs == nil || sellerPub == "" {
		return
	}
	netName := "testnet"
	if s.port != nil {
		if n := core.NormalizeNetwork(s.port.Network()); n != "" {
			netName = n
		}
	}
	ont := strings.ToLower(strings.TrimSpace(ontologyID))
	if ont == "" {
		ont = "global"
	}
	row, err := s.db.GetReputation6DForRole(netName, sellerPub, ont, store.RepSubjectSeller)
	if err != nil && ont != "global" {
		row, err = s.db.GetReputation6DForRole(netName, sellerPub, "global", store.RepSubjectSeller)
	}
	if err != nil {
		cs.TrustTier = "sandbox"
		return
	}
	cs.EigenTrustBP = row.EigenTrustBP
	switch {
	case row.AttestCount > 0 && row.DispBP < 4000:
		cs.TrustTier = "slashed"
	case row.EigenTrustBP >= 5000 || (row.DirectDeals > 0 && row.CompositeBP >= 7000):
		cs.TrustTier = "trusted"
	default:
		cs.TrustTier = "sandbox"
	}
}

func extractAuthorHandle(source string) string {
	s := strings.TrimSpace(source)
	if s == "" {
		return ""
	}
	for _, pref := range []string{"capsule:", "market:", "coach:", "author:", "handle:"} {
		if strings.HasPrefix(strings.ToLower(s), pref) {
			s = strings.TrimSpace(s[len(pref):])
			break
		}
	}
	if at := strings.IndexByte(s, '@'); at > 0 && at < len(s)-1 {
		// Return clean LightBSV handle token (e.g. "elena@runlab.bsv")
		if f := strings.Fields(s); len(f) > 0 && strings.Contains(f[0], "@") {
			return strings.Trim(f[0], "()<>.,;\"'")
		}
		return s
	}
	return ""
}

func stripConsensusTimeAtoms(txt string) string {
	if !strings.Contains(txt, "consensus_time(") && !strings.Contains(txt, "consensus_height(") &&
		!strings.Contains(txt, "committed_at(") && !strings.Contains(txt, "committed_height(") {
		return txt
	}
	lines := strings.Split(txt, "\n")
	kept := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "consensus_time(") || strings.HasPrefix(t, "consensus_height(") ||
			strings.HasPrefix(t, "committed_at(") || strings.HasPrefix(t, "committed_height(") {
			continue
		}
		kept = append(kept, ln)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}
