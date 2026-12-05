package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/sandbox"
)

type canaryHubResult struct {
	URL            string   `json:"url"`
	ReadyOK        bool     `json:"readyOk"`
	ManifestOK     bool     `json:"manifestOk"`
	LookupOK       bool     `json:"lookupOk"`
	TopicCount     int      `json:"topicCount"`
	LatencyMs      int64    `json:"latencyMs"`
	LookupP95Ms    int64    `json:"lookupP95Ms"`
	Errors         []string `json:"errors,omitempty"`
}

type canaryReport struct {
	OK           bool              `json:"ok"`
	CheckedAtUTC string            `json:"checkedAtUtc"`
	Hubs         []canaryHubResult `json:"hubs"`
	ParityOK     bool              `json:"parityOk"`
	ParityNote   string            `json:"parityNote,omitempty"`
}

func cmdCanary(args []string) error {
	fs := flag.NewFlagSet("canary", flag.ContinueOnError)
	hubsFlag := fs.String("hubs", "https://overlay.nektar.run,https://overlay2.nektar.run", "Comma-separated bare-origin Hub URLs to probe")
	probes := fs.Int("probes", 3, "Number of ls_nektar lookup probes per Hub for latency measurement")
	timeoutSec := fs.Int("timeout", 15, "Per-request HTTP timeout in seconds")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON report")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}

	var urls []string
	for part := range strings.SplitSeq(*hubsFlag, ",") {
		u := strings.TrimRight(strings.TrimSpace(part), "/")
		if u != "" {
			urls = append(urls, u)
		}
	}
	if len(urls) == 0 {
		return errors.New("canary: specify at least one Hub URL via --hubs")
	}

	client := core.SafeHTTPClient(core.SafeHTTPOpts{
		Timeout:      time.Duration(max(*timeoutSec, 2)) * time.Second,
		AllowPrivate: true,
	})
	rep := canaryReport{
		OK:           true,
		CheckedAtUTC: time.Now().UTC().Format(time.RFC3339),
		ParityOK:     true,
	}

	for _, base := range urls {
		res := probeCanaryHub(context.Background(), client, base, max(*probes, 1))
		if !res.ReadyOK || !res.ManifestOK || !res.LookupOK {
			rep.OK = false
		}
		rep.Hubs = append(rep.Hubs, res)
	}

	if len(rep.Hubs) >= 2 {
		baseTopics := rep.Hubs[0].TopicCount
		for _, h := range rep.Hubs[1:] {
			diff := baseTopics - h.TopicCount
			if diff < 0 {
				diff = -diff
			}
			if diff > 16 {
				rep.ParityOK = false
				rep.ParityNote = fmt.Sprintf("topic count divergence >16 between %s (%d) and %s (%d)",
					rep.Hubs[0].URL, baseTopics, h.URL, h.TopicCount)
			}
		}
	}

	if *asJSON {
		if err := printJSON(rep); err != nil {
			return err
		}
	} else {
		status := "PASS"
		if !rep.OK {
			status = "FAIL"
		}
		fmt.Printf("nektar canary [%s] %s (parity=%v)\n", status, rep.CheckedAtUTC, rep.ParityOK)
		for _, h := range rep.Hubs {
			fmt.Printf("  %-34s ready=%v manifest=%v lookup=%v topics=%d rtt=%dms p95=%dms\n",
				h.URL, h.ReadyOK, h.ManifestOK, h.LookupOK, h.TopicCount, h.LatencyMs, h.LookupP95Ms)
			for _, e := range h.Errors {
				fmt.Printf("    ! %s\n", e)
			}
		}
	}
	if !rep.OK {
		return errors.New("canary health check failed")
	}
	return nil
}

func probeCanaryHub(ctx context.Context, client *http.Client, base string, probes int) canaryHubResult {
	res := canaryHubResult{URL: base}
	t0 := time.Now()

	// 1. /readyz
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/readyz", nil); err == nil {
		resp, rErr := client.Do(req)
		if rErr != nil {
			res.Errors = append(res.Errors, "readyz: "+rErr.Error())
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				res.ReadyOK = true
			} else {
				res.Errors = append(res.Errors, fmt.Sprintf("readyz HTTP %d", resp.StatusCode))
			}
		}
	}
	res.LatencyMs = time.Since(t0).Milliseconds()

	// 2. /manifest.json & /listTopicManagers
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/manifest.json", nil); err == nil {
		resp, rErr := client.Do(req)
		if rErr != nil {
			res.Errors = append(res.Errors, "manifest: "+rErr.Error())
		} else {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
			_ = resp.Body.Close()
			var m map[string]any
			if resp.StatusCode == http.StatusOK && json.Unmarshal(raw, &m) == nil {
				res.ManifestOK = true
			} else {
				res.Errors = append(res.Errors, fmt.Sprintf("manifest HTTP %d", resp.StatusCode))
			}
		}
	}
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/listTopicManagers", nil); err == nil {
		resp, rErr := client.Do(req)
		if rErr == nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
			_ = resp.Body.Close()
			var m map[string]any
			if resp.StatusCode == http.StatusOK && json.Unmarshal(raw, &m) == nil {
				res.TopicCount = len(m)
			}
		}
	}

	// 3. BRC-24 POST /lookup against ls_nektar
	body := []byte(`{"service":"ls_nektar","query":{"kind":"offer","limit":5}}`)
	var latencies []int64
	okCount := 0
	for range probes {
		lt0 := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/lookup", bytes.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, rErr := client.Do(req)
		latencies = append(latencies, time.Since(lt0).Milliseconds())
		if rErr != nil {
			res.Errors = append(res.Errors, "lookup: "+rErr.Error())
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 512<<10))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			okCount++
		} else {
			res.Errors = append(res.Errors, fmt.Sprintf("lookup HTTP %d", resp.StatusCode))
		}
	}
	res.LookupOK = okCount == probes
	if len(latencies) > 0 {
		slices.Sort(latencies)
		p95Idx := min(int(float64(len(latencies)-1)*0.95), len(latencies)-1)
		res.LookupP95Ms = latencies[p95Idx]
	}
	return res
}

// cmdSeed commits the official Day-1 starter Capsules (0-5 sats) and Mode-2 hosted WASM Boxes
// (including the 0-sat free trial `hello-schema-validator`) onto the local node.
func cmdSeed(args []string) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	autoAnchor := fs.Bool("anchor", false, "Anchor seeded starter Memories on-chain immediately")
	netFlag := fs.String("network", "", "Network override")
	dataDirFlag := fs.String("data-dir", "", "Data directory override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}

	ctx := context.Background()
	rt, err := openRuntime(ctx, *netFlag, *dataDirFlag, "")
	if err != nil {
		return err
	}
	defer rt.closeFn()

	res, err := rt.mem.SeedDay1Pack(ctx, *autoAnchor)
	if err != nil {
		return err
	}
	for _, box := range sandbox.OfficialDay1SeedBoxes() {
		if _, pErr := rt.mem.PublishTEESkill(ctx, memoryPublishSeedBoxInput(box)); pErr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("box %s: %v", box.Name, pErr))
			continue
		}
		res.SeededBoxes = append(res.SeededBoxes, box.Name)
	}
	if *asJSON {
		return printJSON(res)
	}
	fmt.Printf("Seeded %d Day-1 Memories and %d Day-1 WASM Boxes\n", len(res.SeededMemories), len(res.SeededBoxes))
	for _, m := range res.SeededMemories {
		fmt.Printf("  memory: %s\n", m)
	}
	for _, b := range res.SeededBoxes {
		fmt.Printf("  box   : %s\n", b)
	}
	return nil
}
