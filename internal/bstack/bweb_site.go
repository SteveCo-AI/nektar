package bstack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"
)

// BwebObjectEntry describes one content-addressed object inside a published `bweb` site.
type BwebObjectEntry struct {
	Key         string `json:"key"`
	SHA256      string `json:"sha256"`
	Size        uint64 `json:"size"`
	ContentType string `json:"contentType"`
}

// BwebSiteBundle represents a complete published LightBSV `bweb` site (`bws\x01`) backed by `bstore`.
type BwebSiteBundle struct {
	SiteIDHex       string                     `json:"siteId"`
	Topic           string                     `json:"topic"`
	BdnsTXT         string                     `json:"bdnsTxt"`
	Bucket          string                     `json:"bucket"`
	BucketS3Name    string                     `json:"bucketS3Name"`
	Hosts           []string                   `json:"hosts"`
	Index           string                     `json:"index"`
	ErrorDoc        string                     `json:"error,omitempty"`
	Public          bool                       `json:"public"`
	Seq             uint64                     `json:"seq"`
	Created         uint64                     `json:"created"`
	SiteRecordCBOR  string                     `json:"siteRecordHex"`
	TokenScriptHex  string                     `json:"tokenScriptHex,omitempty"`
	Objects         map[string]BwebObjectEntry `json:"objects"`
	Site            *siterec.Site              `json:"-"`
}

// BwebPublishInput configures publishing a static site, `.nkt` capsule bundle, or Memory tree onto `bweb`.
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

// BwebRegistry manages published `bweb` sites, serves verified HTTP origins with `ETag`, `Bweb-Site`,
// `Bweb-Root`, HTTP Range `206`, and operator `451` deny-lists, and implements `bweb/challenge.Reference`.
type BwebRegistry struct {
	mu      sync.RWMutex
	objects ObjectStore
	kv      BsecretKVStore
	sites   map[string]*BwebSiteBundle // siteIdHex -> bundle
	byS3    map[string]string          // bucket S3 name -> latest siteIdHex
	byHost  map[string]string          // lowercase host -> siteIdHex
	blocked map[string]string          // siteIdHex -> 451 legal/abuse reason
}

const bwebKVIndexKey = "bweb_sites_index_v1"

// NewBwebRegistry constructs a cross-platform LightBSV `bweb` origin & challenge registry over objects.
func NewBwebRegistry(objects ObjectStore, kv BsecretKVStore) *BwebRegistry {
	if objects == nil {
		objects = NewMemoryObjectStore()
	}
	reg := &BwebRegistry{
		objects: objects,
		kv:      kv,
		sites:   make(map[string]*BwebSiteBundle),
		byS3:    make(map[string]string),
		byHost:  make(map[string]string),
		blocked: make(map[string]string),
	}
	reg.restoreFromKV()
	return reg
}

func (r *BwebRegistry) restoreFromKV() {
	if r.kv == nil {
		return
	}
	raw, ok, err := r.kv.GetKV(bwebKVIndexKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return
	}
	var saved []*BwebSiteBundle
	if json.Unmarshal([]byte(raw), &saved) != nil {
		return
	}
	for _, b := range saved {
		if b == nil || b.SiteRecordCBOR == "" {
			continue
		}
		recBytes, dErr := hex.DecodeString(b.SiteRecordCBOR)
		if dErr != nil {
			continue
		}
		site, sErr := siterec.DecodeSite(recBytes)
		if sErr != nil {
			continue
		}
		b.Site = site
		r.sites[b.SiteIDHex] = b
		if b.BucketS3Name != "" {
			r.byS3[b.BucketS3Name] = b.SiteIDHex
		}
		for _, h := range b.Hosts {
			r.byHost[h] = b.SiteIDHex
		}
	}
}

func (r *BwebRegistry) persistLocked() {
	if r.kv == nil {
		return
	}
	list := make([]*BwebSiteBundle, 0, len(r.sites))
	for _, b := range r.sites {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SiteIDHex < list[j].SiteIDHex })
	if raw, err := json.Marshal(list); err == nil {
		_ = r.kv.SetKV(bwebKVIndexKey, string(raw))
	}
}

func detectBwebContentType(objKey string, data []byte) string {
	ext := strings.ToLower(path.Ext(objKey))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".md", ".txt":
		return "text/plain; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".nkt":
		return "application/octet-stream"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return http.DetectContentType(data)
}

// Publish stages every file into `bstore` (`ObjectStore`), encodes & signs the `siterec.Site` (`bws\x01`),
// and registers the site for immediate verified serving & `bweb/challenge` auditing.
func (r *BwebRegistry) Publish(ctx context.Context, signer sdkwallet.Interface, in BwebPublishInput) (*BwebSiteBundle, error) {
	if len(in.Files) == 0 {
		return nil, errors.New("bweb: at least one object is required to publish a site")
	}
	site, recBytes, err := BuildBwebSiteRecord(in)
	if err != nil {
		return nil, err
	}
	objs := make(map[string]BwebObjectEntry, len(in.Files))
	for rawKey, content := range in.Files {
		cleanKey := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(rawKey)), "/")
		if !siterec.ValidKey(cleanKey) {
			return nil, fmt.Errorf("bweb: invalid object key %q", rawKey)
		}
		sum := sha256.Sum256(content)
		if err := r.objects.PutObject(sum, content); err != nil {
			return nil, fmt.Errorf("bweb: store object %q: %w", cleanKey, err)
		}
		objs[cleanKey] = BwebObjectEntry{
			Key:         cleanKey,
			SHA256:      hex.EncodeToString(sum[:]),
			Size:        uint64(len(content)),
			ContentType: detectBwebContentType(cleanKey, content),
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
	bundle := &BwebSiteBundle{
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
	}

	r.mu.Lock()
	r.sites[siteHex] = bundle
	if s3Name != "" {
		r.byS3[s3Name] = siteHex
	}
	for _, h := range bundle.Hosts {
		r.byHost[h] = siteHex
	}
	r.persistLocked()
	r.mu.Unlock()
	return bundle, nil
}

// ListSites returns all published `bweb` site bundles in deterministic SiteID order.
func (r *BwebRegistry) ListSites() []*BwebSiteBundle {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*BwebSiteBundle, 0, len(r.sites))
	for _, b := range r.sites {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SiteIDHex < out[j].SiteIDHex })
	return out
}

// GetSite looks up a published `bweb` site by 64-hex SiteID or registered DNS Host.
func (r *BwebRegistry) GetSite(siteOrHost string) (*BwebSiteBundle, bool) {
	q := strings.ToLower(strings.TrimSpace(siteOrHost))
	r.mu.RLock()
	defer r.mu.RUnlock()
	if b, ok := r.sites[q]; ok {
		return b, true
	}
	if id, ok := r.byHost[q]; ok {
		if b, ok2 := r.sites[id]; ok2 {
			return b, true
		}
	}
	return nil, false
}

// BlockSite451 places a site on this operator's local HTTP 451 abuse/legal deny-list.
func (r *BwebRegistry) BlockSite451(siteIDHex, reason string) {
	id := strings.ToLower(strings.TrimSpace(siteIDHex))
	if reason == "" {
		reason = "unavailable for legal reasons"
	}
	r.mu.Lock()
	r.blocked[id] = reason
	r.mu.Unlock()
}

// UnblockSite451 removes a site from this operator's HTTP 451 deny-list.
func (r *BwebRegistry) UnblockSite451(siteIDHex string) {
	r.mu.Lock()
	delete(r.blocked, strings.ToLower(strings.TrimSpace(siteIDHex)))
	r.mu.Unlock()
}

// List implements `github.com/lightwebinc/bweb/challenge.Reference`.
func (r *BwebRegistry) List(_ context.Context, bucket, after string) ([]challenge.Object, bool, error) {
	r.mu.RLock()
	siteID := r.byS3[bucket]
	if siteID == "" {
		for _, b := range r.sites {
			if b.Bucket == bucket || b.BucketS3Name == bucket {
				siteID = b.SiteIDHex
				break
			}
		}
	}
	bundle := r.sites[siteID]
	r.mu.RUnlock()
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
func (r *BwebRegistry) Read(_ context.Context, bucket, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	r.mu.RLock()
	siteID := r.byS3[bucket]
	if siteID == "" {
		for _, b := range r.sites {
			if b.Bucket == bucket || b.BucketS3Name == bucket {
				siteID = b.SiteIDHex
				break
			}
		}
	}
	bundle := r.sites[siteID]
	r.mu.RUnlock()
	if bundle == nil {
		return &challenge.Answer{Status: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}, nil
	}
	return r.readBundleObject(bundle, key, head, cond)
}

func (r *BwebRegistry) readBundleObject(bundle *BwebSiteBundle, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	ent, ok := bundle.Objects[key]
	if !ok {
		return &challenge.Answer{
			Status: http.StatusNotFound,
			Header: make(http.Header),
			Body:   io.NopCloser(bytes.NewReader(nil)),
		}, nil
	}
	hashBytes, err := hex.DecodeString(ent.SHA256)
	if err != nil || len(hashBytes) != 32 {
		return nil, errors.New("bweb: corrupt object sha256")
	}
	var want [32]byte
	copy(want[:], hashBytes)
	data, err := r.objects.GetObject(want)
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(data) != want {
		return nil, errors.New("bweb: object integrity check failed")
	}

	etag := `"` + ent.SHA256 + `"`
	hdr := make(http.Header)
	hdr.Set("Content-Type", ent.ContentType)
	hdr.Set("ETag", etag)
	hdr.Set("Accept-Ranges", "bytes")
	hdr.Set("Last-Modified", time.Unix(int64(bundle.Created), 0).UTC().Format(http.TimeFormat))

	if cond != nil {
		if inm := strings.TrimSpace(cond.Get("If-None-Match")); inm != "" && inm == etag {
			return &challenge.Answer{
				Status: http.StatusNotModified,
				Header: hdr,
				Root:   ent.SHA256,
				Body:   io.NopCloser(bytes.NewReader(nil)),
			}, nil
		}
		if rng := strings.TrimSpace(cond.Get("Range")); strings.HasPrefix(rng, "bytes=") {
			if start, end, okRange := parseSimpleByteRange(rng, len(data)); okRange {
				slice := data[start : end+1]
				hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
				hdr.Set("Content-Length", strconv.Itoa(len(slice)))
				if head {
					slice = nil
				}
				return &challenge.Answer{
					Status: http.StatusPartialContent,
					Header: hdr,
					Root:   ent.SHA256,
					Body:   io.NopCloser(bytes.NewReader(slice)),
				}, nil
			}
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
		Root:   ent.SHA256,
		Body:   io.NopCloser(bytes.NewReader(bodyBytes)),
	}, nil
}

func parseSimpleByteRange(spec string, size int) (int, int, bool) {
	if size <= 0 {
		return 0, 0, false
	}
	rest := strings.TrimPrefix(spec, "bytes=")
	if strings.Contains(rest, ",") {
		return 0, 0, false
	}
	startStr, endStr, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, 0, false
	}
	if startStr == "" {
		sfx, err := strconv.Atoi(endStr)
		if err != nil || sfx <= 0 {
			return 0, 0, false
		}
		if sfx > size {
			sfx = size
		}
		return size - sfx, size - 1, true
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

// ServeSiteHTTP serves one `bweb` site request (`GET` / `HEAD`) following `bweb` origin semantics:
// `ETag: "<sha256>"`, `Bweb-Site: <siteHex>`, `Bweb-Root: <sha256>`, site header rules, index/error resolution, and `451`.
func (r *BwebRegistry) ServeSiteHTTP(w http.ResponseWriter, req *http.Request, siteOrHost, rawPath string) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bundle, ok := r.GetSite(siteOrHost)
	if !ok || bundle == nil || !bundle.Public {
		http.NotFound(w, req)
		return
	}
	r.mu.RLock()
	blockReason, isBlocked := r.blocked[bundle.SiteIDHex]
	r.mu.RUnlock()
	if isBlocked {
		w.Header().Set("Bweb-Site", bundle.SiteIDHex)
		http.Error(w, blockReason, http.StatusUnavailableForLegalReasons)
		return
	}

	reqPath := rawPath
	if reqPath == "" {
		reqPath = "/"
	}
	if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}
	var objKey string
	if strings.HasSuffix(reqPath, "/") {
		objKey = strings.TrimPrefix(reqPath, "/") + bundle.Index
	} else {
		objKey = strings.TrimPrefix(reqPath, "/")
	}

	head := req.Method == http.MethodHead
	ans, err := r.readBundleObject(bundle, objKey, head, req.Header)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if ans.Status == http.StatusNotFound && bundle.ErrorDoc != "" {
		if errAns, eErr := r.readBundleObject(bundle, bundle.ErrorDoc, head, nil); eErr == nil && errAns.Status == http.StatusOK {
			defer errAns.Body.Close()
			w.Header().Set("Bweb-Site", bundle.SiteIDHex)
			if ct := errAns.Header.Get("Content-Type"); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.WriteHeader(http.StatusNotFound)
			if !head {
				_, _ = io.Copy(w, errAns.Body)
			}
			return
		}
	}
	defer ans.Body.Close()

	// Apply custom site header rules (siterec.Settable guarantees byte-proven headers cannot be overridden).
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
	for k, vals := range ans.Header {
		for _, v := range vals {
			w.Header().Set(k, v)
		}
	}
	w.Header().Set("Bweb-Site", bundle.SiteIDHex)
	if ans.Root != "" {
		w.Header().Set("Bweb-Root", ans.Root)
	}
	w.WriteHeader(ans.Status)
	if !head && ans.Status != http.StatusNotModified {
		_, _ = io.Copy(w, ans.Body)
	}
}

// RunChallenge executes LightBSV `bweb/challenge` (`bweb check`) against a candidate server URL
// using this registry's `bstore`-verified objects as the ground-truth reference.
func (r *BwebRegistry) RunChallenge(ctx context.Context, siteOrHost, serverURL string, samples int, firstByte time.Duration, allowPrivate bool) (challenge.Result, error) {
	bundle, ok := r.GetSite(siteOrHost)
	if !ok || bundle == nil || bundle.Site == nil {
		return challenge.Result{}, fmt.Errorf("bweb: unknown site %q", siteOrHost)
	}
	if samples <= 0 {
		samples = 4
	}
	if firstByte <= 0 {
		firstByte = 2500 * time.Millisecond
	}
	ch, err := challenge.New(r, bundle.Site, samples, firstByte)
	if err != nil {
		return challenge.Result{}, err
	}
	ch.Private = allowPrivate
	if err := ch.Prepare(ctx); err != nil {
		return challenge.Result{}, err
	}
	return ch.Run(ctx, serverURL)
}
