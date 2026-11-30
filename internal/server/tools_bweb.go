package server

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lightwebinc/bweb/siterec"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// PublishSiteInput parameterizes `publishSite` (publishing a Nektar Memory or local static directory onto LightBSV `bweb`).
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

// PublishSiteOutput returns the published `bweb` site ID, overlay topic, `bdns` `_bweb` binding TXT, and served path.
type PublishSiteOutput struct {
	OK          bool     `json:"ok"`
	SiteID      string   `json:"siteId"`
	Topic       string   `json:"topic"`
	BdnsTXT     string   `json:"bdnsTxt"`
	Bucket      string   `json:"bucket"`
	Hosts       []string `json:"hosts"`
	Index       string   `json:"index"`
	ObjectCount int      `json:"objectCount"`
	ServePath   string   `json:"servePath"`
	TruthNote   string   `json:"truthNote"`
}

// BwebRegistry returns the Toolbox's shared LightBSV `bweb` origin & challenge registry.
func (tb *Toolbox) BwebRegistry() *bstack.BwebRegistry {
	tb.workflowMu.Lock()
	defer tb.workflowMu.Unlock()
	if tb.bwebReg == nil {
		var objs bstack.ObjectStore
		var kv bstack.BsecretKVStore
		if tb.mem != nil {
			objs = tb.mem.Objects()
			if tb.mem.DB() != nil {
				kv = tb.mem.DB()
			}
		}
		tb.bwebReg = bstack.NewBwebRegistry(objs, kv)
	}
	return tb.bwebReg
}

// ExecPublishSite stages a Memory Repo's committed tree or a local static directory into `bstore`,
// builds & signs a `siterec.Site` (`bws\x01`), registers `tm_bweb_<site>` on any embedded Hub,
// and mounts the site on `/bweb/<siteId>/`.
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

	bundle, err := tb.BwebRegistry().Publish(ctx, tb.mem.Chain().BRC100Wallet(), bstack.BwebPublishInput{
		Bucket:   in.Bucket,
		OwnerPub: ownerPub,
		Hosts:    in.Hosts,
		Index:    in.Index,
		ErrorDoc: in.ErrorDoc,
		Files:    files,
	})
	if err != nil {
		return nil, err
	}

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
		Hosts:       bundle.Hosts,
		Index:       bundle.Index,
		ObjectCount: len(bundle.Objects),
		ServePath:   "/bweb/" + bundle.SiteIDHex + "/",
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

func (tb *Toolbox) runBwebLoopbackCheck(ctx context.Context, siteHex, targetURL string, samples int) (map[string]any, error) {
	res, err := tb.BwebRegistry().RunChallenge(ctx, siteHex, targetURL, samples, 2500*time.Millisecond, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":       res.Pass(),
		"pass":     res.Pass(),
		"samples":  res.Samples,
		"passed":   res.Passed,
		"failures": res.Failures,
		"unread":   res.Unread,
	}, nil
}
