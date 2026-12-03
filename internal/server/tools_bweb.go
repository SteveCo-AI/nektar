package server

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/lightwebinc/bcommon/guard"
	bmodule "github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bstore/storerec"
	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// bwebChainStateKVKey stores ONLY the publisher's resumable chain-continuation state (mirroring
// Lightweb's sites.json for seq advancement & crash recovery). It is NEVER used as a read/serving fallback.
const bwebChainStateKVKey = "bweb_chain_state_v1"

// PublishSiteInput parameterizes `publishSite` (publishing a Nektar Memory or local static directory
// onto real on-chain LightBSV `bstore` + `bweb` token chains).
type PublishSiteInput struct {
	SiteID        string   `json:"siteId,omitempty"` // optional existing 64-hex site ID to advance to seq+1
	Memory        string   `json:"memory,omitempty"`
	Shard         string   `json:"shard,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	Commit        string   `json:"commit,omitempty"`
	Dir           string   `json:"dir,omitempty"`
	Hosts         []string `json:"hosts,omitempty"`
	Bucket        string   `json:"bucket,omitempty"`
	Index         string   `json:"index,omitempty"`
	ErrorDoc      string   `json:"error,omitempty"`
	PublishPieces bool     `json:"publishPieces,omitempty"`
	WaitSeconds   int      `json:"waitSeconds,omitempty"` // 0 => default wait; <0 => --no-wait (resumable pending)
}

// PublishSiteOutput returns the on-chain `bweb` site ID, mined txids, overlay topic, `bstore` bucket, and `bdns` `_bweb` TXT.
type PublishSiteOutput struct {
	OK          bool     `json:"ok"`
	Status      string   `json:"status"` // "published" | "pending"
	SiteID      string   `json:"siteId"`
	SiteTxID    string   `json:"siteTxid,omitempty"`
	Seq         uint64   `json:"seq"`
	Topic       string   `json:"topic"`
	BdnsTXT     string   `json:"bdnsTxt"`
	Bucket      string   `json:"bucket"`
	BucketID    string   `json:"bucketId,omitempty"`
	BucketS3    string   `json:"bucketS3,omitempty"`
	BucketTxID  string   `json:"bucketTxid,omitempty"`
	Hosts       []string `json:"hosts"`
	Index       string   `json:"index"`
	ObjectCount int      `json:"objectCount"`
	TruthNote   string   `json:"truthNote"`
}

// BwebTermsInput configures `POST /v1/bweb/terms` / `nektar bweb terms`.
type BwebTermsInput struct {
	SiteID         string `json:"siteId"`
	Satoshis       uint64 `json:"satoshis"`
	MinPassT       uint64 `json:"t,omitempty"`
	PaidK          uint64 `json:"k,omitempty"`
	TermSeconds    uint64 `json:"termSeconds,omitempty"`
	DeadlineBlocks uint64 `json:"deadlineBlocks,omitempty"`
	CheckC         uint64 `json:"checkC,omitempty"`
	FirstByteMs    uint64 `json:"firstByteMs,omitempty"`
	WaitSeconds    int    `json:"waitSeconds,omitempty"`
}

// BwebAdvertiseInput configures `POST /v1/bweb/advertise` / `nektar bweb advertise`.
type BwebAdvertiseInput struct {
	SiteID      string `json:"siteId"`
	URL         string `json:"url"`
	Location    string `json:"location"`
	Country     string `json:"country"`
	Subdivision string `json:"subdivision,omitempty"`
	TTLSeconds  uint64 `json:"ttlSeconds,omitempty"`
	WaitSeconds int    `json:"waitSeconds,omitempty"`
}

// BwebRaceInput configures `POST /v1/bweb/race` / `nektar bweb race`.
type BwebRaceInput struct {
	SiteID       string `json:"siteId"`
	RaceTxID     string `json:"raceTxid,omitempty"`
	AllowPrivate bool   `json:"allowPrivate,omitempty"`
	WaitSeconds  int    `json:"waitSeconds,omitempty"`
}

func (tb *Toolbox) bstoreSiteObjects() bstack.ObjectStore {
	if tb == nil || tb.mem == nil {
		return nil
	}
	return tb.mem.Objects()
}

func (tb *Toolbox) loadBwebChainStates() map[string]*bstack.BwebSiteChainState {
	out := make(map[string]*bstack.BwebSiteChainState)
	if tb == nil || tb.mem == nil || tb.mem.DB() == nil {
		return out
	}
	raw, ok, err := tb.mem.DB().GetKV(bwebChainStateKVKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func (tb *Toolbox) saveBwebChainState(st *bstack.BwebSiteChainState) error {
	if tb == nil || tb.mem == nil || tb.mem.DB() == nil || st == nil || st.SiteIDHex == "" {
		return nil
	}
	tb.workflowMu.Lock()
	defer tb.workflowMu.Unlock()
	all := tb.loadBwebChainStates()
	all[strings.ToLower(st.SiteIDHex)] = st
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return tb.mem.DB().SetKV(bwebChainStateKVKey, string(raw))
}

func (tb *Toolbox) bwebOverlaySubmitFunc() (bstack.OverlaySubmitFunc, error) {
	if tb == nil {
		return nil, errors.New("bweb: toolbox unavailable")
	}
	hasRemote := tb.disc != nil && len(tb.disc.ActiveHosts()) > 0
	hasLocal := tb.hubNode != nil && tb.hubNode.Ready()
	if !hasRemote && !hasLocal {
		return nil, errors.New("bweb: no active LightBSV overlay host configured (join a Hub or run co-hosted Hub; zero local-only fallback)")
	}
	return func(ctx context.Context, beef []byte, topics []string) error {
		if hasLocal {
			if _, err := tb.hubNode.Submit(ctx, beef, topics); err != nil {
				return err
			}
			if !hasRemote {
				return nil
			}
		}
		if hasRemote {
			n, err := tb.disc.SubmitTopicBEEF(ctx, "bweb", tb.disc.ActiveHosts(), beef, topics)
			if err != nil {
				return err
			}
			if n == 0 {
				return errors.New("bweb: overlay host rejected submission")
			}
		}
		return nil
	}, nil
}

func (tb *Toolbox) localHubOverlayLookupFunc() bstack.OverlayLookupFunc {
	if tb == nil || tb.hubNode == nil {
		return nil
	}
	return func(ctx context.Context, service string, query any) ([]bstack.OverlayOutput, error) {
		if tb.hubNode == nil || !tb.hubNode.Ready() {
			return nil, errors.New("bweb: co-hosted hub unavailable")
		}
		qRaw, err := json.Marshal(query)
		if err != nil {
			return nil, err
		}
		ans, err := tb.hubNode.Lookup(ctx, &lookup.LookupQuestion{
			Service: service,
			Query:   qRaw,
		})
		if err != nil {
			return nil, err
		}
		if ans == nil {
			return nil, nil
		}
		if hydrated, ok := ans.Result.([]bmodule.HydratedOutput); ok {
			out := make([]bstack.OverlayOutput, len(hydrated))
			for i, h := range hydrated {
				out[i] = bstack.OverlayOutput{
					Beef:        h.Beef,
					OutputIndex: h.OutputIndex,
					Context:     h.Context,
				}
			}
			return out, nil
		}
		out := make([]bstack.OverlayOutput, len(ans.Outputs))
		for i, o := range ans.Outputs {
			out[i] = bstack.OverlayOutput{
				Beef:        o.Beef,
				OutputIndex: o.OutputIndex,
			}
		}
		return out, nil
	}
}

func (tb *Toolbox) bwebOverlayLookupFunc() (bstack.OverlayLookupFunc, error) {
	if tb == nil {
		return nil, errors.New("bweb: toolbox unavailable")
	}
	hasRemote := tb.disc != nil && len(tb.disc.ActiveHosts()) > 0
	hasLocal := tb.hubNode != nil && tb.hubNode.Ready()
	if !hasRemote && !hasLocal {
		return nil, errors.New("bweb: no active LightBSV overlay host configured for ls_bweb/ls_bstore")
	}
	return func(ctx context.Context, service string, query any) ([]bstack.OverlayOutput, error) {
		if hasLocal {
			qRaw, err := json.Marshal(query)
			if err != nil {
				return nil, err
			}
			ans, err := tb.hubNode.Lookup(ctx, &lookup.LookupQuestion{
				Service: service,
				Query:   qRaw,
			})
			if err == nil && ans != nil {
				if hydrated, ok := ans.Result.([]bmodule.HydratedOutput); ok {
					out := make([]bstack.OverlayOutput, len(hydrated))
					for i, h := range hydrated {
						out[i] = bstack.OverlayOutput{
							Beef:        h.Beef,
							OutputIndex: h.OutputIndex,
							Context:     h.Context,
						}
					}
					return out, nil
				}
				out := make([]bstack.OverlayOutput, len(ans.Outputs))
				for i, o := range ans.Outputs {
					out[i] = bstack.OverlayOutput{
						Beef:        o.Beef,
						OutputIndex: o.OutputIndex,
					}
				}
				return out, nil
			}
			if !hasRemote {
				return nil, err
			}
		}
		return tb.disc.LookupOverlayOutputs(ctx, tb.disc.ActiveHosts(), service, query)
	}, nil
}

func (tb *Toolbox) bwebWaitDuration(waitSeconds int) time.Duration {
	if waitSeconds < 0 {
		return 0
	}
	if waitSeconds > 0 {
		return time.Duration(waitSeconds) * time.Second
	}
	if tb != nil && tb.mem != nil && tb.mem.Chain() != nil && tb.mem.Chain().Network() == "memory" {
		return 5 * time.Second
	}
	return 10 * time.Minute
}

// ExecPublishSite publishes a Memory Repo's committed tree or a local static directory strictly onto
// real mined LightBSV `bstore` (`tm_bstore_<bucket>`) and `bweb` (`tm_bweb_<site>`) token chains.
// Fails closed with zero local-KV or unmined fallback.
func (tb *Toolbox) ExecPublishSite(ctx context.Context, in PublishSiteInput) (*PublishSiteOutput, error) {
	if tb == nil || tb.mem == nil || tb.mem.Chain() == nil {
		return nil, errors.New("publishSite: memory/chain runtime unavailable")
	}
	cc := CallerContextFor(ctx, policy.Principal{})
	memName := strings.TrimSpace(firstNonEmpty(in.Memory, in.Shard))
	dirPath := strings.TrimSpace(in.Dir)
	if memName == "" && dirPath == "" {
		return nil, errors.New("publishSite: either memory (or shard) or dir is required")
	}
	if dirPath != "" && !cc.IsOperator && cc.FromHTTP {
		return nil, errors.New("publishSite: publishing a host filesystem directory over HTTP requires operator authorization")
	}
	hosts, err := bstack.NormalizeBwebHosts(in.Hosts)
	if err != nil {
		return nil, err
	}

	files := make(map[string][]byte)
	switch {
	case memName != "":
		if err := tb.collectMemorySiteFiles(ctx, memName, in.Branch, in.Commit, cc, files); err != nil {
			return nil, err
		}
	case dirPath != "":
		if err := collectDirSiteFiles(dirPath, files); err != nil {
			return nil, err
		}
	}
	if len(files) == 0 {
		return nil, errors.New("publishSite: source contains zero publishable files")
	}

	submitFn, err := tb.bwebOverlaySubmitFunc()
	if err != nil {
		return nil, fmt.Errorf("publishSite: %w", err)
	}
	minter := discovery.NewChainPortMinter(tb.mem.Chain())
	wait := tb.bwebWaitDuration(in.WaitSeconds)

	var existing *bstack.BwebSiteChainState
	if sid := strings.ToLower(strings.TrimSpace(in.SiteID)); sid != "" {
		existing = tb.loadBwebChainStates()[sid]
		if existing == nil {
			return nil, fmt.Errorf("publishSite: site %q not found in local publisher chain state", sid)
		}
	}

	bucket := strings.TrimSpace(in.Bucket)
	if existing != nil && existing.Bucket != "" {
		bucket = existing.Bucket
	} else if bucket == "" {
		if tb.hubNode != nil && tb.hubNode.DefaultBstoreBucket() != "" {
			bucket = tb.hubNode.DefaultBstoreBucket()
		} else {
			bucket = bstack.NewBstoreBucket("bweb")
		}
	} else if storerec.CheckBucket(bucket) != nil {
		bucket = bstack.NormalizeBstoreBucket(bucket)
	}

	var bstoreState *bstack.BstoreBucketChainState
	if existing != nil {
		bstoreState = existing.BucketState
	}

	bsPub := &bstack.BstoreBucketPublisher{
		Minter:  minter,
		Objects: tb.bstoreSiteObjects(),
		Submit:  submitFn,
		RegisterTopic: func(rctx context.Context, b string, owner []byte, bid [32]byte) error {
			if tb.hubNode != nil && tb.hubNode.Ready() {
				return tb.hubNode.RegisterBstoreBucket(rctx, b, owner, bid)
			}
			return nil
		},
		SaveState: func(bs *bstack.BstoreBucketChainState) error {
			if existing != nil {
				existing.BucketState = bs
				return tb.saveBwebChainState(existing)
			}
			return nil
		},
	}

	bstoreState, bsRes, err := bsPub.PublishFiles(ctx, bstoreState, bucket, files, in.PublishPieces, wait)
	if err != nil {
		if errors.Is(err, bstack.ErrTxPending) {
			return &PublishSiteOutput{
				OK:          true,
				Status:      "pending",
				Bucket:      bucket,
				BucketID:    bstoreState.BucketIDHex,
				Hosts:       hosts,
				Index:       firstNonEmpty(strings.TrimSpace(in.Index), "index.html"),
				ObjectCount: len(files),
				TruthNote:   reasoning.TruthNote,
			}, nil
		}
		return nil, fmt.Errorf("publishSite: bstore publish failed: %w", err)
	}

	if existing != nil {
		existing.BucketState = bstoreState
	}

	sitePub := &bstack.BwebSitePublisher{
		Minter:     minter,
		Submit:     submitFn,
		HTTPClient: tb.httpClient,
		RegisterSite: func(rctx context.Context, sid [32]byte) error {
			if tb.hubNode != nil && tb.hubNode.Ready() {
				_, rErr := tb.hubNode.RegisterBwebSite(rctx, sid)
				return rErr
			}
			return nil
		},
		SaveState: tb.saveBwebChainState,
	}

	siteState, siteRes, err := sitePub.PublishSite(ctx, existing, bstack.BwebSiteSettingsInput{
		Bucket:   bsRes.Bucket,
		BucketID: bsRes.BucketID,
		Hosts:    hosts,
		Index:    firstNonEmpty(strings.TrimSpace(in.Index), "index.html"),
		ErrorDoc: strings.TrimSpace(in.ErrorDoc),
		Public:   true,
	}, wait)
	if siteState != nil {
		siteState.BucketState = bstoreState
		_ = tb.saveBwebChainState(siteState)
	}
	if err != nil {
		if errors.Is(err, bstack.ErrTxPending) && siteState != nil {
			return &PublishSiteOutput{
				OK:          true,
				Status:      "pending",
				SiteID:      siteState.SiteIDHex,
				Bucket:      bsRes.Bucket,
				BucketID:    hex.EncodeToString(bsRes.BucketID[:]),
				BucketS3:    bsRes.BucketS3Name,
				BucketTxID:  bsRes.TokenTxID,
				Hosts:       hosts,
				Index:       firstNonEmpty(strings.TrimSpace(in.Index), "index.html"),
				ObjectCount: bsRes.ObjectCount,
				TruthNote:   reasoning.TruthNote,
			}, nil
		}
		return nil, fmt.Errorf("publishSite: bweb site publish failed: %w", err)
	}

	// Verify SPV read-back from ls_bweb before declaring published (zero blind trust!).
	if lookupFn, lErr := tb.bwebOverlayLookupFunc(); lErr == nil {
		if outs, qErr := lookupFn(ctx, siterec.LookupService, map[string]string{
			"kind": "site",
			"site": siteRes.SiteIDHex,
		}); qErr != nil || len(outs) == 0 {
			return nil, fmt.Errorf("publishSite: ls_bweb read-back verification failed for %s: %w", siteRes.SiteIDHex, qErr)
		}
	}

	return &PublishSiteOutput{
		OK:          true,
		Status:      "published",
		SiteID:      siteRes.SiteIDHex,
		SiteTxID:    siteRes.TokenTxID,
		Seq:         siteRes.Seq,
		Topic:       siteRes.Topic,
		BdnsTXT:     siteRes.BdnsTXT,
		Bucket:      bsRes.Bucket,
		BucketID:    hex.EncodeToString(bsRes.BucketID[:]),
		BucketS3:    bsRes.BucketS3Name,
		BucketTxID:  bsRes.TokenTxID,
		Hosts:       siteRes.Site.Hosts,
		Index:       siteRes.Site.Index,
		ObjectCount: bsRes.ObjectCount,
		TruthNote:   reasoning.TruthNote,
	}, nil
}

// ExecBwebTerms mints, mines, and submits bwt\x01 hosting terms + honor escrow output to tm_bweb_<site>.
func (tb *Toolbox) ExecBwebTerms(ctx context.Context, in BwebTermsInput) (map[string]any, error) {
	if tb == nil || tb.mem == nil || tb.mem.Chain() == nil {
		return nil, errors.New("bweb terms: chain runtime unavailable")
	}
	siteID, ok := siterec.ParseSiteID(strings.ToLower(strings.TrimSpace(in.SiteID)))
	if !ok {
		return nil, errors.New("bweb terms: siteId must be 64 lower-case hex digits")
	}
	if in.Satoshis == 0 {
		return nil, errors.New("bweb terms: satoshis must be > 0")
	}
	submitFn, err := tb.bwebOverlaySubmitFunc()
	if err != nil {
		return nil, err
	}
	pub := &bstack.BwebSitePublisher{
		Minter: discovery.NewChainPortMinter(tb.mem.Chain()),
		Submit: submitFn,
	}
	tx, terms, err := pub.MintHostingTerms(ctx, siteID, in.Satoshis, in.MinPassT, in.PaidK, in.TermSeconds, in.DeadlineBlocks, in.CheckC, in.FirstByteMs, tb.bwebWaitDuration(in.WaitSeconds))
	if err != nil {
		return nil, err
	}
	C := siterec.TermsCommitment([32]byte(*tx.TxID()), 0)
	return map[string]any{
		"ok":         true,
		"siteId":     hex.EncodeToString(siteID[:]),
		"termsTxid":  tx.TxID().String(),
		"commitment": hex.EncodeToString(C[:]),
		"satoshis":   terms.Satoshis,
		"t":          terms.T,
		"k":          terms.K,
		"term":       terms.Term,
		"deadline":   terms.Deadline,
	}, nil
}

// ExecBwebAdvertise mints, mines, and submits a bwa\x01 serving advertisement to tm_bweb_<site>.
func (tb *Toolbox) ExecBwebAdvertise(ctx context.Context, in BwebAdvertiseInput) (map[string]any, error) {
	if tb == nil || tb.mem == nil || tb.mem.Chain() == nil {
		return nil, errors.New("bweb advertise: chain runtime unavailable")
	}
	siteID, ok := siterec.ParseSiteID(strings.ToLower(strings.TrimSpace(in.SiteID)))
	if !ok {
		return nil, errors.New("bweb advertise: siteId must be 64 lower-case hex digits")
	}
	ttl := in.TTLSeconds
	if ttl == 0 {
		ttl = 86400
	}
	submitFn, err := tb.bwebOverlaySubmitFunc()
	if err != nil {
		return nil, err
	}
	pub := &bstack.BwebSitePublisher{
		Minter: discovery.NewChainPortMinter(tb.mem.Chain()),
		Submit: submitFn,
	}
	expiry := uint64(time.Now().Unix()) + ttl
	tx, ad, err := pub.MintAdvertisement(ctx, siteID, in.URL, in.Location, in.Country, in.Subdivision, expiry, nil, 0, tb.bwebWaitDuration(in.WaitSeconds))
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":       true,
		"siteId":   hex.EncodeToString(siteID[:]),
		"adTxid":   tx.TxID().String(),
		"url":      ad.URL,
		"location": ad.Location,
		"country":  ad.Country,
		"expiry":   ad.Expiry,
	}, nil
}

// ExecBwebRace executes a hosting race (challenges, bwo\x01 outcomes, settlement, BRC-29 remittances).
func (tb *Toolbox) ExecBwebRace(ctx context.Context, in BwebRaceInput) (*bstack.BwebRaceResult, error) {
	if tb == nil || tb.mem == nil || tb.mem.Chain() == nil || tb.disc == nil {
		return nil, errors.New("bweb race: memory, chain, and discovery required")
	}
	siteID, ok := siterec.ParseSiteID(strings.ToLower(strings.TrimSpace(in.SiteID)))
	if !ok {
		return nil, errors.New("bweb race: siteId must be 64 lower-case hex digits")
	}
	submitFn, err := tb.bwebOverlaySubmitFunc()
	if err != nil {
		return nil, err
	}
	lookupFn, err := tb.bwebOverlayLookupFunc()
	if err != nil {
		return nil, err
	}
	verifiedSite, err := tb.disc.LookupBwebSite(ctx, tb.disc.ActiveHosts(), siteID)
	if err != nil || verifiedSite == nil {
		return nil, fmt.Errorf("bweb race: verified site token not found on ls_bweb: %w", err)
	}
	termsList, err := tb.disc.LookupBwebTerms(ctx, tb.disc.ActiveHosts(), siteID)
	if err != nil || len(termsList) == 0 {
		return nil, fmt.Errorf("bweb race: no open hosting terms on ls_bweb: %w", err)
	}
	selected := termsList[0]
	if targetRace := strings.TrimSpace(in.RaceTxID); targetRace != "" {
		found := false
		for _, t := range termsList {
			if strings.EqualFold(t.Tx.TxID().String(), targetRace) {
				selected = t
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("bweb race: hosting terms %q not found on ls_bweb", targetRace)
		}
	}

	store := bstack.NewBwebVerifiedStore(tb.bstoreSiteObjects(), tb.mem.Chain().Tracker(), lookupFn, tb.httpClient)
	store.BindSite(verifiedSite.Site)

	st := tb.loadBwebChainStates()[hex.EncodeToString(siteID[:])]
	var bucketTokHash [32]byte
	if st != nil && st.BucketState != nil && st.BucketState.TokenTx != nil {
		bucketTokHash, _ = bstack.TxidHashFromHex(st.BucketState.TokenTx.Txid)
	} else {
		// Fall back to verified bucket token lookup on ls_bstore.
		bOuts, _ := lookupFn(ctx, storerec.LookupService, map[string]string{
			"bucket": verifiedSite.Site.Bucket,
			"owner":  hex.EncodeToString(verifiedSite.Site.Owner),
			"id":     hex.EncodeToString(verifiedSite.Site.BucketID[:]),
		})
		if len(bOuts) > 0 {
			if _, btx, _, pErr := guard.ParseBEEF(bOuts[0].Beef, guard.DefaultBound); pErr == nil && btx != nil {
				bucketTokHash = [32]byte(*btx.TxID())
			}
		}
	}

	pub := &bstack.BwebSitePublisher{
		Minter:     discovery.NewChainPortMinter(tb.mem.Chain()),
		Submit:     submitFn,
		Lookup:     lookupFn,
		SaveState:  tb.saveBwebChainState,
		HTTPClient: tb.httpClient,
	}
	return pub.RunHostingRace(ctx, st, verifiedSite.Site, store, bucketTokHash, selected.Tx, selected.Terms, selected.TermsVout, in.AllowPrivate, tb.bwebWaitDuration(in.WaitSeconds))
}

func (tb *Toolbox) collectMemorySiteFiles(ctx context.Context, repo, branch, commit string, cc CallerContext, out map[string][]byte) error {
	c, tr, blobs, err := tb.mem.RepoTreeAuthorized(ctx, repo, branch, commit, cc.Principal, cc.DisallowBorg)
	if err != nil {
		return err
	}
	if tr == nil || len(tr.Entries) == 0 {
		return fmt.Errorf("publishSite: memory %q has an empty tree", repo)
	}
	var keys []string
	for _, e := range tr.Entries {
		b, ok := blobs[e.BlobHash]
		if !ok || b.Encrypted {
			continue
		}
		raw := memrepo.ResolveBlobBytes(b, tb.mem.Objects())
		if len(raw) == 0 {
			continue
		}
		cleanKey := strings.TrimPrefix(e.Path, "/")
		if !siterec.ValidKey(cleanKey) {
			continue
		}
		out[cleanKey] = raw
		keys = append(keys, cleanKey)
	}
	if len(out) == 0 {
		return fmt.Errorf("publishSite: memory %q contains no unencrypted public blobs (commit with public:true before publishing onto bweb)", repo)
	}
	if _, hasIdx := out["index.html"]; !hasIdx {
		sort.Strings(keys)
		var b strings.Builder
		b.WriteString("<!doctype html><html><head><meta charset=\"utf-8\"><title>Nektar bweb Memory — ")
		b.WriteString(html.EscapeString(repo))
		b.WriteString("</title><style>body{font-family:system-ui,sans-serif;max-width:760px;margin:2rem auto;padding:1rem;background:#120e0c;color:#ece7e4}a{color:#f7991b}li{margin:.35rem 0}code{color:#f7991b}</style></head><body>")
		b.WriteString("<h1>Memory: " + html.EscapeString(repo) + "</h1>")
		if c != nil {
			b.WriteString("<p><small>Commit: <code>" + html.EscapeString(c.CommitHash) + "</code>")
			if c.AnchorTxID != "" {
				b.WriteString(" · BSV Anchor: <code>" + html.EscapeString(c.AnchorTxID) + "</code>")
			}
			b.WriteString("</small></p>")
		}
		b.WriteString("<ul>")
		for _, k := range keys {
			b.WriteString(`<li><a href="./` + html.EscapeString(k) + `">` + html.EscapeString(k) + `</a></li>`)
		}
		b.WriteString("</ul><p><small>" + html.EscapeString(reasoning.TruthNote) + "</small></p></body></html>")
		out["index.html"] = []byte(b.String())
	}
	return nil
}

func collectDirSiteFiles(rootDir string, out map[string][]byte) error {
	const maxFiles = 2048
	const maxFileBytes = 4 << 20
	count := 0
	return filepath.WalkDir(rootDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && strings.HasPrefix(d.Name(), ".") && p != rootDir {
				return filepath.SkipDir
			}
			return err
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if count >= maxFiles {
			return fmt.Errorf("publishSite: directory exceeds %d file limit", maxFiles)
		}
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}
		if info.Size() <= 0 || info.Size() > maxFileBytes {
			return nil
		}
		rel, rErr := filepath.Rel(rootDir, p)
		if rErr != nil {
			return rErr
		}
		key := filepath.ToSlash(rel)
		if !siterec.ValidKey(key) {
			return nil
		}
		data, readErr := os.ReadFile(p)
		if readErr != nil {
			return readErr
		}
		out[key] = data
		count++
		return nil
	})
}
