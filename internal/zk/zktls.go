package zk

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/gorilla/websocket"
	"golang.org/x/crypto/chacha20poly1305"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

// AttestHTTPSOpts configures a blind-witnessed TLS 1.3 HTTPS fetch + Gear 1 BN254 PLONK origin proof.
type AttestHTTPSOpts struct {
	HubURL         string            // e.g. "https://nektar.run/hub" or local Hub URL
	TargetURL      string            // e.g. "https://api.github.com/repos/..."
	Headers        map[string]string // private headers (e.g. Authorization) redacted in ZK
	PaymentHeader  string            // optional BRC-105 X-BSV-Payment header for metered Hubs
	CapsuleBindHex string            // binds proof to target fragment/capsule hash (prevents replay)
	TLSConfig      *tls.Config       // optional custom RootCAs (e.g. httptest.NewTLSServer in unit tests)
	RedactSubstr   []string          // extra substrings to mask out of revealed response in ZK
}

type proxiedTLSCapture struct {
	cs         uint16
	rawResp    []byte
	att        *core.ZKTLSWitnessAttestation
	c2sRecords []capturedTLSRecord
	s2cRecords []capturedTLSRecord
	reqKey     []byte
	reqIV      []byte
	respKey    []byte
	respIV     []byte
}

func (p *proxiedTLSCapture) zeroKeys() {
	core.ZeroBytes(p.reqKey)
	core.ZeroBytes(p.reqIV)
	core.ZeroBytes(p.respKey)
	core.ZeroBytes(p.respIV)
}

func executeProxiedTLS13Fetch(ctx context.Context, opts AttestHTTPSOpts, u *url.URL, port int) (*proxiedTLSCapture, error) {
	wsURL, err := buildHubProxyWSURL(opts.HubURL, u.Hostname(), port)
	if err != nil {
		return nil, err
	}
	reqHdr := http.Header{}
	if strings.TrimSpace(opts.PaymentHeader) != "" {
		reqHdr.Set("X-BSV-Payment", opts.PaymentHeader)
	}
	wsConn, resp, err := websocket.DefaultDialer.DialContext(ctx, wsURL, reqHdr)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("zktls: hub proxy rejected HTTP %d: %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("zktls: dial hub proxy: %w", err)
	}
	defer wsConn.Close()

	proxyConn := newRecordingWSConn(wsConn)
	var keyLogBuf bytes.Buffer
	var keyLogMu sync.Mutex
	tlsCfg := &tls.Config{
		ServerName:   u.Hostname(),
		MinVersion:   tls.VersionTLS13,
		MaxVersion:   tls.VersionTLS13,
		KeyLogWriter: &lockedBufferWriter{mu: &keyLogMu, buf: &keyLogBuf},
	}
	if opts.TLSConfig != nil {
		tlsCfg.RootCAs = opts.TLSConfig.RootCAs
		tlsCfg.InsecureSkipVerify = opts.TLSConfig.InsecureSkipVerify //nolint:gosec // test CA opt-in only
	}
	tlsConn := tls.Client(proxyConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("zktls: tls 1.3 handshake via hub failed: %w", err)
	}
	cs := tlsConn.ConnectionState().CipherSuite
	if cs != tls.TLS_CHACHA20_POLY1305_SHA256 && cs != tls.TLS_AES_128_GCM_SHA256 {
		return nil, fmt.Errorf("zktls: unsupported negotiated TLS 1.3 cipher suite 0x%04x", cs)
	}
	rawResp, err := sendAndReadHTTPSGet(tlsConn, u, opts.Headers)
	if err != nil {
		return nil, err
	}
	att, err := proxyConn.finishAndReadAttestation()
	if err != nil {
		return nil, fmt.Errorf("zktls: read hub witness attestation: %w", err)
	}
	if err := core.VerifyZKTLSWitnessAttestation(*att); err != nil {
		return nil, fmt.Errorf("zktls: hub witness attestation invalid: %w", err)
	}
	keyLogMu.Lock()
	secrets := parseTLS13KeyLog(keyLogBuf.String())
	core.ZeroBytes(keyLogBuf.Bytes())
	keyLogMu.Unlock()
	clientSecret := secrets["CLIENT_TRAFFIC_SECRET_0"]
	serverSecret := secrets["SERVER_TRAFFIC_SECRET_0"]
	defer core.ZeroBytes(clientSecret)
	defer core.ZeroBytes(serverSecret)
	if len(clientSecret) != 32 || len(serverSecret) != 32 {
		return nil, errors.New("zktls: missing TLS 1.3 SHA-256 application traffic secrets")
	}
	keyLen := 32
	if cs == tls.TLS_AES_128_GCM_SHA256 {
		keyLen = 16
	}
	reqKey, reqIV := deriveTLS13TrafficKeyIV(clientSecret, keyLen)
	respKey, respIV := deriveTLS13TrafficKeyIV(serverSecret, keyLen)
	return &proxiedTLSCapture{
		cs: cs, rawResp: rawResp, att: att,
		c2sRecords: proxyConn.c2sRecords, s2cRecords: proxyConn.s2cRecords,
		reqKey: reqKey, reqIV: reqIV, respKey: respKey, respIV: respIV,
	}, nil
}

func sendAndReadHTTPSGet(tlsConn *tls.Conn, u *url.URL, headers map[string]string) ([]byte, error) {
	var reqBuilder strings.Builder
	fmt.Fprintf(&reqBuilder, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\nUser-Agent: nektar-zktls/1\r\n", u.RequestURI(), u.Host)
	for k, v := range headers {
		if strings.EqualFold(k, "Host") || strings.EqualFold(k, "Connection") {
			continue
		}
		fmt.Fprintf(&reqBuilder, "%s: %s\r\n", k, v)
	}
	reqBuilder.WriteString("\r\n")
	if _, err := io.WriteString(tlsConn, reqBuilder.String()); err != nil {
		return nil, fmt.Errorf("zktls: write https request: %w", err)
	}
	rawResp, err := io.ReadAll(io.LimitReader(tlsConn, 1<<20))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("zktls: read https response: %w", err)
	}
	_ = tlsConn.Close()
	return rawResp, nil
}

// AttestHTTPSOrigin executes an HTTPS GET through a blind-witness LightBSV Hub (/v1/zktls/proxy),
// derives TLS 1.3 application traffic keys strictly in local RAM via KeyLogWriter + RFC 8446 HKDF-Expand-Label,
// redacts private headers in ZK, and emits a self-verifying core.OriginAttestation containing a Gear 1 BN254 PLONK proof.
func (e *Engine) AttestHTTPSOrigin(ctx context.Context, opts AttestHTTPSOpts) (*core.OriginAttestation, []byte, error) {
	u, err := url.Parse(strings.TrimSpace(opts.TargetURL))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, nil, fmt.Errorf("zktls: targetURL must be valid https:// URL")
	}
	port := 443
	if p := u.Port(); p != "" {
		pv, pErr := strconv.Atoi(p)
		if pErr != nil || pv <= 0 || pv > 65535 {
			return nil, nil, fmt.Errorf("zktls: invalid target port %q", p)
		}
		port = pv
	}

	capTLS, err := executeProxiedTLS13Fetch(ctx, opts, u, port)
	if err != nil {
		return nil, nil, err
	}
	defer capTLS.zeroKeys()
	cs, att := capTLS.cs, capTLS.att

	reqRec, reqPlain, err := findDecryptedRecord(capTLS.c2sRecords, att.ReqRecords, cs, capTLS.reqKey, capTLS.reqIV, "GET ")
	if err != nil {
		return nil, nil, fmt.Errorf("zktls: match request record: %w", err)
	}
	respRec, respPlain, err := findDecryptedRecord(capTLS.s2cRecords, att.RespRecords, cs, capTLS.respKey, capTLS.respIV, "HTTP/1.")
	if err != nil {
		return nil, nil, fmt.Errorf("zktls: match response record: %w", err)
	}

	reqBlockOffset := uint32(0)
	respBlockOffset := selectResponseBlockOffset(respPlain, cs)

	var reqCipherSlice [circuits.ZKTLSReqBytes]byte
	copy(reqCipherSlice[:], slicePadded(reqRec.ciphertext, int(reqBlockOffset)*blockStride(cs), circuits.ZKTLSReqBytes))
	var respCipherSlice [circuits.ZKTLSRespBytes]byte
	copy(respCipherSlice[:], slicePadded(respRec.ciphertext, int(respBlockOffset)*blockStride(cs), circuits.ZKTLSRespBytes))

	reqPlainWin := slicePadded(reqPlain, int(reqBlockOffset)*blockStride(cs), circuits.ZKTLSReqBytes)
	respPlainWin := slicePadded(respPlain, int(respBlockOffset)*blockStride(cs), circuits.ZKTLSRespBytes)

	reqMask := buildRedactionMask(reqPlainWin, collectSecretValues(opts.Headers))
	respMask := buildRedactionMask(respPlainWin, opts.RedactSubstr)
	reqRedacted := applyMask(reqPlainWin, reqMask)
	respRedacted := applyMask(respPlainWin, respMask)

	reqNonce := computeTLS13RecordNonce(capTLS.reqIV, reqRec.trafficSeq)
	respNonce := computeTLS13RecordNonce(capTLS.respIV, respRec.trafficSeq)
	reqCounter := baseCounterForSuite(cs) + reqBlockOffset
	respCounter := baseCounterForSuite(cs) + respBlockOffset

	circuitID, env, err := e.proveZKTLSWindow(ctx, zktlsProveSpec{
		cs: cs, capsuleBindHex: opts.CapsuleBindHex,
		reqKey: capTLS.reqKey, reqNonce: reqNonce, reqCounter: reqCounter, reqCipher: reqCipherSlice, reqRedacted: reqRedacted, reqMask: reqMask,
		respKey: capTLS.respKey, respNonce: respNonce, respCounter: respCounter, respCipher: respCipherSlice, respRedacted: respRedacted, respMask: respMask,
	})
	if err != nil {
		return nil, nil, err
	}

	origin := &core.OriginAttestation{
		Version:          1,
		CircuitID:        circuitID,
		Scheme:           SchemePLONKBN254,
		TargetHost:       u.Hostname(),
		RevealedRequest:  trimZeroBytes(reqRedacted),
		RevealedResponse: trimZeroBytes(respRedacted),
		ReqRecordSeq:     reqRec.wireSeq,
		RespRecordSeq:    respRec.wireSeq,
		ReqBlockOffset:   reqBlockOffset,
		RespBlockOffset:  respBlockOffset,
		ReqNonceHex:      hex.EncodeToString(reqNonce[:]),
		RespNonceHex:     hex.EncodeToString(respNonce[:]),
		ReqRecordCipher:  append([]byte(nil), reqRec.ciphertext...),
		RespRecordCipher: append([]byte(nil), respRec.ciphertext...),
		CapsuleBindHex:   strings.TrimSpace(opts.CapsuleBindHex),
		ProofBytes:       env.ProofBytes,
		PublicInputsHex:  env.PublicInputsHex,
		Witnesses:        []core.ZKTLSWitnessAttestation{*att},
		TruthNote:        core.FormatOriginTruthNote(u.Hostname(), att.TimestampUnix, []string{att.HubPubHex}),
	}
	return origin, capTLS.rawResp, nil
}

func baseCounterForSuite(cs uint16) uint32 {
	if cs == tls.TLS_AES_128_GCM_SHA256 {
		return 2
	}
	return 1
}

type zktlsProveSpec struct {
	cs             uint16
	capsuleBindHex string
	reqKey         []byte
	reqNonce       [12]byte
	reqCounter     uint32
	reqCipher      [circuits.ZKTLSReqBytes]byte
	reqRedacted    []byte
	reqMask        []byte
	respKey        []byte
	respNonce      [12]byte
	respCounter    uint32
	respCipher     [circuits.ZKTLSRespBytes]byte
	respRedacted   []byte
	respMask       []byte
}

func (e *Engine) proveZKTLSWindow(ctx context.Context, sp zktlsProveSpec) (string, *ProofEnvelope, error) {
	capsuleBind := poseidon2.HashTagToFr("nektar:zktls:bind:" + strings.TrimSpace(sp.capsuleBindHex))
	cipherCommit := circuits.ComputeZKTLSCipherCommit(sp.reqNonce, sp.reqCounter, sp.reqCipher, sp.respNonce, sp.respCounter, sp.respCipher)
	reqCommit := circuits.ComputeZKTLSRevealedCommit(sp.reqRedacted, sp.reqMask)
	respCommit := circuits.ComputeZKTLSRevealedCommit(sp.respRedacted, sp.respMask)
	transcriptBind := circuits.ComputeZKTLSTranscriptBind(cipherCommit, reqCommit, respCommit, capsuleBind)

	if sp.cs == tls.TLS_CHACHA20_POLY1305_SHA256 {
		assign := &circuits.ZKTLSOriginCircuit{
			CipherCommit: cipherCommit, RevealedReqCommit: reqCommit, RevealedRespCommit: respCommit,
			CapsuleBindHash: capsuleBind, TranscriptBind: transcriptBind,
			ReqCounter: uints.NewU32(sp.reqCounter), RespCounter: uints.NewU32(sp.respCounter),
		}
		copyU8Arr(assign.ReqKey[:], sp.reqKey)
		copyU8Arr(assign.ReqNonce[:], sp.reqNonce[:])
		copyU8Arr(assign.ReqCipher[:], sp.reqCipher[:])
		copyMaskVars(assign.ReqMask[:], sp.reqMask)
		copyU8Arr(assign.RespKey[:], sp.respKey)
		copyU8Arr(assign.RespNonce[:], sp.respNonce[:])
		copyU8Arr(assign.RespCipher[:], sp.respCipher[:])
		copyMaskVars(assign.RespMask[:], sp.respMask)
		env, err := e.ProvePLONK(ctx, CircuitZKTLSOrigin, assign)
		if err != nil {
			return "", nil, fmt.Errorf("zktls: prove %s: %w", CircuitZKTLSOrigin, err)
		}
		return CircuitZKTLSOrigin, env, nil
	}
	assign := &circuits.ZKTLSAES128OriginCircuit{
		CipherCommit: cipherCommit, RevealedReqCommit: reqCommit, RevealedRespCommit: respCommit,
		CapsuleBindHash: capsuleBind, TranscriptBind: transcriptBind,
		ReqCounter: uints.NewU32(sp.reqCounter), RespCounter: uints.NewU32(sp.respCounter),
	}
	copyU8Arr(assign.ReqKey[:], sp.reqKey)
	copyU8Arr(assign.ReqNonce[:], sp.reqNonce[:])
	copyU8Arr(assign.ReqCipher[:], sp.reqCipher[:])
	copyMaskVars(assign.ReqMask[:], sp.reqMask)
	copyU8Arr(assign.RespKey[:], sp.respKey)
	copyU8Arr(assign.RespNonce[:], sp.respNonce[:])
	copyU8Arr(assign.RespCipher[:], sp.respCipher[:])
	copyMaskVars(assign.RespMask[:], sp.respMask)
	env, err := e.ProvePLONK(ctx, CircuitZKTLSAES128Origin, assign)
	if err != nil {
		return "", nil, fmt.Errorf("zktls: prove %s: %w", CircuitZKTLSAES128Origin, err)
	}
	return CircuitZKTLSAES128Origin, env, nil
}

func hasWitnessedRecordSHA(recs []core.TLSRecordCommitment, wantSHA string, wantLen int) bool {
	for _, r := range recs {
		if r.ByteLen == wantLen && strings.EqualFold(r.CiphertextSHA256, wantSHA) {
			return true
		}
	}
	return false
}

func verifyRevealedRequestHost(revealedReq, targetHost string) error {
	if !strings.HasPrefix(revealedReq, "GET ") {
		return errors.New("zktls: revealedRequest must begin with GET request line")
	}
	wantHost := strings.ToLower(strings.TrimSpace(targetHost))
	if wantHost == "" {
		return errors.New("zktls: missing targetHost")
	}
	lowerReq := strings.ToLower(revealedReq)
	idx := strings.Index(lowerReq, "\r\nhost:")
	if idx < 0 {
		return errors.New("zktls: revealedRequest must include an unmasked Host header")
	}
	val := strings.TrimLeft(lowerReq[idx+7:], " \t")
	hasLineEnd := strings.ContainsAny(val, "\r\n")
	if cut := strings.IndexAny(val, "\r\n:"); cut >= 0 {
		val = val[:cut]
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return errors.New("zktls: revealedRequest Host header value is empty or masked")
	}
	if hasLineEnd || strings.Contains(lowerReq[idx+7:], ":") {
		if val != wantHost {
			return fmt.Errorf("zktls: revealedRequest Host %q mismatches targetHost %q", val, wantHost)
		}
		return nil
	}
	if !strings.HasPrefix(wantHost, val) {
		return fmt.Errorf("zktls: revealedRequest Host prefix %q mismatches targetHost %q", val, wantHost)
	}
	return nil
}

func expectedZKTLSWitnessCipherSuite(circuitID string) uint16 {
	switch circuitID {
	case CircuitZKTLSOrigin:
		return tls.TLS_CHACHA20_POLY1305_SHA256
	case CircuitZKTLSAES128Origin:
		return tls.TLS_AES_128_GCM_SHA256
	default:
		return 0
	}
}

// VerifyOriginAttestation verifies a seller's zkTLS OriginAttestation completely offline before BRC-29 payment.
func (e *Engine) VerifyOriginAttestation(ctx context.Context, att *core.OriginAttestation, minWitnesses int) error {
	return e.VerifyOriginAttestationTrusted(ctx, att, minWitnesses, e.cfg.TrustedHubPubs)
}

// VerifyOriginAttestationTrusted verifies a seller's zkTLS OriginAttestation against an explicit trusted Hub witness pubkey set
// (required unconditionally on Mainnet, and whenever trustedHubPubs is non-empty on test networks):
//  1. Verifies >= minWitnesses distinct LightBSV Hub blind-witness ECDSA signatures over matching targetHost & cipherSuite
//     AND verifies that ReqRecordCipher / RespRecordCipher match every Hub witness's signed SHA-256 commitments.
//  2. Verifies CipherCommit (pubElems[0]) matches the Hub-witnessed ciphertext slices + nonces + counters.
//  3. Verifies RevealedRequest unmasked Host header + RevealedReqCommit/RevealedRespCommit/CapsuleBindHash/TranscriptBind + BN254 PLONK proof.
func (e *Engine) VerifyOriginAttestationTrusted(ctx context.Context, att *core.OriginAttestation, minWitnesses int, trustedHubPubs []string) error {
	if att == nil || att.Version != 1 {
		return errors.New("zktls: nil or invalid origin attestation")
	}
	if minWitnesses <= 0 {
		minWitnesses = 1
	}
	wantCS := expectedZKTLSWitnessCipherSuite(att.CircuitID)
	if wantCS == 0 {
		return fmt.Errorf("zktls: unsupported circuitId %q", att.CircuitID)
	}
	if len(att.Witnesses) < minWitnesses {
		return fmt.Errorf("zktls: insufficient hub witnesses (%d < %d)", len(att.Witnesses), minWitnesses)
	}
	trustedSet := make(map[string]bool, len(trustedHubPubs))
	for _, pub := range trustedHubPubs {
		if k := strings.ToLower(strings.TrimSpace(pub)); k != "" {
			trustedSet[k] = true
		}
	}
	if isMainnet(e.cfg.Network) && len(trustedSet) == 0 {
		return errors.New("zktls: mainnet origin verification requires at least one pinned trusted Hub witness pubkey")
	}
	if len(att.ReqRecordCipher) == 0 || len(att.RespRecordCipher) == 0 {
		return errors.New("zktls: missing witnessed TLS record ciphertexts")
	}
	if err := verifyRevealedRequestHost(att.RevealedRequest, att.TargetHost); err != nil {
		return err
	}
	reqSum := sha256.Sum256(att.ReqRecordCipher)
	respSum := sha256.Sum256(att.RespRecordCipher)
	reqSHA := hex.EncodeToString(reqSum[:])
	respSHA := hex.EncodeToString(respSum[:])

	seenHubs := make(map[string]bool, len(att.Witnesses))
	for i, w := range att.Witnesses {
		if err := core.VerifyZKTLSWitnessAttestation(w); err != nil {
			return fmt.Errorf("zktls: witness[%d] invalid: %w", i, err)
		}
		if w.CipherSuite != 0 && w.CipherSuite != wantCS {
			return fmt.Errorf("zktls: witness[%d] cipherSuite 0x%04x mismatches circuit %s", i, w.CipherSuite, att.CircuitID)
		}
		if !strings.EqualFold(w.TargetHost, att.TargetHost) {
			return fmt.Errorf("zktls: witness[%d] targetHost %q mismatches attestation %q", i, w.TargetHost, att.TargetHost)
		}
		if !hasWitnessedRecordSHA(w.ReqRecords, reqSHA, len(att.ReqRecordCipher)) {
			return fmt.Errorf("zktls: witness[%d] did not witness reqRecordCipher SHA-256", i)
		}
		if !hasWitnessedRecordSHA(w.RespRecords, respSHA, len(att.RespRecordCipher)) {
			return fmt.Errorf("zktls: witness[%d] did not witness respRecordCipher SHA-256", i)
		}
		hubKey := strings.ToLower(strings.TrimSpace(w.HubPubHex))
		if len(trustedSet) > 0 && !trustedSet[hubKey] {
			return fmt.Errorf("zktls: witness[%d] hub pubkey %s is not in trusted Hub witness set", i, hubKey)
		}
		if seenHubs[hubKey] {
			return fmt.Errorf("zktls: duplicate witness hub pubkey %s", hubKey)
		}
		seenHubs[hubKey] = true
	}
	if len(att.PublicInputsHex) != 5 {
		return fmt.Errorf("zktls: expected 5 public inputs, got %d", len(att.PublicInputsHex))
	}
	pubElems, err := ValidatePublicInputsCanonical(att.PublicInputsHex)
	if err != nil {
		return err
	}
	reqNonceRaw, err := hex.DecodeString(strings.TrimSpace(att.ReqNonceHex))
	if err != nil || len(reqNonceRaw) != 12 {
		return errors.New("zktls: invalid 12-byte reqNonceHex")
	}
	respNonceRaw, err := hex.DecodeString(strings.TrimSpace(att.RespNonceHex))
	if err != nil || len(respNonceRaw) != 12 {
		return errors.New("zktls: invalid 12-byte respNonceHex")
	}
	var reqNonce, respNonce [12]byte
	copy(reqNonce[:], reqNonceRaw)
	copy(respNonce[:], respNonceRaw)

	cs := uint16(tls.TLS_CHACHA20_POLY1305_SHA256)
	if att.CircuitID == CircuitZKTLSAES128Origin {
		cs = tls.TLS_AES_128_GCM_SHA256
	}
	var reqCipherSlice [circuits.ZKTLSReqBytes]byte
	copy(reqCipherSlice[:], slicePadded(att.ReqRecordCipher, int(att.ReqBlockOffset)*blockStride(cs), circuits.ZKTLSReqBytes))
	var respCipherSlice [circuits.ZKTLSRespBytes]byte
	copy(respCipherSlice[:], slicePadded(att.RespRecordCipher, int(att.RespBlockOffset)*blockStride(cs), circuits.ZKTLSRespBytes))
	wantCipher := circuits.ComputeZKTLSCipherCommit(
		reqNonce, baseCounterForSuite(cs)+att.ReqBlockOffset, reqCipherSlice,
		respNonce, baseCounterForSuite(cs)+att.RespBlockOffset, respCipherSlice,
	)
	if !pubElems[0].Equal(&wantCipher) {
		return errors.New("zktls: cipherCommit public input mismatches Hub-witnessed TLS ciphertext")
	}
	wantBind := poseidon2.HashTagToFr("nektar:zktls:bind:" + strings.TrimSpace(att.CapsuleBindHex))
	if !pubElems[3].Equal(&wantBind) {
		return errors.New("zktls: capsuleBindHex mismatches proof public input (replay rejected)")
	}
	wantTranscript := circuits.ComputeZKTLSTranscriptBind(pubElems[0], pubElems[1], pubElems[2], pubElems[3])
	if !pubElems[4].Equal(&wantTranscript) {
		return errors.New("zktls: transcriptBind public input mismatch")
	}
	respWin := slicePadded([]byte(att.RevealedResponse), 0, circuits.ZKTLSRespBytes)
	respMask := make([]byte, circuits.ZKTLSRespBytes)
	for i, b := range respWin {
		if b != 0 {
			respMask[i] = 1
		}
	}
	reqWin := slicePadded([]byte(att.RevealedRequest), 0, circuits.ZKTLSReqBytes)
	reqMask := make([]byte, circuits.ZKTLSReqBytes)
	for i, b := range reqWin {
		if b != 0 {
			reqMask[i] = 1
		}
	}
	wantReqCommit := circuits.ComputeZKTLSRevealedCommit(reqWin, reqMask)
	if !pubElems[1].Equal(&wantReqCommit) {
		return errors.New("zktls: revealedRequest tampered (mismatches proof public input)")
	}
	wantRespCommit := circuits.ComputeZKTLSRevealedCommit(respWin, respMask)
	if !pubElems[2].Equal(&wantRespCommit) {
		return errors.New("zktls: revealedResponse tampered (mismatches proof public input)")
	}

	env := &ProofEnvelope{
		CircuitID:       att.CircuitID,
		Scheme:          att.Scheme,
		ProofBytes:      att.ProofBytes,
		PublicInputsHex: att.PublicInputsHex,
	}
	return e.VerifyPLONK(ctx, env)
}

// --- RFC 8446 TLS 1.3 HKDF-Expand-Label & Record Helpers ---

func deriveTLS13TrafficKeyIV(trafficSecret []byte, keyLen int) (key, iv []byte) {
	key = hkdfExpandLabelSHA256(trafficSecret, "key", nil, keyLen)
	iv = hkdfExpandLabelSHA256(trafficSecret, "iv", nil, 12)
	return key, iv
}

func hkdfExpandLabelSHA256(secret []byte, label string, context []byte, length int) []byte {
	fullLabel := "tls13 " + label
	var info bytes.Buffer
	_ = binary.Write(&info, binary.BigEndian, uint16(length))
	info.WriteByte(byte(len(fullLabel)))
	info.WriteString(fullLabel)
	info.WriteByte(byte(len(context)))
	info.Write(context)

	var out []byte
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, secret)
		mac.Write(prev)
		mac.Write(info.Bytes())
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

func computeTLS13RecordNonce(iv []byte, seq uint64) [12]byte {
	var nonce [12]byte
	copy(nonce[:], iv[:12])
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], seq)
	for i := range 8 {
		nonce[4+i] ^= seqBuf[i]
	}
	return nonce
}

func parseTLS13KeyLog(raw string) map[string][]byte {
	out := make(map[string][]byte)
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 3 {
			if b, err := hex.DecodeString(fields[2]); err == nil {
				out[fields[0]] = b
			}
		}
	}
	return out
}

type capturedTLSRecord struct {
	wireSeq    uint64
	trafficSeq uint64
	header     [5]byte
	ciphertext []byte // without 16B tag
	fullCipher []byte // with 16B tag
}

func findDecryptedRecord(
	captured []capturedTLSRecord,
	witnessed []core.TLSRecordCommitment,
	cs uint16,
	key, iv []byte,
	prefix string,
) (capturedTLSRecord, []byte, error) {
	var aead cipher.AEAD
	var err error
	if cs == tls.TLS_CHACHA20_POLY1305_SHA256 {
		aead, err = chacha20poly1305.New(key)
	} else {
		blk, bErr := aes.NewCipher(key)
		if bErr != nil {
			return capturedTLSRecord{}, nil, bErr
		}
		aead, err = cipher.NewGCM(blk)
	}
	if err != nil {
		return capturedTLSRecord{}, nil, err
	}

	witSet := make(map[string]bool, len(witnessed))
	for _, w := range witnessed {
		witSet[strings.ToLower(w.CiphertextSHA256)] = true
	}

	var trafficSeq uint64
	for _, rec := range captured {
		// Try opening with current application traffic sequence number (skipping earlier encrypted handshake 0x17 records).
		nonce := computeTLS13RecordNonce(iv, trafficSeq)
		plain, oErr := aead.Open(nil, nonce[:], rec.fullCipher, rec.header[:])
		if oErr != nil {
			continue
		}
		rec.trafficSeq = trafficSeq
		trafficSeq++
		// Strip TLS 1.3 inner content type trailer byte(s) (0x17 application_data, ignoring trailing 0x00 padding).
		inner := stripTLS13InnerContentType(plain)
		if len(inner) == 0 {
			continue
		}
		ctSum := sha256.Sum256(rec.ciphertext)
		if !witSet[hex.EncodeToString(ctSum[:])] {
			continue
		}
		if strings.HasPrefix(string(inner), prefix) {
			return rec, inner, nil
		}
	}
	return capturedTLSRecord{}, nil, fmt.Errorf("no Hub-witnessed TLS 1.3 record matching prefix %q", prefix)
}

func stripTLS13InnerContentType(plain []byte) []byte {
	i := len(plain) - 1
	for i >= 0 && plain[i] == 0 {
		i--
	}
	if i < 0 || plain[i] != 0x17 {
		return nil // e.g. 0x16 NewSessionTicket post-handshake message
	}
	return plain[:i]
}

func blockStride(cs uint16) int {
	if cs == tls.TLS_AES_128_GCM_SHA256 {
		return 16
	}
	return 64
}

func selectResponseBlockOffset(respPlain []byte, cs uint16) uint32 {
	stride := blockStride(cs)
	if idx := bytes.Index(respPlain, []byte("\r\n\r\n")); idx >= 0 {
		bodyStart := idx + 4
		if bodyStart < len(respPlain) {
			return uint32(bodyStart / stride)
		}
	}
	return 0
}

func buildRedactionMask(win []byte, secrets []string) []byte {
	mask := make([]byte, len(win))
	for i, b := range win {
		if b != 0 {
			mask[i] = 1
		}
	}
	for _, s := range secrets {
		if len(s) == 0 {
			continue
		}
		sb := []byte(s)
		off := 0
		for {
			idx := bytes.Index(win[off:], sb)
			if idx < 0 {
				break
			}
			for j := range len(sb) {
				mask[off+idx+j] = 0
			}
			off += idx + len(sb)
		}
	}
	return mask
}

func collectSecretValues(headers map[string]string) []string {
	var out []string
	for k, v := range headers {
		kl := strings.ToLower(strings.TrimSpace(k))
		if kl == "authorization" || kl == "cookie" || strings.Contains(kl, "key") || strings.Contains(kl, "token") || strings.Contains(kl, "secret") {
			if strings.TrimSpace(v) != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

func applyMask(win, mask []byte) []byte {
	out := make([]byte, len(win))
	for i := range win {
		if mask[i] == 1 {
			out[i] = win[i]
		}
	}
	return out
}

func slicePadded(src []byte, offset, length int) []byte {
	out := make([]byte, length)
	if offset < len(src) {
		copy(out, src[offset:])
	}
	return out
}

func trimZeroBytes(b []byte) string {
	return string(bytes.TrimRight(b, "\x00"))
}

func copyU8Arr(dst []uints.U8, src []byte) {
	for i := range dst {
		if i < len(src) {
			dst[i] = uints.NewU8(src[i])
		} else {
			dst[i] = uints.NewU8(0)
		}
	}
}

func copyMaskVars(dst []frontend.Variable, mask []byte) {
	for i := range dst {
		if i < len(mask) && mask[i] != 0 {
			dst[i] = 1
		} else {
			dst[i] = 0
		}
	}
}

func buildHubProxyWSURL(hubURL, host string, port int) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(hubURL), "/"))
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("zktls: unsupported hub URL scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/zktls/proxy"
	q := u.Query()
	q.Set("host", host)
	q.Set("port", strconv.Itoa(port))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type lockedBufferWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedBufferWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// recordingWSConn adapts a gorilla/websocket binary stream into a net.Conn for crypto/tls
// while capturing exact TLS 1.3 0x17 ciphertext records in both directions.
type recordingWSConn struct {
	ws         *websocket.Conn
	readBuf    bytes.Buffer
	c2sRecBuf  bytes.Buffer
	s2cRecBuf  bytes.Buffer
	c2sRecords []capturedTLSRecord
	s2cRecords []capturedTLSRecord
	attCh      chan []byte
	attOnce    sync.Once
	writeMu    sync.Mutex
}

func newRecordingWSConn(ws *websocket.Conn) *recordingWSConn {
	return &recordingWSConn{
		ws:    ws,
		attCh: make(chan []byte, 1),
	}
}

func (c *recordingWSConn) Read(p []byte) (int, error) {
	if c.readBuf.Len() > 0 {
		return c.readBuf.Read(p)
	}
	for {
		mt, data, err := c.ws.ReadMessage()
		if err != nil {
			return 0, io.EOF
		}
		if mt == websocket.TextMessage {
			c.attOnce.Do(func() { c.attCh <- data })
			return 0, io.EOF
		}
		if mt == websocket.BinaryMessage && len(data) > 0 {
			c.s2cRecBuf.Write(data)
			drainCapturedRecords(&c.s2cRecBuf, &c.s2cRecords)
			c.readBuf.Write(data)
			return c.readBuf.Read(p)
		}
	}
}

func (c *recordingWSConn) Write(p []byte) (int, error) {
	c.c2sRecBuf.Write(p)
	drainCapturedRecords(&c.c2sRecBuf, &c.c2sRecords)
	c.writeMu.Lock()
	err := c.ws.WriteMessage(websocket.BinaryMessage, p)
	c.writeMu.Unlock()
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *recordingWSConn) finishAndReadAttestation() (*core.ZKTLSWitnessAttestation, error) {
	c.writeMu.Lock()
	_ = c.ws.WriteMessage(websocket.TextMessage, []byte(`{"op":"finish"}`))
	c.writeMu.Unlock()

	select {
	case raw := <-c.attCh:
		var att core.ZKTLSWitnessAttestation
		if err := json.Unmarshal(raw, &att); err != nil {
			return nil, err
		}
		return &att, nil
	default:
	}
	for {
		mt, data, err := c.ws.ReadMessage()
		if err != nil {
			return nil, err
		}
		if mt == websocket.TextMessage {
			var att core.ZKTLSWitnessAttestation
			if err := json.Unmarshal(data, &att); err != nil {
				return nil, err
			}
			return &att, nil
		}
	}
}

func (c *recordingWSConn) Close() error                       { return nil }
func (c *recordingWSConn) LocalAddr() net.Addr                { return &net.TCPAddr{} }
func (c *recordingWSConn) RemoteAddr() net.Addr               { return &net.TCPAddr{} }
func (c *recordingWSConn) SetDeadline(t time.Time) error      { return c.ws.SetReadDeadline(t) }
func (c *recordingWSConn) SetReadDeadline(t time.Time) error  { return c.ws.SetReadDeadline(t) }
func (c *recordingWSConn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

func drainCapturedRecords(buf *bytes.Buffer, dst *[]capturedTLSRecord) {
	for buf.Len() >= 5 {
		b := buf.Bytes()
		recLen := int(binary.BigEndian.Uint16(b[3:5]))
		if buf.Len() < 5+recLen {
			return
		}
		var hdr [5]byte
		copy(hdr[:], buf.Next(5))
		payload := make([]byte, recLen)
		_, _ = io.ReadFull(buf, payload)
		if hdr[0] == 0x17 && len(payload) > 16 {
			*dst = append(*dst, capturedTLSRecord{
				wireSeq:    uint64(len(*dst)),
				header:     hdr,
				ciphertext: append([]byte(nil), payload[:len(payload)-16]...),
				fullCipher: payload,
			})
		}
	}
}
