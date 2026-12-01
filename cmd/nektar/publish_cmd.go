package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/server"
)

func cmdPublish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	siteFlag := fs.String("site", "", "Existing 64-hex bweb site ID to update to seq+1")
	memFlag := fs.String("memory", "", "Nektar Memory name to publish onto LightBSV bweb")
	dirFlag := fs.String("dir", "", "Local static directory to publish onto LightBSV bweb")
	branchFlag := fs.String("branch", "", "Optional Memory branch")
	commitFlag := fs.String("commit", "", "Optional Memory commit ref")
	hostFlag := fs.String("host", "", "Comma-separated DNS hostnames the bweb site answers to (e.g. docs.example.com)")
	bucketFlag := fs.String("bucket", "", "Optional bstore bucket name (<name>_<10letters>)")
	indexFlag := fs.String("index", "index.html", "Index document filename")
	errorFlag := fs.String("error", "", "Optional 404 error document key")
	piecesFlag := fs.Bool("pieces", false, "Also emit stp\\x01 piece carriers onto tm_bstoreblob_<bucket>")
	waitFlag := fs.Duration("wait", 0, "How long to wait for mined block confirmations (0 = network default)")
	noWaitFlag := fs.Bool("no-wait", false, "Return resumable pending status immediately without waiting for block confirmation")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netFlag := fs.String("network", "", "Network override")
	jsonOut := fs.Bool("json", false, "Emit raw JSON output")
	_ = fs.Parse(args)

	waitSeconds := 0
	if *noWaitFlag {
		waitSeconds = -1
	} else if *waitFlag > 0 {
		waitSeconds = int((*waitFlag + time.Second - 1) / time.Second)
	}
	in := server.PublishSiteInput{
		SiteID:        strings.TrimSpace(*siteFlag),
		Memory:        strings.TrimSpace(*memFlag),
		Branch:        strings.TrimSpace(*branchFlag),
		Commit:        strings.TrimSpace(*commitFlag),
		Dir:           strings.TrimSpace(*dirFlag),
		Hosts:         splitCSV(*hostFlag),
		Bucket:        strings.TrimSpace(*bucketFlag),
		Index:         strings.TrimSpace(*indexFlag),
		ErrorDoc:      strings.TrimSpace(*errorFlag),
		PublishPieces: *piecesFlag,
		WaitSeconds:   waitSeconds,
	}
	if in.Memory == "" && in.Dir == "" && fs.NArg() > 0 {
		in.Memory = strings.TrimSpace(fs.Arg(0))
	}

	var out *server.PublishSiteOutput
	liveDir := *dataDir
	if liveDir == "" {
		liveDir = defaultDataDirForNetwork(envOr("NEKTAR_NETWORK", "testnet"))
	}
	if info, ok := server.DetectLiveDaemon(liveDir); ok && info != nil {
		val, err := callLiveAPI(info, http.MethodPost, "/v1/bweb/publish", in)
		if err != nil {
			return err
		}
		if raw, mErr := json.Marshal(val); mErr == nil {
			var parsed server.PublishSiteOutput
			if json.Unmarshal(raw, &parsed) == nil && parsed.OK {
				out = &parsed
			}
		}
	}
	if out == nil {
		ctx := context.Background()
		rt, err := openRuntime(ctx, *netFlag, *dataDir, DefaultLocalPort)
		if err != nil {
			return err
		}
		defer rt.closeFn()
		tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
		res, err := tb.ExecPublishSite(ctx, in)
		if err != nil {
			return err
		}
		out = res
	}

	if *jsonOut {
		return printJSON(out)
	}
	if out.Status == "pending" {
		fmt.Printf("⏳ Broadcast on-chain bstore/bweb transactions (awaiting block confirmation; re-run with --site %s to advance)\n", out.SiteID)
	} else {
		fmt.Printf("✓ Published on-chain LightBSV bweb site (%d object(s), seq %d)\n", out.ObjectCount, out.Seq)
	}
	if out.SiteID != "" {
		fmt.Printf("  siteId     : %s\n", out.SiteID)
	}
	if out.SiteTxID != "" {
		fmt.Printf("  siteTxid   : %s\n", out.SiteTxID)
	}
	if out.Topic != "" {
		fmt.Printf("  topic      : %s\n", out.Topic)
	}
	fmt.Printf("  bucket     : %s (s3: %s)\n", out.Bucket, out.BucketS3)
	if out.BucketID != "" {
		fmt.Printf("  bucketId   : %s\n", out.BucketID)
	}
	if out.BucketTxID != "" {
		fmt.Printf("  bucketTxid : %s\n", out.BucketTxID)
	}
	fmt.Printf("  hosts      : %s\n", strings.Join(out.Hosts, ", "))
	if out.BdnsTXT != "" {
		fmt.Printf("  bdns TXT   : _bweb TXT %q\n", out.BdnsTXT)
	}
	return nil
}
