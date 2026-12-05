package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	base58 "github.com/bsv-blockchain/go-sdk/compat/base58"
)

const (
	// DefaultMainnetHTTPPort is the deterministic loopback HTTP/MCP port for BSV Mainnet.
	DefaultMainnetHTTPPort = 18420
	// DefaultTestnetHTTPPort is the deterministic loopback HTTP/MCP port for BSV Testnet.
	DefaultTestnetHTTPPort = 18430
	// DefaultRegtestHTTPPort is the deterministic loopback HTTP/MCP port for local Regtest.
	DefaultRegtestHTTPPort = 18440

	// ActiveProfileFileName is the sole global network selector under ~/.nektar/.
	ActiveProfileFileName = "active-profile.json"
	// DataDirSentinelFileName permanently binds a profile directory to a single BSV network.
	DataDirSentinelFileName = "NETWORK"
)

var (
	// ErrCrossNetworkDataDir rejects opening a data directory initialized for another BSV network.
	ErrCrossNetworkDataDir = errors.New("ERR_CROSS_NETWORK_DATADIR: data directory belongs to another BSV network")
	// ErrCrossNetworkAddress rejects P2PKH addresses whose version byte mismatches the active network.
	ErrCrossNetworkAddress = errors.New("ERR_CROSS_NETWORK_ADDRESS: address version byte does not match active BSV network")
	// ErrCrossNetworkWIF rejects WIF keys whose network prefix (0x80 vs 0xef) mismatches the active network.
	ErrCrossNetworkWIF = errors.New("ERR_CROSS_NETWORK_WIF: WIF network prefix does not match active BSV network")
	// ErrCrossNetworkBackup rejects restoring or verifying a .nktbak archive across BSV networks.
	ErrCrossNetworkBackup = errors.New("ERR_CROSS_NETWORK_BACKUP: backup archive network does not match target network")
	// ErrCrossNetworkArtifact rejects .nkt capsules, nektarr1.* receipts, or nektarx1.* box receipts from another network.
	ErrCrossNetworkArtifact = errors.New("ERR_CROSS_NETWORK_ARTIFACT: artifact network does not match active BSV network")
	// ErrCrossNetworkHub rejects joining or querying a Hub serving a different BSV network.
	ErrCrossNetworkHub = errors.New("ERR_CROSS_NETWORK_HUB: remote hub network does not match active BSV network")
)

// NetworkSpec defines all deterministic network-scoped parameters for a Nektar node.
type NetworkSpec struct {
	Canonical       string   // "main" | "testnet" | "regtest" | "memory"
	Short           string   // "main" | "test" | "reg" | "mem"
	Subdir          string   // "main" | "test" | "regtest" | "memory"
	DefaultHTTPPort int      // 18420 | 18430 | 18440
	IsMainnet       bool     // true only for "main"
	WIFPrefix       byte     // 0x80 (main) | 0xef (testnet/regtest/memory)
	WoCBaseURL      string   // https://whatsonchain.com | https://test.whatsonchain.com
	MaxFeePerTx     uint64   // network-tuned SpendGuard per-tx fee ceiling
	MaxSpendDay     uint64   // network-tuned SpendGuard UTC daily ceiling
	BroadcastBurst  int      // lock-free SpendGuard burst allowance
	SeedHubs        []string // canonical seed origins
}

// ActiveProfile is persisted at ~/.nektar/active-profile.json as the single source of truth
// across CLI commands, UI switchboards, MCP stdio bridges, and OS reboots.
type ActiveProfile struct {
	Network        string `json:"network"`                  // "main" | "testnet" | "regtest"
	MainnetConfirm bool   `json:"mainnetConfirm,omitempty"` // true once operator explicitly confirmed I_UNDERSTAND
	UpdatedAt      int64  `json:"updatedAt"`
}

// NormalizeNetwork maps user/wire aliases ("main", "mainnet", "test", "testnet", "bsv-testnet",
// "reg", "regtest", "local", "memory") onto Nektar's canonical runtime network identifier.
// Empty input returns "" so callers can distinguish "unset" from explicit "testnet".
func NormalizeNetwork(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "main", "mainnet", "bsv-mainnet":
		return "main"
	case "test", "testnet", "bsv-testnet":
		return "testnet"
	case "reg", "regtest", "local":
		return "regtest"
	case "mem", "memory":
		return "memory"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// NormalizeNetworkDefault normalizes raw and defaults empty strings to "testnet".
func NormalizeNetworkDefault(raw string) string {
	if n := NormalizeNetwork(raw); n != "" {
		return n
	}
	return "testnet"
}

// NetworksCompatible reports whether two network strings refer to the same BSV network.
// If either string is empty, it returns false (callers must check emptiness explicitly when optional).
func NetworksCompatible(a, b string) bool {
	na := NormalizeNetwork(a)
	nb := NormalizeNetwork(b)
	return na != "" && nb != "" && na == nb
}

// IsMainnetP2PKHAddress decodes a Base58Check P2PKH address, verifies its 25-byte length and
// 4-byte DSHA256 checksum, and returns (true, nil) for Mainnet (0x00) or (false, nil) for Testnet/Regtest (0x6f).
func IsMainnetP2PKHAddress(addrStr string) (bool, error) {
	decoded, err := base58.Decode(strings.TrimSpace(addrStr))
	if err != nil || len(decoded) != 25 {
		return false, fmt.Errorf("invalid BSV P2PKH address %q", addrStr)
	}
	chk := DSHA256(decoded[:21])[:4]
	if !EqualBytes(chk, decoded[21:25]) {
		return false, fmt.Errorf("invalid BSV P2PKH address checksum %q", addrStr)
	}
	switch decoded[0] {
	case 0x00:
		return true, nil
	case 0x6f:
		return false, nil
	default:
		return false, fmt.Errorf("unsupported BSV address version byte 0x%02x in %q", decoded[0], addrStr)
	}
}

// ValidateAddressForNetwork enforces that a Base58Check P2PKH address matches wantMainnet,
// returning ErrCrossNetworkAddress when a Testnet address is used on Mainnet or vice versa.
func ValidateAddressForNetwork(addrStr string, wantMainnet bool) error {
	gotMain, err := IsMainnetP2PKHAddress(addrStr)
	if err != nil {
		return err
	}
	if gotMain != wantMainnet {
		return fmt.Errorf("%w: address %q is mainnet=%v, active network mainnet=%v", ErrCrossNetworkAddress, addrStr, gotMain, wantMainnet)
	}
	return nil
}

// SpecForNetwork returns the deterministic NetworkSpec for net.
func SpecForNetwork(net string) NetworkSpec {
	switch NormalizeNetworkDefault(net) {
	case "main":
		return NetworkSpec{
			Canonical:       "main",
			Short:           "main",
			Subdir:          "main",
			DefaultHTTPPort: DefaultMainnetHTTPPort,
			IsMainnet:       true,
			WIFPrefix:       0x80,
			WoCBaseURL:      "https://whatsonchain.com",
			MaxFeePerTx:     2_000,
			MaxSpendDay:     25_000,
			BroadcastBurst:  32,
			SeedHubs:        []string{"https://overlay.nektar.run", "https://overlay2.nektar.run"},
		}
	case "regtest":
		return NetworkSpec{
			Canonical:       "regtest",
			Short:           "reg",
			Subdir:          "regtest",
			DefaultHTTPPort: DefaultRegtestHTTPPort,
			IsMainnet:       false,
			WIFPrefix:       0xef,
			WoCBaseURL:      "",
			MaxFeePerTx:     10_000,
			MaxSpendDay:     500_000,
			BroadcastBurst:  128,
		}
	case "memory":
		return NetworkSpec{
			Canonical:       "memory",
			Short:           "mem",
			Subdir:          "memory",
			DefaultHTTPPort: DefaultTestnetHTTPPort,
			IsMainnet:       false,
			WIFPrefix:       0xef,
			WoCBaseURL:      "",
			MaxFeePerTx:     50_000,
			MaxSpendDay:     10_000_000,
			BroadcastBurst:  256,
		}
	default:
		return NetworkSpec{
			Canonical:       "testnet",
			Short:           "test",
			Subdir:          "test",
			DefaultHTTPPort: DefaultTestnetHTTPPort,
			IsMainnet:       false,
			WIFPrefix:       0xef,
			WoCBaseURL:      "https://test.whatsonchain.com",
			MaxFeePerTx:     10_000,
			MaxSpendDay:     250_000,
			BroadcastBurst:  64,
			SeedHubs:        []string{"https://testnet.nektar.run", "https://testnet2.nektar.run"},
		}
	}
}

// DefaultPortForNetwork returns the deterministic loopback port for net ("18420" main, "18430" testnet).
func DefaultPortForNetwork(net string) string {
	return fmt.Sprintf("%d", SpecForNetwork(net).DefaultHTTPPort)
}

// DefaultListenAddrForNetwork returns "127.0.0.1:<port>" for net.
func DefaultListenAddrForNetwork(net string) string {
	return fmt.Sprintf("127.0.0.1:%d", SpecForNetwork(net).DefaultHTTPPort)
}

// DefaultDaemonURLForNetwork returns "http://127.0.0.1:<port>" for net.
func DefaultDaemonURLForNetwork(net string) string {
	return "http://" + DefaultListenAddrForNetwork(net)
}

// NektarBaseDir returns ~/.nektar (or NEKTAR_HOME if set for hermetic tests).
func NektarBaseDir() string {
	if v := strings.TrimSpace(os.Getenv("NEKTAR_HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ".nektar"
	}
	return filepath.Join(home, ".nektar")
}

// ProfileDataDir returns the strictly isolated subdirectory (~/.nektar/main or ~/.nektar/test) for net.
func ProfileDataDir(baseDir, net string) string {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = NektarBaseDir()
	}
	spec := SpecForNetwork(net)
	return filepath.Join(baseDir, spec.Subdir)
}

// ReadActiveProfile loads ~/.nektar/active-profile.json if present.
func ReadActiveProfile(baseDir string) (ActiveProfile, bool) {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = NektarBaseDir()
	}
	raw, err := os.ReadFile(filepath.Join(baseDir, ActiveProfileFileName))
	if err != nil {
		return ActiveProfile{}, false
	}
	var p ActiveProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return ActiveProfile{}, false
	}
	p.Network = NormalizeNetwork(p.Network)
	if p.Network == "" {
		return ActiveProfile{}, false
	}
	return p, true
}

// WriteActiveProfile atomically updates ~/.nektar/active-profile.json (0600, temp + fsync + rename).
func WriteActiveProfile(baseDir string, prof ActiveProfile) error {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = NektarBaseDir()
	}
	prof.Network = NormalizeNetworkDefault(prof.Network)
	if prof.UpdatedAt <= 0 {
		prof.UpdatedAt = time.Now().Unix()
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return fmt.Errorf("core: mkdir base dir: %w", err)
	}
	raw, err := json.MarshalIndent(prof, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	target := filepath.Join(baseDir, ActiveProfileFileName)
	tmpFile, err := os.CreateTemp(baseDir, "active-profile-*.tmp")
	if err != nil {
		return fmt.Errorf("core: create temp active-profile: %w", err)
	}
	tmpPath := tmpFile.Name()
	_, wErr := tmpFile.Write(raw)
	sErr := tmpFile.Sync()
	cErr := tmpFile.Close()
	if wErr != nil || sErr != nil || cErr != nil {
		_ = os.Remove(tmpPath)
		if wErr != nil {
			return wErr
		}
		if sErr != nil {
			return sErr
		}
		return cErr
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("core: commit active-profile.json: %w", err)
	}
	return nil
}

// ResolveEffectiveNetwork resolves the target network in strict priority order:
//  1. Explicit CLI flag (flagNet)
//  2. Explicit NEKTAR_NETWORK env var
//  3. Persisted ~/.nektar/active-profile.json (survives reboots & MCP restarts!)
//  4. Default "testnet"
func ResolveEffectiveNetwork(flagNet, baseDir string) string {
	if n := NormalizeNetwork(flagNet); n != "" {
		return n
	}
	if n := NormalizeNetwork(os.Getenv("NEKTAR_NETWORK")); n != "" {
		return n
	}
	if prof, ok := ReadActiveProfile(baseDir); ok && prof.Network != "" {
		return prof.Network
	}
	return "testnet"
}

// ReadDataDirSentinel returns the network recorded in <dataDir>/NETWORK, if present.
func ReadDataDirSentinel(dataDir string) (string, bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", false, nil
	}
	p := filepath.Join(dataDir, DataDirSentinelFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("core: read %s: %w", p, err)
	}
	n := NormalizeNetwork(string(raw))
	if n == "" {
		return "", false, fmt.Errorf("%w: corrupt empty sentinel in %s", ErrCrossNetworkDataDir, p)
	}
	return n, true, nil
}

// VerifyOrInitDataDirSentinel enforces that dataDir is never shared between two BSV networks.
// On a fresh directory (or legacy directory matching net), it writes <dataDir>/NETWORK atomically.
func VerifyOrInitDataDirSentinel(dataDir, net string) error {
	want := NormalizeNetworkDefault(net)
	if strings.TrimSpace(dataDir) == "" || dataDir == ":memory:" || want == "memory" {
		return nil
	}
	existing, ok, err := ReadDataDirSentinel(dataDir)
	if err != nil {
		return err
	}
	if ok {
		if existing != want {
			return fmt.Errorf("%w: directory %q is bound to %q, refused open as %q", ErrCrossNetworkDataDir, dataDir, existing, want)
		}
		return nil
	}
	// Also inspect wallet-mode.json if present from pre-sentinel runs.
	if wmRaw, wmErr := os.ReadFile(filepath.Join(dataDir, "wallet-mode.json")); wmErr == nil {
		var wm struct {
			Network string `json:"network"`
		}
		if json.Unmarshal(wmRaw, &wm) == nil {
			if wmNet := NormalizeNetwork(wm.Network); wmNet != "" && wmNet != want {
				return fmt.Errorf("%w: wallet-mode.json in %q is bound to %q, refused open as %q", ErrCrossNetworkDataDir, dataDir, wmNet, want)
			}
		}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("core: mkdir %s: %w", dataDir, err)
	}
	target := filepath.Join(dataDir, DataDirSentinelFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(want+"\n"), 0o600); err != nil {
		return fmt.Errorf("core: write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("core: commit %s: %w", target, err)
	}
	return nil
}

var legacyRootTestnetEntries = []string{
	"nektar.sqlite",
	"nektar.sqlite-wal",
	"nektar.sqlite-shm",
	"wallet",
	"wallet-mode.json",
	"spend-guard.json",
	"headers-pow-cache.bin",
	"chirp",
	"bstore",
	"client-txs",
	"http-token",
	"operator-token",
	"daemon.json",
	"daemon.log",
	"hub_host",
	"zk",
	"workflows.sqlite",
	"workflows.sqlite-wal",
	"workflows.sqlite-shm",
	"workflows.key",
}

// MigrateLegacyRootTestnetDir atomically relocates pre-v0.1 Testnet state out of ~/.nektar/ root
// into ~/.nektar/test/ so ~/.nektar/ root holds ONLY global non-DB pointers (active-profile.json, KILL).
func MigrateLegacyRootTestnetDir(baseDir string) (bool, error) {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = NektarBaseDir()
	}
	// Never migrate if baseDir itself already has a NETWORK sentinel (custom NEKTAR_DATA_DIR).
	if _, hasSentinel, _ := ReadDataDirSentinel(baseDir); hasSentinel {
		return false, nil
	}
	// Check if legacy root has nektar.sqlite or wallet/ while ~/.nektar/test/nektar.sqlite does not yet exist.
	_, errDB := os.Stat(filepath.Join(baseDir, "nektar.sqlite"))
	_, errWal := os.Stat(filepath.Join(baseDir, "wallet"))
	if os.IsNotExist(errDB) && os.IsNotExist(errWal) {
		return false, nil
	}
	// Verify wallet-mode.json in root is not accidentally "main".
	if wmRaw, err := os.ReadFile(filepath.Join(baseDir, "wallet-mode.json")); err == nil {
		var wm struct {
			Network string `json:"network"`
		}
		if json.Unmarshal(wmRaw, &wm) == nil && NormalizeNetwork(wm.Network) == "main" {
			return false, nil
		}
	}
	testDir := filepath.Join(baseDir, "test")
	if _, err := os.Stat(filepath.Join(testDir, "nektar.sqlite")); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(testDir, 0o700); err != nil {
		return false, fmt.Errorf("core: create %s for legacy migration: %w", testDir, err)
	}
	movedAny := false
	for _, name := range legacyRootTestnetEntries {
		src := filepath.Join(baseDir, name)
		if _, sErr := os.Stat(src); os.IsNotExist(sErr) {
			continue
		}
		dst := filepath.Join(testDir, name)
		if _, dErr := os.Stat(dst); dErr == nil {
			continue
		}
		if rErr := os.Rename(src, dst); rErr != nil {
			return movedAny, fmt.Errorf("core: migrate %s -> %s: %w", src, dst, rErr)
		}
		movedAny = true
	}
	if movedAny {
		_ = VerifyOrInitDataDirSentinel(testDir, "testnet")
	}
	return movedAny, nil
}
