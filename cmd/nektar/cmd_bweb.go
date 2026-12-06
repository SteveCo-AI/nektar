package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/server"
)

func cmdBweb(args []string) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printBwebUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "publish":
		return cmdPublish(rest)
	case "terms":
		return cmdBwebTerms(rest)
	case "advertise":
		return cmdBwebAdvertise(rest)
	case "race":
		return cmdBwebRace(rest)
	case "check":
		return cmdBwebCheck(rest, false)
	case "advertised":
		return cmdBwebCheck(rest, true)
	default:
		printBwebUsage()
		return fmt.Errorf("unknown bweb subcommand %q", sub)
	}
}

func printBwebUsage() {
	fmt.Println(`Usage: nektar ops bweb <subcommand> [flags]

Subcommands:
  publish     Publish a Memory tree or directory onto a verifiable bweb site
  terms       Mint & submit bwt\x01 hosting terms + honor-escrow output onto tm_bweb_<site>
  advertise   Mint & submit a bwa\x01 serving advertisement onto tm_bweb_<site>
  race        Challenge live bwa\x01 servers, emit bwo\x01 outcomes, settle storerec.Payouts & remit BRC-29
  check       Query loopback GET /v1/check?site=<64-hex>&addr=<ip>&port=<n>
  advertised  Query loopback GET /v1/advertised?site=<64-hex>`)
}

func cmdBwebTerms(args []string) error {
	fs := flag.NewFlagSet("bweb terms", flag.ExitOnError)
	siteFlag := fs.String("site", "", "64-hex bweb site ID")
	satsFlag := fs.Uint64("sats", 0, "Total hosting race reward in satoshis")
	tFlag := fs.Uint64("t", 1, "Minimum passing servers before settlement")
	kFlag := fs.Uint64("k", 1, "Maximum ranked servers paid")
	termFlag := fs.Duration("term", 24*time.Hour, "Hosting term duration (min 60s)")
	deadlineFlag := fs.Uint64("deadline", 144, "Reclaim deadline in blocks")
	checkCFlag := fs.Uint64("samples", 3, "Challenge sample count")
	firstByteFlag := fs.Uint64("first-byte-ms", 2000, "Max first-byte latency in ms")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netFlag := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	in := server.BwebTermsInput{
		SiteID:         strings.TrimSpace(*siteFlag),
		Satoshis:       *satsFlag,
		MinPassT:       *tFlag,
		PaidK:          *kFlag,
		TermSeconds:    uint64((*termFlag).Seconds()),
		DeadlineBlocks: *deadlineFlag,
		CheckC:         *checkCFlag,
		FirstByteMs:    *firstByteFlag,
	}
	liveDir := *dataDir
	if liveDir == "" {
		liveDir = defaultDataDirForNetwork(envOr("NEKTAR_NETWORK", "testnet"))
	}
	if info, ok := server.DetectLiveDaemon(liveDir); ok && info != nil {
		val, err := callLiveAPI(info, http.MethodPost, "/v1/bweb/terms", in)
		if err != nil {
			return err
		}
		return printJSON(val)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netFlag, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	out, err := tb.ExecBwebTerms(ctx, in)
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdBwebAdvertise(args []string) error {
	fs := flag.NewFlagSet("bweb advertise", flag.ExitOnError)
	siteFlag := fs.String("site", "", "64-hex bweb site ID")
	urlFlag := fs.String("url", "", "Origin URL serving the site (e.g. https://edge.example.com)")
	locFlag := fs.String("location", "FRA", "3-letter uppercase IATA metro code")
	countryFlag := fs.String("country", "DE", "2-letter uppercase ISO 3166-1 country code")
	subFlag := fs.String("subdivision", "", "Optional ISO 3166-2 subdivision (e.g. DE-HE)")
	ttlFlag := fs.Duration("ttl", 24*time.Hour, "Advertisement TTL")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netFlag := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	in := server.BwebAdvertiseInput{
		SiteID:      strings.TrimSpace(*siteFlag),
		URL:         strings.TrimSpace(*urlFlag),
		Location:    strings.TrimSpace(*locFlag),
		Country:     strings.TrimSpace(*countryFlag),
		Subdivision: strings.TrimSpace(*subFlag),
		TTLSeconds:  uint64((*ttlFlag).Seconds()),
	}
	liveDir := *dataDir
	if liveDir == "" {
		liveDir = defaultDataDirForNetwork(envOr("NEKTAR_NETWORK", "testnet"))
	}
	if info, ok := server.DetectLiveDaemon(liveDir); ok && info != nil {
		val, err := callLiveAPI(info, http.MethodPost, "/v1/bweb/advertise", in)
		if err != nil {
			return err
		}
		return printJSON(val)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netFlag, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	out, err := tb.ExecBwebAdvertise(ctx, in)
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdBwebRace(args []string) error {
	fs := flag.NewFlagSet("bweb race", flag.ExitOnError)
	siteFlag := fs.String("site", "", "64-hex bweb site ID")
	raceFlag := fs.String("race", "", "Optional specific terms txid to run")
	privFlag := fs.Bool("allow-private", false, "Allow challenging private/loopback addresses")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netFlag := fs.String("network", "", "Network override")
	_ = fs.Parse(args)

	in := server.BwebRaceInput{
		SiteID:       strings.TrimSpace(*siteFlag),
		RaceTxID:     strings.TrimSpace(*raceFlag),
		AllowPrivate: *privFlag,
	}
	liveDir := *dataDir
	if liveDir == "" {
		liveDir = defaultDataDirForNetwork(envOr("NEKTAR_NETWORK", "testnet"))
	}
	if info, ok := server.DetectLiveDaemon(liveDir); ok && info != nil {
		val, err := callLiveAPI(info, http.MethodPost, "/v1/bweb/race", in)
		if err != nil {
			return err
		}
		return printJSON(val)
	}
	ctx := context.Background()
	rt, err := openRuntime(ctx, *netFlag, *dataDir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	tb := server.NewToolbox(rt.mem, rt.mkt, nil, rt.disc, nil, "operator")
	out, err := tb.ExecBwebRace(ctx, in)
	if err != nil {
		return err
	}
	return printJSON(out)
}

func cmdBwebCheck(args []string, advertised bool) error {
	name := "bweb check"
	if advertised {
		name = "bweb advertised"
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	siteFlag := fs.String("site", "", "64-hex bweb site ID")
	addrFlag := fs.String("addr", "", "Comma-separated IP addresses (check only)")
	portFlag := fs.Int("port", 80, "Target port (check only)")
	freshFlag := fs.Bool("fresh", false, "Bypass verdict cache (fresh=1)")
	baseFlag := fs.String("checker", "", "Loopback checker base URL (default: running daemon)")
	dataDir := fs.String("data-dir", "", "Data directory override")
	_ = fs.Parse(args)

	site := strings.TrimSpace(*siteFlag)
	if site == "" {
		return errors.New("--site <64-hex> is required")
	}
	base := strings.TrimRight(strings.TrimSpace(*baseFlag), "/")
	token := ""
	if base == "" {
		liveDir := *dataDir
		if liveDir == "" {
			liveDir = defaultDataDirForNetwork(envOr("NEKTAR_NETWORK", "testnet"))
		}
		info, ok := server.DetectLiveDaemon(liveDir)
		if !ok || info == nil {
			return errors.New("no running Nektar daemon found; start with `nektar up` or pass --checker http://127.0.0.1:18420")
		}
		base = strings.TrimRight(info.URL, "/")
		token = info.AuthToken
		if token == "" {
			token = info.Token
		}
	}

	q := url.Values{}
	q.Set("site", site)
	if *freshFlag {
		q.Set("fresh", "1")
	}
	pathStr := "/v1/advertised"
	if !advertised {
		pathStr = "/v1/check"
		for _, ip := range splitCSV(*addrFlag) {
			q.Add("addr", ip)
		}
		q.Set("port", fmt.Sprintf("%d", *portFlag))
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+pathStr+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	fmt.Println(strings.TrimSpace(string(body)))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("checker returned HTTP %d", resp.StatusCode)
	}
	return nil
}
