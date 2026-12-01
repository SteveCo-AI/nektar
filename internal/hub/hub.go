package hub

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	"github.com/lightwebinc/bbox/boxrec"
	bboxmod "github.com/lightwebinc/bbox/module"
	"github.com/lightwebinc/bcommon/acceptance"
	"github.com/lightwebinc/bcommon/module"
	"github.com/lightwebinc/bcommon/payee"
	"github.com/lightwebinc/bcommon/termsroute"
	bdnsmod "github.com/lightwebinc/bdns/module"
	"github.com/lightwebinc/bdns/zonerec"
	bfingermod "github.com/lightwebinc/bfinger/module"
	blogsmod "github.com/lightwebinc/blogs/module"
	"github.com/lightwebinc/borg/borgrec"
	borgmod "github.com/lightwebinc/borg/module"
	bsecretmod "github.com/lightwebinc/bsecret/module"
	bstoremod "github.com/lightwebinc/bstore/module"
	"github.com/lightwebinc/bstore/storerec"
	bwebmod "github.com/lightwebinc/bweb/module"
	"github.com/lightwebinc/bweb/siterec"
	oespv "github.com/lightwebinc/overlay-bridge/pkg/spv"
	"github.com/lightwebinc/shard-common/interest"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/eventbus"
	"github.com/kryptokrates/nektar/internal/fabric"
)

// TransportMode selects how Hub-to-Hub live propagation operates (RFC-004 / 1BSV Papers 006/008/009/010).
type TransportMode string

const (
	// TransportPlane (default) keeps internal Hub propagation completely OFF so stock Apache-2.0
	// lightwebinc/overlay-bridge delivers BRC-149 objects & BRC-135 headers (Paper 008).
	TransportPlane TransportMode = "plane"
	// TransportLanRelay embeds stock lightwebinc/interest-relay/relay + publish so a single
	// LAN/dev/private cluster aggregates BRC-223 topic interest without external sidecars.
	TransportLanRelay TransportMode = "lan-relay"
	// TransportUnicast disables live Hub-to-Hub propagation; publishers fan out via bcommon/unicast
	// and Hubs backfill offline gaps via bcommon/replay (Paper 009 §4.5).
	TransportUnicast TransportMode = "unicast"
)

// Config configures the embedded v0.1 Go Overlay Hub.
type Config struct {
	Network              string
	DBPath               string   // durable SQLite path (empty -> ":memory:")
	Lanes                []string // optional hex nibble subset (e.g. ["0","1","2","3"]); empty mounts all 0..f
	EnableFinger         bool          // mounts lightwebinc/bfinger/module (tm_finger, ls_finger)
	EnableBbox           bool          // mounts lightwebinc/bbox/module (zero-config default office when BBOX_OFFICES unset)
	EnableBlogs          bool          // mounts lightwebinc/blogs/module when getenv configures BLOGS_STREAMS
	EnableBorg           bool          // mounts lightwebinc/borg/module (zero-config default hall when BORG_HALLS unset)
	EnableBsecret        bool          // mounts lightwebinc/bsecret/module (zero-config default crypt when BSECRET_CRYPTS unset)
	EnableBstore         bool          // mounts lightwebinc/bstore/module (zero-config default bucket when BSTORE_BUCKETS unset)
	EnableBdns           bool          // mounts lightwebinc/bdns/module (ls_bdns + tm_bdns_<zone>, dynamic zone carry)
	EnableBweb           bool          // mounts lightwebinc/bweb/module (ls_bweb + tm_bweb_<site>, dynamic site onboarding)
	EnableFabric         bool          // starts embedded BRC-223 topic interest receiver + BRC-149 TCP distributor
	FabricUDPListen      string        // optional UDP address for BRC-223 interest datagrams (default "127.0.0.1:0")
	LanRelayConfig       *fabric.LanRelayConfig
	EventBus             *eventbus.Bus
	HandleResolver       http.HandlerFunc
	MaxAdmitsPerMin      int // per-pubkey admission rate limit (default 120/min)
	OnBountySubmit       BountyHandler
	Getenv               func(string) string
	ChainTracker         chaintracker.ChainTracker
	HeaderHandler        http.Handler // optional sovereign Header Store serving /v1/tip, /v1/root/{height}, /v1/header/{hash}
	TransportMode        TransportMode
	PropagationOff       bool
	DemandDrivenUpstream bool // Leaf subscribes to Spine strictly for the union of active downstream topics
	Fees                 FeeSchedule
	FeeCollector         FeeCollector
	PrefixSecret         []byte
	UpstreamSpines       []string
	EgressAuthSigner     func(action, aud string, cursor int64, domainsCSV string) (pub, ts, nonce, sig string, err error)
	OnEgressTopup        func(ctx context.Context, spineURL string, minTopupSats uint64) error
	ZKTLSWitnessPubHex   string
	ZKTLSSignDigest      func(digest []byte) ([]byte, error)
}

// Node is a durable, self-contained Go overlay hub serving BRC-22 /submit, BRC-24 /lookup,
// BRC-180 /manifest.json, BRC-223 topic interest fabric, numbered/cursored SSE /events,
// native Lightweb bbox / bfinger / bstore modules, and /bounties (RFC-004: zero gossip, zero pseudo-plane).
type Node struct {
	mu                   sync.RWMutex
	admitMu              sync.Mutex     // legacy fallback lock for non-lane topics
	laneAdmitMu          [16]sync.Mutex // 16 per-lane admit locks so all 16 nibble lanes admit in parallel
	feeCollectMu         sync.Mutex     // serializes UnminedFastExposure checks with ClaimFeePaymentAtomic + RecordFeeLedger
	downInterestMu       sync.Mutex
	downTopicRefs        map[string]int
	downInterestWake     chan struct{}
	demandDrivenUpstream bool
	net                  string
	host                 *simpleHost
	store                *Store
	objects              bstack.ObjectStore
	bstoreProvider       hubBstoreProvider
	oeStore              *OverlayStore
	oeEngine             *engine.Engine
	spvVerifier          *oespv.Verifier
	fabricSrv            *fabric.HubInterestServer
	lanRelay             *fabric.LanRelayServer
	eventBus             *eventbus.Bus
	handleResolver       http.HandlerFunc
	defaultBboxOffice    string
	defaultBstoreBucket  string
	defaultBorgHall      string
	defaultBsecretCrypt  string
	defaultBlogsStream   string
	bdnsMounted          *bdnsmod.Mounted
	bwebMounted          *bwebmod.Mounted
	bwebSites            [][32]byte
	modCtx               context.Context
	modCancel            context.CancelFunc
	modClosers           []io.Closer
	modOutputs           map[string]modOutputEntry
	modOutOrder          []string
	adminTopicLeases     map[string]map[string]time.Time
	poisonSkipped        atomic.Uint64
	marketLS             *bstack.MarketLookupService
	topics               map[string]module.TopicManager
	lookups              map[string]module.LookupService
	restoreTopics        map[string][]string
	replayers            map[string]module.Replayer
	replayWalkMu         sync.Mutex
	replayCursors        map[string]any
	subs                 map[*sseSubscriber]map[string]bool
	subsByPub            map[string]map[*sseSubscriber]struct{}
	sseBufSize           int
	pubBudget            *termsroute.KeyedBudget
	seenRequests         *termsroute.SeenRequests
	handshakeBudget      *termsroute.HandshakeBudget
	payeeBook            payee.Book
	payeeLedgerPath      string
	maxPerMin            int
	tracker              chaintracker.ChainTracker
	headerHandler        http.Handler
	transportMode        TransportMode
	propagationOff       bool
	guard                *bridgeGuard
	bountyHandler        BountyHandler
	workHandler          WorkHandler
	workTasks            map[string]WorkTask
	workPerPubCapSats    uint64
	workGlobalCapSats    uint64
	fees                 FeeSchedule
	feeCollector         FeeCollector
	feeExposure          *acceptance.Exposure
	feeClaims            *payee.Claims
	prefixSecret         []byte
	spinePeers           map[string]bool
	upstreamSpines       []string
	egressAuthSigner     func(action, aud string, cursor int64, domainsCSV string) (pub, ts, nonce, sig string, err error)
	onEgressTopup        func(ctx context.Context, spineURL string, minTopupSats uint64) error
	httpClient           *http.Client
	sseClient            *http.Client
	stopCh               chan struct{}
	closeOnce            sync.Once
	sseStopCh            chan struct{}
	sseCloseOnce         sync.Once
	wg                   sync.WaitGroup
	zktlsMu              sync.Mutex
	zktlsPubHex          string
	zktlsSigner          func(digest []byte) ([]byte, error)
	allowTestLoopback    bool
}

// NewNode constructs an embedded durable Hub Node mounting Nektar's market lanes + Lightweb Go modules.
func NewNode(cfg Config) (*Node, error) {
	net := cfg.Network
	if net == "" {
		net = "regtest"
	}
	if (net == "main" || net == "testnet") && cfg.ChainTracker == nil {
		return nil, fmt.Errorf("hub: witnessed ChainTracker is required on live network %q", net)
	}
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	st, err := openHubStore(cfg, getenv)
	if err != nil {
		return nil, err
	}
	fees, prefixSecret, err := resolveHubFeesAndSecret(cfg, getenv, st)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	maxPerMin := cfg.MaxAdmitsPerMin
	if maxPerMin <= 0 {
		maxPerMin = 60_000
	}
	tMode, propOff := resolveHubTransport(cfg, getenv)
	demandUp := cfg.DemandDrivenUpstream || strings.EqualFold(strings.TrimSpace(getenv("NEKTAR_HUB_DEMAND_UPSTREAM")), "1")

	pubBudget, _ := termsroute.NewKeyedBudget(termsroute.ResponseBudgetConfig{
		PerSec: float64(maxPerMin) / 60.0,
		Burst:  maxPerMin,
	}, maxRateBuckets, nil)
	hsBudget, _ := termsroute.NewHandshakeBudget(termsroute.DefaultBudget, nil)

	modCtx, modCancel := context.WithCancel(context.Background())
	n := &Node{
		net:                  net,
		host:                 newSimpleHost(),
		store:                st,
		eventBus:             cfg.EventBus,
		handleResolver:       cfg.HandleResolver,
		downTopicRefs:        make(map[string]int),
		downInterestWake:     make(chan struct{}, 1),
		demandDrivenUpstream: demandUp,
		modCtx:               modCtx,
		modCancel:            modCancel,
		modOutputs:           make(map[string]modOutputEntry),
		adminTopicLeases:     make(map[string]map[string]time.Time),
		topics:               make(map[string]module.TopicManager),
		lookups:              make(map[string]module.LookupService),
		restoreTopics:        make(map[string][]string),
		replayers:            make(map[string]module.Replayer),
		replayCursors:        make(map[string]any),
		subs:                 make(map[*sseSubscriber]map[string]bool),
		subsByPub:            make(map[string]map[*sseSubscriber]struct{}),
		pubBudget:            pubBudget,
		seenRequests:         termsroute.NewSeenRequests(termsroute.MaxSeenRequests),
		handshakeBudget:      hsBudget,
		maxPerMin:            maxPerMin,
		tracker:              cfg.ChainTracker,
		headerHandler:        cfg.HeaderHandler,
		transportMode:        tMode,
		propagationOff:       propOff,
		guard:                newBridgeGuard(),
		bountyHandler:        cfg.OnBountySubmit,
		fees:                 fees,
		feeCollector:         cfg.FeeCollector,
		feeExposure:          acceptance.NewExposure(),
		feeClaims:            &payee.Claims{},
		prefixSecret:         prefixSecret,
		spinePeers:           normalizeSpinePeerSet(fees.SpinePeerPubs),
		upstreamSpines:       dedupeUpstreamSpines(cfg.UpstreamSpines),
		egressAuthSigner:     cfg.EgressAuthSigner,
		onEgressTopup:        cfg.OnEgressTopup,
		zktlsPubHex:          strings.ToLower(strings.TrimSpace(cfg.ZKTLSWitnessPubHex)),
		zktlsSigner:          cfg.ZKTLSSignDigest,
		httpClient:           core.SafeHTTPClientForNetwork(net, 20*time.Second),
		sseClient:            core.SafeHTTPClientForNetwork(net, 0),
		stopCh:               make(chan struct{}),
		sseStopCh:            make(chan struct{}),
	}

	cleanupFail := func(err error) (*Node, error) {
		modCancel()
		n.wg.Wait()
		for _, c := range n.modClosers {
			_ = c.Close()
		}
		if n.fabricSrv != nil {
			_ = n.fabricSrv.Close()
		}
		if n.lanRelay != nil {
			_ = n.lanRelay.Close()
		}
		if n.oeStore != nil {
			_ = n.oeStore.Close()
		}
		_ = st.Close()
		return nil, err
	}

	if err := n.initOverlayEngine(context.Background(), cfg.DBPath); err != nil {
		return cleanupFail(err)
	}
	isDisk, stateBaseDir, err := initHubStateDir(cfg.DBPath)
	if err != nil {
		return cleanupFail(err)
	}
	if isDisk {
		n.payeeLedgerPath = filepath.Join(stateBaseDir, termsroute.LedgerFile)
	}
	n.objects = openHubObjectStore(isDisk, stateBaseDir, getenv("NEKTAR_PUBLIC_URL"))
	if pErr := n.mountOptionalBstoreProvider(getenv); pErr != nil {
		return nil, fmt.Errorf("hub bstore provider: %w", pErr)
	}

	if err := n.mountHubModules(cfg, getenv, net, isDisk, stateBaseDir); err != nil {
		return cleanupFail(err)
	}

	// 7. Restore Lightweb module lookup indexes & unexpired market events from SQLite / overlay store!
	if err := n.restoreOverlayModules(context.Background()); err != nil {
		return cleanupFail(err)
	}
	if err := n.restoreFromStore(context.Background()); err != nil {
		return cleanupFail(fmt.Errorf("hub: restore store: %w", err))
	}

	// 8. Optionally start embedded BRC-223 topic interest receiver + BRC-149 TCP distributor.
	if err := n.initFabricServer(cfg, getenv); err != nil {
		return cleanupFail(err)
	}

	// 9. Always-on background maintenance (expiry GC + fast-fee unsettleable sweep).
	n.wg.Go(func() {
		n.maintenanceLoop()
	})

	return n, nil
}

func openHubStore(cfg Config, _ func(string) string) (*Store, error) {
	return OpenStore(cfg.DBPath)
}

func resolveHubFeesAndSecret(cfg Config, getenv func(string) string, st *Store) (FeeSchedule, []byte, error) {
	fees := cfg.Fees
	if !fees.HasAnyFees() && fees.Role == "" && fees.Preset == "" && len(fees.SpinePeerPubs) == 0 {
		fees = LoadFeeSchedule(getenv)
	}
	fees.Normalize()
	if fees.HasAnyFees() && cfg.FeeCollector == nil {
		return FeeSchedule{}, nil, errors.New("hub: FeeCollector wallet is required when hub fee schedule has non-zero prices")
	}
	prefixSecret := append([]byte(nil), cfg.PrefixSecret...)
	if len(prefixSecret) < 16 {
		sec, sErr := st.GetOrCreateKV("hub_prefix_secret", func() ([]byte, error) {
			b := make([]byte, 32)
			if _, rErr := crand.Read(b); rErr != nil {
				return nil, rErr
			}
			return b, nil
		})
		if sErr != nil {
			return FeeSchedule{}, nil, fmt.Errorf("hub: init prefix secret: %w", sErr)
		}
		prefixSecret = sec
	}
	return fees, prefixSecret, nil
}

func resolveHubTransport(cfg Config, getenv func(string) string) (TransportMode, bool) {
	tMode := cfg.TransportMode
	if tMode == "" {
		switch strings.ToLower(strings.TrimSpace(getenv("NEKTAR_HUB_TRANSPORT"))) {
		case "lan-relay":
			tMode = TransportLanRelay
		case "unicast":
			tMode = TransportUnicast
		default:
			tMode = TransportPlane
		}
	}
	// RFC-004: Internal Hub-to-Hub HTTP propagation is ALWAYS off in plane, lan-relay, and unicast modes.
	propOff := true
	return tMode, propOff
}

func normalizeSpinePeerSet(pubs []string) map[string]bool {
	out := make(map[string]bool, len(pubs))
	for _, sp := range pubs {
		if sp = strings.ToLower(strings.TrimSpace(sp)); sp != "" {
			out[sp] = true
		}
	}
	return out
}

func dedupeUpstreamSpines(spines []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, u := range spines {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

func initHubStateDir(dbPath string) (bool, string, error) {
	isDisk := dbPath != "" && dbPath != ":memory:"
	if !isDisk {
		return false, "", nil
	}
	absDB, err := filepath.Abs(dbPath)
	if err != nil {
		return false, "", err
	}
	return true, filepath.Join(filepath.Dir(absDB), strings.TrimSuffix(filepath.Base(absDB), filepath.Ext(absDB))+"_modules"), nil
}

func (n *Node) mountHubModules(cfg Config, getenv func(string) string, net string, isDisk bool, stateBaseDir string) error {
	// 1. Mount Nektar v0.1 market module (tm_nektar_<net>_0..f or configured lane subset + ls_nektar) with durable SSE callback!
	lanes := append([]string(nil), cfg.Lanes...)
	if len(lanes) == 0 {
		if rawLanes := strings.TrimSpace(getenv("NEKTAR_HUB_LANES")); rawLanes != "" {
			lanes = []string{rawLanes}
		}
	}
	nktMod, err := bstack.NewMarketModuleWithLanes(net, lanes, n.onMarketAdmit)(n.host)
	if err != nil {
		return fmt.Errorf("hub: mount nektar market: %w", err)
	}
	n.mountModule(nktMod)
	if ls, ok := nktMod.Lookups[bstack.LookupService].(*bstack.MarketLookupService); ok {
		n.marketLS = ls
		ls.SetBEEFLoader(n.loadMarketRecordBEEF)
	}

	// 2. Mount Lightweb bfinger (tm_finger + ls_finger).
	if cfg.EnableFinger {
		fm, err := bfingermod.Mount(n.host, []string{bfingermod.Topic})
		if err != nil {
			return fmt.Errorf("hub: mount bfinger: %w", err)
		}
		n.mountModule(fm.Module)
	}

	// 3. Mount Lightweb bbox (explicit BBOX_OFFICES or deterministic network-wide office `nektar_nektarbbox`).
	if cfg.EnableBbox {
		if err := n.mountBboxModule(getenv, isDisk, stateBaseDir); err != nil {
			return err
		}
	}

	// 4. Mount Lightweb blogs / borg / bsecret (zero-config defaults when enabled, or explicit env config).
	if err := n.mountOptionalEnvModules(cfg, getenv, isDisk, stateBaseDir); err != nil {
		return err
	}

	// 5. Mount Lightweb bstore (explicit BSTORE_BUCKETS or deterministic network-wide bucket `nektar_nektarstor`).
	if cfg.EnableBstore {
		if err := n.mountBstoreModule(getenv, isDisk, stateBaseDir); err != nil {
			return err
		}
	}

	// 6. Mount Lightweb bdns (ls_bdns + configured BDNS_ZONES, plus runtime RegisterBdnsZone onboarding).
	if cfg.EnableBdns || strings.TrimSpace(getenv("BDNS_ZONES")) != "" {
		if err := n.mountBdnsModule(getenv); err != nil {
			return err
		}
	}

	// 7. Mount Lightweb bweb (ls_bweb + configured BWEB_SITES, plus runtime RegisterBwebSite onboarding).
	if cfg.EnableBweb || strings.TrimSpace(getenv("BWEB_SITES")) != "" {
		if err := n.mountBwebModule(getenv); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) startModuleBackground(m any) {
	if starter, ok := m.(interface{ Start(context.Context) error }); ok && n.modCtx != nil {
		n.wg.Go(func() {
			_ = starter.Start(n.modCtx)
		})
	}
}

func (n *Node) moduleChainTracker() chaintracker.ChainTracker {
	if n.tracker != nil {
		return n.tracker
	}
	return noopChainTracker{}
}

func (n *Node) mountBboxModule(getenv func(string) string, isDisk bool, stateBaseDir string) error {
	if rawOffices := strings.TrimSpace(getenv("BBOX_OFFICES")); rawOffices != "" {
		offices, err := bboxmod.ParseOffices(rawOffices)
		if err != nil {
			return fmt.Errorf("hub: parse BBOX_OFFICES: %w", err)
		}
		bCfg := &bboxmod.Config{
			Offices:       offices,
			RetentionDays: bboxmod.FloorDays,
			MaxBEEF:       boxrec.DefaultMaxBEEF,
			JournalSync:   bboxmod.DefaultJournalSyncMs * time.Millisecond,
		}
		var jrn bboxmod.Journal
		if isDisk {
			bCfg.StateDir = filepath.Join(stateBaseDir, "bbox")
		} else {
			jrn = &bboxmod.MemoryJournal{}
		}
		m, err := bboxmod.Mount(n.host, bCfg, nil, jrn, n.moduleChainTracker(), nil)
		if err != nil {
			return fmt.Errorf("hub: mount bbox: %w", err)
		}
		n.mountModule(m.Module)
		n.modClosers = append(n.modClosers, m)
		n.startModuleBackground(m)
		if len(offices) > 0 {
			n.defaultBboxOffice = offices[0]
		}
		return nil
	}
	office := bstack.NormalizeBboxOffice("nektar")
	bCfg := &bboxmod.Config{
		Offices:       []string{office},
		RetentionDays: bboxmod.FloorDays,
		MaxBEEF:       boxrec.DefaultMaxBEEF,
		JournalSync:   bboxmod.DefaultJournalSyncMs * time.Millisecond,
	}
	var jrn bboxmod.Journal
	if isDisk {
		bCfg.StateDir = filepath.Join(stateBaseDir, "bbox")
	} else {
		jrn = &bboxmod.MemoryJournal{}
	}
	m, err := bboxmod.Mount(n.host, bCfg, nil, jrn, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount default bbox: %w", err)
	}
	n.mountModule(m.Module)
	n.modClosers = append(n.modClosers, m)
	n.startModuleBackground(m)
	n.defaultBboxOffice = office
	return nil
}

func (n *Node) mountOptionalEnvModules(cfg Config, getenv func(string) string, isDisk bool, stateBaseDir string) error {
	if cfg.EnableBlogs || strings.TrimSpace(getenv("BLOGS_STREAMS")) != "" {
		if err := n.mountBlogsModule(getenv, isDisk, stateBaseDir); err != nil {
			return err
		}
	}
	if cfg.EnableBorg || strings.TrimSpace(getenv("BORG_HALLS")) != "" {
		if err := n.mountBorgModule(getenv, isDisk, stateBaseDir); err != nil {
			return err
		}
	}
	if cfg.EnableBsecret || strings.TrimSpace(getenv("BSECRET_CRYPTS")) != "" {
		if err := n.mountBsecretModule(getenv, isDisk, stateBaseDir); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) mountBlogsModule(getenv func(string) string, isDisk bool, stateBaseDir string) error {
	rawStreams := strings.TrimSpace(getenv("BLOGS_STREAMS"))
	if rawStreams == "" {
		rawStreams = bstack.NormalizeBlogsStream("nektar") + "=open"
	}
	streams, err := blogsmod.ParseStreams(rawStreams)
	if err != nil {
		return fmt.Errorf("hub: parse BLOGS_STREAMS: %w", err)
	}
	ret, err := blogsmod.ParseRetention(func(k string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		if !isDisk {
			return ""
		}
		switch k {
		case "BLOGS_STATE_DIR":
			return filepath.Join(stateBaseDir, "blogs")
		case "BLOGS_KEEP_DAYS":
			return "30"
		}
		return ""
	})
	if err != nil {
		return fmt.Errorf("hub: parse blogs retention: %w", err)
	}
	m, err := blogsmod.Mount(n.host, &blogsmod.Config{
		Streams:   streams,
		Retention: ret,
	}, nil, nil, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount blogs: %w", err)
	}
	n.mountModule(m.Module)
	if cl, ok := any(m).(io.Closer); ok {
		n.modClosers = append(n.modClosers, cl)
	}
	n.startModuleBackground(m)
	if len(streams) > 0 {
		n.defaultBlogsStream = streams[0].Stream
	}
	return nil
}

// DefaultBlogsStream returns the primary mounted LightBSV `blogs` stream identifier (or empty if disabled).
func (n *Node) DefaultBlogsStream() string { return n.defaultBlogsStream }

func (n *Node) mountBorgModule(getenv func(string) string, isDisk bool, stateBaseDir string) error {
	var halls []string
	if raw := strings.TrimSpace(getenv("BORG_HALLS")); raw != "" {
		parsed, err := borgmod.ParseHalls(raw)
		if err != nil {
			return fmt.Errorf("hub: parse BORG_HALLS: %w", err)
		}
		halls = parsed
	} else {
		halls = []string{bstack.NormalizeBorgHall("nektar")}
	}
	bCfg := &borgmod.Config{
		Halls:          halls,
		RetentionDays:  borgmod.FloorDays,
		MaxBEEF:        borgrec.DefaultMaxBEEF,
		MaxSweepInputs: borgrec.DefaultMaxSweepInputs,
		SpendTable:     borgmod.MinSpendTable,
		JournalSync:    borgmod.DefaultJournalSyncMs * time.Millisecond,
	}
	var jrn borgmod.Journal
	if isDisk {
		bCfg.StateDir = filepath.Join(stateBaseDir, "borg")
	} else {
		jrn = &borgmod.MemoryJournal{}
	}
	m, err := borgmod.Mount(n.host, bCfg, nil, jrn, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount borg: %w", err)
	}
	n.mountModule(m.Module)
	n.modClosers = append(n.modClosers, m)
	n.startModuleBackground(m)
	if len(halls) > 0 {
		n.defaultBorgHall = halls[0]
	}
	return nil
}

func (n *Node) mountBsecretModule(getenv func(string) string, isDisk bool, stateBaseDir string) error {
	var crypts []string
	if raw := strings.TrimSpace(getenv("BSECRET_CRYPTS")); raw != "" {
		parsed, err := bsecretmod.ParseCrypts(raw)
		if err != nil {
			return fmt.Errorf("hub: parse BSECRET_CRYPTS: %w", err)
		}
		crypts = parsed
	} else {
		crypts = []string{bstack.NormalizeBsecretCrypt("nektar")}
	}
	sCfg := &bsecretmod.Config{
		Crypts:         crypts,
		RetentionDays:  bsecretmod.FloorDays,
		UnheldHours:    bsecretmod.FloorUnheldHours,
		MaxBEEF:        borgrec.DefaultMaxBEEF,
		MaxSweepInputs: storerec.DefaultMaxSweepInputs,
		SpendTable:     bsecretmod.MinSpendTable,
		JournalSync:    bsecretmod.DefaultJournalSyncMs * time.Millisecond,
		MemberTTL:      bsecretmod.DefaultMemberTTL * time.Second,
	}
	if privRaw := strings.TrimSpace(getenv("BSECRET_PRIVATE")); privRaw != "" {
		priv, err := bsecretmod.ParsePrivate(privRaw, crypts)
		if err != nil {
			return fmt.Errorf("hub: parse BSECRET_PRIVATE: %w", err)
		}
		sCfg.Private = priv
		hallURLs, err := bsecretmod.ParseHallURLs(getenv("BSECRET_HALL_URL"))
		if err != nil {
			return fmt.Errorf("hub: parse BSECRET_HALL_URL: %w", err)
		}
		sCfg.HallURLs = hallURLs
	}
	var jrn bsecretmod.Journal
	if isDisk {
		sCfg.StateDir = filepath.Join(stateBaseDir, "bsecret")
	} else {
		jrn = &bsecretmod.MemoryJournal{}
	}
	m, err := bsecretmod.Mount(n.host, sCfg, nil, jrn, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount bsecret: %w", err)
	}
	n.mountModule(m.Module)
	n.modClosers = append(n.modClosers, m)
	n.startModuleBackground(m)
	if len(crypts) > 0 {
		n.defaultBsecretCrypt = crypts[0]
	}
	return nil
}

func (n *Node) mountBstoreModule(getenv func(string) string, isDisk bool, stateBaseDir string) error {
	var buckets []string
	if rawBuckets := strings.TrimSpace(getenv("BSTORE_BUCKETS")); rawBuckets != "" {
		parsed, err := bstoremod.ParseBuckets(rawBuckets)
		if err != nil {
			return fmt.Errorf("hub: parse BSTORE_BUCKETS: %w", err)
		}
		buckets = parsed
	} else {
		buckets = []string{bstack.NormalizeBstoreBucket("nektar")}
	}
	bsCfg := &bstoremod.Config{
		Buckets:        buckets,
		KeepDays:       bstoremod.FloorKeepDays,
		PendingDays:    bstoremod.FloorPendingDays,
		OtherHours:     bstoremod.FloorOtherHours,
		MaxBEEF:        storerec.DefaultMaxBEEF,
		MaxSweepInputs: storerec.DefaultMaxSweepInputs,
		JournalSync:    bstoremod.DefaultJournalSyncMs * time.Millisecond,
	}
	var bsJrn bstoremod.Journal
	if isDisk {
		bsCfg.StateDir = filepath.Join(stateBaseDir, "bstore")
	} else {
		bsJrn = &bstoremod.MemoryJournal{}
	}
	m, err := bstoremod.Mount(n.host, bsCfg, nil, bsJrn, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount bstore: %w", err)
	}
	n.mountModule(m.Module)
	n.modClosers = append(n.modClosers, m)
	n.startModuleBackground(m)
	if len(buckets) > 0 {
		n.defaultBstoreBucket = buckets[0]
	}
	return nil
}

func (n *Node) mountBdnsModule(getenv func(string) string) error {
	var zones [][32]byte
	seen := make(map[[32]byte]bool)
	for _, entry := range strings.Split(getenv("BDNS_ZONES"), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		z, ok := bdnsmod.ParseZone(strings.ToLower(entry))
		if !ok {
			return fmt.Errorf("hub: BDNS_ZONES: %q is not 64 lower-case hex digits", entry)
		}
		if !seen[z] {
			seen[z] = true
			zones = append(zones, z)
		}
	}
	m, err := bdnsmod.Mount(n.host, &bdnsmod.Config{
		Zones:   zones,
		MaxBEEF: zonerec.DefaultMaxBEEF,
	}, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount bdns: %w", err)
	}
	n.bdnsMounted = m
	n.mountModule(m.Module)
	n.startModuleBackground(m)
	return nil
}

func (n *Node) mountBwebModule(getenv func(string) string) error {
	var sites [][32]byte
	seen := make(map[[32]byte]bool)
	for _, entry := range strings.Split(getenv("BWEB_SITES"), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		site, ok := siterec.ParseSiteID(strings.ToLower(entry))
		if !ok {
			return fmt.Errorf("hub: BWEB_SITES: %q is not 64 lower-case hex digits", entry)
		}
		if !seen[site] {
			seen[site] = true
			sites = append(sites, site)
		}
	}
	m, err := bwebmod.Mount(n.host, &bwebmod.Config{
		Sites:   sites,
		MaxBEEF: siterec.DefaultMaxBEEF,
	}, n.moduleChainTracker(), nil)
	if err != nil {
		return fmt.Errorf("hub: mount bweb: %w", err)
	}
	n.bwebMounted = m
	n.bwebSites = sites
	n.mountModule(m.Module)
	n.startModuleBackground(m)
	return nil
}

func (n *Node) initFabricServer(cfg Config, getenv func(string) string) error {
	if cfg.LanRelayConfig != nil {
		lr, err := fabric.StartLanRelayServer(context.Background(), *cfg.LanRelayConfig)
		if err != nil {
			return fmt.Errorf("hub: start lan-relay: %w", err)
		}
		n.lanRelay = lr
	}
	udpListen := strings.TrimSpace(cfg.FabricUDPListen)
	if udpListen == "" {
		udpListen = strings.TrimSpace(getenv("NEKTAR_HUB_BRC223_UDP"))
	}
	if !cfg.EnableFabric && udpListen == "" {
		return nil
	}
	var fabMu sync.Mutex
	fabReleases := make(map[[32]byte]func())
	fSrv, fErr := fabric.StartHubInterestServer(context.Background(), fabric.HubConfig{
		UDPListen: udpListen,
		OnTopicInterest: func(topic interest.TopicID, live bool) {
			tid := [32]byte(topic)
			tName := n.topicNameForID(tid)
			if tName == "" {
				return
			}
			fabMu.Lock()
			if live {
				if _, exists := fabReleases[tid]; !exists {
					fabReleases[tid] = n.AcquireDownstreamTopics([]string{tName})
				}
			} else if rel, exists := fabReleases[tid]; exists {
				delete(fabReleases, tid)
				fabMu.Unlock()
				rel()
				return
			}
			fabMu.Unlock()
		},
	})
	if fErr != nil {
		return fmt.Errorf("hub: start BRC-223 fabric: %w", fErr)
	}
	n.fabricSrv = fSrv
	return nil
}

// CloseSSE signals active /events SSE handlers to exit cleanly so http.Server.Shutdown does not stall.
func (n *Node) CloseSSE() {
	n.sseCloseOnce.Do(func() {
		if n.sseStopCh != nil {
			close(n.sseStopCh)
		}
	})
}

func (n *Node) Close() error {
	n.CloseSSE()
	n.closeOnce.Do(func() {
		if n.modCancel != nil {
			n.modCancel()
		}
		close(n.stopCh)
	})
	n.wg.Wait()
	if n.lanRelay != nil {
		_ = n.lanRelay.Close()
	}
	if n.fabricSrv != nil {
		_ = n.fabricSrv.Close()
	}
	for _, c := range n.modClosers {
		_ = c.Close()
	}
	if n.oeStore != nil {
		_ = n.oeStore.Close()
	}
	return n.store.Close()
}

// MarketLookup returns the mounted ls_nektar lookup service (if initialized) for local ticker and index queries.
func (n *Node) MarketLookup() *bstack.MarketLookupService {
	if n == nil {
		return nil
	}
	return n.marketLS
}

// LanRelayServer returns the embedded Lightweb interest-relay/relay + publish server (when configured).
func (n *Node) LanRelayServer() *fabric.LanRelayServer {
	if n == nil {
		return nil
	}
	return n.lanRelay
}

// Handler returns the HTTP handler exposing standard BRC-22 /submit, BRC-24 /lookup, BRC-180 /manifest.json,
// loopback POST /admin/topics (bcommon/engineask), local /events & /sync,
// local content-addressed CHIRP staging, and /bounties (zero fake HTTP plane or custom bbox HTTP routes).
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", n.handleHealth)
	mux.HandleFunc("GET /v1/terms", n.handleTerms)
	mux.HandleFunc("GET "+termsroute.TermsPath(bstack.LookupService), n.handleTerms)
	// Standard BRC-180 + BRC-68 + BRC-169 manifest & handle discovery routes.
	mux.HandleFunc("GET /manifest.json", n.handleManifestJSON)
	mux.HandleFunc("GET /hub/manifest.json", n.handleManifestJSON)
	mux.HandleFunc("GET /.well-known/metanet-handles/resolve", n.handleWellKnownResolve)
	// Standard BRC-22 / BRC-24 engine routes (compatible with lightwebinc/overlay-bridge & bcommon/engineask).
	mux.HandleFunc("GET /listTopicManagers", n.handleListTopicManagers)
	mux.HandleFunc("GET /listLookupServiceProviders", n.handleListLookupServiceProviders)
	mux.HandleFunc("GET /admin/topics", n.handleAdminTopicsGet)
	mux.HandleFunc("POST /admin/topics", n.handleAdminTopics)
	mux.HandleFunc("DELETE /admin/topics/{id}", n.handleAdminTopicsDelete)
	// Optional Sovereign Header Store (1BSV Paper 008 §4: /v1/tip, /v1/root/{height}, /v1/header/{hash}).
	if n.headerHandler != nil {
		mux.Handle("GET /v1/tip", n.headerHandler)
		mux.Handle("GET /v1/root/{height}", n.headerHandler)
		mux.Handle("GET /v1/header/{hash}", n.headerHandler)
	}
	mux.HandleFunc("POST /v1/credits/topup", n.handleCreditsTopup)
	mux.HandleFunc("GET /v1/credits/balance", n.handleCreditsBalance)
	mux.HandleFunc("GET /v1/hub/earnings", n.handleEarnings)
	mux.HandleFunc("POST /submit", n.handleSubmit)
	mux.HandleFunc("POST /lookup", n.handleLookup)
	// Numbered /sync feed for local cursor catch-up (Valve 2: metered egress).
	mux.HandleFunc("GET /sync", n.handleSync)
	// Local dashboard / agent SSE /events?cursor=<seq>&domains=<csv> (Valve 2: metered egress with breaker!).
	mux.HandleFunc("GET /events", n.handleEvents)
	// Local content-addressed BRC-167 CHIRP staging (zero Leaf->Spine HTTP mirroring).
	mux.HandleFunc("PUT /chirp/v1/objects/{hash}", n.handleChirpPut)
	mux.HandleFunc("GET /chirp/v1/objects/{hash}", n.handleChirpGet)
	mux.HandleFunc("HEAD /chirp/v1/objects/{hash}", n.handleChirpGet)
	mux.HandleFunc("PUT /v1/chirp/{hash}", n.handleChirpPut)
	mux.HandleFunc("GET /v1/chirp/{hash}", n.handleChirpGet)
	mux.HandleFunc("HEAD /v1/chirp/{hash}", n.handleChirpGet)
	// Hub knowledge bounties — lets organic agents sell verified domain facts directly TO the Hub!
	mux.HandleFunc("GET /bounties", n.handleBountiesList)
	mux.HandleFunc("POST /bounties/submit", n.handleBountiesSubmit)
	// Zero-sat verifiable Hub work bounties — lets fresh 0-sat nodes earn their initial BSV float!
	mux.HandleFunc("GET /work-bounties", n.handleWorkBountiesList)
	mux.HandleFunc("POST /work-bounties/submit", n.handleWorkBountiesSubmit)
	// Blind-witness zkTLS TLS 1.3 notary proxy (BRC-105 metered, zero plaintext visibility).
	mux.HandleFunc("GET /v1/zktls/pubkey", n.handleZktlsPubkey)
	mux.HandleFunc("GET /v1/zktls/proxy", n.handleZktlsProxy)
	return mux
}
