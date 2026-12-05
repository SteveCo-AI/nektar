package discovery

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/resolve"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
)

const (
	registeredHandlesStoreKey  = "registered_handles_v1"
	localClaimedHandleStoreKey = "local_claimed_handle_v1"
	handleRegisterSignTag      = "nektar/handle-register/v1"
	handleRegisterMaxSkewSec   = 300
)

// RegisteredHandle persists a verified BRC-169 handle registration backed by `ls_finger`.
type RegisteredHandle struct {
	Handle         string `json:"handle"`
	Domain         string `json:"domain"`
	Acct           string `json:"acct"`
	IdentityPubHex string `json:"identityKey"`
	Messagebox     string `json:"messagebox"`
	FingerTxID     string `json:"fingerTxId,omitempty"`
	RegisteredAt   int64  `json:"registeredAt"`
	UpdatedAt      int64  `json:"updatedAt"`
}

// HandleRegisterRequest is the JSON body accepted by `POST /.well-known/metanet-handles/register`.
type HandleRegisterRequest struct {
	Handle          string `json:"handle"`
	Domain          string `json:"domain,omitempty"`
	IdentityKey     string `json:"identityKey,omitempty"`
	Messagebox      string `json:"messagebox,omitempty"`
	Timestamp       int64  `json:"timestamp,omitempty"`
	SignatureDERHex string `json:"signatureDerHex,omitempty"`
}

// ClaimHandleOptions configures `Service.ClaimHandleCtx`.
type ClaimHandleOptions struct {
	Domain        string   // default "nektar.run"
	RegisterURL   string   // optional explicit origin override (defaults to https://<domain>)
	Messagebox    string   // defaults to node's configured bbox office
	PublicURL     string   // optional public URL published in bfinger
	SellDomains   []string // optional sell domains published in bfinger
	SkipRegister  bool     // publish bfinger + persist locally without calling remote HTTP register
	MaxFeeSats    uint64   // optional max BRC-105 anti-squat registration fee cap (default 500 sats)
}

// ClaimHandleResult summarizes a completed `nektar handle claim` operation.
type ClaimHandleResult struct {
	OK             bool   `json:"ok"`
	Handle         string `json:"handle"`
	Domain         string `json:"domain"`
	Acct           string `json:"acct"`
	IdentityPubHex string `json:"identityKey"`
	Messagebox     string `json:"messagebox"`
	FingerTokenTx  string `json:"fingerTokenTx,omitempty"`
	FingerCarrier  string `json:"fingerCarrierTx,omitempty"`
	RegisteredAt   string `json:"registeredAt,omitempty"`
	Verified       bool   `json:"verified"`
}

func handleRegisterDigest(handle, domain, identityPubHex, messagebox string, ts int64) []byte {
	msg := fmt.Sprintf("%s|%s|%s|%s|%s|%d",
		handleRegisterSignTag,
		strings.ToLower(strings.TrimSpace(handle)),
		strings.ToLower(strings.TrimSpace(domain)),
		strings.ToLower(strings.TrimSpace(identityPubHex)),
		strings.TrimSpace(messagebox),
		ts,
	)
	return core.DSHA256([]byte(msg))
}

func verifyHandleRegisterSignature(ctx context.Context, req HandleRegisterRequest, domain string) (string, error) {
	pub, _, err := core.ParseStrictCompressedPubKey(strings.TrimSpace(req.IdentityKey))
	if err != nil {
		return "", fmt.Errorf("invalid identityKey: %w", err)
	}
	now := time.Now().Unix()
	if req.Timestamp == 0 || req.Timestamp < now-handleRegisterMaxSkewSec || req.Timestamp > now+handleRegisterMaxSkewSec {
		return "", errors.New("registration timestamp expired or out of window")
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(req.SignatureDERHex))
	if err != nil || len(sigBytes) == 0 {
		return "", errors.New("invalid signatureDerHex")
	}
	sig, err := ec.ParseDERSignature(sigBytes)
	if err != nil || sig == nil {
		return "", errors.New("malformed DER signature")
	}
	digest := handleRegisterDigest(req.Handle, domain, req.IdentityKey, req.Messagebox, req.Timestamp)
	if sig.Verify(digest, pub) {
		return strings.ToLower(strings.TrimSpace(req.IdentityKey)), nil
	}
	// Verify BRC-43 CounterpartyTypeAnyone signature derived directly from caller's IdentityKey.
	anyone, err := sdkwallet.NewProtoWallet(sdkwallet.ProtoWalletArgs{Type: sdkwallet.ProtoWalletArgsTypeAnyone})
	if err != nil {
		return "", err
	}
	vres, vErr := anyone.VerifySignature(ctx, sdkwallet.VerifySignatureArgs{
		EncryptionArgs: sdkwallet.EncryptionArgs{
			ProtocolID:   bstack.Protocol,
			KeyID:        "handle-register",
			Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeOther, Counterparty: pub},
		},
		Data:      digest,
		Signature: sig,
	}, bstack.Originator)
	if vErr != nil || vres == nil || !vres.Valid {
		return "", errors.New("registration signature verification failed")
	}
	return strings.ToLower(strings.TrimSpace(req.IdentityKey)), nil
}

// LocalClaimedHandle returns the persisted local `<handle>@<domain>` claimed by this node, if any.
func (s *Service) LocalClaimedHandle() (RegisteredHandle, bool) {
	if s == nil {
		return RegisteredHandle{}, false
	}
	if s.mem != nil && s.mem.DB() != nil {
		var rec RegisteredHandle
		if ok, err := s.mem.DB().GetJSON(localClaimedHandleStoreKey, &rec); err == nil && ok && rec.Acct != "" {
			return rec, true
		}
	}
	s.mu.RLock()
	lh := strings.TrimSpace(s.localHandle)
	loff := strings.TrimSpace(s.localBboxOffice)
	s.mu.RUnlock()
	if lh == "" {
		return RegisteredHandle{}, false
	}
	h, d, _ := strings.Cut(lh, "@")
	return RegisteredHandle{
		Handle:         h,
		Domain:         d,
		Acct:           lh,
		IdentityPubHex: s.AnnouncePubHex(),
		Messagebox:     loff,
	}, true
}

func (s *Service) loadRegisteredHandlesLocked() map[string]RegisteredHandle {
	out := make(map[string]RegisteredHandle)
	if s == nil || s.mem == nil || s.mem.DB() == nil {
		return out
	}
	_, _ = s.mem.DB().GetJSON(registeredHandlesStoreKey, &out)
	if out == nil {
		out = make(map[string]RegisteredHandle)
	}
	return out
}

// LookupRegisteredHandle returns a durably registered BRC-169 handle record for `fullAcct` (`alice@nektar.run`).
func (s *Service) LookupRegisteredHandle(fullAcct string) (RegisteredHandle, bool) {
	if s == nil {
		return RegisteredHandle{}, false
	}
	key := strings.ToLower(strings.TrimSpace(fullAcct))
	if key == "" {
		return RegisteredHandle{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	reg := s.loadRegisteredHandlesLocked()
	rec, ok := reg[key]
	return rec, ok && rec.IdentityPubHex != ""
}

func (s *Service) parseClaimTarget(handle, domain string) (parsedHandleTarget, error) {
	handle = strings.ToLower(strings.TrimSpace(handle))
	domain = strings.ToLower(strings.TrimSpace(domain))
	if _, err := resolve.ParseAcct(handle + "@example.com"); err != nil {
		return parsedHandleTarget{}, err
	}
	return s.parseHandleTarget(handle + "@" + domain)
}

// RegisterHandleRecord persists a verified BRC-169 handle binding, enforcing first-come immutability per identityKey.
func (s *Service) RegisterHandleRecord(rec RegisteredHandle) (RegisteredHandle, error) {
	if s == nil {
		return RegisteredHandle{}, errors.New("discovery: service unavailable")
	}
	acct, err := s.parseClaimTarget(rec.Handle, rec.Domain)
	if err != nil {
		return RegisteredHandle{}, fmt.Errorf("invalid handle: %w", err)
	}
	if _, _, kErr := core.ParseStrictCompressedPubKey(strings.TrimSpace(rec.IdentityPubHex)); kErr != nil {
		return RegisteredHandle{}, fmt.Errorf("invalid identityKey: %w", kErr)
	}
	rec.Handle = acct.handle
	rec.Domain = acct.domain
	rec.Acct = acct.acctStr
	rec.IdentityPubHex = strings.ToLower(strings.TrimSpace(rec.IdentityPubHex))
	if strings.TrimSpace(rec.Messagebox) == "" {
		rec.Messagebox = bstack.NormalizeBboxOffice("nektar")
	}
	now := time.Now().Unix()

	s.mu.Lock()
	defer s.mu.Unlock()
	reg := s.loadRegisteredHandlesLocked()
	if existing, exists := reg[rec.Acct]; exists && !strings.EqualFold(existing.IdentityPubHex, rec.IdentityPubHex) {
		return RegisteredHandle{}, fmt.Errorf("handle %s is already claimed by another identity key", rec.Acct)
	} else if exists {
		rec.RegisteredAt = existing.RegisteredAt
	} else {
		rec.RegisteredAt = now
	}
	rec.UpdatedAt = now
	reg[rec.Acct] = rec
	if s.mem != nil && s.mem.DB() != nil {
		if err := s.mem.DB().SetJSON(registeredHandlesStoreKey, reg); err != nil {
			return RegisteredHandle{}, err
		}
	}
	return rec, nil
}

// WellKnownHandleRegisterHandler serves `POST /.well-known/metanet-handles/register`:
// authenticates the caller via BRC-104 (when `authCaller` returns a verified pubkey) or a signed
// registration payload, verifies a live SPV-proven `bfinger` profile on `ls_finger` claiming the handle,
// enforces first-come ownership, and persists the mapping for `GET /.well-known/metanet-handles/resolve`.
func (s *Service) WellKnownHandleRegisterHandler(
	defaultDomain, defaultBboxOffice string,
	authCaller func(*http.Request) (string, bool),
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "method not allowed"})
			return
		}
		var req HandleRegisterRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid JSON body: " + err.Error()})
			return
		}
		domain := strings.ToLower(strings.TrimSpace(defaultDomain))
		if strings.TrimSpace(req.Domain) != "" && domain == "" {
			domain = strings.ToLower(strings.TrimSpace(req.Domain))
		}
		if domain == "" && r.Host != "" {
			domain = strings.ToLower(strings.TrimSpace(r.Host))
		}
		if domain == "" {
			domain = "nektar.run"
		}
		rawHandle := strings.ToLower(strings.TrimSpace(req.Handle))
		if h, d, hasAt := strings.Cut(rawHandle, "@"); hasAt {
			if !strings.EqualFold(d, domain) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": fmt.Sprintf("handle domain %q does not match host domain %q", d, domain)})
				return
			}
			rawHandle = h
		}
		acct, aErr := s.parseClaimTarget(rawHandle, domain)
		if aErr != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid handle: " + aErr.Error()})
			return
		}

		var callerPub string
		if authCaller != nil {
			if pub, ok := authCaller(r); ok && strings.TrimSpace(pub) != "" {
				callerPub = strings.ToLower(strings.TrimSpace(pub))
			}
		}
		if callerPub == "" {
			sigPub, sErr := verifyHandleRegisterSignature(r.Context(), req, domain)
			if sErr != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "BRC-104 auth or valid signature required: " + sErr.Error()})
				return
			}
			callerPub = sigPub
		} else if req.IdentityKey != "" && !strings.EqualFold(req.IdentityKey, callerPub) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "identityKey does not match BRC-104 authenticated caller"})
			return
		}

		// Verify live SPV-proven `bfinger` profile on `ls_finger` claiming this exact handle!
		ver, _, fErr := s.LookupFingerProfileCtx(r.Context(), callerPub)
		if fErr != nil || ver == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPreconditionFailed)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": "verified ls_finger profile required before handle registration: " + fmt.Sprint(fErr),
			})
			return
		}
		claimed := strings.ToLower(strings.TrimSpace(ver.Fields["handle"]))
		if claimed != acct.acctStr && claimed != acct.handle {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPreconditionFailed)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": fmt.Sprintf("ls_finger profile claims handle %q, not %q", claimed, acct.acctStr),
			})
			return
		}

		messagebox := strings.TrimSpace(req.Messagebox)
		if messagebox == "" {
			messagebox = strings.TrimSpace(ver.Fields["messagebox"])
		}
		if messagebox == "" {
			messagebox = defaultBboxOffice
		}
		if messagebox == "" {
			messagebox = bstack.NormalizeBboxOffice("nektar")
		}

		saved, err := s.RegisterHandleRecord(RegisteredHandle{
			Handle:         acct.handle,
			Domain:         acct.domain,
			Acct:           acct.acctStr,
			IdentityPubHex: callerPub,
			Messagebox:     messagebox,
			FingerTxID:     ver.TokenTxID,
		})
		if err != nil {
			status := http.StatusConflict
			if !strings.Contains(strings.ToLower(err.Error()), "already claimed") {
				status = http.StatusBadRequest
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":             true,
			"metanetHandles": "1.0",
			"handle":         saved.Handle,
			"domain":         saved.Domain,
			"acct":           saved.Acct,
			"identityKey":    saved.IdentityPubHex,
			"messagebox":     saved.Messagebox,
			"fingerTxId":     saved.FingerTxID,
			"ttl":            300,
			"revoked":        false,
		})
	}
}

// ClaimHandleCtx publishes a signed LightBSV `bfinger` profile claiming `<name>@<domain>` to `tm_finger`,
// registers it at `POST <domain>/.well-known/metanet-handles/register`, and persists the local handle.
func (s *Service) ClaimHandleCtx(ctx context.Context, rawHandle string, opts ClaimHandleOptions) (*ClaimHandleResult, error) {
	if s == nil || s.mem == nil || s.mem.Chain() == nil {
		return nil, errors.New("discovery: chain port required to claim handle")
	}
	rawHandle = strings.ToLower(strings.TrimSpace(rawHandle))
	if rawHandle == "" {
		return nil, errors.New("discovery: handle name is required")
	}
	domain := strings.ToLower(strings.TrimSpace(opts.Domain))
	if h, d, hasAt := strings.Cut(rawHandle, "@"); hasAt {
		rawHandle = h
		if domain == "" {
			domain = d
		}
	}
	if domain == "" {
		domain = "nektar.run"
	}
	acct, err := s.parseClaimTarget(rawHandle, domain)
	if err != nil {
		return nil, fmt.Errorf("discovery: invalid handle %q: %w", rawHandle+"@"+domain, err)
	}
	office := strings.TrimSpace(opts.Messagebox)
	if office == "" {
		s.mu.RLock()
		office = s.localBboxOffice
		s.mu.RUnlock()
	}
	if office == "" {
		office = bstack.NormalizeBboxOffice("nektar")
	}

	fields := map[string]string{
		"handle":     acct.acctStr,
		"messagebox": office,
	}
	if pu := strings.TrimSpace(opts.PublicURL); pu != "" {
		fields["publicUrl"] = pu
	}
	if len(opts.SellDomains) > 0 {
		fields["sellDomains"] = strings.Join(opts.SellDomains, ",")
	}
	fingerRes, err := s.PublishFingerProfileCtx(ctx, fields)
	if err != nil {
		return nil, fmt.Errorf("discovery: publish bfinger profile for %s: %w", acct.acctStr, err)
	}

	port := s.mem.Chain()
	pubHex := strings.ToLower(strings.TrimSpace(port.IdentityPubHex()))
	res := &ClaimHandleResult{
		OK:             true,
		Handle:         acct.handle,
		Domain:         acct.domain,
		Acct:           acct.acctStr,
		IdentityPubHex: pubHex,
		Messagebox:     office,
		FingerTokenTx:  fingerRes.TokenTxID,
		FingerCarrier:  fingerRes.CarrierTxID,
		Verified:       true,
	}

	if !opts.SkipRegister {
		regOrigin := strings.TrimRight(strings.TrimSpace(opts.RegisterURL), "/")
		if regOrigin == "" {
			regOrigin = acct.httpOrigin
		}
		regURL := regOrigin + "/.well-known/metanet-handles/register"
		ts := time.Now().Unix()
		digest := handleRegisterDigest(acct.handle, acct.domain, pubHex, office, ts)
		var sigDER []byte
		if wIfc := port.WalletInterface(); wIfc != nil {
			sRes, sErr := wIfc.CreateSignature(ctx, sdkwallet.CreateSignatureArgs{
				EncryptionArgs: sdkwallet.EncryptionArgs{
					ProtocolID:   bstack.Protocol,
					KeyID:        "handle-register",
					Counterparty: sdkwallet.Counterparty{Type: sdkwallet.CounterpartyTypeAnyone},
				},
				Data: digest,
			}, bstack.Originator)
			if sErr != nil {
				return nil, fmt.Errorf("discovery: sign handle registration: %w", sErr)
			}
			sigDER = sRes.Signature.Serialize()
		} else {
			var sErr error
			sigDER, sErr = port.SignDigest(ctx, digest)
			if sErr != nil {
				return nil, fmt.Errorf("discovery: sign handle registration: %w", sErr)
			}
		}
		payload, _ := json.Marshal(HandleRegisterRequest{
			Handle:          acct.handle,
			Domain:          acct.domain,
			IdentityKey:     pubHex,
			Messagebox:      office,
			Timestamp:       ts,
			SignatureDERHex: hex.EncodeToString(sigDER),
		})

		maxFee := opts.MaxFeeSats
		if maxFee == 0 {
			maxFee = 500
		}
		var resp *http.Response
		var rErr error
		if port.WalletInterface() != nil {
			approver := func(_ string, sats uint64) error {
				if sats > maxFee {
					return fmt.Errorf("discovery: handle registration fee %d sats exceeds cap %d sats", sats, maxFee)
				}
				return nil
			}
			resp, _, rErr = FetchWithBRC104And105Detailed(ctx, port, s.httpClient, approver, nil, "handle_register", http.MethodPost, regURL, map[string]string{
				"Content-Type": "application/json",
			}, payload)
			if rErr != nil && resp != nil {
				_ = resp.Body.Close()
				resp = nil
			}
		}
		if rErr != nil || resp == nil {
			httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, regURL, bytes.NewReader(payload))
			if reqErr != nil {
				return nil, reqErr
			}
			httpReq.Header.Set("Content-Type", "application/json")
			resp, rErr = s.httpClient.Do(httpReq)
			if rErr != nil {
				return nil, fmt.Errorf("discovery: POST %s: %w", regURL, rErr)
			}
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("discovery: handle register HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		res.RegisteredAt = regURL
	}

	s.SetLocalHandle(acct.acctStr, opts.PublicURL, office)
	if s.mem.DB() != nil {
		now := time.Now().Unix()
		_ = s.mem.DB().SetJSON(localClaimedHandleStoreKey, RegisteredHandle{
			Handle:         acct.handle,
			Domain:         acct.domain,
			Acct:           acct.acctStr,
			IdentityPubHex: pubHex,
			Messagebox:     office,
			FingerTxID:     fingerRes.TokenTxID,
			RegisteredAt:   now,
			UpdatedAt:      now,
		})
	}
	return res, nil
}
