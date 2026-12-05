package bstack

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
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"
)

// BwebHealthPath, BwebTermsPath, and BwebSettlePath are the canonical LightBSV bweb well-known paths (docs/server.md).
const (
	BwebHealthPath = "/.well-known/bweb/health"
	BwebTermsPath  = "/.well-known/bweb/terms"
	BwebSettlePath = "/.well-known/bweb/settle"
)

// BwebObjectEntry holds verified metadata for a single bstore object entry used to build HTTP answers.
type BwebObjectEntry struct {
	Key         string `json:"key"`
	SHA256      string `json:"sha256"`
	RootHex     string `json:"rootHex"`
	Size        uint64 `json:"size"`
	ContentType string `json:"contentType"`
	CreatedMs   uint64 `json:"createdMs"`
}

// BwebPublishInput configures a real on-chain LightBSV `bweb` site (`bws\x01`) bound to a mined
// `bstore` bucket chain (`BucketID`) and a mined `site-chain` outpoint (`OriginTxid`, `OriginVout`).
type BwebPublishInput struct {
	Bucket     string
	BucketID   [32]byte
	OwnerPub   []byte
	OriginTxid [32]byte
	OriginVout uint32
	Seq        uint64
	Prev       [32]byte
	Hosts      []string
	Index      string
	ErrorDoc   string
	Public     bool
	Headers    []siterec.Rule
	Created    uint64
}

// BdnsBindingTXT returns the canonical `_bweb.<name> TXT` binding string for `bdns` (`v=bweb1 site=<64-hex>`).
func BdnsBindingTXT(siteID [32]byte) string {
	return "v=bweb1 site=" + hex.EncodeToString(siteID[:])
}

// NormalizeBwebHosts canonicalizes, validates, deduplicates, and sorts DNS hostnames per `siterec.ValidHost`.
func NormalizeBwebHosts(rawHosts []string) ([]string, error) {
	seen := make(map[string]bool, len(rawHosts))
	var out []string
	for _, h := range rawHosts {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if h == "" {
			continue
		}
		if !siterec.ValidHost(h) {
			return nil, fmt.Errorf("bweb: invalid DNS host %q (must be lower-case multi-label FQDN)", h)
		}
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("bweb: at least one valid lower-case FQDN host is required")
	}
	sort.Strings(out)
	if len(out) > siterec.MaxHosts {
		out = out[:siterec.MaxHosts]
	}
	return out, nil
}

// BuildBwebSiteRecord constructs and canonically encodes a frozen `siterec.Site` (`bws\x01`).
// Fails closed unless real mined OriginTxid and BucketID are supplied (zero synthetic fallbacks).
func BuildBwebSiteRecord(in BwebPublishInput) (*siterec.Site, []byte, error) {
	if in.OriginTxid == ([32]byte{}) {
		return nil, nil, errors.New("bweb: real mined site-chain OriginTxid is required (no synthetic origin fallback)")
	}
	if in.BucketID == ([32]byte{}) {
		return nil, nil, errors.New("bweb: real mined bstore BucketID is required (no synthetic bucket fallback)")
	}
	bucket := strings.TrimSpace(in.Bucket)
	if err := storerec.CheckBucket(bucket); err != nil {
		return nil, nil, fmt.Errorf("bweb: invalid bstore bucket %q: %w", bucket, err)
	}
	if _, ok := storerec.S3Name(bucket); !ok {
		return nil, nil, fmt.Errorf("bweb: bucket %q has no valid S3 name", bucket)
	}
	hosts, err := NormalizeBwebHosts(in.Hosts)
	if err != nil {
		return nil, nil, err
	}
	idxDoc := strings.TrimSpace(in.Index)
	if idxDoc == "" {
		idxDoc = "index.html"
	}
	created := in.Created
	if created == 0 {
		created = uint64(time.Now().Unix())
	}
	siteID := siterec.SiteID(in.OwnerPub, in.OriginTxid, in.OriginVout)
	site := &siterec.Site{
		Site:       siteID,
		Bucket:     bucket,
		Owner:      append([]byte(nil), in.OwnerPub...),
		BucketID:   in.BucketID,
		Seq:        in.Seq,
		Prev:       in.Prev,
		Hosts:      hosts,
		Index:      idxDoc,
		Error:      strings.TrimSpace(in.ErrorDoc),
		Public:     in.Public,
		Headers:    in.Headers,
		Created:    created,
		OriginTxid: in.OriginTxid,
		OriginVout: in.OriginVout,
	}
	raw, err := site.Encode()
	if err != nil {
		return nil, nil, err
	}
	return site, raw, nil
}

// SignBwebSiteTokenScript locks a `bws\x01` site record under `siterec.SiteDerivation` (`[1, "bweb origin"]`, `"site"`)
// via BRC-100 `sdkwallet.Interface`, producing a PushDrop token output script admissible by `siterec.Admit`.
func SignBwebSiteTokenScript(ctx context.Context, w sdkwallet.Interface, siteRecBytes []byte) (*script.Script, error) {
	if w == nil {
		return nil, errors.New("bweb: wallet interface required to sign site token")
	}
	return siterec.SiteDerivation.Lock(ctx, w, Originator, [][]byte{siterec.TagSite, siteRecBytes}, true)
}

// BuildBwebSiteTokenBEEF encodes the exact 2-transaction token BEEF (`siteTx` + `parentTx`)
// required by `siterec.Admit` and `tm_bweb_<site>`.
func BuildBwebSiteTokenBEEF(siteTx, parentTx *transaction.Transaction) ([]byte, error) {
	return chaintoken.TokenBEEF(siteTx, parentTx)
}

// BuildBwebHostingTerms constructs and encodes a `siterec.Terms` (`bwt\x01`) hosting race contract.
func BuildBwebHostingTerms(siteID [32]byte, ownerPub []byte, vout uint32, sats, minPassT, paidK, termSec, deadlineBlocks, checkC, firstByteMs uint64) (*siterec.Terms, []byte, error) {
	if minPassT == 0 {
		minPassT = 1
	}
	if paidK < minPassT {
		paidK = minPassT
	}
	if termSec < 60 {
		termSec = 86400
	}
	if deadlineBlocks == 0 {
		deadlineBlocks = 144
	}
	if checkC == 0 {
		checkC = 3
	}
	if firstByteMs == 0 {
		firstByteMs = 2000
	}
	terms := &siterec.Terms{
		Site:      siteID,
		Vout:      vout,
		Satoshis:  sats,
		T:         minPassT,
		K:         paidK,
		Term:      termSec,
		Deadline:  deadlineBlocks,
		CheckC:    checkC,
		FirstByte: firstByteMs,
		Created:   uint64(time.Now().Unix()),
		Owner:     append([]byte(nil), ownerPub...),
	}
	raw, err := terms.Encode()
	if err != nil {
		return nil, nil, err
	}
	return terms, raw, nil
}

func detectBwebContentType(objKey string, data []byte) string {
	ext := strings.ToLower(path.Ext(objKey))
	var ct string
	switch ext {
	case ".html", ".htm":
		ct = "text/html"
	case ".css":
		ct = "text/css"
	case ".js", ".mjs":
		ct = "text/javascript"
	case ".json":
		ct = "application/json"
	case ".svg":
		ct = "image/svg+xml"
	case ".md", ".txt":
		ct = "text/plain"
	case ".wasm":
		ct = "application/wasm"
	case ".nkt":
		ct = "application/octet-stream"
	default:
		ct = mime.TypeByExtension(ext)
		if ct == "" {
			ct = http.DetectContentType(data)
		}
	}
	if base, _, ok := strings.Cut(ct, ";"); ok {
		ct = base
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	if storerec.CheckContentType(ct) != nil {
		return "application/octet-stream"
	}
	return ct
}

func buildBwebObjectAnswer(ent BwebObjectEntry, data []byte, head bool, cond http.Header) *challenge.Answer {
	etag := `"` + ent.SHA256 + `"`
	hdr := make(http.Header)
	hdr.Set("Content-Type", ent.ContentType)
	hdr.Set("ETag", etag)
	hdr.Set("Accept-Ranges", "bytes")
	if ent.CreatedMs > 0 {
		hdr.Set("Last-Modified", time.UnixMilli(int64(ent.CreatedMs)).UTC().Format(http.TimeFormat))
	}
	if cond != nil {
		if inm := strings.TrimSpace(cond.Get("If-None-Match")); inm != "" && (inm == etag || inm == "*") {
			return &challenge.Answer{Status: http.StatusNotModified, Header: hdr, Root: ent.RootHex, Body: io.NopCloser(bytes.NewReader(nil))}
		}
		if im := strings.TrimSpace(cond.Get("If-Match")); im != "" && im != etag && im != "*" {
			return &challenge.Answer{Status: http.StatusPreconditionFailed, Header: hdr, Root: ent.RootHex, Body: io.NopCloser(bytes.NewReader(nil))}
		}
		if rng := strings.TrimSpace(cond.Get("Range")); rng != "" {
			start, end, ok := parseSingleByteRange(rng, len(data))
			if !ok {
				hdr.Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
				return &challenge.Answer{Status: http.StatusRequestedRangeNotSatisfiable, Header: hdr, Root: ent.RootHex, Body: io.NopCloser(bytes.NewReader(nil))}
			}
			slice := data[start : end+1]
			hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			hdr.Set("Content-Length", strconv.Itoa(len(slice)))
			if head {
				slice = nil
			}
			return &challenge.Answer{Status: http.StatusPartialContent, Header: hdr, Root: ent.RootHex, Body: io.NopCloser(bytes.NewReader(slice))}
		}
	}
	hdr.Set("Content-Length", strconv.Itoa(len(data)))
	bodyBytes := data
	if head {
		bodyBytes = nil
	}
	return &challenge.Answer{
		Status: http.StatusOK,
		Header: hdr,
		Root:   ent.RootHex,
		Body:   io.NopCloser(bytes.NewReader(bodyBytes)),
	}
}

func parseSingleByteRange(raw string, size int) (int, int, bool) {
	if size <= 0 || !strings.HasPrefix(raw, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(raw, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, false
	}
	if startStr == "" {
		suffixLen, err := strconv.Atoi(endStr)
		if err != nil || suffixLen <= 0 {
			return 0, 0, false
		}
		if suffixLen > size {
			suffixLen = size
		}
		return size - suffixLen, size - 1, true
	}
	start, err := strconv.Atoi(startStr)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if endStr != "" {
		e, eErr := strconv.Atoi(endStr)
		if eErr != nil || e < start {
			return 0, 0, false
		}
		if e < end {
			end = e
		}
	}
	return start, end, true
}

// ServeBwebHostHTTP implements LightBSV `bweb` `Host`-routed HTTP origin behavior (docs/server.md):
//   - Answers `/.well-known/bweb/health` on any host (`200 ok\n`, `Cache-Control: no-store`).
//   - Delegates `/.well-known/bweb/terms` and `/.well-known/bweb/settle` to `hostRoutes` when attached.
//   - Maps `Host` (lowercased, port stripped) to an SPV-verified `*siterec.Site` from `ls_bweb`,
//     emits `Bweb-Site: <siteHex>`, enforces `451` deny lists (`site`, `root`, `sha256`), and
//     serves verified `bstore` objects from `ref` (`BwebVerifiedStore`) on `GET` / `HEAD`.
func ServeBwebHostHTTP(
	w http.ResponseWriter,
	req *http.Request,
	ref challenge.Reference,
	sites []*siterec.Site,
	deny map[string]string,
	hostRoutes http.Handler,
) bool {
	if req.URL.Path == BwebHealthPath {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
		return true
	}
	if hostRoutes != nil && (req.URL.Path == BwebTermsPath || req.URL.Path == BwebSettlePath) {
		hostRoutes.ServeHTTP(w, req)
		return true
	}

	host := strings.ToLower(strings.TrimSpace(req.Host))
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	if host == "" {
		return false
	}
	var site *siterec.Site
	for _, s := range sites {
		if s == nil || !s.Public {
			continue
		}
		for _, h := range s.Hosts {
			if strings.EqualFold(h, host) {
				site = s
				break
			}
		}
		if site != nil {
			break
		}
	}
	if site == nil {
		return false
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	siteHex := hex.EncodeToString(site.Site[:])
	w.Header().Set("Bweb-Site", siteHex)
	if len(req.URL.Path) > 1100 {
		http.Error(w, "uri too long", http.StatusRequestURITooLong)
		return true
	}
	if reason, blocked := matchSiteDeny(site, host, deny); blocked {
		writeBweb451(w, deny, reason)
		return true
	}
	if ref == nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "store unavailable", http.StatusServiceUnavailable)
		return true
	}

	reqPath := req.URL.Path
	if reqPath == "" {
		reqPath = "/"
	}
	dir := strings.HasSuffix(reqPath, "/")
	cleanPath := path.Clean(reqPath)
	objKey := strings.TrimPrefix(cleanPath, "/")
	if dir || objKey == "" {
		if objKey != "" {
			objKey += "/"
		}
		objKey += site.Index
	}

	head := req.Method == http.MethodHead
	bucket, ok := storerec.S3Name(site.Bucket)
	if !ok {
		bucket = site.Bucket
	}
	ans, err := ref.Read(req.Context(), bucket, objKey, head, req.Header)
	if err != nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "store read failed", http.StatusServiceUnavailable)
		return true
	}
	defer ans.Body.Close()

	if ans.Status == http.StatusNotFound && !dir && objKey != "" {
		if dirAns, dErr := ref.Read(req.Context(), bucket, objKey+"/"+site.Index, true, nil); dErr == nil {
			_ = dirAns.Body.Close()
			if dirAns.Status == http.StatusOK {
				target := cleanPath + "/"
				if req.URL.RawQuery != "" {
					target += "?" + req.URL.RawQuery
				}
				http.Redirect(w, req, target, http.StatusMovedPermanently)
				return true
			}
		}
	}
	if ans.Status == http.StatusNotFound && site.Error != "" {
		if errAns, eErr := ref.Read(req.Context(), bucket, site.Error, head, nil); eErr == nil {
			defer errAns.Body.Close()
			if errAns.Status == http.StatusOK && !isAnswerDenied(errAns, deny) {
				if ct := errAns.Header.Get("Content-Type"); ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.WriteHeader(http.StatusNotFound)
				if !head {
					_, _ = io.Copy(w, errAns.Body)
				}
				return true
			}
		}
	}
	if reason, blocked := deniedAnswerReason(ans, deny); blocked {
		writeBweb451(w, deny, reason)
		return true
	}

	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := ans.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	servedPath := "/" + objKey
	applied := make(map[string]bool)
	for _, rule := range site.Headers {
		if (rule.Prefix == "" || strings.HasPrefix(servedPath, rule.Prefix)) &&
			(rule.Suffix == "" || strings.HasSuffix(servedPath, rule.Suffix)) {
			for _, h := range rule.Set {
				lk := strings.ToLower(h.Name)
				if !applied[lk] && siterec.Settable(h.Name) {
					w.Header().Set(h.Name, h.Value)
					applied[lk] = true
				}
			}
		}
	}
	w.WriteHeader(ans.Status)
	if !head && ans.Status != http.StatusNotModified {
		_, _ = io.Copy(w, ans.Body)
	}
	return true
}

func isAnswerDenied(ans *challenge.Answer, deny map[string]string) bool {
	_, blocked := deniedAnswerReason(ans, deny)
	return blocked
}

func writeBweb451(w http.ResponseWriter, deny map[string]string, reason string) {
	pol := "https://nektar.run/legal/takedown"
	if p := strings.TrimSpace(deny["__policy_url__"]); p != "" {
		pol = p
	}
	w.Header().Set("Link", fmt.Sprintf("<%s>; rel=\"blocked-by\"", pol))
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, reason, http.StatusUnavailableForLegalReasons)
}

func checkDenyKeyOrBlind(deny map[string]string, kind, val string) (string, bool) {
	if len(deny) == 0 || val == "" {
		return "", false
	}
	v := strings.ToLower(strings.TrimSpace(val))
	canon := kind + ":" + v
	if r, ok := deny[canon]; ok {
		return r, true
	}
	if r, ok := deny[v]; ok {
		return r, true
	}
	sum := sha256.Sum256([]byte(canon))
	if r, ok := deny["h:"+hex.EncodeToString(sum[:])]; ok {
		return r, true
	}
	return "", false
}

func matchSiteDeny(site *siterec.Site, host string, deny map[string]string) (string, bool) {
	if len(deny) == 0 || site == nil {
		return "", false
	}
	siteHex := hex.EncodeToString(site.Site[:])
	if r, ok := checkDenyKeyOrBlind(deny, "site", siteHex); ok {
		return r, true
	}
	ownerHex := hex.EncodeToString(site.Owner[:])
	if r, ok := checkDenyKeyOrBlind(deny, "pubkey", ownerHex); ok {
		return r, true
	}
	if host != "" {
		if r, ok := checkDenyKeyOrBlind(deny, "host", host); ok {
			return r, true
		}
	}
	return "", false
}

func deniedAnswerReason(ans *challenge.Answer, deny map[string]string) (string, bool) {
	if ans == nil || len(deny) == 0 {
		return "", false
	}
	if ans.Root != "" {
		if reason, ok := checkDenyKeyOrBlind(deny, "root", ans.Root); ok {
			return reason, true
		}
	}
	if etag := strings.Trim(strings.TrimSpace(ans.Header.Get("ETag")), `"`); etag != "" {
		if reason, ok := checkDenyKeyOrBlind(deny, "sha256", etag); ok {
			return reason, true
		}
	}
	return "", false
}

// RunBwebChallenge runs LightBSV `bweb/challenge` against serverURL using ref & site.
func RunBwebChallenge(ctx context.Context, ref challenge.Reference, site *siterec.Site, serverURL string, samples int, firstByte time.Duration, allowPrivate bool) (challenge.Result, error) {
	if site == nil {
		return challenge.Result{}, errors.New("bweb: nil site record")
	}
	if samples <= 0 {
		samples = 3
	}
	if firstByte <= 0 {
		firstByte = 2000 * time.Millisecond
	}
	ch, err := challenge.New(ref, site, samples, firstByte)
	if err != nil {
		return challenge.Result{}, err
	}
	ch.Private = allowPrivate
	if err := ch.Prepare(ctx); err != nil {
		return challenge.Result{}, err
	}
	return ch.Run(ctx, serverURL)
}
