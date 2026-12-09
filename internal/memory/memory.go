package memory

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-sev-guest/verify/trust"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/codeindex"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/jev"
	"github.com/kryptokrates/nektar/internal/jevgraph"
	"github.com/kryptokrates/nektar/internal/lattice"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	"github.com/kryptokrates/nektar/internal/tee"
	"github.com/kryptokrates/nektar/internal/vector"
	"github.com/kryptokrates/nektar/internal/zk"
)

type cachedOntologyEntry struct {
	compiled *jevgraph.CompiledOntology
	info     *DomainOntologyInfo
}

type cachedBridgeEntry struct {
	manifest *jevgraph.BridgeManifest
	info     *BridgeInfo
}

type cachedManifestEntry struct {
	loaded *LoadedOntology
}

type cachedGoGitProjection struct {
	proj    *memrepo.GoGitProjection
	commits []memrepo.CommitObject
	trees   map[string]memrepo.TreeObject
	blobs   map[string]memrepo.BlobObject
}

const (
	ReceiptsShard    = "__receipts__"
	PoliciesShard    = "__policies__"
	OntologyShard    = "__ontology__"
	RevocationsShard = "__revocations__"
	IdentityShard    = "__identity__"
	AccessLogShard   = "__access__"
	DecisionsShard   = "__decisions__"
)

// IsSystemShard reports whether shard is a reserved internal Memory-as-Law shard anchored by NektarAnchor.
func IsSystemShard(shard string) bool {
	switch strings.TrimSpace(shard) {
	case ReceiptsShard, PoliciesShard, OntologyShard, RevocationsShard, IdentityShard, AccessLogShard, DecisionsShard:
		return true
	default:
		return false
	}
}

func isValidShardRune(c rune) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '/' || c == '-'
}

// IsPrivilegedSchemaShard reports whether shard lives in the ontology (`ont-*`) or
// cross-ontology bridge (`bridge-*`) namespaces that compile into Mangle reasoning rules.
func IsPrivilegedSchemaShard(shard string) bool {
	s := strings.ToLower(strings.TrimSpace(shard))
	return strings.HasPrefix(s, OntologyRepoPrefix) || strings.HasPrefix(s, BridgeRepoPrefix)
}

// ValidateExternalImportShardName enforces safe shard names for untrusted external
// capsule and peer-pack imports, blocking both reserved system shards and privileged
// `ont-*` / `bridge-*` rule namespaces.
func ValidateExternalImportShardName(shard string) error {
	if err := ValidateShardName(shard, false); err != nil {
		return err
	}
	if IsPrivilegedSchemaShard(shard) {
		return fmt.Errorf("memory: untrusted external import cannot target privileged ontology/bridge shard %q", shard)
	}
	return nil
}

// ValidateShardName enforces safe, bounded shard names and blocks external access to reserved system shards.
func ValidateShardName(shard string, allowSystem bool) error {
	s := strings.TrimSpace(shard)
	if s == "" {
		return errors.New("memory: shard name is required")
	}
	if len(s) > 128 {
		return errors.New("memory: shard name exceeds 128 characters")
	}
	if IsSystemShard(s) {
		if allowSystem {
			return nil
		}
		return errors.New("memory: reserved system shard cannot be targeted directly")
	}
	if strings.Contains(s, "..") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") {
		return fmt.Errorf("memory: invalid shard name %q", shard)
	}
	for _, c := range s {
		if !isValidShardRune(c) {
			return fmt.Errorf("memory: invalid character in shard name %q", shard)
		}
	}
	return nil
}

// SupersessionEvent notifies subscribers (Grade S live SSE feeds) when a new fragment supersedes an older one.
type SupersessionEvent struct {
	Shard         string `json:"shard"`
	NewSeq        int64  `json:"newSeq"`
	NewLeaf       string `json:"newLeaf"`
	NewHDP        string `json:"newHdp"`
	SupersededSeq int64  `json:"supersededSeq"`
	OntologyID    string `json:"ontologyId,omitempty"`
	EdgesRoot     string `json:"edgesRoot,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Timestamp     int64  `json:"timestamp"`
}

// Config configures a NektarMemory service instance.
type Config struct {
	PolicyText           string
	PolicyDAGRules       []string // optional §14 Mangle Deductive Policy DAG rules (defaults to policy.DefaultPolicyDAGRules)
	DatalogRules         []string
	TrustedZKAuthorities []string // pinned BabyJubjub EdDSA authority pubkey hexes (§13)
	VerifyBaseURL        string   // e.g. http://127.0.0.1:8080/v1/verify
	ModelID                reasoning.ModelIdentity
	JevEvaluator           jev.Evaluator
	Embedder                   vector.Embedder // optional pluggable semantic embedder (defaults to vector.NewFromEnv(); nil degrades cleanly)
	PinnedEmbedderModel        string          // optional §2 pinned embedder model ID (refuses unpinned 60s hot-swap drift)
	DeterministicExtractorOnly bool            // §2 deterministic pure-Go jevgraph write boundary (disables external HTTP LLM extraction on write)
	EventBus                   *eventbus.Bus
	RequireCovenantAnchors bool // deprecated: Rúnar OP_PUSH_TX NektarAnchor covenants are now enabled by default
	UseCompactAnchors      bool // explicit opt-in to compact LightBSV nk\x01 PushDrop state-token anchors
}

// OntologyCommitResult summarizes a batch of DL-Lite / OWL 2 RL / deontic axioms committed to __ontology__.
type OntologyCommitResult struct {
	OntologyHead string                    `json:"ontologyHead"`
	Axioms       []reasoning.OntologyAxiom `json:"axioms"`
	RuleRefs     []reasoning.FragmentRef   `json:"ruleRefs"`
	AnchorTxID   string                    `json:"anchorTxid,omitempty"`
}

// Service is the unified v0.1 NektarMemory engine composing:
//   - pure-Go SQLite persistence (internal/store),
//   - BSV chain + BRC-100 custody + SpendGuard (internal/chain),
//   - Rúnar NektarAnchor Merkle Automaton + SPV/MMR verification (internal/contracts),
//   - Cryptographic Lattice Key Assignment (CLKA) private-by-default encryption (internal/lattice),
//   - Lightweb Borg/BRC-369 encryption + CHIRP object storage (internal/bstack),
//   - native AWS Cedar authorization anchored in __policies__ (internal/policy),
//   - Google Mangle Datalog + DL-Lite/OWL 2 RL ontology in __ontology__ + proof-carrying nektarr1 receipts (internal/reasoning).
type Service struct {
	mu               sync.RWMutex
	keyMu            sync.Mutex
	decisionMu       sync.Mutex
	hookWG           sync.WaitGroup
	shardLocks       [64]sync.Mutex
	publicChirpMu    sync.RWMutex
	publicChirps     map[[32]byte]struct{}
	projCacheMu      sync.RWMutex
	projCache        map[string]*cachedGoGitProjection
	mergedCapMu      sync.RWMutex
	mergedCapsules   map[string]string
	db               *store.DB
	port             *chain.Port
	groups           *bstack.GroupRegistry
	lattice          *lattice.Manager
	objects          bstack.ObjectStore
	policyText       string
	policyCommit     *policy.PolicyCommitment
	policyRef        *reasoning.FragmentRef
	policyDAG        *policy.PolicyDAG
	policyDAGRef     *reasoning.FragmentRef
	rules            []string
	committedRules   []reasoning.CommittedRule
	ontologyHead     string
	verifyBaseURL    string
	modelID          reasoning.ModelIdentity
	bus              *eventbus.Bus
	onRemember       func(shard string)
	onSupersede      func(ev SupersessionEvent)
	jevEval          jev.Evaluator
	ontCacheMu       sync.RWMutex
	ontCache         map[string]*cachedOntologyEntry
	bridgeCache      map[string]*cachedBridgeEntry
	manifestCache    map[string]*cachedManifestEntry
	lastActivityUnix atomic.Int64
	zkMu             sync.Mutex
	zkEng            *zk.Engine
	trustedZKAuths   map[string]bool
	revMu            sync.RWMutex
	revocationSMT    *core.SparseMerkleTree
	codeMu           sync.RWMutex
	codeWatcher      *codeindex.Watcher
	auditMu          sync.RWMutex
	auditStreamName  string
	auditStream      *bstack.BlogsStreamProducer
	auditPublish     func(ctx context.Context, topic string, beef []byte) error
	sandboxOnce      sync.Once
	sandboxEng       *sandbox.Engine
	wasmDecryptCount atomic.Int64
	teeMu            sync.RWMutex
	teeProvider      tee.Provider
	teeVault         *tee.EnclaveVault
	teeTrustedRoots  map[string][]*trust.AMDRootCerts
	unsealNonces           map[string]int64
	requireCovenantAnchors bool
	detExtractorOnly       atomic.Bool
	vecMu                  sync.RWMutex
	hybridEmbedder         vector.Embedder
	pinnedEmbedModel       string
	vecIndex               *vector.HNSW
	vecPrivate             map[string]bool
	vecLevels              map[string]int
	vecLoaded              bool
	vecModelID             string
	vecHasSkippedPrivate   bool
	vecLastPrivateRetry    time.Time
	queryVecMu             sync.Mutex
	queryVecCache          map[string]cachedQueryVec
	backfillMu             sync.Mutex
	backfillState          EmbeddingBackfillStatus
	backfillWake           chan struct{}
	backfillDone           chan struct{}
}

func resolveInitialPolicy(db *store.DB, cfgPolicy string) (string, string) {
	polName := "default"
	pol := cfgPolicy
	if strings.TrimSpace(pol) != "" {
		return polName, pol
	}
	var saved struct {
		Name string `json:"name"`
		Text string `json:"text"`
	}
	if ok, _ := db.GetJSON("cedar_policy_v1", &saved); ok && strings.TrimSpace(saved.Text) != "" {
		if saved.Name != "" {
			polName = saved.Name
		}
		return polName, saved.Text
	}
	return polName, policy.DefaultPolicySet
}

func loadPublicChirpAllowlist(db *store.DB) map[[32]byte]struct{} {
	pubChirps := make(map[[32]byte]struct{})
	if dbHashes, hErr := db.ListPublicChirpHashes(); hErr == nil {
		for _, hx := range dbHashes {
			if b, err := hex.DecodeString(strings.TrimSpace(hx)); err == nil && len(b) == 32 {
				var arr [32]byte
				copy(arr[:], b)
				pubChirps[arr] = struct{}{}
			}
		}
	}
	migrateLegacyPublicChirpHashes(db, pubChirps)
	return pubChirps
}

func migrateLegacyPublicChirpHashes(db *store.DB, pubChirps map[[32]byte]struct{}) {
	var savedPub []string
	if ok, _ := db.GetJSON("public_chirp_hashes_v1", &savedPub); !ok {
		return
	}
	var migrateHex []string
	for _, hx := range savedPub {
		b, err := hex.DecodeString(strings.TrimSpace(hx))
		if err != nil || len(b) != 32 {
			continue
		}
		var arr [32]byte
		copy(arr[:], b)
		pubChirps[arr] = struct{}{}
		migrateHex = append(migrateHex, hex.EncodeToString(b))
	}
	if len(migrateHex) == 0 {
		return
	}
	if err := db.AllowPublicChirpHashes(migrateHex, time.Now().Unix()); err != nil {
		log.Printf("memory: migrate public chirp hashes allowlist: %v", err)
		return
	}
	if dErr := db.DeleteKV("public_chirp_hashes_v1"); dErr != nil {
		log.Printf("memory: delete legacy public_chirp_hashes_v1: %v", dErr)
	}
}

// DefaultUniversalVerifyBaseURL is the fragment-preserving LightBSV `bweb` verification portal URL.
// Using `#` ensures `nektarr1.*` receipt tokens remain in the browser URL fragment (never leaked in server logs/Referers).
const DefaultUniversalVerifyBaseURL = "https://verify.nektar.run/#"

// New constructs a NektarMemory Service.
func New(db *store.DB, port *chain.Port, groups *bstack.GroupRegistry, objects bstack.ObjectStore, cfg Config) (*Service, error) {
	if db == nil || port == nil {
		return nil, errors.New("memory: db and chain port are required")
	}
	if groups == nil {
		groups = bstack.NewGroupRegistry()
	}
	if objects == nil {
		objects = bstack.NewMemoryObjectStore()
	}
	polName, pol := resolveInitialPolicy(db, cfg.PolicyText)
	pc, err := policy.Canonicalize(polName, pol)
	if err != nil {
		return nil, err
	}
	polDAG, err := resolveInitialPolicyDAG(db, cfg.PolicyDAGRules)
	if err != nil {
		return nil, err
	}
	rules := append([]string(nil), cfg.DatalogRules...)
	if len(rules) == 0 {
		var savedRules []string
		if ok, _ := db.GetJSON("mangle_rules_v1", &savedRules); ok && len(savedRules) > 0 {
			rules = savedRules
		}
	}
	baseURL := strings.TrimSpace(cfg.VerifyBaseURL)
	if baseURL == "" {
		baseURL = DefaultUniversalVerifyBaseURL
	} else if !strings.HasSuffix(baseURL, "#") {
		baseURL = strings.TrimRight(baseURL, "/")
	}
	mid := cfg.ModelID
	if mid.Kind == "" {
		mid = reasoning.ModelIdentity{Kind: "api", Provider: "nektar", Release: "v0.1"}
	}
	if port != nil {
		net := port.Network()
		groups.SetRequireOnChainBorg(net == "main" || net == "testnet")
	}
	if err := groups.SetPersistence(&dbGroupStore{db: db, port: port}); err != nil {
		return nil, fmt.Errorf("memory: load borg groups: %w", err)
	}
	latMgr := lattice.NewManager(port.DeriveLatticeRoot)
	if port != nil {
		latMgr.AttachTwoPartyECDH(port.DeriveLatticeRootWithCounterparty, port.DefaultLatticeCounterpartyPub)
	}
	if err := latMgr.SetPersistence(&dbLatticeStore{db: db}); err != nil {
		return nil, fmt.Errorf("memory: load lattice states: %w", err)
	}
	pubChirps := loadPublicChirpAllowlist(db)
	bus := cfg.EventBus
	if bus == nil {
		bus = eventbus.New()
	}
	emb := cfg.Embedder
	if emb == nil {
		emb = vector.NewFromEnv()
	}
	svc := &Service{
		publicChirps:   pubChirps,
		hybridEmbedder: emb,
		db:             db,
		port:           port,
		groups:         groups,
		lattice:        latMgr,
		objects:        objects,
		policyText:     pol,
		policyCommit:   pc,
		policyDAG:      polDAG,
		rules:          rules,
		verifyBaseURL:  baseURL,
		modelID:        mid,
		bus:            bus,
		jevEval:        cfg.JevEvaluator,
		ontCache:       make(map[string]*cachedOntologyEntry),
		bridgeCache:    make(map[string]*cachedBridgeEntry),
		manifestCache:  make(map[string]*cachedManifestEntry),
		trustedZKAuths:         make(map[string]bool),
		revocationSMT:          hydrateRevocationSMT(db),
		requireCovenantAnchors: !cfg.UseCompactAnchors,
		pinnedEmbedModel:       strings.TrimSpace(cfg.PinnedEmbedderModel),
	}
	svc.detExtractorOnly.Store(cfg.DeterministicExtractorOnly)
	for _, ap := range cfg.TrustedZKAuthorities {
		_ = svc.RegisterTrustedZKAuthority(ap)
	}
	if err := svc.hydrateLawShards(context.Background(), polName, pc, rules); err != nil {
		return nil, fmt.Errorf("memory: hydrate law shards: %w", err)
	}
	if err := svc.backfillLegacyRepos(context.Background()); err != nil {
		return nil, fmt.Errorf("memory: backfill legacy repos: %w", err)
	}
	return svc, nil
}

func (s *Service) hydratePolicyShard(ctx context.Context, polName string, pc *policy.PolicyCommitment) error {
	if polFrags, err := s.db.ListFragments(PoliciesShard); err == nil {
		for _, f := range slices.Backward(polFrags) {

			if f.Forgotten || len(f.Data) == 0 {
				continue
			}
			var rec struct {
				Hash string `json:"hash"`
			}
			if json.Unmarshal(f.Data, &rec) == nil && strings.EqualFold(rec.Hash, pc.Hash) {
				s.policyRef = &reasoning.FragmentRef{Shard: PoliciesShard, Seq: f.Seq}
				return s.hydratePolicyDAGShard(ctx)
			}
		}
	}
	stored, _, err := s.CommitSystemAuditRecord(ctx, PoliciesShard, "cedar-policy", map[string]any{
		"name":      polName,
		"hash":      pc.Hash,
		"canonical": pc.Text,
	}, false)
	if err != nil {
		return fmt.Errorf("commit initial policy to %s: %w", PoliciesShard, err)
	}
	if stored != nil {
		s.policyRef = &reasoning.FragmentRef{Shard: PoliciesShard, Seq: stored.Seq}
	}
	return s.hydratePolicyDAGShard(ctx)
}

func resolveInitialPolicyDAG(db *store.DB, cfgRules []string) (*policy.PolicyDAG, error) {
	if len(cfgRules) > 0 {
		return policy.CompilePolicyDAG(cfgRules)
	}
	var saved []string
	if ok, _ := db.GetJSON("mangle_policy_dag_v1", &saved); ok && len(saved) > 0 {
		return policy.CompilePolicyDAG(saved)
	}
	return policy.CompilePolicyDAG(nil)
}

func (s *Service) hydratePolicyDAGShard(ctx context.Context) error {
	if s.policyDAG == nil {
		return nil
	}
	wantRoot := s.policyDAG.RootHex()
	if polFrags, err := s.db.ListFragments(PoliciesShard); err == nil {
		for _, f := range slices.Backward(polFrags) {
			if f.Forgotten || len(f.Data) == 0 {
				continue
			}
			var rec struct {
				Kind    string `json:"kind"`
				RootHex string `json:"rootHex"`
			}
			if json.Unmarshal(f.Data, &rec) == nil && rec.Kind == "mangle-policy-dag" && strings.EqualFold(rec.RootHex, wantRoot) {
				s.policyDAGRef = &reasoning.FragmentRef{Shard: PoliciesShard, Seq: f.Seq}
				return nil
			}
		}
	}
	stored, _, err := s.CommitSystemAuditRecord(ctx, PoliciesShard, "mangle-policy-dag", map[string]any{
		"kind":    "mangle-policy-dag",
		"rootHex": wantRoot,
		"rules":   s.policyDAG.Rules(),
	}, false)
	if err != nil {
		return fmt.Errorf("commit initial PolicyDAG to %s: %w", PoliciesShard, err)
	}
	if stored != nil {
		s.policyDAGRef = &reasoning.FragmentRef{Shard: PoliciesShard, Seq: stored.Seq}
	}
	return nil
}

func extractStoredAxiomRules(data []byte) []string {
	var ax struct {
		CompiledRule  string   `json:"compiledRule"`
		CompiledRules []string `json:"compiledRules"`
		RuleText      string   `json:"ruleText"`
		RuleHash      string   `json:"ruleHash"`
	}
	if json.Unmarshal(data, &ax) != nil {
		return nil
	}
	switch {
	case len(ax.CompiledRules) > 0:
		return ax.CompiledRules
	case strings.TrimSpace(ax.CompiledRule) != "":
		return []string{strings.TrimSpace(ax.CompiledRule)}
	case strings.TrimSpace(ax.RuleText) != "":
		return []string{strings.TrimSpace(ax.RuleText)}
	default:
		return nil
	}
}

func (s *Service) hydrateOntologyShard(ctx context.Context, initRules []string) error {
	seenRuleHash := make(map[string]bool)
	if ontFrags, err := s.db.ListFragments(OntologyShard); err == nil {
		callerPub := ""
		if s.port != nil {
			callerPub = s.port.IdentityPubHex()
		}
		openOpts := openPlaintextOpts{principal: ownerPrincipal(), callerPub: callerPub}
		for _, f := range ontFrags {
			if f.Forgotten {
				continue
			}
			raw := f.Data
			if len(raw) == 0 && len(f.Ciphertext) > 0 {
				if pt, ok := s.openFragmentPlaintext(ctx, f, openOpts); ok {
					raw = pt
				}
			}
			if len(raw) == 0 {
				continue
			}
			s.committedRules = appendUniqueCommittedRulesAtLevel(
				s.committedRules,
				seenRuleHash,
				reasoning.FragmentRef{Shard: OntologyShard, Seq: f.Seq},
				extractStoredAxiomRules(raw),
				f.Level,
			)
		}
	}
	// Ensure any initial rules from Config or kv are committed into __ontology__.
	for _, r := range initRules {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		rh := reasoning.ComputeRuleHash(trimmed)
		if seenRuleHash[rh] {
			continue
		}
		stored, _, err := s.CommitSystemAuditRecord(ctx, OntologyShard, "mangle-rule", map[string]any{
			"kind":          string(reasoning.AxiomMangleRule),
			"compiledRule":  trimmed,
			"compiledRules": []string{trimmed},
			"ruleHash":      rh,
		}, false)
		if err != nil {
			return fmt.Errorf("commit initial rule to %s: %w", OntologyShard, err)
		}
		seenRuleHash[rh] = true
		ref := reasoning.FragmentRef{Shard: OntologyShard, Seq: stored.Seq}
		s.committedRules = append(s.committedRules, reasoning.CommittedRule{
			RuleText: trimmed,
			Ref:      &ref,
			RuleHash: rh,
		})
	}
	return nil
}

// hydrateLawShards loads previously committed __policies__ and __ontology__ fragments on startup
// and ensures the active Cedar policy and any configured Mangle rules are committed as immutable memory.
func (s *Service) hydrateLawShards(ctx context.Context, polName string, pc *policy.PolicyCommitment, initRules []string) error {
	if err := s.hydratePolicyShard(ctx, polName, pc); err != nil {
		return err
	}
	if err := s.hydrateOntologyShard(ctx, initRules); err != nil {
		return err
	}
	s.syncRulesFromCommittedLocked()
	return nil
}

func (s *Service) syncRulesFromCommittedLocked() {
	rules := make([]string, 0, len(s.committedRules))
	var headBuf []byte
	headBuf = append(headBuf, core.TagOntologyV1...)
	for _, cr := range s.committedRules {
		rules = append(rules, cr.RuleText)
		headBuf = append(headBuf, []byte(cr.RuleHash)...)
	}
	s.rules = rules
	if len(s.committedRules) == 0 {
		s.ontologyHead = ""
	} else {
		s.ontologyHead = core.ToHex(core.SHA256(headBuf))
	}
}

// AllowPublicChirpHashes registers CHIRP DAG object hashes that may be fetched unauthenticated via /v1/chirp/{hash}
// and persists the allowlist incrementally in SQLite in O(k) so intentionally published packs survive daemon restarts.
func (s *Service) AllowPublicChirpHashes(hashes ...[32]byte) {
	if len(hashes) == 0 {
		return
	}
	var newHex []string
	s.publicChirpMu.Lock()
	for _, h := range hashes {
		if _, exists := s.publicChirps[h]; !exists {
			s.publicChirps[h] = struct{}{}
			newHex = append(newHex, hex.EncodeToString(h[:]))
		}
	}
	s.publicChirpMu.Unlock()
	if len(newHex) > 0 && s.db != nil {
		if err := s.db.AllowPublicChirpHashes(newHex, time.Now().Unix()); err != nil {
			log.Printf("memory: persist public chirp hashes: %v", err)
		}
	}
}

// RevokePublicChirpHashes removes CHIRP DAG object hashes from the public unauthenticated allowlist
// and deletes them incrementally in SQLite in O(k) (called when shredding forgotten fragments).
func (s *Service) RevokePublicChirpHashes(hashes ...[32]byte) {
	if len(hashes) == 0 {
		return
	}
	var delHex []string
	s.publicChirpMu.Lock()
	for _, h := range hashes {
		if _, exists := s.publicChirps[h]; exists {
			delete(s.publicChirps, h)
			delHex = append(delHex, hex.EncodeToString(h[:]))
		}
	}
	s.publicChirpMu.Unlock()
	if len(delHex) > 0 && s.db != nil {
		if err := s.db.RevokePublicChirpHashes(delHex); err != nil {
			log.Printf("memory: revoke public chirp hashes: %v", err)
		}
	}
}

// IsPublicChirp reports whether hash h belongs to an intentionally published public CHIRP closure.
func (s *Service) IsPublicChirp(h [32]byte) bool {
	s.publicChirpMu.RLock()
	_, ok := s.publicChirps[h]
	s.publicChirpMu.RUnlock()
	return ok
}

func (s *Service) lockShard(shard string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(shard))
	m := &s.shardLocks[h.Sum32()%uint32(len(s.shardLocks))]
	m.Lock()
	return m.Unlock
}

// SetOnRemember registers an optional hook invoked whenever a new fragment is committed to a shard
// (used to trigger durable Restate AnchorCadence scheduling).
func (s *Service) SetOnRemember(fn func(shard string)) {
	s.mu.Lock()
	s.onRemember = fn
	s.mu.Unlock()
}

// SetOnSupersede registers an optional hook invoked whenever a non-dedup fragment supersedes
// an older fragment via Supersedes or core.RefinementSupersedes (powering Grade S live SSE feeds).
func (s *Service) SetOnSupersede(fn func(ev SupersessionEvent)) {
	s.mu.Lock()
	s.onSupersede = fn
	s.mu.Unlock()
}

// SetEventBus attaches the process-wide zero-polling EventBus for instant shard & Grade S notifications.
func (s *Service) SetEventBus(b *eventbus.Bus) {
	s.mu.Lock()
	s.bus = b
	s.mu.Unlock()
}

// EventBus returns the attached EventBus, if any.
func (s *Service) EventBus() *eventbus.Bus {
	s.mu.RLock()
	b := s.bus
	s.mu.RUnlock()
	return b
}

func (s *Service) notifyRemember(shard string) {
	if strings.TrimSpace(shard) == "" {
		return
	}
	s.mu.RLock()
	hook := s.onRemember
	bus := s.bus
	s.mu.RUnlock()
	if bus != nil {
		bus.Publish("shard:"+shard, "fragment_committed", map[string]any{"shard": shard})
	}
	if hook != nil {
		s.hookWG.Add(1)
		go func(sh string) {
			defer s.hookWG.Done()
			hook(sh)
		}(shard)
	}
}

// Close waits for all in-flight asynchronous hooks to finish draining and zeroes in-RAM enclave keys/modules.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.closeCodeWatcher()
	s.closeTEEEnclave()
	if s.sandboxEng != nil {
		_ = s.sandboxEng.Close()
	}
	s.hookWG.Wait()
	s.closeAuditStream()
	return nil
}

func (s *Service) DB() *store.DB                 { return s.db }
func (s *Service) Chain() *chain.Port            { return s.port }
func (s *Service) Groups() *bstack.GroupRegistry { return s.groups }
func (s *Service) Lattice() *lattice.Manager     { return s.lattice }
func (s *Service) Objects() bstack.ObjectStore   { return s.objects }

// SetJevEvaluator attaches or replaces the self-hosted System One evaluator used by JevGraph extraction & alignment.
func (s *Service) SetJevEvaluator(eval jev.Evaluator) {
	s.mu.Lock()
	s.jevEval = eval
	s.mu.Unlock()
}

// JevEvaluator returns the configured System One evaluator, or nil when running offline/deterministic.
func (s *Service) JevEvaluator() jev.Evaluator {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.jevEval
}

func (s *Service) PolicyCommit() *policy.PolicyCommitment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policyCommit
}

func (s *Service) PolicyRef() *reasoning.FragmentRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.policyRef == nil {
		return nil
	}
	cp := *s.policyRef
	return &cp
}

func (s *Service) OntologyHead() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ontologyHead
}

func (s *Service) CommittedRules() []reasoning.CommittedRule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]reasoning.CommittedRule, len(s.committedRules))
	copy(out, s.committedRules)
	return out
}

// SetPolicy updates the active Cedar policy set atomically, verifies zero Conflict(pi) against PolicyDAG (§14),
// commits it with policy refinement lineage into __policies__, and persists it to SQLite. Fails closed on any error.
func (s *Service) SetPolicy(name, text string) (*policy.PolicyCommitment, error) {
	pc, err := policy.Canonicalize(name, text)
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	dag := s.policyDAG
	prevCommit := s.policyCommit
	var prevRef *reasoning.FragmentRef
	if s.policyRef != nil {
		cp := *s.policyRef
		prevRef = &cp
	}
	s.mu.RUnlock()

	if conflicts, cErr := policy.DetectPolicyConflicts(text, dag); cErr != nil {
		return nil, cErr
	} else if len(conflicts) > 0 {
		return nil, fmt.Errorf("memory: policy conflict detected (§14): %s", strings.Join(conflicts, "; "))
	}
	payload := map[string]any{
		"name":      name,
		"hash":      pc.Hash,
		"canonical": pc.Text,
	}
	if prevRef != nil && prevCommit != nil {
		payload["prevSeq"] = prevRef.Seq
		payload["prevHash"] = prevCommit.Hash
		if edge, eErr := policy.FinalizePolicyEdge(policy.PolicyEdgeCommitment{
			ParentHash: prevCommit.Hash,
			ChildHash:  pc.Hash,
			Timestamp:  time.Now().Unix(),
		}); eErr == nil {
			payload["inheritanceEdge"] = edge
		}
	}
	stored, _, err := s.CommitSystemAuditRecord(context.Background(), PoliciesShard, "cedar-policy", payload, false)
	if err != nil {
		return nil, fmt.Errorf("memory: commit cedar policy to %s: %w", PoliciesShard, err)
	}
	if err := s.db.SetJSON("cedar_policy_v1", map[string]string{"name": name, "text": text}); err != nil {
		return nil, fmt.Errorf("memory: persist cedar policy: %w", err)
	}
	s.mu.Lock()
	s.policyText = text
	s.policyCommit = pc
	if stored != nil {
		s.policyRef = &reasoning.FragmentRef{Shard: PoliciesShard, Seq: stored.Seq}
	}
	s.mu.Unlock()
	return pc, nil
}

// AddRules appends Mangle Datalog rules, commits each rule as an immutable fragment in __ontology__,
// and persists rules to SQLite. Fails closed on any error so RAM and disk never diverge.
func (s *Service) AddRules(rules ...string) error {
	ctx := context.Background()
	var added []reasoning.CommittedRule
	for _, r := range rules {
		trimmed := strings.TrimSpace(r)
		if trimmed == "" {
			continue
		}
		rh := reasoning.ComputeRuleHash(trimmed)
		stored, _, err := s.CommitSystemAuditRecord(ctx, OntologyShard, "mangle-rule", map[string]any{
			"kind":          string(reasoning.AxiomMangleRule),
			"compiledRule":  trimmed,
			"compiledRules": []string{trimmed},
			"ruleHash":      rh,
		}, false)
		if err != nil {
			return fmt.Errorf("memory: commit rule to %s: %w", OntologyShard, err)
		}
		ref := reasoning.FragmentRef{Shard: OntologyShard, Seq: stored.Seq}
		added = append(added, reasoning.CommittedRule{
			RuleText: trimmed,
			Ref:      &ref,
			RuleHash: rh,
		})
	}
	s.mu.Lock()
	seen := make(map[string]bool, len(s.committedRules))
	for _, cr := range s.committedRules {
		seen[cr.RuleHash] = true
	}
	nextCommitted := append([]reasoning.CommittedRule(nil), s.committedRules...)
	for _, cr := range added {
		if !seen[cr.RuleHash] {
			seen[cr.RuleHash] = true
			nextCommitted = append(nextCommitted, cr)
		}
	}
	nextRules := make([]string, 0, len(nextCommitted))
	for _, cr := range nextCommitted {
		nextRules = append(nextRules, cr.RuleText)
	}
	s.mu.Unlock()

	if err := s.db.SetJSON("mangle_rules_v1", nextRules); err != nil {
		return fmt.Errorf("memory: persist mangle rules: %w", err)
	}
	s.mu.Lock()
	s.committedRules = nextCommitted
	s.syncRulesFromCommittedLocked()
	s.mu.Unlock()
	return nil
}

// CommitOntologyAxioms compiles DL-Lite / OWL 2 RL / deontic axioms into stratified Mangle rules,
// verifies consistency, commits each axiom into __ontology__, updates OntologyHead, and optionally anchors __ontology__.
func (s *Service) CommitOntologyAxioms(ctx context.Context, axioms []reasoning.OntologyAxiom, autoAnchor bool) (*OntologyCommitResult, error) {
	if len(axioms) == 0 {
		return nil, errors.New("memory: at least one ontology axiom is required")
	}
	type compiledAx struct {
		axiom reasoning.OntologyAxiom
		rules []string
	}
	finalized := make([]reasoning.OntologyAxiom, 0, len(axioms))
	compiledList := make([]compiledAx, 0, len(axioms))
	var allCompiledRules []string
	for i, ax := range axioms {
		f, rules, err := reasoning.FinalizeAxiom(ax)
		if err != nil {
			return nil, fmt.Errorf("memory: axiom %d invalid: %w", i, err)
		}
		finalized = append(finalized, f)
		compiledList = append(compiledList, compiledAx{axiom: f, rules: rules})
		allCompiledRules = append(allCompiledRules, rules...)
	}
	s.mu.RLock()
	cumulativeTBox := make([]string, 0, len(s.rules)+len(allCompiledRules))
	cumulativeTBox = append(cumulativeTBox, s.rules...)
	s.mu.RUnlock()
	cumulativeTBox = append(cumulativeTBox, allCompiledRules...)
	if rep, err := reasoning.CheckOntologyConsistency(nil, cumulativeTBox); err != nil {
		return nil, fmt.Errorf("memory: ontology consistency check failed: %w", err)
	} else if rep != nil && !rep.Consistent {
		return nil, fmt.Errorf("memory: inconsistent ontology (conflicts=%v violations=%v)", rep.Conflicts, rep.DeonticViolations)
	}

	var added []reasoning.CommittedRule
	var refs []reasoning.FragmentRef
	for _, item := range compiledList {
		ax := item.axiom
		primaryRule := ""
		if len(item.rules) > 0 {
			primaryRule = item.rules[0]
		}
		stored, _, err := s.CommitSystemAuditRecordAtLevel(ctx, OntologyShard, "ontology-axiom", ax.Level, map[string]any{
			"id":            ax.ID,
			"kind":          string(ax.Kind),
			"subject":       ax.Subject,
			"object":        ax.Object,
			"ruleText":      ax.RuleText,
			"level":         ax.Level,
			"compiledRule":  primaryRule,
			"compiledRules": item.rules,
			"axiomHash":     ax.Hash,
		}, false)
		if err != nil {
			return nil, fmt.Errorf("memory: commit axiom to %s: %w", OntologyShard, err)
		}
		ref := reasoning.FragmentRef{Shard: OntologyShard, Seq: stored.Seq}
		refs = append(refs, ref)
		for _, rt := range item.rules {
			rc := ref
			added = append(added, reasoning.CommittedRule{
				RuleText: rt,
				Ref:      &rc,
				RuleHash: reasoning.ComputeRuleHash(rt),
				Level:    ax.Level,
			})
		}
	}

	s.mu.Lock()
	seen := make(map[string]bool, len(s.committedRules))
	for _, cr := range s.committedRules {
		seen[cr.RuleHash] = true
	}
	nextCommitted := append([]reasoning.CommittedRule(nil), s.committedRules...)
	for _, cr := range added {
		if !seen[cr.RuleHash] {
			seen[cr.RuleHash] = true
			nextCommitted = append(nextCommitted, cr)
		}
	}
	nextRules := make([]string, 0, len(nextCommitted))
	for _, cr := range nextCommitted {
		nextRules = append(nextRules, cr.RuleText)
	}
	s.mu.Unlock()

	if err := s.db.SetJSON("mangle_rules_v1", nextRules); err != nil {
		return nil, fmt.Errorf("memory: persist ontology rules: %w", err)
	}
	s.mu.Lock()
	s.committedRules = nextCommitted
	s.syncRulesFromCommittedLocked()
	head := s.ontologyHead
	s.mu.Unlock()

	var anchorTxID string
	if autoAnchor && s.port != nil {
		batch, err := s.AnchorShard(ctx, OntologyShard)
		if err != nil {
			return nil, err
		}
		if batch != nil {
			anchorTxID = batch.TxID
		}
	}
	return &OntologyCommitResult{
		OntologyHead: head,
		Axioms:       finalized,
		RuleRefs:     refs,
		AnchorTxID:   anchorTxID,
	}, nil
}

// PolicyDAG returns the active Merkle-committed Mangle Deductive Policy DAG (§14).
func (s *Service) PolicyDAG() *policy.PolicyDAG {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policyDAG
}

// PolicyDAGRef returns the __policies__ fragment ref where the active PolicyDAG root is committed.
func (s *Service) PolicyDAGRef() *reasoning.FragmentRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.policyDAGRef == nil {
		return nil
	}
	cp := *s.policyDAGRef
	return &cp
}

// SetPolicyDAG compiles a new Mangle Deductive Policy DAG (§14), verifies structural level isolation and zero Conflict(pi),
// commits its Merkle root + rules + inheritance lineage into __policies__, and atomically activates it alongside Cedar.
func (s *Service) SetPolicyDAG(rules []string) (*policy.PolicyDAG, error) {
	dag, err := policy.CompilePolicyDAG(rules)
	if err != nil {
		return nil, err
	}
	if err := policy.ProvePolicyDAGLevelIsolation(dag); err != nil {
		return nil, err
	}
	s.mu.RLock()
	polText := s.policyText
	prevDAG := s.policyDAG
	var prevRef *reasoning.FragmentRef
	if s.policyDAGRef != nil {
		cp := *s.policyDAGRef
		prevRef = &cp
	}
	s.mu.RUnlock()

	if conflicts, cErr := policy.DetectPolicyConflicts(polText, dag); cErr != nil {
		return nil, cErr
	} else if len(conflicts) > 0 {
		return nil, fmt.Errorf("memory: PolicyDAG conflict detected (§14): %s", strings.Join(conflicts, "; "))
	}
	payload := map[string]any{
		"kind":    "mangle-policy-dag",
		"rootHex": dag.RootHex(),
		"rules":   dag.Rules(),
	}
	if prevRef != nil && prevDAG != nil {
		payload["prevSeq"] = prevRef.Seq
		payload["prevRootHex"] = prevDAG.RootHex()
		if edge, eErr := policy.FinalizePolicyEdge(policy.PolicyEdgeCommitment{
			ParentHash: prevDAG.RootHex(),
			ChildHash:  dag.RootHex(),
			Timestamp:  time.Now().Unix(),
		}); eErr == nil {
			payload["inheritanceEdge"] = edge
		}
	}
	stored, _, err := s.CommitSystemAuditRecord(context.Background(), PoliciesShard, "mangle-policy-dag", payload, false)
	if err != nil {
		return nil, fmt.Errorf("memory: commit PolicyDAG to %s: %w", PoliciesShard, err)
	}
	if err := s.db.SetJSON("mangle_policy_dag_v1", dag.Rules()); err != nil {
		return nil, fmt.Errorf("memory: persist PolicyDAG: %w", err)
	}
	s.mu.Lock()
	s.policyDAG = dag
	if stored != nil {
		s.policyDAGRef = &reasoning.FragmentRef{Shard: PoliciesShard, Seq: stored.Seq}
	}
	s.mu.Unlock()
	return dag, nil
}

// ProvePolicyAuthorization evaluates the conjoined Cedar ∧ PolicyDAG authorizer and returns the
// Merkle-proven PolicyDAGProof when permitted (§14).
func (s *Service) ProvePolicyAuthorization(principal policy.Principal, action string, resource policy.Resource) (*policy.PolicyDAGProof, error) {
	dec, err := s.AuthorizeAction(principal, action, resource)
	if err != nil {
		return nil, err
	}
	if !dec.Allow {
		return nil, errors.New("memory: authorization denied by conjoined Cedar ∧ PolicyDAG ∧ DeonticOntology policy")
	}
	s.mu.RLock()
	dag := s.policyDAG
	s.mu.RUnlock()
	if dag == nil {
		return nil, errors.New("memory: PolicyDAG not initialized")
	}
	proof, ok, err := dag.EvaluateAndProve(principal, action, resource)
	if err != nil {
		return nil, err
	}
	if !ok || proof == nil {
		return nil, errors.New("memory: PolicyDAG proof generation failed")
	}
	return proof, nil
}

// AuthorizeAction evaluates the conjoined active AWS Cedar policy ∧ Mangle Deductive Policy DAG
// ∧ committed __ontology__ deontic prohibitions (§14) for any action.
func (s *Service) AuthorizeAction(principal policy.Principal, action string, resource policy.Resource) (policy.Decision, error) {
	return s.AuthorizeActionWithContext(principal, action, resource, nil)
}
