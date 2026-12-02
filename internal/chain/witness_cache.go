package chain

import (
	"bytes"
	"encoding/binary"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/lightwebinc/bcommon/headers"
)

const (
	diskHeaderCacheMagic   = "NKTHDR01"
	diskHeaderRecordBytes  = 84 // 4-byte BE height + 80-byte raw block header
	maxDiskHeaderCacheRecs = 20_000
)

func decodeRawHeader80(height uint32, raw [80]byte) headers.Header {
	var prev, merkle chainhash.Hash
	copy(prev[:], raw[4:36])
	copy(merkle[:], raw[36:68])
	return headers.Header{
		Height:     height,
		Hash:       chainhash.DoubleHashH(raw[:]),
		Version:    binary.LittleEndian.Uint32(raw[0:4]),
		Prev:       prev,
		MerkleRoot: merkle,
		Time:       binary.LittleEndian.Uint32(raw[68:72]),
		Bits:       binary.LittleEndian.Uint32(raw[72:76]),
		Nonce:      binary.LittleEndian.Uint32(raw[76:80]),
	}
}

// AttachDiskCache binds a sovereign PoW-verified on-disk cache of deep immutable headers
// (Paper 008 §4 / Paper 011 Step 11). Every loaded 80-byte header is independently PoW-verified
// via verifyHeaderLocalPoW before entering memory (zero trust in disk contents).
func (t *WitnessedTracker) AttachDiskCache(path string) int {
	if t == nil {
		return 0
	}
	clean := strings.TrimSpace(path)
	if clean == "" {
		return 0
	}
	t.diskMu.Lock()
	t.diskPath = clean
	raw, err := os.ReadFile(clean)
	t.diskMu.Unlock()
	if err != nil || len(raw) < len(diskHeaderCacheMagic) || !bytes.Equal(raw[:len(diskHeaderCacheMagic)], []byte(diskHeaderCacheMagic)) {
		return 0
	}
	body := raw[len(diskHeaderCacheMagic):]
	count := min(len(body)/diskHeaderRecordBytes, maxDiskHeaderCacheRecs)
	now := time.Now()
	loaded := make([]cachedHeader, 0, count)
	for i := range count {
		off := i * diskHeaderRecordBytes
		height := binary.BigEndian.Uint32(body[off : off+4])
		var hdrRaw [80]byte
		copy(hdrRaw[:], body[off+4:off+diskHeaderRecordBytes])
		hdr := decodeRawHeader80(height, hdrRaw)
		verRaw, work, pErr := verifyHeaderLocalPoW(&hdr, height, t.minDifficulty)
		if pErr != nil {
			continue
		}
		loaded = append(loaded, cachedHeader{
			hdr:       hdr,
			raw:       verRaw,
			work:      work,
			fetchedAt: now,
		})
	}
	if len(loaded) > 0 {
		t.putCachedHeaders(loaded)
	}
	return len(loaded)
}

// PersistDeepHeaders atomically flushes verified deep headers (height + reorgWindow < cachedTip)
// to the attached disk cache. Near-tip headers are intentionally never persisted so reorgs are
// always verified freshly against witnesses.
func (t *WitnessedTracker) PersistDeepHeaders() error {
	if t == nil {
		return nil
	}
	t.diskMu.Lock()
	defer t.diskMu.Unlock()
	if t.diskPath == "" {
		return nil
	}
	t.mu.RLock()
	tip := t.cachedTip
	if tip <= t.reorgWindow {
		t.mu.RUnlock()
		return nil
	}
	cutoff := tip - t.reorgWindow
	entries := make([]cachedHeader, 0, len(t.cache))
	for h, e := range t.cache {
		if h < cutoff {
			entries = append(entries, e)
		}
	}
	t.mu.RUnlock()
	if len(entries) == 0 {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].hdr.Height < entries[j].hdr.Height })
	if len(entries) > maxDiskHeaderCacheRecs {
		entries = entries[len(entries)-maxDiskHeaderCacheRecs:]
	}
	buf := make([]byte, len(diskHeaderCacheMagic)+len(entries)*diskHeaderRecordBytes)
	copy(buf, diskHeaderCacheMagic)
	for i, e := range entries {
		off := len(diskHeaderCacheMagic) + i*diskHeaderRecordBytes
		binary.BigEndian.PutUint32(buf[off:off+4], e.hdr.Height)
		copy(buf[off+4:off+diskHeaderRecordBytes], e.raw[:])
	}
	if err := os.MkdirAll(filepath.Dir(t.diskPath), 0o700); err != nil {
		return err
	}
	tmpPath := t.diskPath + ".tmp"
	if err := os.WriteFile(tmpPath, buf, 0o600); err != nil {
		return err
	}
	return os.Rename(tmpPath, t.diskPath)
}

func (t *WitnessedTracker) persistDeepHeadersIfNeeded(stored []cachedHeader) {
	if t == nil || len(stored) == 0 {
		return
	}
	t.diskMu.Lock()
	hasPath := t.diskPath != ""
	t.diskMu.Unlock()
	if !hasPath {
		return
	}
	t.mu.RLock()
	tip := t.cachedTip
	reorgWin := t.reorgWindow
	t.mu.RUnlock()
	if tip <= reorgWin {
		return
	}
	cutoff := tip - reorgWin
	hasDeep := false
	for _, e := range stored {
		if e.hdr.Height < cutoff {
			hasDeep = true
			break
		}
	}
	if !hasDeep {
		return
	}
	if !t.diskFlushing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer t.diskFlushing.Store(false)
		if pErr := t.PersistDeepHeaders(); pErr != nil {
			log.Printf("chain: persist deep header cache: %v", pErr)
		}
	}()
}
