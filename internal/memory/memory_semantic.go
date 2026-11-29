package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/jev"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/semantic"
	"github.com/kryptokrates/nektar/internal/store"
)

const (
	// MinSemanticScore floors cosine similarity so unrelated / zero-vector queries return 0 false-positive hits.
	MinSemanticScore          = float32(0.25)
	defaultRerankTimeout      = 1500 * time.Millisecond
	semanticBackfillBatchSize = 64
)

// SemanticConfig configures Nektar's pure-Go local hybrid semantic search subsystem.
type SemanticConfig struct {
	Provider          string            // "model2vec" (default) | "openai_compat" | "off"
	ModelName         string            // e.g. "potion-base-8M" (default), "potion-retrieval-32M", "potion-code-16M-v2"
	ModelsDir         string            // local cache dir (typically <dataDir>/models)
	CustomModelDir    string            // optional air-gapped NEKTAR_EMBED_MODEL_DIR override
	Embedder          semantic.Embedder // optional pre-constructed embedder (tests / custom injection)
	BaseURL           string            // optional openai_compat /v1/embeddings endpoint
	APIKey            string            // optional openai_compat Bearer token
	AllowCloudPrivate bool              // fail-closed default false: blocks CLKA private text on non-loopback endpoints
	AutoDownload      bool              // true on live daemon boot to lazily fetch & SHA-256 verify Model2Vec weights
	RerankMode        string            // "auto" (default) | "off"
	RerankModelName   string            // pure-Go rembed Stage-2 model (default "all-MiniLM-L6-v2")
	RerankCustomDir   string            // optional air-gapped local rembed directory
	Reranker          semantic.Reranker // optional pre-constructed reranker (tests / custom injection)
}

// SemanticStatus reports live hybrid search health for `nektar doctor` and `nektar models status`.
type SemanticStatus struct {
	Enabled         bool   `json:"enabled"`
	Provider        string `json:"provider"`
	ModelID         string `json:"modelId,omitempty"`
	ModelName       string `json:"modelName,omitempty"`
	Dim             int    `json:"dim,omitempty"`
	Ready           bool   `json:"ready"`
	Downloading     bool   `json:"downloading,omitempty"`
	LastError       string `json:"lastError,omitempty"`
	IndexedVectors  int    `json:"indexedVectors"`
	EligibleTotal   int    `json:"eligibleTotal"`
	InMemoryVectors int    `json:"inMemoryVectors"`
	AllowsPrivate   bool   `json:"allowsPrivate"`
	RerankMode      string `json:"rerankMode"`
	RerankHealthy   bool   `json:"rerankHealthy"`
}

type semanticRuntime struct {
	svc        *Service
	cfg        SemanticConfig
	index      semantic.VectorIndex
	rerankMode string

	mu            sync.RWMutex
	embedder      semantic.Embedder
	reranker      *semantic.KevReranker
	rembedRerank  *semantic.RembedReranker
	customRerank  semantic.Reranker
	downloading   bool
	lastErr       string

	pokeCh    chan struct{}
	idleMu    sync.Mutex
	idleCond  *sync.Cond
	busyCount int64
	pending   atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newSemanticRuntime(svc *Service, jevEval jev.Evaluator) *semanticRuntime {
	sr := &semanticRuntime{
		svc:        svc,
		index:      semantic.NewHNSWIndex(),
		rerankMode: "auto",
		pokeCh:     make(chan struct{}, 1),
	}
	sr.idleCond = sync.NewCond(&sr.idleMu)
	if jevEval != nil {
		sr.reranker = semantic.NewKevReranker(jevEval, "")
	}
	return sr
}

// ConfigureSemantic initializes and starts the always-background semantic indexer and optional Model2Vec lazy download.
func (s *Service) ConfigureSemantic(parentCtx context.Context, cfg SemanticConfig) error {
	if s == nil {
		return errors.New("memory: nil service")
	}
	if parentCtx == nil {
		return errors.New("memory: nil context")
	}

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		provider = semantic.ProviderModel2Vec
	}
	cfg.Provider = provider
	if strings.TrimSpace(cfg.ModelName) == "" {
		cfg.ModelName = semantic.DefaultModelName
	}
	rerankMode := strings.ToLower(strings.TrimSpace(cfg.RerankMode))
	if rerankMode == "" {
		rerankMode = "auto"
	}
	cfg.RerankMode = rerankMode

	s.semMu.Lock()
	if s.sem != nil {
		prev := s.sem
		s.semMu.Unlock()
		prev.stop()
		s.semMu.Lock()
	}
	sr := newSemanticRuntime(s, s.JevEvaluator())
	sr.cfg = cfg
	sr.rerankMode = rerankMode
	sr.ctx, sr.cancel = context.WithCancel(parentCtx)
	s.sem = sr
	s.semMu.Unlock()

	if provider == semantic.ProviderOff {
		return nil
	}

	if err := sr.initEmbedder(parentCtx); err != nil {
		sr.setLastErr(err.Error())
		return err
	}
	sr.initRembedReranker(parentCtx)
	sr.startWorker()
	return nil
}

// SemanticStatus returns a point-in-time health snapshot of the semantic search subsystem.
func (s *Service) SemanticStatus(ctx context.Context) SemanticStatus {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()

	if sr == nil {
		return SemanticStatus{Enabled: false, Provider: semantic.ProviderOff, RerankMode: "off"}
	}
	sr.mu.RLock()
	emb := sr.embedder
	reranker := sr.effectiveRerankerLocked()
	downloading := sr.downloading
	lastErr := sr.lastErr
	cfg := sr.cfg
	rerankMode := sr.rerankMode
	sr.mu.RUnlock()

	st := SemanticStatus{
		Enabled:         cfg.Provider != semantic.ProviderOff,
		Provider:        cfg.Provider,
		ModelName:       cfg.ModelName,
		Downloading:     downloading,
		LastError:       lastErr,
		InMemoryVectors: sr.index.Len(),
		RerankMode:      rerankMode,
	}
	s.populateSemanticVectorCounts(&st, emb)
	if rerankMode != "off" && reranker != nil && ctx != nil {
		st.RerankHealthy = reranker.IsHealthy(ctx)
	}
	return st
}

func (s *Service) populateSemanticVectorCounts(st *SemanticStatus, emb semantic.Embedder) {
	if emb != nil {
		st.Ready = true
		st.ModelID = emb.ModelID()
		st.Dim = emb.Dim()
		st.AllowsPrivate = emb.AllowsPrivate()
		if s.db == nil {
			return
		}
		if idx, tot, err := s.db.CountVectorStats(emb.ModelID(), emb.AllowsPrivate()); err == nil {
			st.IndexedVectors = idx
			st.EligibleTotal = tot
		}
		return
	}
	if s.db != nil {
		if _, tot, err := s.db.CountVectorStats("", true); err == nil {
			st.EligibleTotal = tot
		}
	}
}

// WaitSemanticIdle blocks until all pending background semantic indexing work finishes or ctx is canceled.
// Intended for deterministic tests and CLI commands that want fresh vectors before returning.
func (s *Service) WaitSemanticIdle(ctx context.Context) error {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil {
		return nil
	}
	sr.poke()
	return sr.waitIdle(ctx)
}

func (s *Service) closeSemantic() {
	s.semMu.Lock()
	sr := s.sem
	s.sem = nil
	s.semMu.Unlock()
	if sr != nil {
		sr.stop()
	}
}

func (s *Service) updateSemanticJevEvaluator(eval jev.Evaluator) {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil {
		return
	}
	sr.mu.Lock()
	if eval != nil {
		sr.reranker = semantic.NewKevReranker(eval, "")
	} else {
		sr.reranker = nil
	}
	sr.mu.Unlock()
}

func (s *Service) evictSemanticVector(shard string, seq int64) {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr != nil {
		if sr.index != nil {
			sr.index.Delete(shard, seq)
		}
		sr.mu.RLock()
		rr := sr.rembedRerank
		sr.mu.RUnlock()
		if rr != nil {
			rr.Evict(shard, seq)
		}
	}
}

func (sr *semanticRuntime) setLastErr(msg string) {
	sr.mu.Lock()
	sr.lastErr = msg
	sr.mu.Unlock()
}

func (sr *semanticRuntime) setEmbedder(emb semantic.Embedder) {
	sr.mu.Lock()
	prev := sr.embedder
	sr.embedder = emb
	sr.downloading = false
	sr.lastErr = ""
	sr.mu.Unlock()

	if prev != nil && prev != emb {
		if cl, ok := prev.(io.Closer); ok {
			_ = cl.Close()
		}
	}
	sr.index.Clear()
	if emb != nil {
		sr.hydrateFromDB(sr.ctx, emb)
		sr.poke()
	}
}

func (sr *semanticRuntime) getEmbedder() semantic.Embedder {
	sr.mu.RLock()
	emb := sr.embedder
	sr.mu.RUnlock()
	return emb
}

func (sr *semanticRuntime) initEmbedder(ctx context.Context) error {
	if sr.cfg.Embedder != nil {
		sr.setEmbedder(sr.cfg.Embedder)
		return nil
	}
	switch sr.cfg.Provider {
	case semantic.ProviderOpenAICompat:
		netName := ""
		if sr.svc.port != nil {
			netName = sr.svc.port.Network()
		}
		emb, err := semantic.NewOpenAICompatEmbedder(semantic.OpenAICompatConfig{
			BaseURL:           sr.cfg.BaseURL,
			Model:             sr.cfg.ModelName,
			APIKey:            sr.cfg.APIKey,
			Network:           netName,
			AllowCloudPrivate: sr.cfg.AllowCloudPrivate,
		})
		if err != nil {
			return err
		}
		sr.setEmbedder(emb)
		return nil
	case semantic.ProviderModel2Vec:
		return sr.initModel2Vec(ctx)
	default:
		return fmt.Errorf("memory: unsupported NEKTAR_EMBED_PROVIDER %q", sr.cfg.Provider)
	}
}

func (sr *semanticRuntime) initModel2Vec(ctx context.Context) error {
	// 1. Air-gapped custom local directory override.
	if customDir := strings.TrimSpace(sr.cfg.CustomModelDir); customDir != "" {
		emb, err := semantic.LoadModel2VecFromCustomDir(ctx, customDir, sr.cfg.ModelName)
		if err != nil {
			return err
		}
		sr.setEmbedder(emb)
		return nil
	}
	modelsDir := strings.TrimSpace(sr.cfg.ModelsDir)
	if modelsDir == "" {
		return nil
	}
	// 2. Fast synchronous load if SHA-256 verified weights are already cached on disk.
	if _, cached := semantic.IsModelCached(modelsDir, sr.cfg.ModelName); cached {
		emb, err := semantic.LoadModel2Vec(ctx, modelsDir, sr.cfg.ModelName)
		if err == nil {
			sr.setEmbedder(emb)
			return nil
		}
		sr.setLastErr(err.Error())
	}
	// 3. Lazy non-blocking background download on first boot when AutoDownload is enabled.
	if !sr.cfg.AutoDownload {
		return nil
	}
	sr.mu.Lock()
	sr.downloading = true
	sr.mu.Unlock()
	sr.wg.Add(1)
	go func() {
		defer sr.wg.Done()
		if _, err := semantic.EnsureModelDownloaded(sr.ctx, modelsDir, sr.cfg.ModelName, nil); err != nil {
			if sr.ctx.Err() == nil {
				log.Printf("semantic: lazy Model2Vec download (%s) skipped/failed (keyword recall remains active): %v", sr.cfg.ModelName, err)
				sr.mu.Lock()
				sr.downloading = false
				sr.lastErr = err.Error()
				sr.mu.Unlock()
			}
			return
		}
		emb, err := semantic.LoadModel2Vec(sr.ctx, modelsDir, sr.cfg.ModelName)
		if err != nil {
			sr.mu.Lock()
			sr.downloading = false
			sr.lastErr = err.Error()
			sr.mu.Unlock()
			return
		}
		log.Printf("semantic: Model2Vec %s loaded (dim=%d, pure-Go SIMD)", emb.ModelID(), emb.Dim())
		sr.setEmbedder(emb)
	}()
	return nil
}

func (sr *semanticRuntime) startWorker() {
	var sub *eventbus.Subscription
	if bus := sr.svc.EventBus(); bus != nil {
		sub = bus.Subscribe([]string{"shard:*"}, 256)
	}
	sr.wg.Add(1)
	go func() {
		defer sr.wg.Done()
		if sub != nil {
			defer sub.Close()
		}
		sr.runLoop(sub)
	}()
	sr.poke()
}

func (sr *semanticRuntime) stop() {
	if sr == nil {
		return
	}
	if sr.cancel != nil {
		sr.cancel()
	}
	sr.idleMu.Lock()
	sr.idleCond.Broadcast()
	sr.idleMu.Unlock()
	sr.wg.Wait()

	sr.mu.Lock()
	emb := sr.embedder
	sr.embedder = nil
	rr := sr.rembedRerank
	sr.rembedRerank = nil
	sr.mu.Unlock()
	if emb != nil {
		if cl, ok := emb.(io.Closer); ok {
			_ = cl.Close()
		}
	}
	if rr != nil {
		_ = rr.Close()
	}
}

func (sr *semanticRuntime) effectiveRerankerLocked() semantic.Reranker {
	if sr.customRerank != nil {
		return sr.customRerank
	}
	var chain []semantic.Reranker
	if sr.reranker != nil {
		chain = append(chain, sr.reranker)
	}
	if sr.rembedRerank != nil {
		chain = append(chain, sr.rembedRerank)
	}
	if len(chain) == 0 {
		return nil
	}
	if len(chain) == 1 {
		return chain[0]
	}
	return semantic.NewChainedReranker(chain...)
}

func (sr *semanticRuntime) initRembedReranker(_ context.Context) {
	if sr.rerankMode == "off" {
		return
	}
	if sr.cfg.Reranker != nil {
		sr.mu.Lock()
		sr.customRerank = sr.cfg.Reranker
		sr.mu.Unlock()
		return
	}
	if customDir := strings.TrimSpace(sr.cfg.RerankCustomDir); customDir != "" {
		if rr, err := semantic.LoadRembedReranker(customDir); err == nil {
			sr.mu.Lock()
			sr.rembedRerank = rr
			sr.mu.Unlock()
		}
		return
	}
	modelsDir := strings.TrimSpace(sr.cfg.ModelsDir)
	if modelsDir == "" {
		return
	}
	modelName := strings.TrimSpace(sr.cfg.RerankModelName)
	if modelName == "" {
		modelName = semantic.DefaultRerankModelName
	}
	if dir, cached := semantic.IsRerankModelCached(modelsDir, modelName); cached {
		if rr, err := semantic.LoadRembedReranker(dir); err == nil {
			sr.mu.Lock()
			sr.rembedRerank = rr
			sr.mu.Unlock()
			return
		}
	}
	if !sr.cfg.AutoDownload {
		return
	}
	sr.wg.Add(1)
	go func() {
		defer sr.wg.Done()
		dir, err := semantic.EnsureRerankModelDownloaded(sr.ctx, modelsDir, modelName, nil)
		if err != nil {
			if sr.ctx.Err() == nil {
				log.Printf("semantic: lazy rembed reranker download (%s) skipped (RRF active): %v", modelName, err)
			}
			return
		}
		rr, err := semantic.LoadRembedReranker(dir)
		if err != nil {
			log.Printf("semantic: rembed reranker load (%s) failed: %v", modelName, err)
			return
		}
		log.Printf("semantic: pure-Go rembed Stage-2 MaxSim reranker %s loaded (int8 SIMD)", modelName)
		sr.mu.Lock()
		sr.rembedRerank = rr
		sr.mu.Unlock()
	}()
}

func (sr *semanticRuntime) poke() {
	sr.pending.Store(true)
	select {
	case sr.pokeCh <- struct{}{}:
	default:
	}
}

func (sr *semanticRuntime) markBusy(delta int64) {
	sr.idleMu.Lock()
	sr.busyCount += delta
	if sr.busyCount <= 0 {
		sr.busyCount = 0
		sr.idleCond.Broadcast()
	}
	sr.idleMu.Unlock()
}

func (sr *semanticRuntime) waitIdle(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		sr.idleMu.Lock()
		defer sr.idleMu.Unlock()
		for sr.ctx.Err() == nil && (sr.busyCount > 0 || sr.pending.Load()) {
			sr.idleCond.Wait()
		}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		sr.idleMu.Lock()
		sr.idleCond.Broadcast()
		sr.idleMu.Unlock()
		return ctx.Err()
	}
}

func (sr *semanticRuntime) runLoop(sub *eventbus.Subscription) {
	var evCh <-chan eventbus.Event
	var wakeCh <-chan struct{}
	if sub != nil {
		evCh = sub.Events()
		wakeCh = sub.Wake()
	}
	for {
		if sub != nil && sub.TakeGap() {
			sr.drainBackfill()
		}
		select {
		case <-sr.ctx.Done():
			return
		case <-sr.pokeCh:
			sr.drainBackfill()
		case <-wakeCh:
			sr.drainBackfill()
		case ev, ok := <-evCh:
			if !ok {
				return
			}
			sr.handleBusEvent(ev)
		}
	}
}

func (sr *semanticRuntime) handleBusEvent(ev eventbus.Event) {
	if ev.Kind == "fragment_forgotten" {
		if m, ok := ev.Payload.(map[string]any); ok {
			sh, _ := m["shard"].(string)
			switch seq := m["seq"].(type) {
			case int64:
				sr.index.Delete(sh, seq)
			case int:
				sr.index.Delete(sh, int64(seq))
			}
		}
		return
	}
	if ev.Kind == "fragment_committed" || ev.Kind == "fragment_superseded" {
		sr.drainBackfill()
	}
}

func (sr *semanticRuntime) drainBackfill() {
	sr.markBusy(1)
	defer sr.markBusy(-1)
	sr.pending.Store(false)

	emb := sr.getEmbedder()
	if emb == nil || sr.svc.db == nil {
		return
	}
	for sr.ctx.Err() == nil {
		batch, err := sr.svc.db.ListUnindexedFragments(emb.ModelID(), emb.AllowsPrivate(), semanticBackfillBatchSize)
		if err != nil || len(batch) == 0 {
			return
		}
		progressed := 0
		for _, rec := range batch {
			if sr.ctx.Err() != nil {
				return
			}
			if sr.indexOneFragment(sr.ctx, emb, rec) {
				progressed++
			}
		}
		if progressed == 0 {
			return
		}
	}
}

func (sr *semanticRuntime) indexOneFragment(ctx context.Context, emb semantic.Embedder, rec store.FragmentRecord) bool {
	if rec.Forgotten || rec.BorgGroup != "" || IsSystemShard(rec.Shard) {
		return false
	}
	isPrivate := rec.LatticeEpoch > 0
	if isPrivate && !emb.AllowsPrivate() {
		return false
	}

	plain, ephemeral := sr.openFragmentForIndexing(ctx, rec)
	if len(plain) == 0 {
		return false
	}
	text := string(plain)
	if ephemeral {
		clear(plain)
	}

	vec, err := emb.Embed(ctx, text)
	if err != nil || len(vec) == 0 {
		if err != nil {
			sr.setLastErr(err.Error())
		}
		return false
	}

	vecRow, err := sr.buildVectorRecord(ctx, emb, rec, vec, isPrivate)
	if err != nil {
		sr.setLastErr(err.Error())
		return false
	}
	stored, err := sr.svc.db.UpsertFragmentVector(vecRow)
	if err != nil {
		sr.setLastErr(err.Error())
		return false
	}
	if !stored {
		// Fragment was concurrently forgotten before vector commit: ensure RAM stays clean.
		sr.index.Delete(rec.Shard, rec.Seq)
		return false
	}
	sr.index.Upsert(rec.Shard, rec.Seq, rec.Level, vec)
	return true
}

func (sr *semanticRuntime) openFragmentForIndexing(ctx context.Context, rec store.FragmentRecord) ([]byte, bool) {
	if rec.LatticeEpoch == 0 && len(rec.Data) > 0 {
		return rec.Data, false
	}
	opts := openPlaintextOpts{
		principal:    policy.Principal{Type: "Agent", ID: "owner", Level: lattice.MaxLevel},
		disallowBorg: true,
	}
	plain, ok := sr.svc.openFragmentPlaintext(ctx, rec, opts)
	if !ok || len(plain) == 0 {
		return nil, false
	}
	return plain, true
}

func vectorContentID(hdpHex, modelID string) [32]byte {
	var out [32]byte
	sum := core.DSHA256(core.Concat([]byte("nektar:vec:v1"), core.Field([]byte(hdpHex)), core.Field([]byte(modelID))))
	copy(out[:], sum)
	return out
}

func (sr *semanticRuntime) buildVectorRecord(
	ctx context.Context,
	emb semantic.Embedder,
	rec store.FragmentRecord,
	vec []float32,
	isPrivate bool,
) (store.FragmentVectorRecord, error) {
	rawLE := semantic.EncodeVectorLE(vec)
	row := store.FragmentVectorRecord{
		Shard:     rec.Shard,
		Seq:       rec.Seq,
		ModelID:   emb.ModelID(),
		Dim:       len(vec),
		Encrypted: isPrivate,
		Level:     rec.Level,
		Class:     rec.Class,
		UpdatedAt: time.Now().Unix(),
	}
	if !isPrivate {
		row.VecBlob = rawLE
		return row, nil
	}
	if sr.svc.lattice == nil {
		core.ZeroBytes(rawLE)
		return store.FragmentVectorRecord{}, errors.New("memory: lattice manager unavailable for private vector sealing")
	}
	env, _, err := sr.svc.lattice.SealFragment(ctx, rec.Shard, rec.Level, rec.Class, vectorContentID(rec.HDP, emb.ModelID()), rawLE)
	core.ZeroBytes(rawLE)
	if err != nil {
		return store.FragmentVectorRecord{}, fmt.Errorf("memory: seal private vector: %w", err)
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return store.FragmentVectorRecord{}, fmt.Errorf("memory: marshal sealed vector envelope: %w", err)
	}
	row.LatticeEpoch = env.Epoch
	row.VecBlob = envJSON
	return row, nil
}

func (sr *semanticRuntime) hydrateFromDB(ctx context.Context, emb semantic.Embedder) {
	if sr.svc.db == nil || emb == nil {
		return
	}
	rows, err := sr.svc.db.ListFragmentVectorsByModel(emb.ModelID())
	if err != nil {
		sr.setLastErr(err.Error())
		return
	}
	for _, row := range rows {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		vec, err := sr.decodeVectorRow(ctx, row, emb.Dim())
		if err != nil {
			continue
		}
		sr.index.Upsert(row.Shard, row.Seq, row.Level, vec)
	}
}

func (sr *semanticRuntime) decodeVectorRow(ctx context.Context, row store.FragmentVectorRecord, expectedDim int) ([]float32, error) {
	if !row.Encrypted {
		return semantic.DecodeVectorLE(row.VecBlob, expectedDim)
	}
	if sr.svc.lattice == nil {
		return nil, errors.New("memory: lattice manager unavailable")
	}
	var env lattice.SealedEnvelope
	if err := json.Unmarshal(row.VecBlob, &env); err != nil {
		return nil, err
	}
	raw, err := sr.svc.lattice.OpenFragmentForPrincipal(ctx, &env, lattice.MaxLevel)
	if err != nil {
		return nil, err
	}
	defer core.ZeroBytes(raw)
	return semantic.DecodeVectorLE(raw, expectedDim)
}

func (s *Service) embedRecallQuery(ctx context.Context, query string) ([]float32, bool) {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil {
		return nil, false
	}
	emb := sr.getEmbedder()
	if emb == nil || sr.index.Len() == 0 {
		return nil, false
	}
	vec, err := emb.Embed(ctx, query)
	if err != nil || len(vec) == 0 {
		return nil, false
	}
	if isZeroVector(vec) {
		return nil, false
	}
	return vec, true
}

func isZeroVector(vec []float32) bool {
	for _, v := range vec {
		if v != 0 {
			return false
		}
	}
	return true
}

func (s *Service) searchShardVectors(shard string, maxLevel int, queryVec []float32, topK int) map[semantic.VectorKey]int {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil || sr.index == nil || len(queryVec) == 0 {
		return nil
	}
	hits := sr.index.Search(shard, maxLevel, queryVec, topK)
	if len(hits) == 0 {
		return nil
	}
	ranks := make(map[semantic.VectorKey]int, len(hits))
	rank := 0
	for _, h := range hits {
		if h.Score < MinSemanticScore {
			continue
		}
		ranks[semantic.VectorKey{Shard: h.Shard, Seq: h.Seq}] = rank
		rank++
	}
	return ranks
}

func (s *Service) searchAllShardsVectors(shards []string, maxLevel int, queryVec []float32, topK int) map[semantic.VectorKey]int {
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil || sr.index == nil || len(queryVec) == 0 || len(shards) == 0 {
		return nil
	}
	hits := sr.index.SearchAll(shards, maxLevel, queryVec, topK)
	if len(hits) == 0 {
		return nil
	}
	ranks := make(map[semantic.VectorKey]int, len(hits))
	rank := 0
	for _, h := range hits {
		if h.Score < MinSemanticScore {
			continue
		}
		ranks[semantic.VectorKey{Shard: h.Shard, Seq: h.Seq}] = rank
		rank++
	}
	return ranks
}

// SemanticScoreBP returns integer basis-point cosine similarity scores ([2500..10000]) for query
// across shards at clearance <= maxLevel (used by Stage-1 seller candidate pre-filtering before kev-0.8b).
func (s *Service) SemanticScoreBP(ctx context.Context, shards []string, maxLevel int, query string) map[semantic.VectorKey]int {
	if strings.TrimSpace(query) == "" || len(shards) == 0 {
		return nil
	}
	qVec, ok := s.embedRecallQuery(ctx, query)
	if !ok {
		return nil
	}
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()
	if sr == nil || sr.index == nil {
		return nil
	}
	hits := sr.index.SearchAll(shards, maxLevel, qVec, 128)
	if len(hits) == 0 {
		return nil
	}
	out := make(map[semantic.VectorKey]int, len(hits))
	for _, h := range hits {
		if h.Score < MinSemanticScore {
			continue
		}
		bp := int(h.Score * 10000)
		if bp > 10000 {
			bp = 10000
		}
		out[semantic.VectorKey{Shard: h.Shard, Seq: h.Seq}] = bp
	}
	return out
}

func (s *Service) shouldRunRerank(in RecallInput) (semantic.Reranker, time.Duration) {
	if in.Rerank != nil && !*in.Rerank {
		return nil, 0
	}
	s.semMu.RLock()
	sr := s.sem
	s.semMu.RUnlock()

	var reranker semantic.Reranker
	if sr != nil {
		sr.mu.RLock()
		mode := sr.rerankMode
		reranker = sr.effectiveRerankerLocked()
		sr.mu.RUnlock()
		if mode == "off" && (in.Rerank == nil || !*in.Rerank) {
			return nil, 0
		}
	} else if eval := s.JevEvaluator(); eval != nil {
		reranker = semantic.NewKevReranker(eval, "")
	}
	if reranker == nil {
		return nil, 0
	}
	timeout := in.RerankTimeout
	if timeout <= 0 {
		timeout = defaultRerankTimeout
	}
	return reranker, timeout
}

func (s *Service) rerankRecallItems(ctx context.Context, in RecallInput, items []RecalledFragment) []RecalledFragment {
	if len(items) < 2 || strings.TrimSpace(in.Query) == "" {
		return items
	}
	reranker, timeout := s.shouldRunRerank(in)
	if reranker == nil {
		return items
	}
	cands := make([]semantic.RerankCandidate, len(items))
	byKey := make(map[semantic.VectorKey]RecalledFragment, len(items))
	for i, it := range items {
		vk := semantic.VectorKey{Shard: it.Shard, Seq: it.Seq}
		byKey[vk] = it
		cands[i] = semantic.RerankCandidate{
			Key:         vk,
			Text:        it.Text,
			Class:       it.Class,
			Stage1Score: it.Score,
		}
	}
	reranked, used := reranker.Rerank(ctx, in.Query, cands, timeout)
	if !used {
		return items
	}
	out := make([]RecalledFragment, 0, len(reranked))
	for _, rc := range reranked {
		it, ok := byKey[rc.Key]
		if !ok {
			continue
		}
		if rc.RerankScore > 0 {
			it.Score = rc.RerankScore
		} else if rc.KevScore > 0 {
			it.Score = rc.KevScore
		}
		tag := rc.RerankTag
		if tag == "" {
			tag = "+kev"
		}
		if it.MatchMode != "" && !strings.HasSuffix(it.MatchMode, tag) {
			it.MatchMode += tag
		}
		out = append(out, it)
	}
	return out
}
