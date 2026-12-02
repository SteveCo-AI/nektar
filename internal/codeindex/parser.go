package codeindex

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

const (
	maxSignatureRunes = 240
	maxSnippetRunes   = 900
	maxSymbolsPerFile = 256
)

// Symbol describes one structural AST symbol extracted from a repository source file.
type Symbol struct {
	RelPath       string `json:"relPath"`
	Language      string `json:"language"`
	Kind          string `json:"kind"`
	QualifiedName string `json:"qualifiedName"`
	Signature     string `json:"signature"`
	Snippet       string `json:"snippet"`
	StartLine     int    `json:"startLine"`
	EndLine       int    `json:"endLine"`
	ASTHash       string `json:"astHash"` // 32-byte lowercase hex structural AST digest (comments ignored)
	BodySHA256    string `json:"bodySha256"`
}

// ParseFile parses source using pure-Go gotreesitter (with graceful heading/line fallback for
// unrecognized extensions) and extracts deterministic structural symbols with comment-insensitive AST hashes.
func ParseFile(relPath string, source []byte) ([]Symbol, string, error) {
	relPath = filepath.ToSlash(strings.TrimSpace(relPath))
	if len(source) == 0 {
		return nil, "", nil
	}
	langName, lang := resolveGrammar(relPath)
	if lang == nil {
		return parseFallbackChunks(relPath, source), fallbackLanguage(relPath), nil
	}
	if langName == "markdown" || langName == "json" || langName == "yaml" || langName == "toml" {
		syms := parseStructuredDoc(relPath, langName, lang, source)
		if len(syms) > 0 {
			return syms, langName, nil
		}
		return parseFallbackChunks(relPath, source), langName, nil
	}

	parser := gotreesitter.NewParser(lang)
	tree, err := parser.Parse(source)
	if err != nil || tree == nil || tree.RootNode() == nil {
		return parseFallbackChunks(relPath, source), langName, nil //nolint:nilerr // fall back to chunking on AST parse error
	}

	syms := extractASTSymbols(relPath, langName, lang, tree.RootNode(), source)
	if len(syms) == 0 {
		return parseFallbackChunks(relPath, source), langName, nil
	}
	return syms, langName, nil
}

// declarationKinds maps Tree-sitter node types across our 17 core languages to canonical symbol kinds.
var declarationKinds = map[string]string{
	// Go
	"function_declaration": "function",
	"method_declaration":   "method",
	"type_spec":            "type",
	// TypeScript / JavaScript / TSX
	"class_declaration":          "class",
	"interface_declaration":      "interface",
	"type_alias_declaration":     "type",
	"enum_declaration":           "enum",
	"method_definition":          "method",
	"lexical_declaration":        "const",
	"export_statement":           "",
	"function_definition":        "function",
	"class_definition":           "class",
	"decorated_definition":       "",
	"function_item":              "function",
	"struct_item":                "struct",
	"enum_item":                  "enum",
	"trait_item":                 "trait",
	"impl_item":                  "impl",
	"struct_specifier":           "struct",
	"class_specifier":            "class",
	"constructor_declaration":    "method",
	"record_declaration":         "class",
	"method":                     "method",
	"singleton_method":           "method",
	"class":                      "class",
	"module":                     "module",
	"create_table":               "table",
	"create_table_statement":     "table",
	"create_function":            "function",
	"create_function_statement":  "function",
	"create_view":                "view",
	"create_index":               "index",
	"function_definition_header": "function",
}

func extractASTSymbols(relPath, langName string, lang *gotreesitter.Language, root *gotreesitter.Node, src []byte) []Symbol {
	var out []Symbol
	seen := make(map[string]int)

	var walk func(n *gotreesitter.Node, scope string)
	walk = func(n *gotreesitter.Node, scope string) {
		if n == nil || len(out) >= maxSymbolsPerFile {
			return
		}
		nodeType := n.Type(lang)
		if kind, ok := declarationKinds[nodeType]; ok && kind != "" && (nodeType != "module" || n != root) {
			// Skip trivial non-function lexical declarations in JS/TS (only keep arrow/function consts or exported bindings).
			if nodeType == "lexical_declaration" && !looksLikeFunctionBinding(n, lang, src) {
				goto descend
			}
			name := extractSymbolName(n, lang, src)
			if name != "" {
				qName := name
				if scope != "" && !strings.HasPrefix(name, scope+".") {
					qName = scope + "." + name
				}
				// Disambiguate overloads deterministically by ordinal.
				seen[qName]++
				if seen[qName] > 1 {
					qName = fmt.Sprintf("%s#%d", qName, seen[qName])
				}
				sym := buildSymbol(relPath, langName, kind, qName, n, lang, src)
				out = append(out, sym)

				// Update scope for container types so nested methods become Class.Method.
				nextScope := scope
				if kind == "class" || kind == "interface" || kind == "struct" || kind == "trait" || kind == "impl" || kind == "module" {
					nextScope = qName
				}
				for i := 0; i < n.NamedChildCount(); i++ {
					walk(n.NamedChild(i), nextScope)
				}
				return
			}
		}
	descend:
		for i := 0; i < n.NamedChildCount(); i++ {
			walk(n.NamedChild(i), scope)
		}
	}

	walk(root, "")
	return out
}

func looksLikeFunctionBinding(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	txt := n.Text(src)
	return strings.Contains(txt, "=>") || strings.Contains(txt, "function(") || strings.Contains(txt, "function ")
}

func extractSymbolName(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	// Go method_declaration: extract receiver type + method name -> "(Recv).Method"
	if n.Type(lang) == "method_declaration" {
		nameNode := n.ChildByFieldName("name", lang)
		if nameNode != nil {
			mName := strings.TrimSpace(nameNode.Text(src))
			if recv := n.ChildByFieldName("receiver", lang); recv != nil {
				if rt := extractReceiverType(recv, lang, src); rt != "" {
					return rt + "." + mName
				}
			}
			return mName
		}
	}
	// Rust impl_item: combine trait/type names.
	if n.Type(lang) == "impl_item" {
		if tNode := n.ChildByFieldName("type", lang); tNode != nil {
			return strings.TrimSpace(tNode.Text(src))
		}
	}
	for _, field := range []string{"name", "declarator", "type"} {
		if child := n.ChildByFieldName(field, lang); child != nil {
			if id := findFirstIdentifier(child, lang, src); id != "" {
				return id
			}
		}
	}
	return findFirstIdentifier(n, lang, src)
}

func extractReceiverType(recv *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	var found string
	gotreesitter.Walk(recv, func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		t := node.Type(lang)
		if t == "type_identifier" {
			found = strings.TrimSpace(node.Text(src))
			return gotreesitter.WalkStop
		}
		return gotreesitter.WalkContinue
	})
	return found
}

func findFirstIdentifier(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if n == nil {
		return ""
	}
	t := n.Type(lang)
	if isIdentifierNodeType(t) {
		return strings.TrimSpace(n.Text(src))
	}
	for i := 0; i < n.NamedChildCount(); i++ {
		if id := findFirstIdentifier(n.NamedChild(i), lang, src); id != "" {
			return id
		}
	}
	return ""
}

func isIdentifierNodeType(nodeType string) bool {
	switch nodeType {
	case "identifier", "type_identifier", "field_identifier", "property_identifier",
		"constant", "word", "name", "object_reference":
		return true
	default:
		return false
	}
}

func buildSymbol(relPath, langName, kind, qName string, n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) Symbol {
	rawText := n.Text(src)
	bodySum := sha256.Sum256([]byte(rawText))
	astHash := computeStructuralASTHash(n, lang, src)
	sig := firstLineSignature(rawText)
	return Symbol{
		RelPath:       relPath,
		Language:      langName,
		Kind:          kind,
		QualifiedName: qName,
		Signature:     truncateRunes(sig, maxSignatureRunes),
		Snippet:       truncateRunes(rawText, maxSnippetRunes),
		StartLine:     int(n.StartPoint().Row) + 1,
		EndLine:       int(n.EndPoint().Row) + 1,
		ASTHash:       astHash,
		BodySHA256:    hex.EncodeToString(bodySum[:]),
	}
}

// computeStructuralASTHash hashes the normalized AST node structure and non-comment leaf tokens
// so comment edits or blank-line reformatting do NOT trigger false-positive staleness drift.
func computeStructuralASTHash(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte("nektar:ast:v1\x00"))
	var visit func(cur *gotreesitter.Node)
	visit = func(cur *gotreesitter.Node) {
		if cur == nil || cur.IsExtra() {
			return
		}
		nt := cur.Type(lang)
		if isCommentNodeType(nt) {
			return
		}
		_, _ = h.Write([]byte(nt))
		_, _ = h.Write([]byte{0x1f})
		if cur.ChildCount() == 0 {
			tok := strings.TrimSpace(cur.Text(src))
			_, _ = h.Write([]byte(tok))
			_, _ = h.Write([]byte{0x1e})
			return
		}
		for i := 0; i < cur.ChildCount(); i++ {
			visit(cur.Child(i))
		}
		_, _ = h.Write([]byte{0x1d})
	}
	visit(n)
	return hex.EncodeToString(h.Sum(nil))
}

func isCommentNodeType(nodeType string) bool {
	low := strings.ToLower(nodeType)
	return low == "comment" || low == "line_comment" || low == "block_comment" ||
		strings.Contains(low, "comment")
}

func parseStructuredDoc(relPath, langName string, lang *gotreesitter.Language, src []byte) []Symbol {
	if langName == "markdown" {
		return parseMarkdownHeadings(relPath, src)
	}
	parser := gotreesitter.NewParser(lang)
	tree, err := parser.Parse(src)
	if err != nil || tree == nil || tree.RootNode() == nil {
		return nil
	}
	root := tree.RootNode()
	var out []Symbol
	seen := make(map[string]int)
	gotreesitter.Walk(root, func(n *gotreesitter.Node, depth int) gotreesitter.WalkAction {
		if len(out) >= maxSymbolsPerFile || depth > 3 {
			return gotreesitter.WalkSkipChildren
		}
		nt := n.Type(lang)
		if nt == "pair" || nt == "block_mapping_pair" || nt == "table" {
			keyNode := n.ChildByFieldName("key", lang)
			if keyNode == nil && n.NamedChildCount() > 0 {
				keyNode = n.NamedChild(0)
			}
			if keyNode != nil {
				k := strings.Trim(strings.TrimSpace(keyNode.Text(src)), `"'[]`)
				if k != "" && len(k) <= 80 {
					seen[k]++
					qName := k
					if seen[k] > 1 {
						qName = fmt.Sprintf("%s#%d", k, seen[k])
					}
					out = append(out, buildSymbol(relPath, langName, "config_key", qName, n, lang, src))
					return gotreesitter.WalkSkipChildren
				}
			}
		}
		return gotreesitter.WalkContinue
	})
	return out
}

func parseMarkdownHeadings(relPath string, src []byte) []Symbol {
	var out []Symbol
	scanner := bufio.NewScanner(bytes.NewReader(src))
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var (
		curTitle string
		curStart int
		curLines []string
		lineNo   int
	)
	flush := func(endLine int) {
		if curTitle == "" || len(out) >= maxSymbolsPerFile {
			return
		}
		body := strings.TrimSpace(strings.Join(curLines, "\n"))
		sum := sha256.Sum256([]byte("nektar:md:v1\x00" + normalizeWhitespace(body)))
		rawSum := sha256.Sum256([]byte(body))
		out = append(out, Symbol{
			RelPath:       relPath,
			Language:      "markdown",
			Kind:          "section",
			QualifiedName: curTitle,
			Signature:     truncateRunes(curTitle, maxSignatureRunes),
			Snippet:       truncateRunes(body, maxSnippetRunes),
			StartLine:     curStart,
			EndLine:       endLine,
			ASTHash:       hex.EncodeToString(sum[:]),
			BodySHA256:    hex.EncodeToString(rawSum[:]),
		})
	}
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			title := strings.TrimSpace(strings.TrimLeft(trim, "#"))
			if title != "" {
				flush(lineNo - 1)
				curTitle = title
				curStart = lineNo
				curLines = []string{line}
				continue
			}
		}
		if curTitle != "" {
			curLines = append(curLines, line)
		}
	}
	flush(lineNo)
	return out
}

func parseFallbackChunks(relPath string, src []byte) []Symbol {
	text := strings.TrimSpace(string(src))
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	sum := sha256.Sum256([]byte("nektar:file:v1\x00" + normalizeWhitespace(text)))
	rawSum := sha256.Sum256(src)
	return []Symbol{{
		RelPath:       relPath,
		Language:      fallbackLanguage(relPath),
		Kind:          "file",
		QualifiedName: filepath.Base(relPath),
		Signature:     truncateRunes(firstLineSignature(text), maxSignatureRunes),
		Snippet:       truncateRunes(text, maxSnippetRunes),
		StartLine:     1,
		EndLine:       len(lines),
		ASTHash:       hex.EncodeToString(sum[:]),
		BodySHA256:    hex.EncodeToString(rawSum[:]),
	}}
}

func fallbackLanguage(relPath string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(relPath)), ".")
	if ext == "" {
		return "text"
	}
	return ext
}

func firstLineSignature(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		trim := strings.TrimSpace(line)
		if trim != "" {
			return trim
		}
	}
	return ""
}

func normalizeWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\x00", ""))
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// SymbolMap indexes symbols by QualifiedName for O(1) AST drift comparison.
func SymbolMap(syms []Symbol) map[string]Symbol {
	out := make(map[string]Symbol, len(syms))
	for _, s := range syms {
		out[s.QualifiedName] = s
	}
	return out
}

// SortedSymbolNames returns deterministic symbol names from m.
func SortedSymbolNames(m map[string]Symbol) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
