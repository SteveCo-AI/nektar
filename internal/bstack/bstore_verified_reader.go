package bstack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/bcommon/chaintoken"
	"github.com/lightwebinc/bcommon/chirp"
	"github.com/lightwebinc/bcommon/commit"
	"github.com/lightwebinc/bcommon/pushdrop"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/challenge"
	"github.com/lightwebinc/bweb/siterec"
)

// BwebStoreBucketBinding maps an S3 bucket name to its canonical LightBSV bstore chain triple.
type BwebStoreBucketBinding struct {
	Bucket   string
	OwnerHex string
	BucketID [32]byte
}

// BwebVerifiedStore implements `github.com/lightwebinc/bweb/challenge.Reference` strictly per
// bstore/docs/spec.md §15 & bweb/docs/architecture.md with ZERO unverified local fallbacks:
//   - On Unix when an embedded `BstoreGatewayClient` (`bstore/gateway.Gateway`) is open, it delegates
//     directly to the gateway.
//   - Otherwise (pure Go across Windows & Linux), every `List` and `Read` proves the bucket token
//     chain via `ls_bstore` + `Headers` (`chaintoken.MinedCheck` + `storerec.CheckWalk`), proves
//     key inclusion/absence (`storerec.CheckHead` / `storerec.CheckPage`), reads CHIRP blobs from
//     local `bstore/backend.Native` or fetches missing blobs from SPV-verified advertising
//     `bstore/provider` nodes via `ls_bstore` (`ads`), checks SHA-256 + `ContentHash` + `ProofRoot`,
//     and caches verified blobs locally (`keep_fetched`).
type BwebVerifiedStore struct {
	Gateway    *BstoreGatewayClient
	Objects    ObjectStore
	Headers    chaintracker.ChainTracker
	Lookup     OverlayLookupFunc
	HTTPClient *http.Client

	mu       sync.Mutex
	bindings map[string]BwebStoreBucketBinding // bucket or s3Name -> binding
	held     map[string]*storerec.Held         // "bucket|owner|id" -> highest verified token tip
}

var _ challenge.Reference = (*BwebVerifiedStore)(nil)

// NewBwebVerifiedStore constructs a zero-fallback SPV-verified bstore reader.
func NewBwebVerifiedStore(objects ObjectStore, headers chaintracker.ChainTracker, lookup OverlayLookupFunc, httpCli *http.Client) *BwebVerifiedStore {
	if httpCli == nil {
		httpCli = &http.Client{Timeout: 15 * time.Second}
	}
	return &BwebVerifiedStore{
		Objects:    objects,
		Headers:    headers,
		Lookup:     lookup,
		HTTPClient: httpCli,
		bindings:   make(map[string]BwebStoreBucketBinding),
		held:       make(map[string]*storerec.Held),
	}
}

// BindSite registers the verified siterec.Site's bstore chain triple on this reader.
func (s *BwebVerifiedStore) BindSite(site *siterec.Site) {
	if s == nil || site == nil {
		return
	}
	b := BwebStoreBucketBinding{
		Bucket:   site.Bucket,
		OwnerHex: hex.EncodeToString(site.Owner),
		BucketID: site.BucketID,
	}
	s3Name, _ := storerec.S3Name(site.Bucket)
	s.mu.Lock()
	if s.bindings == nil {
		s.bindings = make(map[string]BwebStoreBucketBinding)
	}
	s.bindings[site.Bucket] = b
	if s3Name != "" {
		s.bindings[s3Name] = b
	}
	s.mu.Unlock()
}

func (s *BwebVerifiedStore) bindingFor(bucket string) (BwebStoreBucketBinding, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.bindings[bucket]
	return b, ok
}

// List implements `challenge.Reference`: proves a page of objects against the bucket's latest mined token.
func (s *BwebVerifiedStore) List(ctx context.Context, bucket, after string) ([]challenge.Object, bool, error) {
	if s == nil {
		return nil, false, errors.New("bweb store: nil reader")
	}
	if s.Gateway != nil {
		objs, more, err := s.Gateway.List(ctx, bucket, after)
		if err == nil {
			out := make([]challenge.Object, len(objs))
			for i, o := range objs {
				out[i] = challenge.Object{Key: o.Key, ETag: o.ETag, Size: uint64(o.Size)}
			}
			return out, more, nil
		}
		if !errors.Is(err, ErrBstoreGatewayUnsupportedOnWindows) {
			return nil, false, err
		}
	}
	bind, ok := s.bindingFor(bucket)
	if !ok {
		return nil, false, fmt.Errorf("bweb store: bucket %q is not bound to a verified site record", bucket)
	}
	if s.Lookup == nil || s.Headers == nil {
		return nil, false, errors.New("bweb store: overlay lookup and header tracker required for verified List")
	}

	outs, err := s.Lookup(ctx, storerec.LookupService, map[string]string{
		"bucket": bind.Bucket,
		"owner":  bind.OwnerHex,
		"id":     hex.EncodeToString(bind.BucketID[:]),
		"prefix": "",
		"after":  after,
	})
	if err != nil {
		return nil, false, fmt.Errorf("bweb store: ls_bstore list: %w", err)
	}
	if len(outs) == 0 {
		return nil, false, errors.New("bweb store: ls_bstore returned no bucket token for list")
	}

	tokTx, tok, err := s.verifyTokenOutput(ctx, outs[0], bind)
	if err != nil {
		return nil, false, err
	}
	if err := s.verifyTokenWalk(ctx, bind, tokTx, tok); err != nil {
		return nil, false, err
	}
	leaves, err := storerec.DecodeTokenContext(outs[0].Context)
	if err != nil {
		return nil, false, fmt.Errorf("bweb store: decode list token context: %w", err)
	}

	pageEntries := make([]storerec.PageEntry, 0, len(outs)-1)
	listed := make([]challenge.Object, 0, len(outs)-1)
	for i := 1; i < len(outs); i++ {
		entry, c, err := verifyBstoreEntryCarrier(ctx, outs[i].Beef, bind, s.Headers)
		if err != nil {
			return nil, false, fmt.Errorf("bweb store: verify list entry %d: %w", i-1, err)
		}
		if err := storerec.CheckWriter(entry, tok.Bucket); err != nil {
			return nil, false, err
		}
		if err := storerec.CheckKind(entry); err != nil {
			return nil, false, err
		}
		ectx, err := storerec.DecodeEntryContext(outs[i].Context)
		if err != nil {
			return nil, false, fmt.Errorf("bweb store: decode list entry context %d: %w", i-1, err)
		}
		pageEntries = append(pageEntries, storerec.PageEntry{Key: entry.Key, C: c, Ctx: ectx})
		listed = append(listed, challenge.Object{
			Key:  entry.Key,
			ETag: `"` + hex.EncodeToString(entry.ContentHash[:]) + `"`,
			Size: entry.Size,
		})
	}
	if err := storerec.CheckPage(tok.Bucket.Count, tok.Bucket.MapRoot, "", after, storerec.PageList, pageEntries, leaves); err != nil {
		return nil, false, fmt.Errorf("bweb store: list map proof failed: %w", err)
	}
	for _, l := range leaves {
		if l.Role == storerec.RoleUnheld {
			return nil, false, errors.New("bweb store: overlay host does not hold all entries in list range")
		}
	}
	more := len(pageEntries) == storerec.PageList
	return listed, more, nil
}

// Read implements `challenge.Reference`: proves key inclusion/absence against the bucket's latest
// mined token, fetches missing CHIRP blobs from verified providers, checks SHA-256 + ProofRoot,
// and returns the verified HTTP answer.
func (s *BwebVerifiedStore) Read(ctx context.Context, bucket, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	if s == nil {
		return nil, errors.New("bweb store: nil reader")
	}
	if s.Gateway != nil {
		if gwAns, err := s.readViaGateway(ctx, bucket, key, head, cond); err == nil {
			return gwAns, nil
		} else if !errors.Is(err, ErrBstoreGatewayUnsupportedOnWindows) {
			return nil, err
		}
	}
	bind, ok := s.bindingFor(bucket)
	if !ok {
		return nil, fmt.Errorf("bweb store: bucket %q is not bound to a verified site record", bucket)
	}
	if s.Lookup == nil || s.Headers == nil {
		return nil, errors.New("bweb store: overlay lookup and header tracker required for verified Read")
	}
	if err := storerec.CheckObjectKey(key); err != nil {
		return &challenge.Answer{Status: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}, nil //nolint:nilerr // invalid object key maps to HTTP 404 answer
	}

	outs, err := s.Lookup(ctx, storerec.LookupService, map[string]string{
		"bucket": bind.Bucket,
		"owner":  bind.OwnerHex,
		"id":     hex.EncodeToString(bind.BucketID[:]),
		"key":    key,
	})
	if err != nil {
		return nil, fmt.Errorf("bweb store: ls_bstore object %q: %w", key, err)
	}
	if len(outs) == 0 {
		return nil, fmt.Errorf("bweb store: ls_bstore returned no bucket token for %q", key)
	}

	tokTx, tok, err := s.verifyTokenOutput(ctx, outs[0], bind)
	if err != nil {
		return nil, err
	}
	if err := s.verifyTokenWalk(ctx, bind, tokTx, tok); err != nil {
		return nil, err
	}
	leaves, err := storerec.DecodeTokenContext(outs[0].Context)
	if err != nil {
		return nil, fmt.Errorf("bweb store: decode object token context: %w", err)
	}

	if len(outs) == 1 {
		res, _, err := storerec.CheckObject(tok.Bucket.Count, tok.Bucket.MapRoot, key, nil, nil, leaves)
		if err != nil {
			return nil, fmt.Errorf("bweb store: absence proof failed for %q: %w", key, err)
		}
		if res == storerec.ObjectAbsent {
			return &challenge.Answer{Status: http.StatusNotFound, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(nil))}, nil
		}
		return nil, fmt.Errorf("bweb store: key %q exists in map but entry is unheld by overlay host", key)
	}
	if len(outs) != 2 {
		return nil, fmt.Errorf("bweb store: unexpected %d outputs in object answer for %q", len(outs), key)
	}

	entry, c, err := verifyBstoreEntryCarrier(ctx, outs[1].Beef, bind, s.Headers)
	if err != nil {
		return nil, fmt.Errorf("bweb store: verify entry carrier for %q: %w", key, err)
	}
	ectx, err := storerec.DecodeEntryContext(outs[1].Context)
	if err != nil {
		return nil, fmt.Errorf("bweb store: decode entry context for %q: %w", key, err)
	}
	res, err := storerec.CheckHead(tok.Bucket, key, &c, entry, &ectx, leaves)
	if err != nil || res != storerec.ObjectFound {
		return nil, fmt.Errorf("bweb store: CheckHead failed for %q (res=%d): %w", key, res, err)
	}

	ent := BwebObjectEntry{
		Key:         entry.Key,
		SHA256:      hex.EncodeToString(entry.ContentHash[:]),
		RootHex:     hex.EncodeToString(entry.Root[:]),
		Size:        entry.Size,
		ContentType: entry.ContentType,
		CreatedMs:   entry.Created,
	}

	// Head request stops after CheckHead (spec §15.1: never fetches bytes from providers).
	if head {
		return buildVerifiedHeadAnswer(ent, cond), nil
	}

	var data []byte
	if entry.Size > 0 {
		data, err = s.fetchAndVerifyEntryBytes(ctx, bind, entry)
		if err != nil {
			return nil, err
		}
	}
	return buildBwebObjectAnswer(ent, data, false, cond), nil
}

func (s *BwebVerifiedStore) readViaGateway(ctx context.Context, bucket, key string, head bool, cond http.Header) (*challenge.Answer, error) {
	if s.Gateway == nil {
		return nil, ErrBstoreGatewayUnsupportedOnWindows
	}
	return s.Gateway.ReadAnswer(ctx, bucket, key, head, cond)
}

func buildVerifiedHeadAnswer(ent BwebObjectEntry, cond http.Header) *challenge.Answer {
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
	}
	hdr.Set("Content-Length", strconv.FormatUint(ent.Size, 10))
	return &challenge.Answer{
		Status: http.StatusOK,
		Header: hdr,
		Root:   ent.RootHex,
		Body:   io.NopCloser(bytes.NewReader(nil)),
	}
}

func (s *BwebVerifiedStore) verifyTokenOutput(ctx context.Context, out OverlayOutput, bind BwebStoreBucketBinding) (*transaction.Transaction, *storerec.Token, error) {
	tx, err := chaintoken.Stored(out.Beef, storerec.DefaultMaxBEEF)
	if err != nil {
		return nil, nil, fmt.Errorf("bweb store: parse bucket token BEEF: %w", err)
	}
	ok, err := chaintoken.MinedCheck(ctx, tx, s.Headers)
	if err != nil {
		return nil, nil, fmt.Errorf("bweb store: check bucket token headers: %w", err)
	}
	if !ok {
		return nil, nil, errors.New("bweb store: bucket token Merkle proof does not verify against headers")
	}
	tok, err := storerec.ReadToken(tx)
	if err != nil {
		return nil, nil, fmt.Errorf("bweb store: read bucket token: %w", err)
	}
	if tok.Bucket.Bucket != bind.Bucket || tok.Bucket.ID != bind.BucketID || hex.EncodeToString(tok.Bucket.Owner) != bind.OwnerHex {
		return nil, nil, errors.New("bweb store: bucket token does not match bound (bucket, owner, id)")
	}
	return tx, tok, nil
}

func (s *BwebVerifiedStore) verifyTokenWalk(ctx context.Context, bind BwebStoreBucketBinding, topTx *transaction.Transaction, topTok *storerec.Token) error {
	chainKey := bind.Bucket + "|" + bind.OwnerHex + "|" + hex.EncodeToString(bind.BucketID[:])
	s.mu.Lock()
	held := s.held[chainKey]
	s.mu.Unlock()

	topTxid := [32]byte(*topTx.TxID())
	if held != nil && topTok.Bucket.Seq == held.Seq && topTxid == held.Txid {
		return nil
	}
	if held != nil && topTok.Bucket.Seq < held.Seq {
		return storerec.ErrRollback
	}

	walk := []storerec.Link{tokenLink(topTx, topTok)}
	curSeq := topTok.Bucket.Seq
	curPrev := topTok.Bucket.Prev

	for curSeq > 0 {
		if held != nil && curSeq == held.Seq {
			break
		}
		targetSeq := curSeq - 1
		outs, err := s.Lookup(ctx, storerec.LookupService, map[string]string{
			"bucket": bind.Bucket,
			"owner":  bind.OwnerHex,
			"id":     hex.EncodeToString(bind.BucketID[:]),
			"seq":    strconv.FormatUint(targetSeq, 10),
		})
		if err != nil {
			return fmt.Errorf("bweb store: ls_bstore bucket-seq %d: %w", targetSeq, err)
		}
		var matchedTx *transaction.Transaction
		var matchedTok *storerec.Token
		for _, o := range outs {
			tx, tok, vErr := s.verifyTokenOutput(ctx, o, bind)
			if vErr != nil {
				continue
			}
			if tok.Bucket.Seq == targetSeq && [32]byte(*tx.TxID()) == curPrev {
				matchedTx, matchedTok = tx, tok
				break
			}
		}
		if matchedTx == nil {
			return fmt.Errorf("bweb store: missing proven predecessor bucket token at seq %d", targetSeq)
		}
		walk = append(walk, tokenLink(matchedTx, matchedTok))
		curSeq = matchedTok.Bucket.Seq
		curPrev = matchedTok.Bucket.Prev
	}

	if err := storerec.CheckWalk(held, walk); err != nil {
		return fmt.Errorf("bweb store: bucket token chain walk failed: %w", err)
	}
	s.mu.Lock()
	if s.held == nil {
		s.held = make(map[string]*storerec.Held)
	}
	s.held[chainKey] = &storerec.Held{Seq: topTok.Bucket.Seq, Txid: topTxid}
	s.mu.Unlock()
	return nil
}

func tokenLink(tx *transaction.Transaction, tok *storerec.Token) storerec.Link {
	l := storerec.Link{
		Txid:   [32]byte(*tx.TxID()),
		Bucket: tok.Bucket,
	}
	if tok.Bucket.Seq == 0 {
		for _, in := range tx.Inputs {
			if in.SourceTXID == nil {
				continue
			}
			txid := [32]byte(*in.SourceTXID)
			if storerec.BucketID(txid, in.SourceTxOutIndex) == tok.Bucket.ID {
				l.Spends = &storerec.Outpoint{Txid: txid, Vout: in.SourceTxOutIndex}
				break
			}
		}
	}
	return l
}

func verifyBstoreEntryCarrier(ctx context.Context, beef []byte, bind BwebStoreBucketBinding, headers chaintracker.ChainTracker) (*storerec.Entry, [32]byte, error) {
	w, err := chaintoken.ReadWire(beef, storerec.MaxCarrierBEEF)
	if err != nil {
		return nil, [32]byte{}, err
	}
	tx := w.SubjectTx()
	if len(tx.Inputs) != 1 || len(tx.Outputs) != 1 {
		return nil, [32]byte{}, storerec.ErrShape
	}
	fund, err := w.Carrier(tx)
	if err != nil {
		return nil, [32]byte{}, err
	}
	ok, err := chaintoken.MinedCheck(ctx, fund.Tx, headers)
	if err != nil {
		return nil, [32]byte{}, err
	}
	if !ok {
		return nil, [32]byte{}, storerec.ErrUnmined
	}
	in, out := tx.Inputs[0], tx.Outputs[0]
	if out == nil || out.LockingScript == nil {
		return nil, [32]byte{}, storerec.ErrShape
	}
	if tx.LockTime < carrier.LockTime || in.SequenceNumber == transaction.MaxTxInSequenceNum {
		return nil, [32]byte{}, storerec.ErrMineable
	}
	if err := carrier.CheckUnlocking(tx); err != nil {
		return nil, [32]byte{}, storerec.ErrUnlock
	}
	fields, _ := pushdrop.Fields(*out.LockingScript)
	if len(fields) != 2 {
		return nil, [32]byte{}, storerec.ErrLock
	}
	entry, err := storerec.DecodeEntry(fields[0])
	if err != nil {
		return nil, [32]byte{}, err
	}
	if entry.Bucket != bind.Bucket || entry.ID != bind.BucketID {
		return nil, [32]byte{}, storerec.ErrEntry
	}
	key, err := storerec.LockingKey(storerec.EntryDerivation, entry.Writer)
	if err != nil {
		return nil, [32]byte{}, err
	}
	if !bytes.Equal(*out.LockingScript, pushdrop.Script(key, [][]byte{fields[0]}, fields[1])) {
		return nil, [32]byte{}, storerec.ErrLock
	}
	if !chaintoken.VerifyField(key, fields[0], fields[1]) {
		return nil, [32]byte{}, storerec.ErrFieldSig
	}
	if int(in.SourceTxOutIndex) >= len(fund.Tx.Outputs) {
		return nil, [32]byte{}, storerec.ErrFunding
	}
	src := fund.Tx.Outputs[in.SourceTxOutIndex]
	if src == nil || src.LockingScript == nil || !bytes.Equal(*src.LockingScript, storerec.FundingScript(key)) || src.Satoshis != out.Satoshis {
		return nil, [32]byte{}, storerec.ErrFunding
	}
	return entry, carrier.Commitment(tx), nil
}

// fetchAndVerifyEntryBytes reads the entry's CHIRP closure from local Objects first, then fetches
// missing blobs from SPV-verified advertising bstore/provider nodes via ls_bstore ads, verifying
// every blob SHA-256, ContentHash, and SegmentRoot ProofRoot before caching and returning bytes.
func (s *BwebVerifiedStore) fetchAndVerifyEntryBytes(ctx context.Context, bind BwebStoreBucketBinding, entry *storerec.Entry) ([]byte, error) {
	if s.Objects != nil {
		if raw, err := resolveChirpRoot(s.Objects, entry.Root); err == nil {
			if err := verifyEntryContent(entry, raw); err != nil {
				return nil, err
			}
			return raw, nil
		}
	}

	// Query ls_bstore for live mined BRC-26 advertisements for entry.Root, latest expiry first.
	providers, err := s.discoverVerifiedProviders(ctx, bind.Bucket, entry.Root)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("bweb store: no local bytes and no verified bstore providers advertising root %x", entry.Root)
	}

	var lastErr error
	for _, baseURL := range providers {
		raw, fErr := s.fetchClosureFromProvider(ctx, baseURL, entry.Root)
		if fErr != nil {
			lastErr = fErr
			continue
		}
		if vErr := verifyEntryContent(entry, raw); vErr != nil {
			lastErr = vErr
			continue
		}
		return raw, nil
	}
	return nil, fmt.Errorf("bweb store: failed to fetch verified closure %x from %d provider(s): %w", entry.Root, len(providers), lastErr)
}

func (s *BwebVerifiedStore) discoverVerifiedProviders(ctx context.Context, bucket string, root [32]byte) ([]string, error) {
	outs, err := s.Lookup(ctx, storerec.LookupService, map[string]string{
		"bucket": bucket,
		"root":   hex.EncodeToString(root[:]),
		"after":  "",
	})
	if err != nil {
		return nil, fmt.Errorf("bweb store: ls_bstore ads: %w", err)
	}
	nowUnix := uint64(time.Now().Unix())
	type cand struct {
		url    string
		expiry uint64
	}
	var cands []cand
	seen := make(map[string]bool)
	for _, o := range outs {
		tx, err := chaintoken.Stored(o.Beef, storerec.DefaultMaxBEEF)
		if err != nil {
			continue
		}
		ok, err := chaintoken.MinedCheck(ctx, tx, s.Headers)
		if err != nil || !ok {
			continue
		}
		if int(o.OutputIndex) >= len(tx.Outputs) || tx.Outputs[o.OutputIndex] == nil || tx.Outputs[o.OutputIndex].LockingScript == nil {
			continue
		}
		ad, err := storerec.DecodeAdvertisement(*tx.Outputs[o.OutputIndex].LockingScript)
		if err != nil || ad.Hash != root || ad.Expiry <= nowUnix {
			continue
		}
		u := strings.TrimRight(strings.TrimSpace(ad.URL), "/")
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		cands = append(cands, cand{url: u, expiry: ad.Expiry})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].expiry > cands[j].expiry })
	urls := make([]string, len(cands))
	for i, c := range cands {
		urls[i] = c.url
	}
	return urls, nil
}

func (s *BwebVerifiedStore) fetchClosureFromProvider(ctx context.Context, baseURL string, root [32]byte) ([]byte, error) {
	held := make(map[[32]byte][]byte)
	fetchObj := func(h [32]byte) ([]byte, error) {
		if b, ok := held[h]; ok {
			return b, nil
		}
		if s.Objects != nil {
			if local, err := s.Objects.GetObject(h); err == nil && sha256.Sum256(local) == h {
				held[h] = local
				return local, nil
			}
		}
		hx := hex.EncodeToString(h[:])
		target := baseURL
		if !strings.HasSuffix(target, "/chirp/v1/objects/"+hx) {
			if idx := strings.Index(target, "/chirp/v1/objects/"); idx > 0 {
				target = target[:idx] + "/chirp/v1/objects/" + hx
			} else {
				target = strings.TrimRight(target, "/") + "/chirp/v1/objects/" + hx
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, err
		}
		resp, err := s.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("provider %s HTTP %d", target, resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxChirpObjectBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > MaxChirpObjectBytes {
			return nil, errors.New("provider object exceeds CHIRP max object size")
		}
		if sha256.Sum256(raw) != h {
			return nil, fmt.Errorf("provider object SHA-256 mismatch for %x", h)
		}
		if s.Objects != nil {
			_ = s.Objects.PutObject(h, raw) // keep_fetched verified blob locally
		}
		held[h] = raw
		return raw, nil
	}

	closure, err := chirp.Verify(root, fetchObj, DefaultChirpLimits())
	if err != nil {
		return nil, fmt.Errorf("bweb store: verify CHIRP closure %x: %w", root, err)
	}
	var out bytes.Buffer
	for _, blobRef := range closure.Blobs {
		b, ok := held[blobRef.Hash]
		if !ok {
			return nil, errors.New("bweb store: missing verified blob in closure")
		}
		if out.Len()+len(b) > MaxChirpTotalBytes {
			return nil, fmt.Errorf("bweb store: reassembled closure exceeds max %d bytes", MaxChirpTotalBytes)
		}
		_, _ = out.Write(b)
	}
	return out.Bytes(), nil
}

func resolveChirpRoot(objs ObjectStore, root [32]byte) ([]byte, error) {
	return ResolveChirp(objs, chirp.URL(root))
}

func verifyEntryContent(entry *storerec.Entry, data []byte) error {
	if uint64(len(data)) != entry.Size {
		return fmt.Errorf("%w: got %d bytes, expected %d", storerec.ErrContent, len(data), entry.Size)
	}
	if sha256.Sum256(data) != entry.ContentHash {
		return storerec.ErrContent
	}
	pr, err := commit.SegmentRoot(data, storerec.SegmentSize)
	if err != nil {
		return err
	}
	if pr != entry.ProofRoot {
		return storerec.ErrProofRoot
	}
	return nil
}
