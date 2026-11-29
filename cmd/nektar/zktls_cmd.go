package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strings"

	"github.com/kryptokrates/nektar/internal/memory"
)

func cmdAttestURL(args []string) error {
	fs := flag.NewFlagSet("attest-url", flag.ContinueOnError)
	hubURL := fs.String("hub", envOr("NEKTAR_ZKTLS_HUB", "https://nektar.run/hub"), "LightBSV Hub URL providing /v1/zktls/proxy")
	shard := fs.String("shard", "attested", "target Memory Repo shard")
	headerFlag := fs.String("header", "", "optional private HTTP header (e.g. 'Authorization: Bearer ...', redacted in ZK)")
	publicFlag := fs.Bool("public", false, "commit fragment without CLKA encryption")
	netFlag := fs.String("network", "", "network override")
	dataDirFlag := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() < 1 || strings.TrimSpace(fs.Arg(0)) == "" {
		return errors.New("usage: nektar attest-url [--hub URL] [--shard attested] [--header 'Key: Val'] <https://...>")
	}
	headers := map[string]string{}
	if h := strings.TrimSpace(*headerFlag); h != "" {
		if kv := strings.SplitN(h, ":", 2); len(kv) == 2 {
			headers[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		}
	}
	rt, err := openRuntime(context.Background(), *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	res, err := rt.mem.AttestWebOrigin(context.Background(), memory.AttestWebOriginInput{
		HubURL:    *hubURL,
		TargetURL: strings.TrimSpace(fs.Arg(0)),
		Headers:   headers,
		Shard:     *shard,
		Public:    *publicFlag,
	})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}
