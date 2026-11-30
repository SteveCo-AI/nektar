package hub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/module"
	bdnsmod "github.com/lightwebinc/bdns/module"
	"github.com/lightwebinc/bdns/zonerec"
	bwebmod "github.com/lightwebinc/bweb/module"
	"github.com/lightwebinc/bweb/siterec"
	oespv "github.com/lightwebinc/overlay-bridge/pkg/spv"
	oemodule "github.com/lightwebinc/overlay-engine/pkg/module"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/fabric"
)

var (
	// ErrHubRefused classifies permanent consensus, SPV, carrier, or schema refusals (ARCH-F5:
	// federation/plane consumers skip & count poison frames instead of stalling forever).
	ErrHubRefused = errors.New("hub: submission permanently refused")

	// ErrHubTransient classifies transient chain-tracker, deadline, or storage unavailability
	// (ARCH-F5: federation/plane consumers preserve cursor and retry with backoff).
	ErrHubTransient = errors.New("hub: transient verification error")

	// ErrRateLimited classifies per-pubkey admission throttling (HTTP 429).
	ErrRateLimited = errors.New("hub: rate limit exceeded")
)

const (
	maxDynamicMarketTopics = 4096
	maxInMemModOutputs     = 4096
)

type modOutputEntry struct {
	topic string
	beef  []byte
	spent bool
}

// noopChainTracker satisfies chaintracker.ChainTracker for memory/regtest Hubs where no external
// header source is configured so Lightweb modules (e.g. bstore) mount zero-config cleanly.
type noopChainTracker struct{}

func (noopChainTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}

func (noopChainTracker) CurrentHeight(context.Context) (uint32, error) {
	return 1, nil
}

// DefaultAlphaSuffix10 derives a deterministic 10-character lowercase ASCII letter suffix ([a-z]{10})
// satisfying both Lightweb bbox (`boxrec.CheckOffice`) and bstore (`storerec.CheckBucket`) grammars.

func (n *Node) initOverlayEngine(ctx context.Context, dbPath string) error {
	spvNet := oespv.NetworkAll
	switch n.net {
	case "main":
		spvNet = oespv.NetworkMain
	case "testnet":
		spvNet = oespv.NetworkTest
	}
	if n.tracker != nil {
		n.spvVerifier = &oespv.Verifier{
			Tracker: n.tracker,
			Network: spvNet,
			Timeout: 10 * time.Second,
		}
	}

	var st engine.Storage
	if dbPath != "" && dbPath != ":memory:" {
		baseDir := filepath.Join(filepath.Dir(dbPath), strings.TrimSuffix(filepath.Base(dbPath), filepath.Ext(dbPath))+"_overlay")
		blobsDir := filepath.Join(baseDir, "blobs")
		idxPath := filepath.Join(baseDir, "index.sqlite")
		oes, err := OpenOverlayStore(ctx, idxPath, blobsDir)
		if err != nil {
			return fmt.Errorf("hub: open overlay store: %w", err)
		}
		n.oeStore = oes
		n.store.SetBlobStore(oes.Blobs)
		st = oes
	}

	eng := engine.NewEngine(&engine.Config{
		Storage:      st,
		ChainTracker: n.tracker,
	})
	eng.Verifier = func(vCtx context.Context, tx *transaction.Transaction, _ *chainhash.Hash) error {
		if n.spvVerifier == nil || tx == nil || len(tx.Inputs) == 0 {
			return nil
		}
		raw, err := tx.AtomicBEEF(false)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrHubRefused, err)
		}
		vd := n.spvVerifier.Verify(vCtx, raw)
		switch vd.Result {
		case oespv.ResultOK:
			return nil
		case oespv.ResultError:
			return fmt.Errorf("%w (%s): %w", ErrHubTransient, vd.Reason, vd.Err)
		default:
			return fmt.Errorf("%w (%s): %w", ErrHubRefused, vd.Reason, vd.Err)
		}
	}
	n.oeEngine = eng
	return nil
}

func (n *Node) wrapEngineTopicManager(tm module.TopicManager) engine.TopicManager {
	return oemodule.TopicManager(tm)
}

func (n *Node) wrapEngineLookupService(ls module.LookupService) engine.LookupService {
	return oemodule.LookupService(ls)
}

type oeRestoreSeam struct {
	st engine.Storage
}

func (s *oeRestoreSeam) FindOutput(ctx context.Context, outpoint *transaction.Outpoint, topic string) (*module.Output, error) {
	if s.st == nil || outpoint == nil {
		return nil, nil
	}
	var tp *string
	if topic != "" {
		tp = &topic
	}
	o, err := s.st.FindOutput(ctx, outpoint, tp, nil, true)
	if err != nil || o == nil {
		return nil, err
	}
	return oemodule.Output(o)
}

func (s *oeRestoreSeam) DeleteOutput(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	if s.st == nil || outpoint == nil {
		return nil
	}
	return s.st.DeleteOutput(ctx, outpoint, topic)
}

func (s *oeRestoreSeam) DoesAppliedTransactionExist(ctx context.Context, txid *chainhash.Hash, topic string) (bool, error) {
	if s.st == nil || txid == nil {
		return false, nil
	}
	return s.st.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: txid, Topic: topic})
}

func (s *oeRestoreSeam) DeleteAppliedTransaction(ctx context.Context, txid *chainhash.Hash, topic string) error {
	if s.st == nil || txid == nil {
		return nil
	}
	if d, ok := s.st.(interface {
		DeleteAppliedTransaction(context.Context, *chainhash.Hash, string) error
	}); ok {
		return d.DeleteAppliedTransaction(ctx, txid, topic)
	}
	return oemodule.ErrCannotEvict
}

func (n *Node) restoreOverlayModules(ctx context.Context) error {
	if n.oeStore == nil {
		return nil
	}
	byTopic := make(map[string][]module.Output)
	seam := &oeRestoreSeam{st: n.oeStore}
	for name, ls := range n.lookups {
		if name == bstack.LookupService {
			continue
		}
		r, ok := ls.(module.Restorer)
		if !ok {
			continue
		}
		ownTopics := n.restoreTopics[name]
		if len(ownTopics) == 0 {
			continue
		}
		var rows []module.Output
		for _, topic := range ownTopics {
			topicRows, loaded := byTopic[topic]
			if !loaded {
				var err error
				topicRows, err = n.loadOverlayTopicRows(ctx, topic)
				if err != nil {
					return err
				}
				byTopic[topic] = topicRows
			}
			rows = append(rows, topicRows...)
		}
		if _, err := r.Restore(ctx, rows, seam); err != nil {
			return fmt.Errorf("hub: restore lookup %s: %w", name, err)
		}
	}
	return nil
}

func (n *Node) loadMarketRecordBEEF(ctx context.Context, op transaction.Outpoint, topic string) ([]byte, error) {
	if n.oeStore != nil {
		var tp *string
		if topic != "" {
			tp = &topic
		}
		if o, err := n.oeStore.FindOutput(ctx, &op, tp, nil, true); err == nil && o != nil && o.Beef != nil {
			if ab, aErr := o.Beef.AtomicBytes(&o.Outpoint.Txid); aErr == nil && len(ab) > 0 {
				return ab, nil
			}
		}
	}
	if n.store != nil {
		return n.store.LoadEventBEEFByOutpointCtx(ctx, op.String(), op.Txid.String())
	}
	return nil, nil
}

func (n *Node) loadOverlayTopicRows(ctx context.Context, topic string) ([]module.Output, error) {
	var rows []module.Output
	var since float64
	for {
		outs, err := n.oeStore.FindUTXOsForTopic(ctx, topic, since, 1000, true)
		if err != nil {
			return nil, fmt.Errorf("hub: restore topic %s: %w", topic, err)
		}
		for _, o := range outs {
			r, cErr := oemodule.Output(o)
			if cErr != nil {
				return nil, cErr
			}
			rows = append(rows, *r)
			if o.Score+1 > since {
				since = o.Score + 1
			}
		}
		if len(outs) < 1000 {
			break
		}
	}
	return rows, nil
}

type moduleOutputRecord struct {
	topic     string
	txid      *chainhash.Hash
	vout      uint32
	beef      *transaction.Beef
	rawBEEF   []byte
	ancillary []*chainhash.Hash
}

func (n *Node) recordModuleOutput(ctx context.Context, rec moduleOutputRecord) (bool, error) {
	op := transaction.Outpoint{Txid: *rec.txid, Index: rec.vout}
	key := op.String()
	n.mu.Lock()
	if n.modOutputs == nil {
		n.modOutputs = make(map[string]modOutputEntry)
	}
	_, exists := n.modOutputs[key]
	if !exists {
		if len(n.modOutOrder) >= maxInMemModOutputs {
			evict := n.modOutOrder[0]
			n.modOutOrder = n.modOutOrder[1:]
			delete(n.modOutputs, evict)
		}
		n.modOutOrder = append(n.modOutOrder, key)
	}
	n.modOutputs[key] = modOutputEntry{
		topic: rec.topic,
		beef:  append([]byte(nil), rec.rawBEEF...),
	}
	n.mu.Unlock()

	if n.oeStore != nil {
		if err := n.oeStore.InsertOutputs(ctx, rec.topic, rec.txid, []uint32{rec.vout}, nil, rec.beef, rec.ancillary); err != nil {
			return false, fmt.Errorf("hub: overlay insert outputs: %w", err)
		}
		if err := n.oeStore.InsertAppliedTransaction(ctx, &overlay.AppliedTransaction{Txid: rec.txid, Topic: rec.topic}); err != nil {
			return false, fmt.Errorf("hub: overlay insert applied tx: %w", err)
		}
	}
	return !exists, nil
}

func (n *Node) findModuleOutpointTopic(ctx context.Context, op transaction.Outpoint) (topic string, spent bool, found bool) {
	key := op.String()
	n.mu.RLock()
	if ent, ok := n.modOutputs[key]; ok {
		n.mu.RUnlock()
		return ent.topic, ent.spent, true
	}
	n.mu.RUnlock()
	if n.oeStore != nil {
		if o, err := n.oeStore.FindOutput(ctx, &op, nil, nil, false); err == nil && o != nil {
			return o.Topic, o.Spent, true
		}
	}
	return "", false, false
}

func (n *Node) markModuleOutpointSpent(ctx context.Context, op transaction.Outpoint, topic string) error {
	key := op.String()
	n.mu.Lock()
	if ent, ok := n.modOutputs[key]; ok {
		ent.spent = true
		n.modOutputs[key] = ent
	}
	n.mu.Unlock()
	if n.oeStore != nil && topic != "" {
		if err := n.oeStore.DeleteOutput(ctx, &op, topic); err != nil {
			return fmt.Errorf("hub: overlay delete spent output %s: %w", op.String(), err)
		}
	}
	return nil
}

func (n *Node) hydrateLookupFormulas(ctx context.Context, ans *lookup.LookupAnswer) *lookup.LookupAnswer {
	if ans == nil {
		return nil
	}
	if hydrated, ok := ans.Result.([]module.HydratedOutput); ok && ans.Type == lookup.AnswerTypeOutputList {
		outs := make([]*lookup.OutputListItem, 0, len(hydrated))
		resolved := make([]module.HydratedOutput, 0, len(hydrated))
		for i, h := range hydrated {
			raw := h.Beef
			if len(raw) == 0 && i < len(ans.Outputs) && ans.Outputs[i] != nil {
				raw = ans.Outputs[i].Beef
			}
			resolved = append(resolved, module.HydratedOutput{
				Beef:        raw,
				OutputIndex: h.OutputIndex,
				Context:     h.Context,
			})
			outs = append(outs, &lookup.OutputListItem{
				Beef:        raw,
				OutputIndex: h.OutputIndex,
			})
		}
		return &lookup.LookupAnswer{
			Type:    lookup.AnswerTypeOutputList,
			Outputs: outs,
			Result:  resolved,
		}
	}
	if ans.Type != lookup.AnswerTypeFormula {
		return ans
	}
	outs := make([]*lookup.OutputListItem, 0, len(ans.Formulas))
	for _, f := range ans.Formulas {
		if f.Outpoint == nil {
			continue
		}
		key := f.Outpoint.String()
		var raw []byte
		n.mu.RLock()
		if ent, ok := n.modOutputs[key]; ok && len(ent.beef) > 0 {
			raw = ent.beef
		}
		n.mu.RUnlock()
		if len(raw) == 0 && n.oeStore != nil {
			if o, err := n.oeStore.FindOutput(ctx, f.Outpoint, nil, nil, true); err == nil && o != nil && o.Beef != nil {
				if ab, aErr := o.Beef.AtomicBytes(&o.Outpoint.Txid); aErr == nil {
					raw = ab
				}
			}
		}
		if len(raw) > 0 {
			outs = append(outs, &lookup.OutputListItem{
				Beef:        raw,
				OutputIndex: f.Outpoint.Index,
			})
		}
	}
	return &lookup.LookupAnswer{
		Type:    lookup.AnswerTypeOutputList,
		Outputs: outs,
	}
}

// OverlayEngine returns the embedded LightBSV go-overlay-services Engine.
func (n *Node) OverlayEngine() *engine.Engine {
	if n == nil {
		return nil
	}
	return n.oeEngine
}

// FabricServer returns the embedded BRC-223 topic interest & BRC-149 unicast distributor server (when enabled).
func (n *Node) FabricServer() *fabric.HubInterestServer {
	if n == nil {
		return nil
	}
	return n.fabricSrv
}

// EventBus returns the Hub's attached in-process EventBus (if configured).
func (n *Node) EventBus() *eventbus.Bus {
	if n == nil {
		return nil
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.eventBus
}

// SetEventBus attaches an in-process EventBus so local agents wake in <1ms on Hub admissions.
func (n *Node) SetEventBus(bus *eventbus.Bus) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.eventBus = bus
	n.mu.Unlock()
}

// SetHandleResolver attaches a BRC-169 `/.well-known/metanet-handles/resolve` handler for Tier 1 handles.
func (n *Node) SetHandleResolver(fn http.HandlerFunc) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.handleResolver = fn
	n.mu.Unlock()
}

// PoisonFramesSkipped returns the count of permanently invalid BRC-149 / catch-up frames skipped via ARCH-F5.
func (n *Node) PoisonFramesSkipped() uint64 {
	if n == nil {
		return 0
	}
	return n.poisonSkipped.Load()
}

// DefaultBboxOffice returns this Hub's mounted Lightweb bbox office identifier (`<name>_<10letters>`).
func (n *Node) DefaultBboxOffice() string {
	if n == nil {
		return ""
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.defaultBboxOffice
}

// DefaultBstoreBucket returns this Hub's mounted Lightweb bstore bucket identifier (`<name>_<10letters>`).
func (n *Node) DefaultBstoreBucket() string {
	if n == nil {
		return ""
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.defaultBstoreBucket
}

// DefaultBorgHall returns this Hub's mounted Lightweb borg hall identifier (`<name>_<10letters>`).
func (n *Node) DefaultBorgHall() string {
	if n == nil {
		return ""
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.defaultBorgHall
}

// DefaultBsecretCrypt returns this Hub's mounted Lightweb bsecret crypt identifier (`<name>_<10letters>`).
func (n *Node) DefaultBsecretCrypt() string {
	if n == nil {
		return ""
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.defaultBsecretCrypt
}

// RegisterBdnsZone dynamically onboards a 32-byte `bdns` zone/origin onto `ls_bdns` and mounts
// its `tm_bdns_<z>` topic manager in-place without restarting the Hub.
func (n *Node) RegisterBdnsZone(ctx context.Context, zone [32]byte) (string, error) {
	if n == nil {
		return "", errors.New("hub: nil node")
	}
	topic := zonerec.Topic(zone)
	n.mu.Lock()
	if _, exists := n.topics[topic]; exists {
		n.mu.Unlock()
		return topic, nil
	}
	if n.bdnsMounted == nil {
		m, err := bdnsmod.Mount(n.host, &bdnsmod.Config{MaxBEEF: zonerec.DefaultMaxBEEF}, n.moduleChainTracker(), nil)
		if err != nil {
			n.mu.Unlock()
			return "", err
		}
		n.bdnsMounted = m
		n.mountModule(m.Module)
		n.startModuleBackground(m)
	}
	tm, err := bdnsmod.NewTopicManager(n.host, zonerec.Admitter{
		Zone:    zone,
		Headers: n.moduleChainTracker(),
		MaxBEEF: zonerec.DefaultMaxBEEF,
		View:    n.bdnsMounted.LS.Carry(zone),
	})
	if err != nil {
		n.mu.Unlock()
		return "", err
	}
	n.topics[topic] = tm
	n.restoreTopics[zonerec.LookupService] = append(n.restoreTopics[zonerec.LookupService], topic)
	if n.oeEngine != nil {
		n.oeEngine.RegisterTopicManager(topic, n.wrapEngineTopicManager(tm))
	}
	ls := n.bdnsMounted.LS
	n.mu.Unlock()

	if n.oeStore != nil {
		if rows, rErr := n.loadOverlayTopicRows(ctx, topic); rErr == nil && len(rows) > 0 {
			_, _ = ls.Restore(ctx, rows, &oeRestoreSeam{st: n.oeStore})
		}
	}
	return topic, nil
}

// RegisterBwebSite dynamically onboards a 32-byte `bweb` site ID onto `ls_bweb` and mounts
// its `tm_bweb_<site>` topic manager without restarting the Hub.
func (n *Node) RegisterBwebSite(ctx context.Context, site [32]byte) (string, error) {
	if n == nil {
		return "", errors.New("hub: nil node")
	}
	topic := siterec.Topic(site)
	n.mu.Lock()
	if _, exists := n.topics[topic]; exists {
		n.mu.Unlock()
		return topic, nil
	}
	nextSites := append([][32]byte(nil), n.bwebSites...)
	nextSites = append(nextSites, site)
	m, err := bwebmod.Mount(n.host, &bwebmod.Config{
		Sites:   nextSites,
		MaxBEEF: siterec.DefaultMaxBEEF,
	}, n.moduleChainTracker(), nil)
	if err != nil {
		n.mu.Unlock()
		return "", err
	}
	n.bwebMounted = m
	n.bwebSites = nextSites
	n.mountModule(m.Module)
	topicsToRestore := append([]string(nil), n.restoreTopics[siterec.LookupService]...)
	ls := m.LS
	n.mu.Unlock()

	if n.oeStore != nil && len(topicsToRestore) > 0 {
		var rows []module.Output
		for _, tp := range topicsToRestore {
			if tpRows, rErr := n.loadOverlayTopicRows(ctx, tp); rErr == nil {
				rows = append(rows, tpRows...)
			}
		}
		if len(rows) > 0 {
			_, _ = ls.Restore(ctx, rows, &oeRestoreSeam{st: n.oeStore})
		}
	}
	return topic, nil
}

// resolveTopicManager looks up a mounted topic manager or dynamically instantiates a semantic/ontology
// MarketTopicManager (`tm_nektar_<net>_dom_<slug>` / `tm_nektar_<net>_ont_<id16>`) on demand.
func (n *Node) resolveTopicManager(topic string) (module.TopicManager, bool) {
	n.mu.RLock()
	tm, ok := n.topics[topic]
	if ok {
		n.mu.RUnlock()
		return tm, true
	}
	// Compute ownerLane BEFORE ever escalating to an exclusive write lock so non-owned
	// dynamic semantic/ontology topics reject lock-free under RLock!
	domPrefix := "tm_nektar_" + n.net + "_dom_"
	ontPrefix := "tm_nektar_" + n.net + "_ont_"
	var ownerLane string
	if after, ok0 := strings.CutPrefix(topic, domPrefix); ok0 {
		ownerLane = bstack.LaneOf(n.net, after)
	} else if after, ok0 := strings.CutPrefix(topic, ontPrefix); ok0 {
		rest := after
		if len(rest) > 0 {
			ownerLane = "tm_nektar_" + n.net + "_" + rest[:1]
		}
	}
	if ownerLane != "" {
		if _, owns := n.topics[ownerLane]; !owns {
			n.mu.RUnlock()
			return nil, false
		}
	}
	n.mu.RUnlock()

	dyn := bstack.DynamicTopicForMarket(n.net, topic)
	if dyn == nil {
		return nil, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if existing, exists := n.topics[topic]; exists {
		return existing, true
	}
	if ownerLane != "" {
		if _, owns := n.topics[ownerLane]; !owns {
			return nil, false
		}
	}
	if len(n.topics) >= maxDynamicMarketTopics {
		return dyn, true
	}
	n.topics[topic] = dyn
	if n.oeEngine != nil {
		n.oeEngine.RegisterTopicManager(topic, n.wrapEngineTopicManager(dyn))
	}
	return dyn, true
}

func (n *Node) verifyBEEFWithSPV(ctx context.Context, rawBEEF []byte, tx *transaction.Transaction) error {
	if len(tx.Inputs) == 0 || n.tracker == nil {
		return nil
	}
	if n.spvVerifier == nil {
		return nil
	}
	vd := n.spvVerifier.Verify(ctx, rawBEEF)
	switch vd.Result {
	case oespv.ResultOK:
		return nil
	case oespv.ResultError:
		return fmt.Errorf("%w: tracker unavailable (%s): %w", ErrHubTransient, vd.Reason, vd.Err)
	default:
		return fmt.Errorf("%w: SPV verification refused (%s): %w", ErrHubRefused, vd.Reason, vd.Err)
	}
}

func (n *Node) handleWellKnownResolve(w http.ResponseWriter, r *http.Request) {
	n.mu.RLock()
	fn := n.handleResolver
	n.mu.RUnlock()
	if fn != nil {
		fn(w, r)
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "handle resolver not configured on this hub"})
}

func isLoopbackHostHeader(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return strings.HasPrefix(h, "127.0.0.1") || strings.HasPrefix(h, "localhost") || strings.HasPrefix(h, "[::1]")
}

// topicNameForID resolves a 32-byte BRC-148/223 TopicID back to a mounted or leased topic name.
func (n *Node) topicNameForID(tid [32]byte) string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for name := range n.topics {
		if TopicIDOf(name) == tid {
			return name
		}
	}
	now := time.Now()
	for _, leases := range n.adminTopicLeases {
		for name, exp := range leases {
			if now.Before(exp) && TopicIDOf(name) == tid {
				return name
			}
		}
	}
	return ""
}

// handleManifestJSON serves a strict BRC-180 + BRC-68 + BRC-169 `/manifest.json` document compatible
// with Lightweb's `bcommon/resolve.ParseManifest` and `FetchManifest`.
func (n *Node) handleManifestJSON(w http.ResponseWriter, r *http.Request) {
	scheme := "https"
	if r.TLS == nil && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "http"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	rootBaseURL := scheme + "://" + host
	hubPrefix := strings.TrimRight(strings.TrimSpace(r.Header.Get("X-Nektar-Hub-Prefix")), "/")
	if hubPrefix == "" && strings.HasSuffix(r.URL.Path, "/hub/manifest.json") {
		hubPrefix = "/hub"
	}
	baseURL := rootBaseURL + hubPrefix

	n.mu.RLock()
	overlays := make(map[string]string, len(n.topics)+len(n.lookups))
	for name := range n.topics {
		overlays[name] = baseURL
	}
	for name := range n.lookups {
		overlays[name] = baseURL
	}
	hasFinger := n.lookups["ls_finger"] != nil
	hasResolver := n.handleResolver != nil
	bboxOffice := n.defaultBboxOffice
	bstoreBucket := n.defaultBstoreBucket
	borgHall := n.defaultBorgHall
	bsecretCrypt := n.defaultBsecretCrypt
	n.mu.RUnlock()

	metanet := map[string]any{
		"overlays": overlays,
	}
	if pub := n.PayeeIdentityKey(); pub != "" {
		metanet["trust"] = map[string]any{
			"name":      "nektar-hub",
			"publicKey": pub,
		}
	}
	if hasFinger || hasResolver || bboxOffice != "" {
		handles := map[string]any{
			"version": "1.0",
			"resolve": rootBaseURL + "/.well-known/metanet-handles/resolve",
		}
		if bboxOffice != "" {
			handles["messagebox"] = bboxOffice
		}
		metanet["handles"] = handles
	}
	if bstoreBucket != "" {
		metanet["bstore"] = map[string]any{
			"defaultBucket": bstoreBucket,
		}
	}
	if borgHall != "" {
		metanet["borg"] = map[string]any{
			"defaultHall": borgHall,
		}
	}
	if bsecretCrypt != "" {
		metanet["bsecret"] = map[string]any{
			"defaultCrypt": bsecretCrypt,
		}
	}
	brc223 := map[string]any{}
	if n.fabricSrv != nil {
		udpAP := n.fabricSrv.UDPAddr()
		if !udpAP.Addr().IsLoopback() || isLoopbackHostHeader(host) {
			brc223["udpAddr"] = udpAP.String()
		}
	}
	if n.lanRelay != nil {
		downAP := n.lanRelay.DownUDPAddr()
		if _, has := brc223["udpAddr"]; !has && (!downAP.Addr().IsLoopback() || isLoopbackHostHeader(host)) {
			brc223["udpAddr"] = downAP.String()
		}
		if pubAP := n.lanRelay.PublishAddr(); pubAP.IsValid() {
			if !pubAP.Addr().IsLoopback() || isLoopbackHostHeader(host) {
				brc223["publishAddr"] = pubAP.String()
			}
		}
	}
	if len(brc223) > 0 {
		metanet["brc223"] = brc223
	}
	// RFC 9170 / RFC 6709 capability advertisement (ignored cleanly by stock BRC-180 clients).
	metanet["nektar"] = map[string]any{
		"wireVersion":       "nkt1",
		"supportedKinds":    []int{1, 2, 3, 4},
		"cborExtensionRule": "even-critical-odd-optional",
		"transportMode":     string(n.transportMode),
	}

	writeJSONWithETag(w, r, map[string]any{
		"metanet": metanet,
	})
}
