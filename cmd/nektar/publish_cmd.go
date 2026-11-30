package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"strings"

	"github.com/kryptokrates/nektar/internal/server"
)

func cmdPublish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ExitOnError)
	memFlag := fs.String("memory", "", "Nektar Memory name to publish onto LightBSV bweb")
	dirFlag := fs.String("dir", "", "Local static directory to publish onto LightBSV bweb")
	branchFlag := fs.String("branch", "", "Optional Memory branch")
	commitFlag := fs.String("commit", "", "Optional Memory commit ref")
	hostFlag := fs.String("host", "", "Comma-separated DNS hostnames the bweb site answers to (e.g. docs.example.com)")
	bucketFlag := fs.String("bucket", "", "Optional bstore bucket name (<name>_<10letters>)")
	indexFlag := fs.String("index", "index.html", "Index document filename")
	errorFlag := fs.String("error", "", "Optional 404 error document key")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netFlag := fs.String("network", "", "Network override")
	jsonOut := fs.Bool("json", false, "Emit raw JSON output")
	_ = fs.Parse(args)

	var hosts []string
	for _, h := range splitCSV(*hostFlag) {
		hosts = append(hosts, h)
	}
	in := server.PublishSiteInput{
		Memory:   strings.TrimSpace(*memFlag),
		Branch:   strings.TrimSpace(*branchFlag),
		Commit:   strings.TrimSpace(*commitFlag),
		Dir:      strings.TrimSpace(*dirFlag),
		Hosts:    hosts,
		Bucket:   strings.TrimSpace(*bucketFlag),
		Index:    strings.TrimSpace(*indexFlag),
		ErrorDoc: strings.TrimSpace(*errorFlag),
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
		if err == nil && val != nil {
			if raw, mErr := json.Marshal(val); mErr == nil {
				var parsed server.PublishSiteOutput
				if json.Unmarshal(raw, &parsed) == nil && parsed.OK {
					out = &parsed
				}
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
	fmt.Printf("✓ Published LightBSV bweb site (%d object(s))\n", out.ObjectCount)
	fmt.Printf("  siteId    : %s\n", out.SiteID)
	fmt.Printf("  topic     : %s\n", out.Topic)
	fmt.Printf("  bucket    : %s\n", out.Bucket)
	fmt.Printf("  hosts     : %s\n", strings.Join(out.Hosts, ", "))
	fmt.Printf("  bdns TXT  : _bweb TXT %q\n", out.BdnsTXT)
	fmt.Printf("  servePath : %s\n", out.ServePath)
	return nil
}
