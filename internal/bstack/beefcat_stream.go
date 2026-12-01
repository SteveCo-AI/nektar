package bstack

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/carrier"
	"github.com/lightwebinc/beefcat/recv"
	"github.com/lightwebinc/beefcat/wire"

	"github.com/kryptokrates/nektar/internal/core"
)

// DefaultBeefcatChunkBytes is the default per-carrier payload size (512 KiB, well within wire.MaxData = 4 MiB).
const DefaultBeefcatChunkBytes = 512 << 10

// BeefcatSenderConfig configures a cross-platform LightBSV `beefcat` stream sender backed by `CarrierPostage`.
type BeefcatSenderConfig struct {
	IdentityPubHex string
	Wallet         sdkwallet.Interface
	FundTree       CarrierFundFunc
	VerifyRoot     func(ctx context.Context, root *chainhash.Hash, height uint32) bool
	LoadPostage    func() (PersistedCarrierTrees, bool)
	SavePostage    func(PersistedCarrierTrees) error
	ChunkSize      int
}

// BeefcatSender streams arbitrary data as signed, SPV-anchored LightBSV `BEEFCAT\x01` carrier frames
// using `github.com/lightwebinc/beefcat/wire` + `bstack.CarrierPostage` (100% cross-platform, zero POSIX flock).
type BeefcatSender struct {
	cfg       BeefcatSenderConfig
	idKey     [33]byte
	postage   *CarrierPostage
	chunkSize int
}

// NewBeefcatSender constructs a LightBSV `beefcat` carrier stream sender.
func NewBeefcatSender(cfg BeefcatSenderConfig) (*BeefcatSender, error) {
	_, pubBytes, err := core.ParseStrictCompressedPubKey(cfg.IdentityPubHex)
	if err != nil {
		return nil, fmt.Errorf("beefcat sender: invalid identity pubkey: %w", err)
	}
	if cfg.Wallet == nil {
		return nil, errors.New("beefcat sender: wallet required")
	}
	chunkSize := cfg.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultBeefcatChunkBytes
	}
	if chunkSize > wire.MaxData {
		chunkSize = wire.MaxData
	}
	s := &BeefcatSender{
		cfg:       cfg,
		chunkSize: chunkSize,
	}
	copy(s.idKey[:], pubBytes)
	s.postage = NewCarrierPostage(CarrierPostageConfig{
		IdentityPubHex: cfg.IdentityPubHex,
		Params:         wire.Params,
		Topic:          "tm_beefcat",
		Width:          32,
		OutputSats:     1,
		Fund:           cfg.FundTree,
		VerifyRoot:     cfg.VerifyRoot,
		LoadState:      cfg.LoadPostage,
		SaveState:      cfg.SavePostage,
	})
	return s, nil
}

// SendStream reads all bytes from r, frames each chunk inside an unmined `BCAT` v1 PushDrop carrier
// spending a mined `beefcat fund` postage slot, and writes a complete `BEEFCAT\x01` stream to w.
func (s *BeefcatSender) SendStream(ctx context.Context, r io.Reader, w io.Writer) (streamID [16]byte, carriers int, totalBytes int64, err error) {
	if _, err = rand.Read(streamID[:]); err != nil {
		return streamID, 0, 0, err
	}
	if err = wire.WritePreamble(w); err != nil {
		return streamID, 0, 0, err
	}

	readChunk := func() ([]byte, bool, error) {
		buf := make([]byte, s.chunkSize)
		n, rErr := io.ReadFull(r, buf)
		switch {
		case rErr == nil:
			return buf[:n], false, nil
		case errors.Is(rErr, io.EOF):
			return nil, true, nil
		case errors.Is(rErr, io.ErrUnexpectedEOF):
			return buf[:n], true, nil
		default:
			return nil, false, rErr
		}
	}

	emitFrame := func(seq uint64, data []byte, isLast bool) error {
		hdr := wire.Header{
			Last:     isLast,
			Stream:   streamID,
			Seq:      seq,
			Identity: s.idKey,
		}
		payload := make([]byte, 0, wire.HeaderLen+len(data))
		payload = hdr.Append(payload)
		payload = append(payload, data...)

		fundTx, vout, slotErr := s.postage.SpendSlot(ctx, s.cfg.Wallet)
		if slotErr != nil {
			return fmt.Errorf("beefcat sender: spend postage slot: %w", slotErr)
		}
		carrierTx, mErr := carrier.Mint(ctx, s.cfg.Wallet, Originator, wire.Params, payload, fundTx, vout)
		if mErr != nil {
			return fmt.Errorf("beefcat sender: mint carrier %d: %w", seq, mErr)
		}
		if len(carrierTx.Inputs) > 0 && carrierTx.Inputs[0].SourceTransaction == nil {
			carrierTx.Inputs[0].SourceTransaction = fundTx
		}
		frameBEEF, bErr := carrierTx.AtomicBEEF(false)
		if bErr != nil {
			return fmt.Errorf("beefcat sender: encode atomic BEEF %d: %w", seq, bErr)
		}
		return wire.WriteFrame(w, frameBEEF)
	}

	cur, curEOF, err := readChunk()
	if err != nil {
		return streamID, 0, 0, err
	}
	if curEOF {
		if err = emitFrame(0, cur, true); err != nil {
			return streamID, 0, 0, err
		}
		return streamID, 1, int64(len(cur)), nil
	}

	var seq uint64
	for {
		next, nextEOF, nErr := readChunk()
		if nErr != nil {
			return streamID, carriers, totalBytes, nErr
		}
		if nextEOF && len(next) == 0 {
			if err = emitFrame(seq, cur, true); err != nil {
				return streamID, carriers, totalBytes, err
			}
			carriers++
			totalBytes += int64(len(cur))
			return streamID, carriers, totalBytes, nil
		}
		if err = emitFrame(seq, cur, false); err != nil {
			return streamID, carriers, totalBytes, err
		}
		carriers++
		totalBytes += int64(len(cur))
		seq++
		cur = next
		if nextEOF {
			if err = emitFrame(seq, cur, true); err != nil {
				return streamID, carriers, totalBytes, err
			}
			carriers++
			totalBytes += int64(len(cur))
			return streamID, carriers, totalBytes, nil
		}
	}
}

const MaxBeefcatStreamPayloadBytes = 64 << 20 // 64 MiB defensive aggregate cap

type limitedWriter struct {
	w         io.Writer
	remaining int64
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > lw.remaining {
		return 0, fmt.Errorf("beefcat recv: stream payload exceeds %d-byte limit", MaxBeefcatStreamPayloadBytes)
	}
	n, err := lw.w.Write(p)
	lw.remaining -= int64(n)
	return n, err
}

// ReceiveBeefcatStream verifies a `BEEFCAT\x01` stream against `headers` (and optional pinned sender identity keys)
// via upstream `github.com/lightwebinc/beefcat/recv.Receive`, writing payload bytes to `w` only as each carrier passes SPV.
func ReceiveBeefcatStream(
	ctx context.Context,
	r io.Reader,
	w io.Writer,
	headers chaintracker.ChainTracker,
	trustedPubHexes ...string,
) (recv.Summary, error) {
	var trusted [][33]byte
	for _, raw := range trustedPubHexes {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return recv.Summary{}, errors.New("beefcat recv: empty trusted pubkey entry")
		}
		_, pubBytes, err := core.ParseStrictCompressedPubKey(trimmed)
		if err != nil {
			return recv.Summary{}, fmt.Errorf("beefcat recv: invalid trusted pubkey %q: %w", raw, err)
		}
		var k [33]byte
		copy(k[:], pubBytes)
		trusted = append(trusted, k)
	}
	lw := &limitedWriter{w: w, remaining: MaxBeefcatStreamPayloadBytes}
	return recv.Receive(ctx, r, lw, recv.Options{
		Headers: headers,
		Trusted: trusted,
	})
}
