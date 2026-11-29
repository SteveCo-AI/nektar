package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/semantic"
)

func configureRuntimeSemantic(ctx context.Context, mem *memory.Service, net, dir, dbPath string) {
	if semErr := mem.ConfigureSemantic(context.WithoutCancel(ctx), memory.SemanticConfig{
		Provider:          envOr("NEKTAR_EMBED_PROVIDER", semantic.ProviderModel2Vec),
		ModelName:         envOr("NEKTAR_EMBED_MODEL", semantic.DefaultModelName),
		ModelsDir:         filepath.Join(dir, "models"),
		CustomModelDir:    strings.TrimSpace(os.Getenv("NEKTAR_EMBED_MODEL_DIR")),
		BaseURL:           strings.TrimSpace(os.Getenv("NEKTAR_EMBED_BASE_URL")),
		APIKey:            strings.TrimSpace(os.Getenv("NEKTAR_EMBED_API_KEY")),
		AllowCloudPrivate: envOr("NEKTAR_EMBED_ALLOW_CLOUD_PRIVATE", "0") == "1",
		AutoDownload:      net != "memory" && dbPath != ":memory:",
		RerankMode:        envOr("NEKTAR_RECALL_RERANK", "auto"),
	}); semErr != nil {
		fmt.Fprintf(os.Stderr, "semantic search disabled (keyword recall remains active): %v\n", semErr)
	}
}

func cmdModels(args []string) error {
	sub := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		args = args[1:]
	}
	switch sub {
	case "status", "list":
		return cmdModelsStatus(args)
	case "pull", "download":
		return cmdModelsPull(args)
	default:
		return fmt.Errorf("unknown models subcommand %q (expected: status | list | pull [model])", sub)
	}
}

func cmdModelsStatus(args []string) error {
	fs := flag.NewFlagSet("models status", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory override")
	netFlag := fs.String("network", "", "network override")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := resolveModelsBaseDir(*dataDir, *netFlag)
	activeProvider := envOr("NEKTAR_EMBED_PROVIDER", semantic.ProviderModel2Vec)
	activeModel := envOr("NEKTAR_EMBED_MODEL", semantic.DefaultModelName)

	type modelRow struct {
		Name        string `json:"name"`
		PotionModel string `json:"potionModel"`
		Repo        string `json:"repo"`
		Dim         int    `json:"dim"`
		Cached      bool   `json:"cached"`
		Path        string `json:"path"`
		Active      bool   `json:"active"`
	}
	known := semantic.KnownModels()
	rows := make([]modelRow, 0, len(known))
	for _, m := range known {
		p, ok := semantic.IsModelCached(dir, m.Name)
		rows = append(rows, modelRow{
			Name:        m.Name,
			PotionModel: string(m.PotionModel),
			Repo:        m.Repo,
			Dim:         m.Dim,
			Cached:      ok,
			Path:        p,
			Active:      strings.EqualFold(m.Name, activeModel) || strings.EqualFold(string(m.PotionModel), activeModel),
		})
	}
	if *asJSON {
		b, _ := json.MarshalIndent(map[string]any{
			"provider":    activeProvider,
			"activeModel": activeModel,
			"modelsDir":   dir,
			"models":      rows,
		}, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	fmt.Printf("Semantic provider: %s (active model: %s)\nModels cache dir:  %s\n\n", activeProvider, activeModel, dir)
	for _, r := range rows {
		mark := " "
		if r.Active {
			mark = "*"
		}
		state := "not downloaded"
		if r.Cached {
			state = "cached & SHA-256 verified"
		}
		fmt.Printf(" %s %-26s (%-16s dim=%-3d)  %s\n", mark, r.Name, r.PotionModel, r.Dim, state)
	}
	return nil
}

func cmdModelsPull(args []string) error {
	fs := flag.NewFlagSet("models pull", flag.ContinueOnError)
	dataDir := fs.String("data", "", "data directory override")
	netFlag := fs.String("network", "", "network override")
	if err := fs.Parse(args); err != nil {
		return err
	}
	modelName := envOr("NEKTAR_EMBED_MODEL", semantic.DefaultModelName)
	if fs.NArg() > 0 {
		modelName = strings.TrimSpace(fs.Arg(0))
	}
	spec, ok := semantic.LookupModelSpec(modelName)
	if !ok {
		return fmt.Errorf("unknown Model2Vec model %q (run `nektar models list` to view pinned models)", modelName)
	}
	baseDir := resolveModelsBaseDir(*dataDir, *netFlag)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	fmt.Printf("Downloading and SHA-256 verifying %s (%s @ %s) into %s...\n",
		spec.Name, spec.Repo, spec.Revision[:10], semantic.ModelDir(baseDir, spec.Name))
	dir, err := semantic.EnsureModelDownloaded(ctx, baseDir, spec.Name, nil)
	if err != nil {
		return err
	}
	emb, err := semantic.LoadModel2Vec(ctx, baseDir, spec.Name)
	if err != nil {
		return err
	}
	defer func() { _ = emb.Close() }()
	fmt.Printf("Ready: %s (dim=%d, pure-Go go-potion SIMD) at %s\n", emb.ModelID(), emb.Dim(), dir)
	return nil
}

func resolveModelsBaseDir(dataDirOverride, networkOverride string) string {
	if custom := strings.TrimSpace(os.Getenv("NEKTAR_EMBED_MODEL_DIR")); custom != "" {
		return custom
	}
	dir := strings.TrimSpace(dataDirOverride)
	if dir == "" {
		net := strings.TrimSpace(networkOverride)
		if net == "" {
			net = envOr("NEKTAR_NETWORK", "testnet")
		}
		dir = defaultDataDirForNetwork(net)
	}
	return filepath.Join(dir, "models")
}
