package ingest

import (
	"encoding/csv"
	"fmt"
	"maps"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultTargetWords targets ~400-word self-contained sections for sharp HNSW search & nektarr1 receipts.
	DefaultTargetWords = 400
	// MaxChunkBytes keeps every chunk well under BlindCapsuleSaleCompact's 8 KiB ceiling.
	MaxChunkBytes = 4096
)

var (
	reObsidianWikiLink = regexp.MustCompile(`\[\[([^\]|#]+)(?:\|([^\]]+))?\]\]`)
	reHeadingLine      = regexp.MustCompile(`^(#{1,4})\s+(.+?)\s*$`)
	reCodeTopDecl      = regexp.MustCompile(`^(?:func|type|var|const|class|def|async\s+def|export|pub\s+fn|fn|struct|enum|impl|interface|contract)\b`)
)

// Chunk is one structure-aware searchable section derived from a source file or URL.
type Chunk struct {
	Index     int               `json:"index"`
	Total     int               `json:"total"`
	Section   string            `json:"section,omitempty"`
	StartLine int               `json:"startLine,omitempty"`
	EndLine   int               `json:"endLine,omitempty"`
	Text      string            `json:"text"`
	ExtraMeta map[string]string `json:"extraMeta,omitempty"`
}

// ChunkDocument splits UTF-8 / Markdown / HTML-extracted / code / CSV / JSON text into
// structure-aware ~400-word self-contained chunks with breadcrumb headers.
func ChunkDocument(relPath, mediaType, rawText string, targetWords int) []Chunk {
	if targetWords <= 0 {
		targetWords = DefaultTargetWords
	}
	normalized := strings.ReplaceAll(rawText, "\r\n", "\n")
	if strings.TrimSpace(normalized) == "" {
		return nil
	}

	ext := strings.ToLower(path.Ext(relPath))
	var rawChunks []Chunk
	switch {
	case mediaType == "text/markdown" || mediaType == "text/html" || ext == ".md" || ext == ".mdx":
		rawChunks = chunkMarkdown(relPath, normalized, targetWords)
	case ext == ".csv" || ext == ".tsv" || mediaType == "text/csv":
		rawChunks = chunkDelimitedTable(relPath, normalized, targetWords)
	case isSourceCodeExt(ext):
		rawChunks = chunkSourceCode(relPath, normalized, targetWords)
	default:
		rawChunks = chunkParagraphs(relPath, "", normalized, targetWords, nil)
	}

	for i := range rawChunks {
		rawChunks[i].Index = i
		rawChunks[i].Total = len(rawChunks)
	}
	return rawChunks
}

func chunkMarkdown(relPath, text string, targetWords int) []Chunk {
	meta, body, bodyStartLine := parseYAMLFrontmatter(text)
	frontmatterTags := extractFrontmatterHashtags(meta["tags"])

	type mdSection struct {
		breadcrumb string
		lines      []string
		startLine  int
		endLine    int
	}
	var stack [4]string
	if t := strings.TrimSpace(meta["title"]); t != "" {
		stack[0] = t
	}
	var sections []mdSection
	var curLines []string
	curStart := bodyStartLine
	curCrumb := buildBreadcrumb(stack[:])
	inFence := false

	lines := strings.Split(body, "\n")
	for idx, ln := range lines {
		lineNo := bodyStartLine + idx
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
		}
		if !inFence {
			if m := reHeadingLine.FindStringSubmatch(ln); len(m) == 3 {
				if strings.TrimSpace(strings.Join(curLines, "\n")) != "" {
					sections = append(sections, mdSection{
						breadcrumb: curCrumb, lines: curLines, startLine: curStart, endLine: lineNo - 1,
					})
				}
				lvl := len(m[1]) - 1
				stack[lvl] = strings.TrimSpace(m[2])
				for clearIdx := lvl + 1; clearIdx < len(stack); clearIdx++ {
					stack[clearIdx] = ""
				}
				curCrumb = buildBreadcrumb(stack[:])
				curLines = []string{ln}
				curStart = lineNo
				continue
			}
		}
		curLines = append(curLines, ln)
	}
	if strings.TrimSpace(strings.Join(curLines, "\n")) != "" {
		sections = append(sections, mdSection{
			breadcrumb: curCrumb, lines: curLines, startLine: curStart, endLine: bodyStartLine + len(lines) - 1,
		})
	}

	var out []Chunk
	for secIdx, sec := range sections {
		rawSecText := strings.TrimSpace(strings.Join(sec.lines, "\n"))
		wikiTargets := extractObsidianWikiTargets(rawSecText)
		secText := normalizeObsidianLinks(rawSecText)
		if suffix := buildObsidianMetaFooter(wikiTargets, secIdx == 0, frontmatterTags); suffix != "" {
			secText += "\n" + suffix
		}
		sub := chunkParagraphs(relPath, sec.breadcrumb, secText, targetWords, meta)
		for i := range sub {
			if sub[i].StartLine == 0 {
				sub[i].StartLine = sec.startLine
				sub[i].EndLine = sec.endLine
			}
			out = append(out, sub[i])
		}
	}
	return out
}

func extractObsidianWikiTargets(text string) []string {
	matches := reObsidianWikiLink.FindAllStringSubmatch(text, 24)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		tgt := strings.TrimSpace(m[1])
		if tgt == "" {
			continue
		}
		low := strings.ToLower(tgt)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, tgt)
	}
	return out
}

func extractFrontmatterHashtags(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	s = strings.Trim(s, "[]")
	repl := strings.NewReplacer(",", " ", ";", " ", "\"", "", "'", "")
	seen := make(map[string]struct{}, 8)
	var out []string
	for tok := range strings.FieldsSeq(repl.Replace(s)) {
		t := strings.TrimPrefix(strings.TrimSpace(tok), "#")
		if len(t) < 2 || len(t) > 48 {
			continue
		}
		low := strings.ToLower(t)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, "#"+low)
		if len(out) >= 16 {
			break
		}
	}
	return out
}

func buildObsidianMetaFooter(wikiTargets []string, includeTags bool, tags []string) string {
	var parts []string
	if len(wikiTargets) > 0 {
		linked := make([]string, len(wikiTargets))
		for i, t := range wikiTargets {
			linked[i] = "[[" + t + "]]"
		}
		parts = append(parts, "Links: "+strings.Join(linked, ", "))
	}
	if includeTags && len(tags) > 0 {
		parts = append(parts, "Tags: "+strings.Join(tags, " "))
	}
	return strings.Join(parts, " | ")
}

func chunkParagraphs(relPath, section, text string, targetWords int, meta map[string]string) []Chunk {
	blocks := splitFenceSafeBlocks(text)
	var out []Chunk
	var cur []string
	curWords := 0
	curBytes := 0

	flush := func() {
		if len(cur) == 0 {
			return
		}
		body := strings.TrimSpace(strings.Join(cur, "\n\n"))
		if body != "" {
			for _, piece := range enforceMaxChunkBytes(formatChunkWithHeader(relPath, section, body), MaxChunkBytes) {
				out = append(out, Chunk{
					Section:   section,
					Text:      piece,
					ExtraMeta: cloneStringMap(meta),
				})
			}
		}
		cur = nil
		curWords = 0
		curBytes = 0
	}

	for _, b := range blocks {
		w := len(strings.Fields(b))
		if len(cur) > 0 && (curWords+w > targetWords || curBytes+len(b) > MaxChunkBytes-256) {
			flush()
		}
		cur = append(cur, b)
		curWords += w
		curBytes += len(b) + 2
	}
	flush()
	return out
}

func splitFenceSafeBlocks(text string) []string {
	var blocks []string
	var buf []string
	inFence := false
	for ln := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(ln)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			buf = append(buf, ln)
			continue
		}
		if !inFence && trimmed == "" {
			if len(buf) > 0 {
				blocks = append(blocks, strings.Join(buf, "\n"))
				buf = nil
			}
			continue
		}
		buf = append(buf, ln)
	}
	if len(buf) > 0 {
		blocks = append(blocks, strings.Join(buf, "\n"))
	}
	return blocks
}

func chunkSourceCode(relPath, text string, targetWords int) []Chunk {
	lines := strings.Split(text, "\n")
	var out []Chunk
	var buf []string
	startLine := 1
	curWords := 0
	curBytes := 0

	flush := func(endLine int) {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		if body != "" {
			sec := fmt.Sprintf("lines %d-%d", startLine, endLine)
			for _, piece := range enforceMaxChunkBytes(formatChunkWithHeader(relPath, sec, body), MaxChunkBytes) {
				out = append(out, Chunk{Section: sec, StartLine: startLine, EndLine: endLine, Text: piece})
			}
		}
		buf = nil
		curWords = 0
		curBytes = 0
	}

	for idx, ln := range lines {
		lineNo := idx + 1
		isBoundary := reCodeTopDecl.MatchString(strings.TrimSpace(ln))
		w := len(strings.Fields(ln))
		if len(buf) > 0 && ((isBoundary && curWords >= targetWords/2) || curWords+w > targetWords || curBytes+len(ln) > MaxChunkBytes-256) {
			flush(lineNo - 1)
			startLine = lineNo
		}
		buf = append(buf, ln)
		curWords += w
		curBytes += len(ln) + 1
	}
	flush(len(lines))
	return out
}

func chunkDelimitedTable(relPath, text string, targetWords int) []Chunk {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	// Parse RFC 4180 CSV (preserving quoted multiline fields) when the file is comma-delimited;
	// fall back to raw line splitting for TSV or malformed tables.
	var lines []string
	if strings.HasSuffix(strings.ToLower(relPath), ".csv") {
		r := csv.NewReader(strings.NewReader(trimmed))
		r.FieldsPerRecord = -1
		if recs, err := r.ReadAll(); err == nil && len(recs) > 0 {
			lines = make([]string, 0, len(recs))
			for _, rec := range recs {
				var b strings.Builder
				w := csv.NewWriter(&b)
				_ = w.Write(rec)
				w.Flush()
				lines = append(lines, strings.TrimRight(b.String(), "\r\n"))
			}
		}
	}
	if len(lines) == 0 {
		lines = strings.Split(trimmed, "\n")
	}
	if len(lines) == 0 {
		return nil
	}
	header := strings.TrimSpace(lines[0])
	if len(lines) == 1 {
		return []Chunk{{Text: formatChunkWithHeader(relPath, "header", header)}}
	}
	var out []Chunk
	var rows []string
	curWords := len(strings.Fields(header))
	curBytes := len(header)
	startRow := 2

	flush := func(endRow int) {
		if len(rows) == 0 {
			return
		}
		sec := fmt.Sprintf("rows %d-%d", startRow, endRow)
		body := header + "\n" + strings.Join(rows, "\n")
		for _, piece := range enforceMaxChunkBytes(formatChunkWithHeader(relPath, sec, body), MaxChunkBytes) {
			out = append(out, Chunk{Section: sec, StartLine: startRow, EndLine: endRow, Text: piece})
		}
		rows = nil
		curWords = len(strings.Fields(header))
		curBytes = len(header)
	}

	for i := 1; i < len(lines); i++ {
		row := strings.TrimSpace(lines[i])
		if row == "" {
			continue
		}
		w := len(strings.Fields(row))
		if len(rows) > 0 && (curWords+w > targetWords || curBytes+len(row) > MaxChunkBytes-256) {
			flush(i)
			startRow = i + 1
		}
		rows = append(rows, row)
		curWords += w
		curBytes += len(row) + 1
	}
	flush(len(lines))
	return out
}

func parseYAMLFrontmatter(text string) (map[string]string, string, int) {
	if !strings.HasPrefix(text, "---\n") {
		return nil, text, 1
	}
	rest := text[4:]
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 || endIdx > 4096 {
		return nil, text, 1
	}
	yamlRaw := rest[:endIdx]
	body := rest[endIdx+5:]
	startLine := 3 + strings.Count(yamlRaw, "\n")

	var rawMap map[string]any
	if err := yaml.Unmarshal([]byte(yamlRaw), &rawMap); err != nil || len(rawMap) == 0 {
		return nil, body, startLine
	}
	meta := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		meta[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(fmt.Sprint(v))
	}
	return meta, body, startLine
}

func normalizeObsidianLinks(text string) string {
	return reObsidianWikiLink.ReplaceAllStringFunc(text, func(m string) string {
		sub := reObsidianWikiLink.FindStringSubmatch(m)
		if len(sub) >= 3 && strings.TrimSpace(sub[2]) != "" {
			return strings.TrimSpace(sub[2]) + " (" + strings.TrimSpace(sub[1]) + ")"
		}
		if len(sub) >= 2 {
			return strings.TrimSpace(sub[1])
		}
		return m
	})
}

func buildBreadcrumb(stack []string) string {
	var parts []string
	for _, s := range stack {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, " > ")
}

func formatChunkWithHeader(relPath, section, body string) string {
	hdr := "[" + relPath
	if section != "" {
		hdr += " > " + section
	}
	hdr += "]"
	if strings.HasPrefix(body, hdr) {
		return body
	}
	return hdr + "\n" + body
}

func enforceMaxChunkBytes(text string, maxBytes int) []string {
	if len(text) <= maxBytes {
		return []string{text}
	}
	var out []string
	rem := text
	for len(rem) > maxBytes {
		cut := maxBytes
		for cut > 0 && (rem[cut]&0xc0) == 0x80 {
			cut--
		}
		if nl := strings.LastIndexByte(rem[:cut], '\n'); nl > maxBytes/2 {
			cut = nl
		} else if sp := strings.LastIndexByte(rem[:cut], ' '); sp > maxBytes/2 {
			cut = sp
		}
		out = append(out, strings.TrimSpace(rem[:cut]))
		rem = strings.TrimSpace(rem[cut:])
	}
	if rem != "" {
		out = append(out, rem)
	}
	return out
}

func isSourceCodeExt(ext string) bool {
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".py", ".rs", ".sol", ".java", ".c", ".h", ".cpp", ".cs", ".rb", ".php", ".sh", ".ps1":
		return true
	default:
		return false
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	cp := make(map[string]string, len(m))
	maps.Copy(cp, m)
	return cp
}
