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

	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

const bwebPublishedSitesKVKey = "bweb_published_sites_v2"

// PublishSiteInput parameterizes `publishSite` (publishing a Nektar Memory or local static directory onto LightBSV `bstore` + `bweb`).
type PublishSiteInput struct {
	Memory   string   `json:"memory,omitempty"`
	Shard    string   `json:"shard,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	Commit   string   `json:"commit,omitempty"`
	Dir      string   `json:"dir,omitempty"`
	Hosts    []string `json:"hosts,omitempty"`
	Bucket   string   `json:"bucket,omitempty"`
	Index    string   `json:"index,omitempty"`
	ErrorDoc string   `json:"error,omitempty"`
}

// PublishSiteOutput returns the published `bweb` site ID, overlay topic, `bstore` bucket, and `bdns` `_bweb` binding TXT.
type PublishSiteOutput struct {
	OK          bool     `json:"ok"`
	SiteID      string   `json:"siteId"`
	Topic       string   `json:"topic"`
	BdnsTXT     string   `json:"bdnsTxt"`
	Bucket      string   `json:"bucket"`
	BucketS3    string   `json:"bucketS3,omitempty"`
	Hosts       []string `json:"hosts"`
	Index       string   `json:"index"`
	ObjectCount int      `json:"objectCount"`
	TruthNote   string   `json:"truthNote"`
}

func (tb *Toolbox) bstoreSiteObjects() bstack.ObjectStore {
	if tb == nil || tb.mem == nil {
		return nil
	}
	return tb.mem.Objects()
}

func (tb *Toolbox) loadPublishedBwebBundles() []*bstack.BwebSiteBundle {
	if tb == nil || tb.mem == nil || tb.mem.DB() == nil {
		return nil
	}
	raw, ok, err := tb.mem.DB().GetKV(bwebPublishedSitesKVKey)
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var saved []*bstack.BwebSiteBundle
	if json.Unmarshal([]byte(raw), &saved) != nil {
		return nil
	}
	out := make([]*bstack.BwebSiteBundle, 0, len(saved))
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
		out = append(out, b)
	}
	return out
}

func (tb *Toolbox) findPublishedBwebBundle(siteIDHex string) (*bstack.BwebSiteBundle, bool) {
	q := strings.ToLower(strings.TrimSpace(siteIDHex))
	for _, b := range tb.loadPublishedBwebBundles() {
		if strings.EqualFold(b.SiteIDHex, q) {
			return b, true
		}
	}
	return nil, false
}

func (tb *Toolbox) savePublishedBwebBundle(bundle *bstack.BwebSiteBundle) {
	if tb == nil || tb.mem == nil || tb.mem.DB() == nil || bundle == nil {
		return
	}
	tb.workflowMu.Lock()
	defer tb.workflowMu.Unlock()
	existing := tb.loadPublishedBwebBundles()
	byID := make(map[string]*bstack.BwebSiteBundle, len(existing)+1)
	for _, b := range existing {
		byID[strings.ToLower(b.SiteIDHex)] = b
	}
	byID[strings.ToLower(bundle.SiteIDHex)] = bundle
	list := make([]*bstack.BwebSiteBundle, 0, len(byID))
	for _, b := range byID {
		list = append(list, b)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].SiteIDHex < list[j].SiteIDHex })
	if raw, err := json.Marshal(list); err == nil {
		_ = tb.mem.DB().SetKV(bwebPublishedSitesKVKey, string(raw))
	}
}

// ExecPublishSite stages a Memory Repo's committed tree or a local static directory as verified
// BRC-167 CHIRP closures + `storerec.Entry` (`ste\x01`) in `bstore`, builds & signs `siterec.Site` (`bws\x01`),
// and registers `tm_bweb_<site>` on any co-hosted LightBSV overlay host.
func (tb *Toolbox) ExecPublishSite(ctx context.Context, in PublishSiteInput) (*PublishSiteOutput, error) {
	if tb.mem == nil || tb.mem.Chain() == nil {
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

	pubHex := tb.mem.Chain().IdentityPubHex()
	ownerPub, err := hex.DecodeString(pubHex)
	if err != nil || len(ownerPub) != 33 {
		return nil, errors.New("publishSite: invalid compressed node identity public key")
	}

	bucket := strings.TrimSpace(in.Bucket)
	if bucket == "" {
		if tb.hubNode != nil && tb.hubNode.DefaultBstoreBucket() != "" {
			bucket = tb.hubNode.DefaultBstoreBucket()
		} else {
			bucket = bstack.NewBstoreBucket("bweb")
		}
	}

	bundle, err := bstack.StageBwebSiteToBstore(ctx, tb.bstoreSiteObjects(), tb.mem.Chain().BRC100Wallet(), bstack.BwebPublishInput{
		Bucket:   bucket,
		OwnerPub: ownerPub,
		Hosts:    in.Hosts,
		Index:    in.Index,
		ErrorDoc: in.ErrorDoc,
		Files:    files,
	})
	if err != nil {
		return nil, err
	}
	tb.savePublishedBwebBundle(bundle)

	if tb.hubNode != nil {
		if siteID, ok := siterec.ParseSiteID(bundle.SiteIDHex); ok {
			_, _ = tb.hubNode.RegisterBwebSite(ctx, siteID)
		}
	}

	return &PublishSiteOutput{
		OK:          true,
		SiteID:      bundle.SiteIDHex,
		Topic:       bundle.Topic,
		BdnsTXT:     bundle.BdnsTXT,
		Bucket:      bundle.Bucket,
		BucketS3:    bundle.BucketS3Name,
		Hosts:       bundle.Hosts,
		Index:       bundle.Index,
		ObjectCount: len(bundle.Objects),
		TruthNote:   reasoning.TruthNote,
	}, nil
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
