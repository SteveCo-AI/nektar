package memory

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/vector"
)

const (
	embedBackfillBatchSize    = 4
	embedBackfillBatchTimeout = 45 * time.Second
	embedBackfillYield        = 50 * time.Millisecond
	embedAutoProbeInterval    = 60 * time.Second
)

// EmbeddingBackfillStatus reports live progress of the low-priority background embedding backfill.
type EmbeddingBackfillStatus struct {
	Running      bool   `json:"running"`
	ModelID      string `json:"modelId,omitempty"`
	IndexedCount int    `json:"indexedCount"`
	SkippedCount int    `json:"skippedCount"`
	LastError    string `json:"lastError,omitempty"`
	StartedAt    int64  `json:"startedAt,omitempty"`
	CompletedAt  int64  `json:"completedAt,omitempty"`
}

// EmbeddingBackfillReport summarizes one completed or triggered reindex pass.
type EmbeddingBackfillReport struct {
	ModelID       string `json:"modelId"`
	Indexed       int    `json:"indexed"`
	Skipped       int    `json:"skipped"`
	PrunedRows    int64  `json:"prunedRows,omitempty"`
	EmbeddedTotal int    `json:"embeddedTotal"`
	EligibleTotal int    `json:"eligibleTotal"`
	Async         bool   `json:"async,omitempty"`
}

// EmbeddingStatusSnapshot combines live provider status, database coverage, and backfill state.
type EmbeddingStatusSnapshot struct {
	vector.EmbedStatus
	EmbeddedFragments int                     `json:"embeddedFragments"`
	EligibleFragments int                     `json:"eligibleFragments"`
	PrivateFragments  int                     `json:"privateFragments"`
	CoveragePct       int                     `json:"coveragePct"`
	StoredModels      []string                `json:"storedModels,omitempty"`
	Backfill          EmbeddingBackfillStatus `json:"backfill"`
}

func (s *Service) wakeEmbeddingBackfill() {
	if s == nil {
		return
	}
	s.backfillMu.Lock()
	ch := s.backfillWake
	s.backfillMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// StartEmbeddingSupervisor runs the background 60s localhost hot-upgrade probe and resumable
// batched embedding backfill worker until ctx is cancelled.
func (s *Service) StartEmbeddingSupervisor(ctx context.Context, adaptive *vector.AdaptiveEmbedder) {
	if s == nil {
		return
	}
	wake := make(chan struct{}, 1)
	s.backfillMu.Lock()
	s.backfillWake = wake
	s.backfillMu.Unlock()

	if adaptive != nil {
		adaptive.SetOnActivated(func(_ string) {
			s.ResetVectorIndexCache()
			s.wakeEmbeddingBackfill()
		})
	}

	// Kick an initial non-blocking backfill pass if a model is already active at boot.
	s.wakeEmbeddingBackfill()

	ticker := time.NewTicker(embedAutoProbeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			_, _ = s.runEmbeddingBackfillPass(ctx, false)
		case <-ticker.C:
			if adaptive != nil && adaptive.TryAutoAttach(ctx) {
				s.ResetVectorIndexCache()
				_, _ = s.runEmbeddingBackfillPass(ctx, false)
			} else if emb := s.HybridEmbedder(); emb != nil && emb.ModelID() != "" {
				_, _ = s.runEmbeddingBackfillPass(ctx, false)
			}
		}
	}
}

// TriggerEmbeddingBackfill kicks off a backfill pass (synchronously if wait=true, asynchronously otherwise)
// and optionally prunes embeddings belonging to older models.
func (s *Service) TriggerEmbeddingBackfill(ctx context.Context, wait, pruneOld bool) (EmbeddingBackfillReport, error) {
	if s == nil || s.db == nil {
		return EmbeddingBackfillReport{}, errors.New("memory: service unavailable")
	}
	emb := s.HybridEmbedder()
	if emb == nil || emb.ModelID() == "" {
		return EmbeddingBackfillReport{}, errors.New("memory: no active embedding provider (run `nektar embed setup`)")
	}
	if wait {
		// If an async pass is already in flight, wait for it to finish before returning final coverage.
		s.backfillMu.Lock()
		doneCh := s.backfillDone
		running := s.backfillState.Running
		s.backfillMu.Unlock()
		if running && doneCh != nil {
			select {
			case <-doneCh:
			case <-ctx.Done():
				return EmbeddingBackfillReport{}, ctx.Err()
			}
		}
		return s.runEmbeddingBackfillPass(ctx, pruneOld)
	}
	var pruned int64
	if pruneOld {
		pruned, _ = s.db.PruneOtherModelEmbeddings(emb.ModelID())
	}
	s.wakeEmbeddingBackfill()
	// Also launch an immediate goroutine if no supervisor loop was started (e.g. direct API call).
	s.backfillMu.Lock()
	hasSupervisor := s.backfillWake != nil
	s.backfillMu.Unlock()
	if !hasSupervisor {
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			_, _ = s.runEmbeddingBackfillPass(bgCtx, false)
		}()
	}
	includePriv := vector.EmbedderAllowsPrivate(emb)
	embedded, eligible, _, _ := s.db.EmbeddingCoverageStats(emb.ModelID(), includePriv)
	return EmbeddingBackfillReport{
		ModelID:       emb.ModelID(),
		PrunedRows:    pruned,
		EmbeddedTotal: embedded,
		EligibleTotal: eligible,
		Async:         true,
	}, nil
}

func (s *Service) runEmbeddingBackfillPass(ctx context.Context, pruneOld bool) (EmbeddingBackfillReport, error) {
	if s == nil || s.db == nil {
		return EmbeddingBackfillReport{}, nil
	}
	idx, _, emb := s.ensureVectorIndex()
	if emb == nil || idx == nil || emb.ModelID() == "" {
		return EmbeddingBackfillReport{}, nil
	}
	modelID := emb.ModelID()
	includePriv := vector.EmbedderAllowsPrivate(emb)

	s.backfillMu.Lock()
	if s.backfillState.Running {
		s.backfillMu.Unlock()
		embedded, eligible, _, _ := s.db.EmbeddingCoverageStats(modelID, includePriv)
		return EmbeddingBackfillReport{ModelID: modelID, EmbeddedTotal: embedded, EligibleTotal: eligible, Async: true}, nil
	}
	doneCh := make(chan struct{})
	s.backfillDone = doneCh
	s.backfillState = EmbeddingBackfillStatus{
		Running:   true,
		ModelID:   modelID,
		StartedAt: time.Now().Unix(),
	}
	s.backfillMu.Unlock()

	defer func() {
		s.backfillMu.Lock()
		s.backfillState.Running = false
		s.backfillState.CompletedAt = time.Now().Unix()
		if s.backfillDone == doneCh {
			s.backfillDone = nil
		}
		s.backfillMu.Unlock()
		close(doneCh)
	}()

	var pruned int64
	if pruneOld {
		pruned, _ = s.db.PruneOtherModelEmbeddings(modelID)
	}

	callerPub := ""
	if s.Chain() != nil {
		callerPub = s.Chain().IdentityPubHex()
	}
	openOpts := openPlaintextOpts{
		principal:       ownerPrincipal(),
		callerPub:       callerPub,
		disallowPrivate: !includePriv,
		disallowBorg:    !includePriv,
	}

	var totalIndexed, totalSkipped int
	failedCoords := make(map[store.FragmentCoord]bool)

	for ctx.Err() == nil {
		batch, err := s.db.ListUnembeddedFragments(modelID, includePriv, embedBackfillBatchSize*2)
		if err != nil {
			s.setBackfillError(err.Error())
			return EmbeddingBackfillReport{ModelID: modelID, Indexed: totalIndexed, Skipped: totalSkipped, PrunedRows: pruned}, err
		}
		type workItem struct {
			rec       store.FragmentRecord
			isPrivate bool
			text      string
		}
		var items []workItem
		for _, rec := range batch {
			coord := store.FragmentCoord{Shard: rec.Shard, Seq: rec.Seq}
			if failedCoords[coord] {
				continue
			}
			isPriv := rec.BorgGroup != "" || rec.LatticeEpoch > 0
			if isPriv && !includePriv {
				failedCoords[coord] = true
				totalSkipped++
				continue
			}
			pt, ok := s.openFragmentPlaintext(ctx, rec, openOpts)
			if !ok || strings.TrimSpace(string(pt)) == "" {
				failedCoords[coord] = true
				totalSkipped++
				continue
			}
			items = append(items, workItem{
				rec:       rec,
				isPrivate: isPriv,
				text:      composeEmbeddingText(rec.Path, rec.Class, string(pt)),
			})
			if len(items) >= embedBackfillBatchSize {
				break
			}
		}
		if len(items) == 0 {
			break
		}
		texts := make([]string, len(items))
		for i, it := range items {
			texts[i] = it.text
		}
		bCtx, cancel := context.WithTimeout(ctx, embedBackfillBatchTimeout)
		vecs, err := vector.EmbedWithKind(bCtx, emb, vector.KindDocument, texts)
		cancel()
		if err != nil || len(vecs) != len(items) {
			if err != nil {
				s.setBackfillError(err.Error())
				if totalIndexed == 0 {
					embedded, eligible, _, _ := s.db.EmbeddingCoverageStats(modelID, includePriv)
					return EmbeddingBackfillReport{
						ModelID:       modelID,
						Indexed:       totalIndexed,
						Skipped:       totalSkipped,
						PrunedRows:    pruned,
						EmbeddedTotal: embedded,
						EligibleTotal: eligible,
					}, err
				}
			}
			break
		}
		for i, it := range items {
			plainBlob, qErr := vector.QuantizeInt8(vecs[i])
			if qErr != nil {
				failedCoords[store.FragmentCoord{Shard: it.rec.Shard, Seq: it.rec.Seq}] = true
				totalSkipped++
				continue
			}
			storeBlob, sErr := s.sealVectorBlobForStorage(ctx, it.rec, it.isPrivate, plainBlob)
			if sErr != nil {
				failedCoords[store.FragmentCoord{Shard: it.rec.Shard, Seq: it.rec.Seq}] = true
				totalSkipped++
				continue
			}
			if err := s.db.SaveFragmentEmbedding(store.FragmentEmbeddingRow{
				Shard:     it.rec.Shard,
				Seq:       it.rec.Seq,
				ModelID:   modelID,
				Dims:      len(vecs[i]),
				VecBlob:   storeBlob,
				UpdatedAt: time.Now().Unix(),
			}); err != nil {
				failedCoords[store.FragmentCoord{Shard: it.rec.Shard, Seq: it.rec.Seq}] = true
				totalSkipped++
				continue
			}
			k := fragVectorKey(it.rec.Shard, it.rec.Seq)
			if err := idx.UpsertBlob(k, plainBlob); err == nil && (it.isPrivate || it.rec.Level > 0) {
				s.vecMu.Lock()
				if it.isPrivate {
					if s.vecPrivate == nil {
						s.vecPrivate = make(map[string]bool)
					}
					s.vecPrivate[k] = true
				}
				if it.rec.Level > 0 {
					if s.vecLevels == nil {
						s.vecLevels = make(map[string]int)
					}
					s.vecLevels[k] = it.rec.Level
				}
				s.vecMu.Unlock()
			}
			totalIndexed++
		}
		s.backfillMu.Lock()
		s.backfillState.IndexedCount = totalIndexed
		s.backfillState.SkippedCount = totalSkipped
		s.backfillMu.Unlock()
		if bus := s.EventBus(); bus != nil {
			bus.Publish("embed:progress", modelID, totalIndexed)
		}
		select {
		case <-ctx.Done():
		case <-time.After(embedBackfillYield):
		}
	}

	embedded, eligible, _, _ := s.db.EmbeddingCoverageStats(modelID, includePriv)
	return EmbeddingBackfillReport{
		ModelID:       modelID,
		Indexed:       totalIndexed,
		Skipped:       totalSkipped,
		PrunedRows:    pruned,
		EmbeddedTotal: embedded,
		EligibleTotal: eligible,
	}, nil
}

func (s *Service) setBackfillError(msg string) {
	s.backfillMu.Lock()
	s.backfillState.LastError = msg
	s.backfillMu.Unlock()
}

// EmbeddingStatus returns the unified live status of neural embeddings, coverage, and backfill progress.
func (s *Service) EmbeddingStatus(ctx context.Context) EmbeddingStatusSnapshot {
	snap := EmbeddingStatusSnapshot{
		EmbedStatus: vector.EmbedStatus{
			ConfiguredProvider: "auto",
			Mode:               "bm25_only",
			CircuitState:       "inactive",
			Source:             "none",
		},
	}
	if s == nil {
		return snap
	}
	emb := s.HybridEmbedder()
	if ae, ok := emb.(*vector.AdaptiveEmbedder); ok {
		snap.EmbedStatus = ae.Status()
	} else if emb != nil && emb.ModelID() != "" {
		isLocal := vector.EmbedderIsLocal(emb)
		mode := "neural_local"
		if strings.HasPrefix(emb.ModelID(), "nektar-hash-") {
			mode = "hash"
		} else if !isLocal {
			mode = "neural_remote"
		}
		prov := "custom"
		if la, ok := emb.(vector.LocalityAware); ok && la.ProviderName() != "" {
			prov = la.ProviderName()
		}
		snap.EmbedStatus = vector.EmbedStatus{
			ConfiguredProvider: prov,
			Active:             true,
			Mode:               mode,
			Provider:           prov,
			Model:              strings.TrimPrefix(emb.ModelID(), "http:"),
			ModelID:            emb.ModelID(),
			Dims:               emb.Dims(),
			IsLocal:            isLocal,
			AllowRemotePrivate: vector.EmbedderAllowsPrivate(emb) && !isLocal,
			PrivateSafe:        isLocal,
			CircuitState:       "closed",
			Source:             "env",
		}
	}
	if s.db != nil {
		includePriv := vector.EmbedderAllowsPrivate(emb)
		embedded, eligible, privTotal, _ := s.db.EmbeddingCoverageStats(snap.ModelID, includePriv)
		snap.EmbeddedFragments = embedded
		snap.EligibleFragments = eligible
		snap.PrivateFragments = privTotal
		if eligible > 0 {
			snap.CoveragePct = (embedded * 100) / eligible
		} else if snap.Active {
			snap.CoveragePct = 100
		}
		snap.StoredModels, _ = s.db.ListEmbeddingModels()
	}
	s.backfillMu.Lock()
	snap.Backfill = s.backfillState
	s.backfillMu.Unlock()
	_ = ctx
	return snap
}
