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

// BwebObjectEntry describes one content-addressed BRC-167 CHIRP object inside a published `bweb` site.
type BwebObjectEntry struct {
	Key         string `json:"key"`
	SHA256      string `json:"sha256"`
	RootHex     string `json:"rootHex"`
	ChirpURL    string `json:"chirpUrl"`
	EntryHex    string `json:"entryHex"`
	Size        uint64 `json:"size"`
	ContentType string `json:"contentType"`
	CreatedMs   uint64 `json:"createdMs"`
}

// BwebSiteBundle represents a published LightBSV `bweb` site (`bws\x01`) backed by `bstore` (`ste\x01` + CHIRP).
type BwebSiteBundle struct {
	SiteIDHex      string                     `json:"siteId"`
	Topic          string                     `json:"topic"`
	BdnsTXT        string                     `json:"bdnsTxt"`
	Bucket         string                     `json:"bucket"`
	BucketS3Name   string                     `json:"bucketS3Name"`
	Hosts          []string                   `json:"hosts"`
	Index          string                     `json:"index"`
	ErrorDoc       string                     `json:"error,omitempty"`
	Public         bool                       `json:"public"`
	Seq            uint64                     `json:"seq"`
	Created        uint64                     `json:"created"`
	SiteRecordCBOR string                     `json:"siteRecordHex"`
	TokenScriptHex string                     `json:"tokenScriptHex,omitempty"`
	Objects        map[string]BwebObjectEntry `json:"objects"`
	Site           *siterec.Site              `json:"-"`
}

// BwebPublishInput configures publishing a static site, `.nkt` capsule bundle, or Memory tree onto `bstore` + `bweb`.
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
	Headers    []siterec.Rule
	Created    uint64
	Files      map[string][]byte // object key -> raw bytes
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
		out = []string{"site.nektar.local"}
	}
	sort.Strings(out)
	if len(out) > siterec.MaxHosts {
		out = out[:siterec.MaxHosts]
	}
	return out, nil
}

// BuildBwebSiteRecord constructs and canonically encodes a frozen `siterec.Site` (`bws\x01`).
func BuildBwebSiteRecord(in BwebPublishInput) (*siterec.Site, []byte, error) {
	bucket := strings.TrimSpace(in.Bucket)
	if bucket == "" {
		bucket = NormalizeBstoreBucket("nektar")
	} else if storerec.CheckBucket(bucket) != nil {
		bucket = NormalizeBstoreBucket(bucket)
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
	originTxid := in.OriginTxid
	if originTxid == ([32]byte{}) {
		originTxid = sha256.Sum256([]byte("nektar:bweb:origin:" + bucket + ":" + strings.Join(hosts, ",")))
	}
	bucketID := in.BucketID
	if bucketID == ([32]byte{}) && len(in.OwnerPub) == 33 {
		bucketID = ComputeBstoreBucketID(in.OwnerPub, bucket)
	}
	if bucketID == ([32]byte{}) {
		bucketID = sha256.Sum256([]byte("nektar:bstore:bucket:" + bucket))
	}
	siteID := siterec.SiteID(in.OwnerPub, originTxid, in.OriginVout)
	site := &siterec.Site{
		Site:       siteID,
		Bucket:     bucket,
		Owner:      append([]byte(nil), in.OwnerPub...),
		BucketID:   bucketID,
		Seq:        in.Seq,
		Prev:       in.Prev,
		Hosts:      hosts,
		Index:      idxDoc,
		Error:      strings.TrimSpace(in.ErrorDoc),
		Public:     true,
		Headers:    in.Headers,
		Created:    created,
		OriginTxid: originTxid,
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
func BuildBwebHostingTerms(siteID [32]byte, ownerPub []byte, vout uint32, sats, minPassT, paidK, termSec, deadlineBlocks uint64) (*siterec.Terms, []byte, error) {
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
	terms := &siterec.Terms{
		Site:      siteID,
		Vout:      vout,
		Satoshis:  sats,
		T:         minPassT,
		K:         paidK,
		Term:      termSec,
		Deadline:  deadlineBlocks,
		CheckC:    8,
		FirstByte: 2500,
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

// StageBwebSiteToBstore writes every site file as a verified BRC-167 CHIRP closure + `storerec.Entry` (`ste\x01`)
// into `objects` (`bstore/backend.Native` or `ObjectStore`) and signs the `siterec.Site` (`bws\x01`).
func StageBwebSiteToBstore(ctx context.Context, objects ObjectStore, signer sdkwallet.Interface, in BwebPublishInput) (*BwebSiteBundle, error) {
	if objects == nil {
		return nil, errors.New("bweb: bstore ObjectStore required")
	}
	if len(in.Files) == 0 {
		return nil, errors.New("bweb: at least one object is required to publish a site")
	}
	site, recBytes, err := BuildBwebSiteRecord(in)
	if err != nil {
		return nil, err
	}
	createdMs := site.Created * 1000
	objs := make(map[string]BwebObjectEntry, len(in.Files))
	for rawKey, content := range in.Files {
		cleanKey := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(rawKey)), "/")
		if !siterec.ValidKey(cleanKey) {
			return nil, fmt.Errorf("bweb: invalid object key %q", rawKey)
		}
		ct := detectBwebContentType(cleanKey, content)
		chirpURL, entry, entryCBOR, _, bErr := BuildBstoreEntryForData(objects, site.Bucket, site.Owner, cleanKey, ct, content, createdMs)
		if bErr != nil {
			return nil, fmt.Errorf("bweb: stage bstore entry %q: %w", cleanKey, bErr)
		}
		objs[cleanKey] = BwebObjectEntry{
			Key:         cleanKey,
			SHA256:      hex.EncodeToString(entry.ContentHash[:]),
			RootHex:     hex.EncodeToString(entry.Root[:]),
			ChirpURL:    chirpURL,
			EntryHex:    hex.EncodeToString(entryCBOR),
			Size:        entry.Size,
			ContentType: ct,
			CreatedMs:   createdMs,
		}
	}
	var tokScriptHex string
	if signer != nil {
		lock, sErr := SignBwebSiteTokenScript(ctx, signer, recBytes)
		if sErr != nil {
			return nil, sErr
		}
		tokScriptHex = hex.EncodeToString(*lock)
	}
	s3Name, _ := storerec.S3Name(site.Bucket)
	siteHex := hex.EncodeToString(site.Site[:])
	return &BwebSiteBundle{
		SiteIDHex:      siteHex,
		Topic:          siterec.Topic(site.Site),
		BdnsTXT:        BdnsBindingTXT(site.Site),
		Bucket:         site.Bucket,
		BucketS3Name:   s3Name,
		Hosts:          append([]string(nil), site.Hosts...),
		Index:          site.Index,
		ErrorDoc:       site.Error,
		Public:         site.Public,
		Seq:            site.Seq,
		Created:        site.Created,
		SiteRecordCBOR: hex.EncodeToString(recBytes),
		TokenScriptHex: tokScriptHex,
		Objects:        objs,
		Site:           site,
	}, nil
}

// BwebStoreReference adapts a `bstore` CHIRP ObjectStore + published `BwebSiteBundle` (or embedded `BstoreGatewayClient`)
// to `github.com/lightwebinc/bweb/challenge.Reference`, verifying every CHIRP closure on read before returning a byte.
type BwebStoreReference struct {
	Objects ObjectStore
	Gateway *BstoreGatewayClient
	Bundles []*BwebSiteBundle
}

func (r *BwebStoreReference) findBundle(bucket string) *BwebSiteBundle {
	if r == nil {
		return nil
	}
	for _, b := range r.Bundles {
		if b != nil && (b.BucketS3Name == bucket || b.Bucket == bucket) {
			return b
		}
	}
	return nil
}

// List implements `github.com/lightwebinc/bweb/challenge.Reference`.
func (r *BwebStoreReference) List(ctx context.Context, bucket, after string) ([]challenge.Object, bool, error) {
	if r != nil && r.Gateway != nil {
		if objs, more, err := r.Gateway.List(ctx, bucket, after); err == nil {
			out := make([]challenge.Object, len(objs))
			for i, o := range objs {
				out[i] = challenge.Object{Key: o.Key, ETag: o.ETag, Size: uint64(o.Size)}
			}
			return out, more, nil
		}
	}
	bundle := r.findBundle(bucket)
	if bundle == nil {
		return nil, false, fmt.Errorf("bweb: unknown bucket %q", bucket)
	}
	keys := make([]string, 0, len(bundle.Objects))
	for k := range bundle.Objects {
		if k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	const pageLimit = 1000
	more := false
	if len(keys) > pageLimit {
		keys = keys[:pageLimit]
		more = true
	}
	out := make([]challenge.Object, len(keys))
	for i, k := range keys {
		ent := bundle.Objects[k]
		out[i] = challenge.Object{
			Key:  ent.Key,
			ETag: `"` + ent.SHA256 + `"`,
			Size: ent.Size,
		}
	}
	return out, more, nil
}

// Read implements `github.com/lightwebinc/bweb/challenge.Reference`.
func (r *BwebStoreReference) Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	bundle := r.findBundle(bucket)
	if bundle == nil {
		return &challenge.Answer{Status: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}, nil
	}
	ent, ok := bundle.Objects[key]
	if !ok {
		return &challenge.Answer{Status: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}, nil
	}
	var data []byte
	if ent.Size > 0 {
		if r.Gateway != nil {
			if gwBytes, _, gwErr := r.Gateway.ReadVerified(ctx, bucket, key); gwErr == nil {
				data = gwBytes
			}
		}
		if data == nil {
			if r.Objects == nil {
				return nil, errors.New("bweb: bstore objects unavailable")
			}
			var err error
			if ent.ChirpURL != "" {
				data, err = ResolveChirp(r.Objects, ent.ChirpURL)
			} else {
				rawSum, _ := hex.DecodeString(ent.SHA256)
				var sum [32]byte
				copy(sum[:], rawSum)
				data, err = r.Objects.GetObject(sum)
			}
			if err != nil {
				return nil, err
			}
		}
		gotSum := sha256.Sum256(data)
		if hex.EncodeToString(gotSum[:]) != ent.SHA256 {
			return nil, fmt.Errorf("bweb: content hash mismatch for %q", key)
		}
	}
	return buildBwebObjectAnswer(ent, data, head, cond), nil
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
// maps `Host` (lowercased, port stripped) to a published `BwebSiteBundle`, enforces `451` deny lists,
// answers `/.well-known/bweb/health`, and serves verified `bstore` objects on `GET` / `HEAD`.
func ServeBwebHostHTTP(w http.ResponseWriter, req *http.Request, ref challenge.Reference, bundles []*BwebSiteBundle, deny map[string]string) bool {
	if req.URL.Path == "/.well-known/bweb/health" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
		return true
	}
	host := strings.ToLower(strings.TrimSpace(req.Host))
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	if host == "" {
		return false
	}
	var bundle *BwebSiteBundle
	for _, b := range bundles {
		if b == nil || !b.Public {
			continue
		}
		for _, h := range b.Hosts {
			if strings.EqualFold(h, host) {
				bundle = b
				break
			}
		}
		if bundle != nil {
			break
		}
	}
	if bundle == nil {
		return false
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	if len(req.URL.Path) > 1100 {
		http.Error(w, "uri too long", http.StatusRequestURITooLong)
		return true
	}
	if reason, blocked := deny[strings.ToLower(bundle.SiteIDHex)]; blocked {
		http.Error(w, reason, http.StatusUnavailableForLegalReasons)
		return true
	}

	reqPath := req.URL.Path
	if reqPath == "" {
		reqPath = "/"
	}
	var objKey string
	if strings.HasSuffix(reqPath, "/") {
		objKey = strings.TrimPrefix(path.Clean(reqPath), "/")
		if objKey != "" {
			objKey += "/" + bundle.Index
		} else {
			objKey = bundle.Index
		}
	} else {
		objKey = strings.TrimPrefix(path.Clean(reqPath), "/")
	}

	head := req.Method == http.MethodHead
	bucket := bundle.BucketS3Name
	if bucket == "" {
		bucket = bundle.Bucket
	}
	ans, err := ref.Read(req.Context(), bucket, objKey, head, req.Header)
	if err != nil {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "store read failed", http.StatusServiceUnavailable)
		return true
	}
	defer ans.Body.Close()

	if ans.Status == http.StatusNotFound && !strings.HasSuffix(reqPath, "/") {
		dirIdx := objKey + "/" + bundle.Index
		if _, hasDir := bundle.Objects[dirIdx]; hasDir {
			target := reqPath + "/"
			if req.URL.RawQuery != "" {
				target += "?" + req.URL.RawQuery
			}
			http.Redirect(w, req, target, http.StatusMovedPermanently)
			return true
		}
	}
	if ans.Status == http.StatusNotFound && bundle.ErrorDoc != "" {
		if _, errBlocked := deny[strings.ToLower(bundle.Objects[bundle.ErrorDoc].SHA256)]; !errBlocked {
			if errAns, eErr := ref.Read(req.Context(), bucket, bundle.ErrorDoc, head, nil); eErr == nil && errAns.Status == http.StatusOK {
				defer errAns.Body.Close()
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
	if ent, ok := bundle.Objects[objKey]; ok {
		if reason, blocked := deny[strings.ToLower(ent.RootHex)]; blocked {
			http.Error(w, reason, http.StatusUnavailableForLegalReasons)
			return true
		}
		if reason, blocked := deny[strings.ToLower(ent.SHA256)]; blocked {
			http.Error(w, reason, http.StatusUnavailableForLegalReasons)
			return true
		}
	}

	for k, vals := range ans.Header {
		for _, v := range vals {
			w.Header().Set(k, v)
		}
	}
	if bundle.Site != nil {
		servedPath := "/" + objKey
		for _, rule := range bundle.Site.Headers {
			if (rule.Prefix == "" || strings.HasPrefix(servedPath, rule.Prefix)) &&
				(rule.Suffix == "" || strings.HasSuffix(servedPath, rule.Suffix)) {
				for _, h := range rule.Set {
					if siterec.Settable(h.Name) {
						w.Header().Set(h.Name, h.Value)
					}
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
