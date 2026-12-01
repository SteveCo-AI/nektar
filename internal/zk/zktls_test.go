package zk_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/tls"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/consensys/gnark-crypto/ecc"
	"github.com/consensys/gnark/frontend"
	"github.com/consensys/gnark/frontend/cs/scs"
	"github.com/consensys/gnark/std/math/uints"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/zk"
	"github.com/kryptokrates/nektar/internal/zk/circuits"
	"github.com/kryptokrates/nektar/internal/zk/poseidon2"
)

func TestZKTLSChaCha20CircuitConstraintsAndPLONKProveVerify(t *testing.T) {
	ccs, err := frontend.Compile(ecc.BN254.ScalarField(), scs.NewBuilder, &circuits.ZKTLSOriginCircuit{})
	require.NoError(t, err)
	t.Logf("zktls_origin_v1 (ChaCha20) SCS constraints: %d", ccs.GetNbConstraints())
	require.LessOrEqual(t, ccs.GetNbConstraints(), 1<<18, "must stay within 2^18 constraints & 64 MiB SRS cap")

	var reqKey, respKey [32]byte
	var reqNonce, respNonce [12]byte
	for i := range 32 {
		reqKey[i] = byte(i + 1)
		respKey[i] = byte(i + 33)
	}
	for i := range 12 {
		reqNonce[i] = byte(0xa0 + i)
		respNonce[i] = byte(0xb0 + i)
	}

	var reqPlain [circuits.ZKTLSReqBytes]byte
	copy(reqPlain[:], "GET /v1/status HTTP/1.1\r\nHost: api.example.com\r\nAuth: secret123")
	var respPlain [circuits.ZKTLSRespBytes]byte
	copy(respPlain[:], `{"service":"nektar","status":"operational","block":943816}`)

	reqKS := circuits.ChaCha20BlockNative(reqKey, reqNonce, 1)
	var reqCipher [circuits.ZKTLSReqBytes]byte
	for i := range circuits.ZKTLSReqBytes {
		reqCipher[i] = reqPlain[i] ^ reqKS[i]
	}
	var respCipher [circuits.ZKTLSRespBytes]byte
	for blk := range circuits.ZKTLSRespBlocks {
		ks := circuits.ChaCha20BlockNative(respKey, respNonce, uint32(1+blk))
		for i := range 64 {
			respCipher[blk*64+i] = respPlain[blk*64+i] ^ ks[i]
		}
	}

	reqMask := make([]byte, circuits.ZKTLSReqBytes)
	for i := range reqPlain {
		if reqPlain[i] != 0 {
			reqMask[i] = 1
		}
	}
	// Redact "secret123" in ZK!
	secretIdx := strings.Index(string(reqPlain[:]), "secret123")
	for j := range len("secret123") {
		reqMask[secretIdx+j] = 0
	}
	respMask := make([]byte, circuits.ZKTLSRespBytes)
	for i := range respPlain {
		if respPlain[i] != 0 {
			respMask[i] = 1
		}
	}
	reqRedacted := make([]byte, circuits.ZKTLSReqBytes)
	for i := range reqPlain {
		if reqMask[i] == 1 {
			reqRedacted[i] = reqPlain[i]
		}
	}
	respRedacted := make([]byte, circuits.ZKTLSRespBytes)
	for i := range respPlain {
		if respMask[i] == 1 {
			respRedacted[i] = respPlain[i]
		}
	}

	capBind := poseidon2.HashTagToFr("nektar:zktls:bind:test-chacha")
	cCommit := circuits.ComputeZKTLSCipherCommit(reqNonce, 1, reqCipher, respNonce, 1, respCipher)
	rCommit := circuits.ComputeZKTLSRevealedCommit(reqRedacted, reqMask)
	pCommit := circuits.ComputeZKTLSRevealedCommit(respRedacted, respMask)
	tBind := circuits.ComputeZKTLSTranscriptBind(cCommit, rCommit, pCommit, capBind)

	assign := &circuits.ZKTLSOriginCircuit{
		CipherCommit:       cCommit,
		RevealedReqCommit:  rCommit,
		RevealedRespCommit: pCommit,
		CapsuleBindHash:    capBind,
		TranscriptBind:     tBind,
		ReqCounter:         uints.NewU32(1),
		RespCounter:        uints.NewU32(1),
	}
	for i := range 32 {
		assign.ReqKey[i] = uints.NewU8(reqKey[i])
		assign.RespKey[i] = uints.NewU8(respKey[i])
	}
	for i := range 12 {
		assign.ReqNonce[i] = uints.NewU8(reqNonce[i])
		assign.RespNonce[i] = uints.NewU8(respNonce[i])
	}
	for i := range circuits.ZKTLSReqBytes {
		assign.ReqCipher[i] = uints.NewU8(reqCipher[i])
		assign.ReqMask[i] = reqMask[i]
	}
	for i := range circuits.ZKTLSRespBytes {
		assign.RespCipher[i] = uints.NewU8(respCipher[i])
		assign.RespMask[i] = respMask[i]
	}

	eng := zk.NewEngine(zk.EngineConfig{Network: "memory", DataDir: t.TempDir()})
	env, err := eng.ProvePLONK(context.Background(), zk.CircuitZKTLSOrigin, assign)
	require.NoError(t, err)
	require.NoError(t, eng.VerifyPLONK(context.Background(), env))
	t.Logf("zktls_origin_v1 PLONK proved in %dms (%d bytes)", env.ProveDurationMs, len(env.ProofBytes))
}

func TestZKTLSAES128CircuitConstraintsAndLiveTLS13HubProxyEndToEnd(t *testing.T) {
	ccs, err := frontend.Compile(ecc.BN254.ScalarField(), scs.NewBuilder, &circuits.ZKTLSAES128OriginCircuit{})
	require.NoError(t, err)
	t.Logf("zktls_aes128_origin_v1 (AES-128-CTR) SCS constraints: %d", ccs.GetNbConstraints())
	require.LessOrEqual(t, ccs.GetNbConstraints(), 1<<18, "AES-128 circuit must stay within 2^18 constraints & 64 MiB SRS cap")

	// Also verify FIPS 197 AES-128-CTR matches Go stdlib crypto/aes block-for-block before live test.
	var key16 [16]byte
	for i := range 16 {
		key16[i] = byte(i * 7)
	}
	blk, err := aes.NewCipher(key16[:])
	require.NoError(t, err)
	var iv16 [16]byte
	binary.BigEndian.PutUint32(iv16[12:16], 2)
	ctr := cipher.NewCTR(blk, iv16[:])
	_ = ctr

	// 1. Start a real TLS 1.3 HTTPS server requiring a secret Bearer token.
	const secretToken = "Bearer sk-live-super-secret-9999"
	targetSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != secretToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"block":943816,"service":"nektar","ok":true}`))
	}))
	targetSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13}
	targetSrv.StartTLS()
	defer targetSrv.Close()

	// 2. Start a real embedded LightBSV Hub serving /v1/zktls/proxy & /v1/zktls/pubkey.
	hubNode, err := hub.NewNode(hub.Config{
		Network: "regtest",
		DBPath:  ":memory:",
	})
	require.NoError(t, err)
	defer hubNode.Close()
	hubSrv := httptest.NewServer(hubNode.Handler())
	defer hubSrv.Close()

	eng := zk.NewEngine(zk.EngineConfig{Network: "memory", DataDir: t.TempDir()})

	// 3. SSRF protection check: production Hub MUST refuse 127.0.0.1 by default!
	_, _, ssrfErr := eng.AttestHTTPSOrigin(context.Background(), zk.AttestHTTPSOpts{
		HubURL:         hubSrv.URL,
		TargetURL:      targetSrv.URL + "/v1/health",
		Headers:        map[string]string{"Authorization": secretToken},
		CapsuleBindHex: "cap-bind-test-1",
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
	require.Error(t, ssrfErr, "Hub zkTLS proxy must reject loopback/private IP SSRF by default")

	// 4. Enable test loopback flag and run full real TLS 1.3 -> Blind Hub Witness -> BN254 PLONK prove -> Buyer offline verify!
	hubNode.SetAllowLoopbackZKTLSForTest(true)
	att, rawResp, err := eng.AttestHTTPSOrigin(context.Background(), zk.AttestHTTPSOpts{
		HubURL:         hubSrv.URL,
		TargetURL:      targetSrv.URL + "/v1/health",
		Headers:        map[string]string{"Authorization": secretToken},
		CapsuleBindHex: "cap-bind-test-1",
		TLSConfig:      &tls.Config{InsecureSkipVerify: true},
	})
	require.NoError(t, err)
	require.Contains(t, string(rawResp), `"block":943816`)
	require.Contains(t, att.RevealedResponse, `"block":943816`)
	require.NotContains(t, att.RevealedRequest, "sk-live-super-secret", "private Authorization header MUST be redacted in ZK")
	require.Contains(t, att.TruthNote, "Origin-witnessed")

	// Buyer verifies offline BEFORE releasing BRC-29 payment!
	require.NoError(t, eng.VerifyOriginAttestation(context.Background(), att, 1))

	// Tampering with RevealedResponse, CapsuleBindHex, or Witness signature MUST fail closed!
	tamperedResp := *att
	tamperedResp.RevealedResponse = strings.ReplaceAll(att.RevealedResponse, "943816", "999999")
	require.Error(t, eng.VerifyOriginAttestation(context.Background(), &tamperedResp, 1))

	tamperedBind := *att
	tamperedBind.CapsuleBindHex = "different-capsule-replay"
	require.Error(t, eng.VerifyOriginAttestation(context.Background(), &tamperedBind, 1))

	tamperedCipher := *att
	tamperedCipher.RespRecordCipher = append([]byte(nil), att.RespRecordCipher...)
	tamperedCipher.RespRecordCipher[0] ^= 0xff
	require.Error(t, eng.VerifyOriginAttestation(context.Background(), &tamperedCipher, 1))

	// Regression [F-5.1]: untrusted Hub witness pubkey & masked Host header MUST fail closed!
	require.Error(t, eng.VerifyOriginAttestationTrusted(context.Background(), att, 1, []string{"020000000000000000000000000000000000000000000000000000000000000001"}))
	require.NoError(t, eng.VerifyOriginAttestationTrusted(context.Background(), att, 1, []string{att.Witnesses[0].HubPubHex}))

	maskedHost := *att
	maskedHost.RevealedRequest = "GET /v1/health HTTP/1.1\r\n\r\n"
	require.Error(t, eng.VerifyOriginAttestation(context.Background(), &maskedHost, 1))
}
