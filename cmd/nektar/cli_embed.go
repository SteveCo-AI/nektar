package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/vector"
)

// cmdEmbed manages neural semantic embeddings (auto-detected local Ollama/LM Studio/llama.cpp
// preferring bge-m3 -> nomic-embed-text, or remote OpenAI/Gemini/Voyage/Jina presets).
func cmdEmbed(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printEmbedUsage()
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "status":
		return cmdEmbedStatus(rest)
	case "setup", "init":
		return cmdEmbedSetup(rest)
	case "set", "config":
		return cmdEmbedSet(rest)
	case "reindex", "backfill":
		return cmdEmbedReindex(rest)
	case "test", "bench":
		return cmdEmbedTest(rest)
	case "disable", "off":
		return cmdEmbedSet(append([]string{"-provider", "disabled"}, rest...))
	default:
		return fmt.Errorf("unknown embed subcommand %q (use status | setup | set | reindex | test | disable)", sub)
	}
}

func printEmbedUsage() {
	fmt.Println(`nektar mem embed — Multilingual neural semantic embeddings (local-first, private-safe)

Usage:
  nektar mem embed status  [-json]
  nektar mem embed setup   [--model bge-m3|nomic-embed-text] [--fast] [--provider ...] [--url ...] [--api-key ...]
  nektar mem embed set     -provider <auto|ollama|lmstudio|llamacpp|openai|gemini|voyage|jina|custom|hash|disabled> [options]
  nektar mem embed reindex [--wait] [--prune] [-json]
  nektar mem embed test    "<text A>" "<text B>" [-json]

Privacy model:
  - Local engines (Ollama :11434, LM Studio :1234, llama.cpp :8080) embed BOTH public and private
    memories automatically, sealing private vectors at rest in SQLite with AES-256-GCM (VE\x01\x00).
  - Remote cloud APIs (OpenAI/Gemini/Voyage/Jina) NEVER receive private memory plaintext unless
    --allow-remote-private is explicitly set.`)
}

func cmdEmbedStatus(args []string) error {
	fs := flag.NewFlagSet("embed status", flag.ExitOnError)
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok && info != nil {
		if out, err := callLiveAPI(info, http.MethodGet, "/v1/embeddings/status", nil); err == nil {
			if *asJSON {
				return printJSON(out)
			}
			printEmbedStatusHuman(out)
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ae := vector.NewAdaptiveEmbedder(ctx, "", nil)
	st := ae.Status()
	if *asJSON {
		return printJSON(st)
	}
	b, _ := json.Marshal(st)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	printEmbedStatusHuman(m)
	return nil
}

func printEmbedStatusHuman(raw any) {
	b, _ := json.Marshal(raw)
	var st struct {
		ConfiguredProvider string                  `json:"configuredProvider"`
		Active             bool                    `json:"active"`
		Mode               string                  `json:"mode"`
		Provider           string                  `json:"provider"`
		Model              string                  `json:"model"`
		ModelID            string                  `json:"modelId"`
		BaseURL            string                  `json:"baseUrl"`
		Dims               int                     `json:"dims"`
		IsLocal            bool                    `json:"isLocal"`
		PrivateSafe        bool                    `json:"privateSafe"`
		AllowRemotePrivate bool                    `json:"allowRemotePrivate"`
		CircuitState       string                  `json:"circuitState"`
		LastError          string                  `json:"lastError"`
		Source             string                  `json:"source"`
		EmbeddedFragments  int                     `json:"embeddedFragments"`
		EligibleFragments  int                     `json:"eligibleFragments"`
		PrivateFragments   int                     `json:"privateFragments"`
		CoveragePct        int                     `json:"coveragePct"`
		DetectedEngines    []vector.DetectedEngine `json:"detectedEngines"`
		Backfill           struct {
			Running      bool `json:"running"`
			IndexedCount int  `json:"indexedCount"`
		} `json:"backfill"`
	}
	_ = json.Unmarshal(b, &st)

	if st.Active {
		privLabel := "public-only (private memories never leave host)"
		if st.PrivateSafe {
			privLabel = "private-safe (local, VE\\x01\\x00 AES-GCM at rest)"
		} else if st.AllowRemotePrivate {
			privLabel = "remote + private opted-in"
		}
		fmt.Printf("Semantic Embeddings : ACTIVE [%s] %s (%s)\n", st.Mode, st.Model, st.Provider)
		if st.BaseURL != "" {
			fmt.Printf("  Endpoint          : %s (source=%s · circuit=%s)\n", st.BaseURL, st.Source, st.CircuitState)
		}
		if st.Dims > 0 {
			fmt.Printf("  Dimensions        : %d (int8 quantized -> %d B/fragment)\n", st.Dims, st.Dims+10)
		}
		fmt.Printf("  Privacy           : %s\n", privLabel)
	} else {
		fmt.Printf("Semantic Embeddings : BM25+Graph only (configured=%s · mode=%s)\n", st.ConfiguredProvider, st.Mode)
		fmt.Println("  Tip               : Run `nektar mem embed setup` to enable multilingual bge-m3 (local Ollama) or a cloud API.")
	}
	if st.EligibleFragments > 0 || st.EmbeddedFragments > 0 {
		bf := ""
		if st.Backfill.Running {
			bf = fmt.Sprintf(" (backfilling... +%d)", st.Backfill.IndexedCount)
		}
		fmt.Printf("  Coverage          : %d / %d eligible fragments (%d%% · private=%d)%s\n",
			st.EmbeddedFragments, st.EligibleFragments, st.CoveragePct, st.PrivateFragments, bf)
	}
	if st.LastError != "" {
		fmt.Printf("  Last Error        : %s\n", st.LastError)
	}
	if len(st.DetectedEngines) > 0 {
		fmt.Println("  Detected Engines  :")
		for _, eng := range st.DetectedEngines {
			best := eng.BestModel
			if best == "" {
				best = "(no embedding model installed — run `nektar mem embed setup`)"
			}
			fmt.Printf("    - %-9s %s -> %s\n", eng.Provider, eng.BaseURL, best)
		}
	}
}

func cmdEmbedSetup(args []string) error {
	fs := flag.NewFlagSet("embed setup", flag.ExitOnError)
	provider := fs.String("provider", "", "Provider: ollama | lmstudio | llamacpp | openai | gemini | voyage | jina | custom")
	model := fs.String("model", "", "Embedding model (default bge-m3 on Ollama, or nomic-embed-text with --fast)")
	fast := fs.Bool("fast", false, "Prefer smaller/faster nomic-embed-text (~274 MB) over bge-m3 (~1.2 GB) on Ollama")
	baseURL := fs.String("url", "", "Custom base URL override")
	apiKey := fs.String("api-key", "", "API key for remote provider")
	apiKeyRef := fs.String("api-key-ref", "", "Secret reference (e.g. bsecret://embed/api-key or env:OPENAI_API_KEY)")
	allowRemotePriv := fs.Bool("allow-remote-private", false, "Explicitly permit sending private fragments to a remote API")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	prov := strings.ToLower(strings.TrimSpace(*provider))
	chosenModel := strings.TrimSpace(*model)
	chosenURL := strings.TrimSpace(*baseURL)

	if prov == "" || prov == "ollama" {
		engines := vector.DetectLocalEngines(ctx)
		var ollamaEng *vector.DetectedEngine
		var anyReady *vector.DetectedEngine
		for i := range engines {
			if engines[i].Provider == "ollama" {
				ollamaEng = &engines[i]
			}
			if anyReady == nil && engines[i].BestModel != "" {
				anyReady = &engines[i]
			}
		}
		if ollamaEng != nil {
			prov = "ollama"
			if chosenURL == "" {
				chosenURL = ollamaEng.BaseURL
			}
			if chosenModel == "" {
				if *fast {
					chosenModel = "nomic-embed-text"
				} else if ollamaEng.BestModel != "" {
					chosenModel = ollamaEng.BestModel
				} else {
					chosenModel = "bge-m3"
				}
			}
			alreadyInstalled := false
			for _, m := range ollamaEng.Models {
				if strings.EqualFold(m, chosenModel) || strings.HasPrefix(strings.ToLower(m), strings.ToLower(chosenModel)+":") {
					alreadyInstalled = true
					chosenModel = m
					break
				}
			}
			if !alreadyInstalled {
				if !*asJSON {
					fmt.Printf("Pulling %s into local Ollama (%s)...\n", chosenModel, chosenURL)
				}
				lastPct := -1
				err := vector.PullOllamaModel(ctx, chosenURL, chosenModel, func(ev vector.PullProgress) {
					if *asJSON {
						return
					}
					if ev.Total > 0 {
						pct := int((ev.Completed * 100) / ev.Total)
						if pct/10 != lastPct/10 {
							lastPct = pct
							fmt.Printf("  %s: %d%%\n", ev.Status, pct)
						}
					} else if ev.Status != "" && lastPct < 0 {
						fmt.Printf("  %s\n", ev.Status)
					}
				})
				if err != nil {
					return fmt.Errorf("pull %s from Ollama: %w", chosenModel, err)
				}
				if !*asJSON {
					fmt.Printf("✓ Pulled %s\n", chosenModel)
				}
			}
		} else if anyReady != nil && prov == "" {
			prov = anyReady.Provider
			chosenURL = anyReady.BaseURL
			if chosenModel == "" {
				chosenModel = anyReady.BestModel
			}
		} else if prov == "" {
			return errors.New("no local Ollama/LM Studio/llama.cpp engine detected.\n  Option 1 (Local Private-Safe): install Ollama (https://ollama.com) then run `nektar mem embed setup`\n  Option 2 (Cloud API): `nektar mem embed setup --provider openai --api-key sk-...` (or gemini|voyage|jina)")
		}
	}

	cfg := vector.EmbedConfig{
		Provider:           prov,
		BaseURL:            chosenURL,
		Model:              chosenModel,
		APIKey:             strings.TrimSpace(*apiKey),
		APIKeyRef:          strings.TrimSpace(*apiKeyRef),
		AllowRemotePrivate: *allowRemotePriv,
	}
	return applyAndPersistEmbedConfig(ctx, cfg, *dataDir, *netName, *asJSON)
}

func cmdEmbedSet(args []string) error {
	fs := flag.NewFlagSet("embed set", flag.ExitOnError)
	provider := fs.String("provider", "auto", "Provider: auto|ollama|lmstudio|llamacpp|openai|gemini|voyage|jina|custom|hash|disabled")
	model := fs.String("model", "", "Embedding model name")
	baseURL := fs.String("url", "", "Embedding server base URL")
	apiKey := fs.String("api-key", "", "API key (stored with 0600 perms unless -api-key-ref is used)")
	apiKeyRef := fs.String("api-key-ref", "", "Secret reference (bsecret://embed/api-key or env:OPENAI_API_KEY)")
	dims := fs.Int("dims", 0, "Optional vector dimensions override")
	allowRemotePriv := fs.Bool("allow-remote-private", false, "Allow sending private memories to remote API")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	cfg := vector.EmbedConfig{
		Provider:           strings.ToLower(strings.TrimSpace(*provider)),
		BaseURL:            strings.TrimSpace(*baseURL),
		Model:              strings.TrimSpace(*model),
		APIKey:             strings.TrimSpace(*apiKey),
		APIKeyRef:          strings.TrimSpace(*apiKeyRef),
		Dims:               *dims,
		AllowRemotePrivate: *allowRemotePriv,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return applyAndPersistEmbedConfig(ctx, cfg, *dataDir, *netName, *asJSON)
}

func applyAndPersistEmbedConfig(ctx context.Context, cfg vector.EmbedConfig, dataDir, netName string, asJSON bool) error {
	if err := vector.WriteEmbedConfig("", cfg); err != nil {
		return err
	}
	if info, ok := detectDaemon(dataDir, netName); ok && info != nil {
		out, err := callLiveAPI(info, http.MethodPost, "/v1/embeddings/config", cfg)
		if err != nil {
			return fmt.Errorf("saved %s, but live daemon reload failed: %w", vector.EmbedConfigPath(""), err)
		}
		if asJSON {
			return printJSON(out)
		}
		fmt.Printf("✓ Saved %s and hot-reloaded daemon (background backfill started).\n", vector.EmbedConfigPath(""))
		printEmbedStatusHuman(out)
		return nil
	}
	ae := vector.NewAdaptiveEmbedder(ctx, "", nil)
	st := ae.Status()
	if asJSON {
		return printJSON(map[string]any{"configPath": vector.EmbedConfigPath(""), "status": st})
	}
	fmt.Printf("✓ Saved %s (daemon not running; will auto-activate & backfill on `nektar up`).\n", vector.EmbedConfigPath(""))
	printEmbedStatusHuman(st)
	return nil
}

func cmdEmbedReindex(args []string) error {
	fs := flag.NewFlagSet("embed reindex", flag.ExitOnError)
	waitFlag := fs.Bool("wait", true, "Wait for backfill pass to finish")
	pruneFlag := fs.Bool("prune", false, "Prune stored embeddings belonging to older models")
	dataDir := fs.String("data-dir", "", "Data directory override")
	netName := fs.String("network", "", "Network override")
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	if _, err := parseInterspersedFlags(fs, args); err != nil {
		return err
	}
	if info, ok := detectDaemon(*dataDir, *netName); ok && info != nil {
		out, err := callLiveAPI(info, http.MethodPost, "/v1/embeddings/reindex", map[string]any{
			"wait":  *waitFlag,
			"prune": *pruneFlag,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(out)
		}
		m, _ := out.(map[string]any)
		fmt.Printf("✓ Embedding reindex complete: model=%v indexed=%v coverage=%v/%v pruned=%v\n",
			m["modelId"], m["indexed"], m["embeddedTotal"], m["eligibleTotal"], m["prunedRows"])
		return nil
	}

	// Offline fallback: open the local SQLite Memory runtime directly and run backfill synchronously.
	dir := resolveMemoryDataDir(*dataDir, *netName)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	rt, err := openRuntime(ctx, *netName, dir, DefaultLocalPort)
	if err != nil {
		return err
	}
	defer rt.closeFn()
	attachOfflineCLIEmbedder(rt)
	rep, err := rt.mem.TriggerEmbeddingBackfill(ctx, true, *pruneFlag)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(rep)
	}
	fmt.Printf("✓ Embedding reindex complete (offline): model=%s indexed=%d coverage=%d/%d pruned=%d\n",
		rep.ModelID, rep.Indexed, rep.EmbeddedTotal, rep.EligibleTotal, rep.PrunedRows)
	return nil
}

// attachOfflineCLIEmbedder wires ~/.nektar/embed.json / env / local loopback Ollama into
// one-shot offline CLI commands (recall, embed reindex) so offline semantic recall matches daemon mode.
func attachOfflineCLIEmbedder(rt *runtimeBundle) {
	if rt == nil || rt.mem == nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	ae := vector.NewAdaptiveEmbedder(probeCtx, "", buildDaemonSecretResolver(rt))
	if ae.Status().Active {
		rt.mem.SetHybridEmbedder(ae)
	}
}

func cmdEmbedTest(args []string) error {
	fs := flag.NewFlagSet("embed test", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Machine-readable JSON output")
	pos, err := parseInterspersedFlags(fs, args)
	if err != nil {
		return err
	}
	textA := "Meine Kfz-Police läuft bis Dezember"
	textB := "Autoversicherung Vertragsende"
	if len(pos) >= 2 {
		textA = pos[0]
		textB = pos[1]
	} else if len(pos) == 1 {
		textA = pos[0]
		textB = pos[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ae := vector.NewAdaptiveEmbedder(ctx, "", nil)
	st := ae.Status()
	if !st.Active {
		return errors.New("no active embedding provider found (run `nektar mem embed setup` first)")
	}
	t0 := time.Now()
	docVecs, err := vector.EmbedWithKind(ctx, ae, vector.KindDocument, []string{textA})
	if err != nil {
		return err
	}
	qVecs, err := vector.EmbedWithKind(ctx, ae, vector.KindQuery, []string{textB})
	if err != nil {
		return err
	}
	elapsedMs := float64(time.Since(t0).Microseconds()) / 1000.0
	sim := cosineFloat32(docVecs[0], qVecs[0])
	res := map[string]any{
		"modelId":    ae.ModelID(),
		"provider":   st.Provider,
		"dims":       len(docVecs[0]),
		"isLocal":    st.IsLocal,
		"textA":      textA,
		"textB":      textB,
		"cosine":     math.Round(sim*10000) / 10000,
		"elapsedMs":  math.Round(elapsedMs*10) / 10,
	}
	if *asJSON {
		return printJSON(res)
	}
	fmt.Printf("Model   : %s (%s · %d dims · local=%v)\n", ae.ModelID(), st.Provider, len(docVecs[0]), st.IsLocal)
	fmt.Printf("Text A  : %q\n", textA)
	fmt.Printf("Text B  : %q\n", textB)
	fmt.Printf("Cosine  : %.4f (%.1f ms)\n", sim, elapsedMs)
	return nil
}

func cosineFloat32(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}

// buildDaemonSecretResolver resolves `bsecret://...` URIs using the daemon's local BRC-100 wallet & DB.
func buildDaemonSecretResolver(rt *runtimeBundle) vector.SecretResolver {
	return func(ctx context.Context, ref string) (string, error) {
		if rt == nil || rt.mem == nil || rt.mem.DB() == nil || rt.mem.Chain() == nil || rt.mem.Chain().BRC100Wallet() == nil {
			return "", errors.New("bsecret vault unavailable")
		}
		raw, err := bstack.ResolveBsecretURI(ctx, rt.mem.DB(), rt.mem.Chain().BRC100Wallet(), core.SafeHTTPClient(core.SafeHTTPOpts{Timeout: 5 * time.Second}), ref)
		return strings.TrimSpace(string(raw)), err
	}
}

// quickSemanticSummaryLine returns a fast (<400ms) one-line summary for `nektar init` / `nektar up`.
func quickSemanticSummaryLine() string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	ae := vector.NewAdaptiveEmbedder(ctx, "", nil)
	st := ae.Status()
	if st.Active {
		scope := "local, private-safe"
		if !st.IsLocal {
			scope = "remote, public-only"
		}
		return fmt.Sprintf("%s (%s)", st.Model, scope)
	}
	return "BM25+Graph (run `nektar mem embed setup` to enable multilingual bge-m3)"
}
