package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/kryptokrates/nektar/internal/core"
)

const defaultURLMaxBytes = int64(16 << 20) // 16 MiB cap for direct URL ingestion

var reMultiBlankLines = regexp.MustCompile(`\n{3,}`)

// FetchURL fetches an http/https URL using an SSRF-safe HTTP client (or custom test client),
// hashes the verbatim response bytes (SingularGrit Layer 0), extracts readable Markdown blocks
// for static HTML via golang.org/x/net/html, and routes PDFs/images/JS-shells to PendingRichFile.
func FetchURL(ctx context.Context, rawURL, network string, httpClient *http.Client, maxBytes int64) (ScannedItem, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ScannedItem{}, fmt.Errorf("ingest: invalid http(s) URL %q", rawURL)
	}
	if maxBytes <= 0 {
		maxBytes = defaultURLMaxBytes
	}
	hc := httpClient
	if hc == nil {
		hc = core.SafeHTTPClientForNetwork(network, 0)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return ScannedItem{}, fmt.Errorf("ingest: build request %q: %w", rawURL, err)
	}
	req.Header.Set("User-Agent", "Nektar-Ingest/0.1")
	req.Header.Set("Accept", "text/markdown, text/html, text/plain, application/json, application/pdf;q=0.8, */*;q=0.5")

	resp, err := hc.Do(req)
	if err != nil {
		return ScannedItem{}, fmt.Errorf("ingest: fetch %q: %w", rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ScannedItem{}, fmt.Errorf("ingest: fetch %q returned HTTP %d", rawURL, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return ScannedItem{}, fmt.Errorf("ingest: read response %q: %w", rawURL, err)
	}
	if int64(len(body)) > maxBytes {
		return ScannedItem{}, fmt.Errorf("ingest: URL %q exceeds %s cap", rawURL, humanBytes(maxBytes))
	}
	if len(body) == 0 {
		return ScannedItem{}, errors.New("ingest: URL returned empty body")
	}

	sum := sha256.Sum256(body)
	shaHex := hex.EncodeToString(sum[:])
	relPath := deriveRepoPathFromURL(u, resp.Header.Get("Content-Type"))
	return classifyFetchedPayload(u.String(), relPath, resp.Header.Get("Content-Type"), body, shaHex)
}

func classifyFetchedPayload(srcURI, relPath, rawCT string, body []byte, shaHex string) (ScannedItem, error) {
	mediaType := normalizeContentType(rawCT, relPath)
	if isRichBinaryMediaType(mediaType, path.Ext(relPath)) {
		return ScannedItem{
			RelPath:       relPath,
			SourceURI:     srcURI,
			Kind:          KindRichBinary,
			MediaType:     mediaType,
			Size:          int64(len(body)),
			ContentSHA256: shaHex,
			RawBytes:      body,
			RichReason:    "remote_rich_binary",
		}, nil
	}
	if bytes.IndexByte(body, 0) >= 0 || !utf8.Valid(body) {
		return ScannedItem{}, fmt.Errorf("ingest: unsupported binary content-type %q at %s", mediaType, srcURI)
	}
	if mediaType == "text/html" || strings.HasSuffix(relPath, ".html") {
		md, title, isJSShell := ExtractHTMLMarkdown(body)
		if isJSShell {
			return ScannedItem{
				RelPath:       relPath,
				SourceURI:     srcURI,
				Kind:          KindRichBinary,
				MediaType:     "text/html",
				Size:          int64(len(body)),
				ContentSHA256: shaHex,
				RawBytes:      body,
				Title:         title,
				RichReason:    "js_rendered_shell",
			}, nil
		}
		return ScannedItem{
			RelPath:       relPath,
			SourceURI:     srcURI,
			Kind:          KindStaticHTML,
			MediaType:     "text/html",
			Size:          int64(len(body)),
			ContentSHA256: shaHex,
			RawBytes:      body,
			Text:          md,
			Title:         title,
		}, nil
	}
	return ScannedItem{
		RelPath:       relPath,
		SourceURI:     srcURI,
		Kind:          KindUTF8,
		MediaType:     mediaType,
		Size:          int64(len(body)),
		ContentSHA256: shaHex,
		RawBytes:      body,
		Text:          string(body),
	}, nil
}

// ExtractHTMLMarkdown converts static HTML bytes into clean readable Markdown using golang.org/x/net/html,
// stripping scripts/styles/navigation and detecting empty client-rendered JS shells.
func ExtractHTMLMarkdown(rawHTML []byte) (markdown, title string, isJSShell bool) {
	doc, err := html.Parse(bytes.NewReader(rawHTML))
	if err != nil {
		txt := strings.TrimSpace(string(rawHTML))
		return txt, "", len(strings.Fields(txt)) < 15
	}
	st := &htmlExtractState{}
	st.walk(doc, false)
	cleaned := strings.TrimSpace(reMultiBlankLines.ReplaceAllString(st.buf.String(), "\n\n"))
	wordCount := len(strings.Fields(cleaned))
	if wordCount < 20 && st.scriptTags > 0 {
		return cleaned, st.title, true
	}
	if st.title != "" && !strings.HasPrefix(cleaned, "# ") {
		cleaned = "# " + st.title + "\n\n" + cleaned
	}
	return strings.TrimSpace(cleaned), st.title, false
}

type htmlExtractState struct {
	buf        strings.Builder
	title      string
	inPre      bool
	scriptTags int
}

func (s *htmlExtractState) walk(n *html.Node, skip bool) {
	if n.Type == html.ElementNode {
		tag := strings.ToLower(n.Data)
		if tag == "script" {
			s.scriptTags++
		}
		if isIgnoredHTMLTag(tag) {
			return
		}
		if tag == "title" && s.title == "" && n.FirstChild != nil {
			s.title = strings.TrimSpace(n.FirstChild.Data)
			return
		}
		s.emitOpenTag(tag)
		prevPre := s.inPre
		if tag == "pre" {
			s.inPre = true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			s.walk(c, skip)
		}
		s.inPre = prevPre
		s.emitCloseTag(tag)
		return
	}
	if n.Type == html.TextNode && !skip {
		s.emitTextNode(n.Data)
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		s.walk(c, skip)
	}
}

func (s *htmlExtractState) emitTextNode(raw string) {
	if s.inPre {
		s.buf.WriteString(raw)
		return
	}
	txt := strings.Join(strings.Fields(raw), " ")
	if txt == "" {
		return
	}
	if s.buf.Len() > 0 {
		last := s.buf.String()[s.buf.Len()-1]
		if last != '\n' && last != ' ' && last != '#' {
			s.buf.WriteByte(' ')
		}
	}
	s.buf.WriteString(txt)
}

func isIgnoredHTMLTag(tag string) bool {
	switch tag {
	case "script", "style", "noscript", "svg", "nav", "footer", "aside", "iframe", "form", "button":
		return true
	default:
		return false
	}
}

func (s *htmlExtractState) emitOpenTag(tag string) {
	switch tag {
	case "h1":
		s.buf.WriteString("\n\n# ")
	case "h2":
		s.buf.WriteString("\n\n## ")
	case "h3":
		s.buf.WriteString("\n\n### ")
	case "h4", "h5", "h6":
		s.buf.WriteString("\n\n#### ")
	case "p", "div", "section", "article", "blockquote", "tr":
		s.buf.WriteString("\n\n")
	case "br":
		s.buf.WriteString("\n")
	case "li":
		s.buf.WriteString("\n- ")
	case "pre":
		s.buf.WriteString("\n\n```\n")
	case "td", "th":
		s.buf.WriteString(" | ")
	}
}

func (s *htmlExtractState) emitCloseTag(tag string) {
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6", "p", "div", "section", "article", "blockquote":
		s.buf.WriteString("\n")
	case "pre":
		s.buf.WriteString("\n```\n\n")
	}
}

func normalizeContentType(rawCT, relPath string) string {
	if rawCT != "" {
		if med, _, err := mime.ParseMediaType(rawCT); err == nil && med != "" {
			return strings.ToLower(med)
		}
	}
	ext := strings.ToLower(path.Ext(relPath))
	if richMT, ok := richBinaryExts[ext]; ok {
		return richMT
	}
	return inferUTF8MediaType(relPath, ext)
}

func isRichBinaryMediaType(mediaType, ext string) bool {
	if _, ok := richBinaryExts[strings.ToLower(ext)]; ok {
		return true
	}
	if mediaType == "application/pdf" || strings.HasPrefix(mediaType, "image/") {
		return true
	}
	return strings.Contains(mediaType, "officedocument") || mediaType == "application/epub+zip"
}

func deriveRepoPathFromURL(u *url.URL, rawCT string) string {
	host := strings.ToLower(strings.ReplaceAll(u.Hostname(), ":", "_"))
	cleanPath := strings.Trim(path.Clean(u.Path), "/")
	if cleanPath == "" || cleanPath == "." {
		cleanPath = "index"
	}
	ext := strings.ToLower(path.Ext(cleanPath))
	if ext == "" {
		med := normalizeContentType(rawCT, "")
		switch med {
		case "application/pdf":
			cleanPath += ".pdf"
		case "text/markdown":
			cleanPath += ".md"
		case "application/json":
			cleanPath += ".json"
		default:
			cleanPath += ".html"
		}
	}
	return path.Join("web", host, cleanPath)
}
