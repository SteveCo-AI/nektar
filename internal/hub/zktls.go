package hub

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"strconv"
	"strings"
	"sync"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/gorilla/websocket"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	zktlsMaxSessionDuration = 30 * time.Second
	zktlsMaxForwardedBytes  = 2 << 20 // 2 MiB hard per-session cap
	zktlsTLSRecordHeaderLen = 5
	zktlsRecordHandshake    = 0x16
	zktlsRecordAppData      = 0x17
	zktlsAEADTagLen         = 16
)

var zktlsWSUpgrader = websocket.Upgrader{
	ReadBufferSize:  16 << 10,
	WriteBufferSize: 16 << 10,
	CheckOrigin:     func(*http.Request) bool { return true },
}

// SetAllowLoopbackZKTLSForTest enables proxying to 127.0.0.1 in automated unit tests only.
// Production Hubs always reject loopback/RFC1918/link-local/metadata IPs at dial time.
func (n *Node) SetAllowLoopbackZKTLSForTest(allow bool) {
	n.zktlsMu.Lock()
	n.allowTestLoopback = allow
	n.zktlsMu.Unlock()
}

func (n *Node) ensureZKTLSKey() (*ec.PrivateKey, string, error) {
	n.zktlsMu.Lock()
	defer n.zktlsMu.Unlock()
	if n.zktlsKey != nil {
		return n.zktlsKey, hex.EncodeToString(n.zktlsKey.PubKey().Compressed()), nil
	}
	k, err := ec.NewPrivateKey()
	if err != nil {
		return nil, "", fmt.Errorf("hub: generate zktls witness key: %w", err)
	}
	n.zktlsKey = k
	return k, hex.EncodeToString(k.PubKey().Compressed()), nil
}

// ZKTLSWitnessPubHex returns the Hub's compressed secp256k1 pubkey used to sign blind zkTLS attestations.
func (n *Node) ZKTLSWitnessPubHex() string {
	_, pub, err := n.ensureZKTLSKey()
	if err != nil {
		return ""
	}
	return pub
}

func (n *Node) handleZktlsPubkey(w http.ResponseWriter, _ *http.Request) {
	_, pubHex, err := n.ensureZKTLSKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"hubPubHex":    pubHex,
		"witnessSats":  n.fees.ZktlsWitnessSats,
		"cipherSuites": []string{"TLS_CHACHA20_POLY1305_SHA256", "TLS_AES_128_GCM_SHA256"},
		"maxBytes":     zktlsMaxForwardedBytes,
		"maxDurationS": int(zktlsMaxSessionDuration.Seconds()),
	})
}

func (n *Node) handleZktlsProxy(w http.ResponseWriter, r *http.Request) {
	targetHost := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("host")))
	if targetHost == "" || strings.ContainsAny(targetHost, " /:\\@") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing or invalid ?host= query parameter"})
		return
	}
	targetPort := 443
	if pRaw := strings.TrimSpace(r.URL.Query().Get("port")); pRaw != "" {
		p, err := strconv.Atoi(pRaw)
		if err != nil || p <= 0 || p > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid ?port= parameter"})
			return
		}
		targetPort = p
	}
	n.zktlsMu.Lock()
	allowLoop := n.allowTestLoopback
	n.zktlsMu.Unlock()
	if !allowLoop && targetPort != 443 {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "zkTLS witness proxy permits port 443 only"})
		return
	}

	// Enforce BRC-105 metering BEFORE dialing any upstream host!
	if price := n.fees.ZktlsWitnessSats; price > 0 {
		out := n.verifyAndCollectFee(r.Context(), ActionZktlsWitness, targetHost, price, r.Header.Get("X-BSV-Payment"))
		if out.HTTPStatus != http.StatusOK {
			n.writeFeeOutcome(w, ActionZktlsWitness, price, out)
			return
		}
	}

	// DNS-rebinding-safe SSRF dial guard: resolve & verify every IP before opening TCP connection.
	dialCtx, dialCancel := context.WithTimeout(r.Context(), 8*time.Second)
	upstream, err := dialSafeZKTLSUpstream(dialCtx, targetHost, targetPort, allowLoop)
	dialCancel()
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	defer upstream.Close()

	ws, err := zktlsWSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()

	var sid [16]byte
	_, _ = rand.Read(sid[:])
	sessionID := hex.EncodeToString(sid[:])

	sessDeadline := time.Now().Add(zktlsMaxSessionDuration)
	_ = upstream.SetDeadline(sessDeadline)
	_ = ws.SetReadDeadline(sessDeadline)

	rec := &zktlsTranscriptObserver{targetHost: targetHost}
	var totalBytes int64
	var wsWriteMu sync.Mutex

	// Pump server -> client (WebSocket binary frames) while blindly hashing TLS 1.3 response records.
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		buf := make([]byte, 32<<10)
		for {
			nr, rErr := upstream.Read(buf)
			if nr > 0 {
				chunk := append([]byte(nil), buf[:nr]...)
				rec.observeServerToClient(chunk)
				wsWriteMu.Lock()
				wErr := ws.WriteMessage(websocket.BinaryMessage, chunk)
				wsWriteMu.Unlock()
				if wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	// Pump client -> server (WebSocket binary frames). Text frame {"op":"finish"} ends forwarding & requests attestation.
	for {
		mt, data, rErr := ws.ReadMessage()
		if rErr != nil {
			break
		}
		if mt == websocket.TextMessage {
			if strings.Contains(string(data), "finish") {
				break
			}
			continue
		}
		if mt != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		totalBytes += int64(len(data))
		if totalBytes > zktlsMaxForwardedBytes {
			break
		}
		rec.observeClientToServer(data)
		if _, wErr := upstream.Write(data); wErr != nil {
			break
		}
	}

	_ = upstream.Close()
	<-serverDone

	att, err := n.signZKTLSAttestation(sessionID, targetHost, targetPort, rec)
	if err != nil {
		return
	}
	attJSON, err := json.Marshal(att)
	if err != nil {
		return
	}
	wsWriteMu.Lock()
	_ = ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_ = ws.WriteMessage(websocket.TextMessage, attJSON)
	wsWriteMu.Unlock()
}

func (n *Node) signZKTLSAttestation(sessionID, targetHost string, targetPort int, obs *zktlsTranscriptObserver) (*core.ZKTLSWitnessAttestation, error) {
	priv, pubHex, err := n.ensureZKTLSKey()
	if err != nil {
		return nil, err
	}
	obs.mu.Lock()
	cs := obs.cipherSuite
	reqRecs := append([]core.TLSRecordCommitment(nil), obs.reqRecords...)
	respRecs := append([]core.TLSRecordCommitment(nil), obs.respRecords...)
	obs.mu.Unlock()

	if cs == 0 {
		cs = tls.TLS_CHACHA20_POLY1305_SHA256
	}
	att := core.ZKTLSWitnessAttestation{
		Version:       1,
		SessionID:     sessionID,
		TargetHost:    targetHost,
		TargetPort:    targetPort,
		CipherSuite:   cs,
		TimestampUnix: time.Now().Unix(),
		ReqRecords:    reqRecs,
		RespRecords:   respRecs,
		HubPubHex:     pubHex,
	}
	digest, err := att.SignableDigest()
	if err != nil {
		return nil, err
	}
	sig, err := priv.Sign(digest)
	if err != nil {
		return nil, err
	}
	att.SignatureDERHex = hex.EncodeToString(sig.Serialize())
	return &att, nil
}

func dialSafeZKTLSUpstream(ctx context.Context, host string, port int, allowLoopback bool) (net.Conn, error) {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		if err != nil {
			return nil, fmt.Errorf("zktls: dns resolve %q failed: %w", host, err)
		}
		return nil, fmt.Errorf("zktls: dns resolve %q returned no addresses", host)
	}
	var chosen net.IP
	for _, ipa := range ips {
		if !allowLoopback && isPrivateOrReservedIP(ipa.IP) {
			return nil, fmt.Errorf("zktls: ssrf blocked private/reserved IP %s for %q", ipa.IP.String(), host)
		}
		if chosen == nil {
			chosen = ipa.IP
		}
	}
	dialer := &net.Dialer{Timeout: 6 * time.Second}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(chosen.String(), strconv.Itoa(port)))
}

func isPrivateOrReservedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		// Block 100.64.0.0/10 (CGNAT) and 169.254.0.0/16 (cloud metadata).
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		if v4[0] == 169 && v4[1] == 254 {
			return true
		}
	}
	return false
}

// zktlsTranscriptObserver parses TLS 1.3 record framing blindly on the wire,
// hashing application_data (0x17) ciphertext payloads without ever decrypting them.
type zktlsTranscriptObserver struct {
	mu          sync.Mutex
	targetHost  string
	cipherSuite uint16
	c2sBuf      bytes.Buffer
	s2cBuf      bytes.Buffer
	reqSeq      uint64
	respSeq     uint64
	reqRecords  []core.TLSRecordCommitment
	respRecords []core.TLSRecordCommitment
}

func (o *zktlsTranscriptObserver) observeClientToServer(chunk []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.c2sBuf.Write(chunk)
	o.drainRecords(&o.c2sBuf, true)
}

func (o *zktlsTranscriptObserver) observeServerToClient(chunk []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.s2cBuf.Write(chunk)
	o.drainRecords(&o.s2cBuf, false)
}

func (o *zktlsTranscriptObserver) drainRecords(buf *bytes.Buffer, clientToServer bool) {
	for buf.Len() >= zktlsTLSRecordHeaderLen {
		b := buf.Bytes()
		recType := b[0]
		recLen := int(binary.BigEndian.Uint16(b[3:5]))
		if buf.Len() < zktlsTLSRecordHeaderLen+recLen {
			return
		}
		payload := make([]byte, recLen)
		_ = buf.Next(zktlsTLSRecordHeaderLen)
		_, _ = io.ReadFull(buf, payload)

		if recType == zktlsRecordHandshake && !clientToServer {
			// Inspect cleartext ServerHello (handshake type 0x02) to record negotiated cipher suite.
			if cs, ok := parseServerHelloCipherSuite(payload); ok {
				o.cipherSuite = cs
			}
			continue
		}
		if recType == zktlsRecordAppData && len(payload) > zktlsAEADTagLen {
			ct := payload[:len(payload)-zktlsAEADTagLen]
			sum := sha256.Sum256(ct)
			if clientToServer {
				o.reqRecords = append(o.reqRecords, core.TLSRecordCommitment{
					SeqNum:           o.reqSeq,
					CiphertextSHA256: hex.EncodeToString(sum[:]),
					ByteLen:          len(ct),
				})
				o.reqSeq++
			} else {
				o.respRecords = append(o.respRecords, core.TLSRecordCommitment{
					SeqNum:           o.respSeq,
					CiphertextSHA256: hex.EncodeToString(sum[:]),
					ByteLen:          len(ct),
				})
				o.respSeq++
			}
		}
	}
}

// parseServerHelloCipherSuite extracts the 2-byte TLS cipher suite from a cleartext ServerHello handshake message.
func parseServerHelloCipherSuite(handshake []byte) (uint16, bool) {
	// Handshake header: 1B msg_type (0x02) + 3B length + 2B legacy_version + 32B random = 38 bytes
	if len(handshake) < 39 || handshake[0] != 0x02 {
		return 0, false
	}
	sessLen := int(handshake[38])
	off := 39 + sessLen
	if off+2 > len(handshake) {
		return 0, false
	}
	return binary.BigEndian.Uint16(handshake[off : off+2]), true
}

// errZKTLSUnused guards against unused errors import if extended.
var _ = errors.New
