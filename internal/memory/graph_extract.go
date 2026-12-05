package memory

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/store"
)

const maxAutoEdgesPerFragment = 24

var (
	reWikiLink = regexp.MustCompile(`\[\[([^\]|]{2,80})(?:\|[^\]]{1,80})?\]\]`)
	reArrowSPO = regexp.MustCompile(`(?m)\b([A-Za-z0-9][A-Za-z0-9._/@ -]{1,48}?)\s*(?:->|=>|→)\s*([A-Za-z0-9][A-Za-z0-9._/@ -]{1,48})\b`)
	reVerbSPO  = regexp.MustCompile(`(?i)\b([A-Za-z][A-Za-z0-9._-]{1,40}(?:\s+[A-Za-z0-9._-]{2,24}){0,2})\s+(uses|depends on|connects to|calls|implements|stores|replaces|runs on|owns|manages|routes to|anchors to|verifies|deployed on|hosted on|authored by|belongs to)\s+([A-Za-z0-9][A-Za-z0-9._/@-]{1,40}(?:\s+[A-Za-z0-9._/@-]{2,24}){0,2})`)
	reKVLine   = regexp.MustCompile(`(?m)^([A-Za-z][A-Za-z0-9 _-]{1,28}):\s+([A-Za-z0-9_./@-][^\r\n]{1,64})$`)
	reFragRef  = regexp.MustCompile(`\b([a-z0-9][a-z0-9/_-]{1,48}#\d+)\b`)
	reQuoted   = regexp.MustCompile(`"([^"]{2,64})"`)
)

var graphStopwords = map[string]bool{
	"the": true, "this": true, "that": true, "these": true, "those": true,
	"and": true, "for": true, "with": true, "from": true, "into": true,
	"onto": true, "about": true, "what": true, "when": true, "where": true,
	"which": true, "while": true, "have": true, "has": true, "had": true,
	"are": true, "was": true, "were": true, "been": true, "being": true,
	"will": true, "would": true, "could": true, "should": true, "their": true,
	"there": true, "here": true, "true": true, "false": true, "null": true,
	"none": true, "http": true, "https": true, "note": true, "notes": true,
	"facts": true, "general": true, "default": true,
}

func normalizeGraphEntity(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, " \t\r\n.,;:!?()[]{}\"'`*")
	s = strings.ToLower(s)
	if len(s) < 2 || len(s) > 80 {
		return ""
	}
	parts := strings.Fields(s)
	if len(parts) == 0 || len(parts) > 5 {
		return ""
	}
	// Strip leading articles ("the ", "a ", "an ") so "the hetzner hub" aligns with "hetzner hub".
	for len(parts) > 1 && (parts[0] == "the" || parts[0] == "a" || parts[0] == "an") {
		parts = parts[1:]
	}
	joined := strings.Join(parts, " ")
	if len(joined) < 2 || graphStopwords[joined] {
		return ""
	}
	return joined
}

func normalizeDocStem(path string) string {
	p := strings.TrimSpace(path)
	if p == "" {
		return ""
	}
	base := filepath.Base(p)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if len(stem) >= 4 && isAllDigits(stem) {
		return ""
	}
	return normalizeGraphEntity(strings.NewReplacer("-", " ", "_", " ").Replace(stem))
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return s != ""
}

// ExtractLocalMemoryEdges deterministically derives lightweight entity/shard graph edges for
// a non-encrypted fragment without requiring an external LLM and without altering any L1 hash.
func ExtractLocalMemoryEdges(
	shard string,
	seq int64,
	path, class, text string,
	refines []core.RefinementEdge,
	jevEdges []store.KnowledgeEdgeRow,
	createdAt int64,
) []store.MemoryEdgeRow {
	if shard == "" || seq <= 0 || IsSystemShard(shard) {
		return nil
	}
	fragNode := fmt.Sprintf("%s#%d", strings.ToLower(shard), seq)
	docStem := normalizeDocStem(path)

	seen := make(map[string]struct{}, maxAutoEdgesPerFragment)
	out := make([]store.MemoryEdgeRow, 0, 12)
	add := func(sub, pred, obj, source string, weight float64) {
		if len(out) >= maxAutoEdgesPerFragment {
			return
		}
		ns := normalizeGraphEntity(sub)
		np := strings.ToLower(strings.TrimSpace(pred))
		no := normalizeGraphEntity(obj)
		if ns == "" || np == "" || no == "" || ns == no {
			return
		}
		key := ns + "\x00" + np + "\x00" + no
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, store.MemoryEdgeRow{
			Shard:     shard,
			Seq:       seq,
			Subject:   ns,
			Predicate: np,
			Object:    no,
			Source:    source,
			Weight:    weight,
			CreatedAt: createdAt,
		})
	}

	// 1. Mirror accepted JevGraph ontology edges.
	for _, ke := range jevEdges {
		if !strings.EqualFold(ke.Status, "accepted") {
			continue
		}
		w := 0.95
		if ke.ConfidenceBP > 0 {
			w = min(1.0, float64(ke.ConfidenceBP)/10000.0)
		}
		add(ke.Subject, ke.Predicate, ke.Object, "jevgraph", w)
	}

	// 2. Mirror L1 Provenance.Refines edges.
	for _, rf := range refines {
		tShard := strings.TrimSpace(rf.TargetShard)
		if tShard == "" {
			tShard = shard
		}
		if rf.TargetSeq > 0 {
			kind := strings.TrimSpace(string(rf.Kind))
			if kind == "" {
				kind = "refines"
			}
			targetNode := fmt.Sprintf("%s#%d", strings.ToLower(tShard), rf.TargetSeq)
			add(fragNode, kind, targetNode, "refines", 1.0)
		}
	}

	// 3. Explicit [[wikilinks]] and inline #hashtags.
	anchorSub := fragNode
	if docStem != "" {
		add(fragNode, "title", docStem, "auto", 0.9)
		anchorSub = docStem
	}
	for _, m := range reWikiLink.FindAllStringSubmatch(text, 12) {
		if len(m) >= 2 {
			add(anchorSub, "links_to", m[1], "wikilink", 1.0)
		}
	}
	for tag := range strings.FieldsSeq(store.ExtractIndexTags(class, "", []byte(text))) {
		add(anchorSub, "tagged", tag, "auto", 0.8)
	}

	// 4. Lightweight structural SPO triples (arrows, verb patterns, concise Key: Value).
	for _, m := range reArrowSPO.FindAllStringSubmatch(text, 8) {
		if len(m) >= 3 {
			add(m[1], "relates_to", m[2], "auto", 0.9)
		}
	}
	for _, m := range reVerbSPO.FindAllStringSubmatch(text, 10) {
		if len(m) >= 4 {
			pred := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(m[2])), " ", "_")
			add(m[1], pred, m[3], "auto", 0.9)
		}
	}
	for _, m := range reKVLine.FindAllStringSubmatch(text, 8) {
		if len(m) >= 3 {
			key := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(m[1])), " ", "_")
			if key == "http" || key == "https" || key == "receipt" || key == "verify" {
				continue
			}
			add(anchorSub, key, m[2], "auto", 0.85)
		}
	}
	return out
}

// ExtractQueryEntities extracts normalized entity seeds from a recall query for 1-hop / 2-hop graph lookup.
func ExtractQueryEntities(query string) []string {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	seen := make(map[string]struct{}, 20)
	out := make([]string, 0, 20)
	add := func(raw string) {
		if len(out) >= 20 {
			return
		}
		e := normalizeGraphEntity(raw)
		if e == "" {
			return
		}
		if _, dup := seen[e]; dup {
			return
		}
		seen[e] = struct{}{}
		out = append(out, e)
	}

	for _, m := range reWikiLink.FindAllStringSubmatch(q, 6) {
		if len(m) >= 2 {
			add(m[1])
		}
	}
	for _, m := range reFragRef.FindAllStringSubmatch(strings.ToLower(q), 4) {
		if len(m) >= 2 {
			add(m[1])
		}
	}
	for _, m := range reQuoted.FindAllStringSubmatch(q, 4) {
		if len(m) >= 2 {
			add(m[1])
		}
	}
	for tag := range strings.FieldsSeq(store.ExtractIndexTags("", "", []byte(q))) {
		add(tag)
	}

	toks := tokenizeBM25(q)
	salient := make([]string, 0, len(toks))
	for _, tok := range toks {
		if len(tok) >= 3 && !graphStopwords[tok] {
			salient = append(salient, tok)
			add(tok)
		}
	}
	for i := 0; i+1 < len(salient) && len(out) < 20; i++ {
		add(salient[i] + " " + salient[i+1])
	}
	return out
}
