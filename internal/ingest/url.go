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

	readability "codeberg.org/readeck/go-readability/v2"
	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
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

// ExtractHTMLMarkdown converts static HTML bytes into clean readable CommonMark Markdown using
// go-readability/v2 (article/chrome stripping) + html-to-markdown/v2, while detecting empty JS shells.
func ExtractHTMLMarkdown(rawHTML []byte) (markdown, title string, isJSShell bool) {
	scriptCount, fallbackTitle := inspectHTMLMeta(rawHTML)
	var htmlForMD string
	if art, err := readability.FromReader(bytes.NewReader(rawHTML), nil); err == nil {
		if t := strings.TrimSpace(art.Title()); t != "" {
			title = t
		}
		var artBuf bytes.Buffer
		if rErr := art.RenderHTML(&artBuf); rErr == nil && artBuf.Len() > 0 {
			htmlForMD = artBuf.String()
		}
	}
	if title == "" {
		title = fallbackTitle
	}
	if htmlForMD == "" {
		htmlForMD = string(rawHTML)
	}
	converted, err := htmltomarkdown.ConvertString(htmlForMD)
	if err != nil {
		converted = strings.TrimSpace(string(rawHTML))
	}
	cleaned := strings.TrimSpace(reMultiBlankLines.ReplaceAllString(converted, "\n\n"))
	wordCount := len(strings.Fields(cleaned))
	if wordCount < 20 && scriptCount > 0 {
		return cleaned, title, true
	}
	if title != "" && !strings.HasPrefix(cleaned, "# ") {
		cleaned = "# " + title + "\n\n" + cleaned
	}
	return strings.TrimSpace(cleaned), title, false
}

func inspectHTMLMeta(rawHTML []byte) (scriptTags int, title string) {
	doc, err := html.Parse(bytes.NewReader(rawHTML))
	if err != nil {
		return 0, ""
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch strings.ToLower(n.Data) {
			case "script":
				scriptTags++
			case "title":
				if title == "" {
					var b strings.Builder
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						if c.Type == html.TextNode {
							b.WriteString(c.Data)
						}
					}
					title = strings.TrimSpace(b.String())
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return scriptTags, title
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
