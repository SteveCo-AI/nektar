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
	"os"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/guard"

	"github.com/kryptokrates/nektar/internal/core"
)

func isInsufficientFundsForCarrier(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "insufficient") ||
		strings.Contains(low, "no spendable") ||
		strings.Contains(low, "balance") ||
		strings.Contains(low, "0 sats") ||
		strings.Contains(low, "no funding")
}

// RequestSponsoredPostage claims a starter `nk\x02` carrier funding tree (`count` slots, 1..4)
// from a reachable Hub / Spine `POST /v1/postage/sponsor` endpoint (solving Hashcash PoW on HTTP 402),
// allowing brand-new 0-sat Seller nodes to publish OfferAds/BoxAds and earn their first sats.
func (s *Service) RequestSponsoredPostage(
	ctx context.Context,
	fundLock *script.Script,
	count int,
) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
	if s == nil || fundLock == nil || len(*fundLock) == 0 {
		return nil, nil, 0, errors.New("discovery: sponsor postage requires funding script")
	}
	pubHex := s.AnnouncePubHex()
	if pubHex == "" {
		return nil, nil, 0, errors.New("discovery: sponsor postage requires identity pubkey")
	}
	if count <= 0 || count > 4 {
		count = 4
	}
	var candidates []string
	if envURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NEKTAR_SPONSOR_URL")), "/"); envURL != "" {
		candidates = appendUnique(candidates, envURL)
	}
	for _, h := range s.ActiveHosts() {
		candidates = appendUnique(candidates, strings.TrimRight(strings.TrimSpace(h), "/"))
	}
	if len(candidates) == 0 {
		return nil, nil, 0, errors.New("discovery: no sponsor endpoint or active hub configured")
	}

	reqPayload, err := json.Marshal(map[string]any{
		"pubKey":           pubHex,
		"fundingScriptHex": hex.EncodeToString(*fundLock),
		"count":            count,
	})
	if err != nil {
		return nil, nil, 0, err
	}

	var lastErr error
	for _, base := range candidates {
		endpoint := base + "/v1/postage/sponsor"
		tx, mp, h, sErr := s.requestSponsoredPostageOnce(ctx, endpoint, reqPayload)
		if sErr == nil && tx != nil {
			return tx, mp, h, nil
		}
		lastErr = sErr
	}
	if lastErr == nil {
		lastErr = errors.New("discovery: postage sponsorship unavailable")
	}
	return nil, nil, 0, lastErr
}

func (s *Service) requestSponsoredPostageOnce(
	ctx context.Context,
	endpoint string,
	reqPayload []byte,
) (*transaction.Transaction, *transaction.MerklePath, uint32, error) {
	if s.mem == nil || s.mem.Chain() == nil || s.mem.Chain().WalletInterface() == nil {
		return nil, nil, 0, errors.New("discovery: BRC-100 wallet required for BRC-104 sponsored postage")
	}
	sCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	extractChallenge := func(resp *http.Response) string {
		chal := strings.TrimSpace(resp.Header.Get("X-Nektar-PoW-Challenge"))
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		_ = resp.Body.Close()
		if chal == "" {
			var cObj struct {
				PoWChallenge string `json:"powChallenge"`
			}
			if json.Unmarshal(body, &cObj) == nil {
				chal = strings.TrimSpace(cObj.PoWChallenge)
			}
		}
		return chal
	}

	doAuthPost := func(powSolution string) (*http.Response, error) {
		bodyToSend := reqPayload
		if powSolution != "" {
			var bodyMap map[string]any
			if json.Unmarshal(reqPayload, &bodyMap) == nil && bodyMap != nil {
				bodyMap["pow"] = powSolution
				if b, mErr := json.Marshal(bodyMap); mErr == nil {
					bodyToSend = b
				}
			}
		}
		resp, _, err := FetchWithBRC104And105Detailed(
			sCtx,
			s.mem.Chain(),
			s.httpClient,
			nil,
			nil,
			"postage_sponsor",
			http.MethodPost,
			endpoint,
			map[string]string{"Content-Type": "application/json"},
			bodyToSend,
		)
		return resp, err
	}

	// Step 1: Cheap unauthenticated PoW probe (avoids burning a BRC-104 handshake before solving PoW).
	probeReq, err := http.NewRequestWithContext(sCtx, http.MethodPost, endpoint, bytes.NewReader(reqPayload))
	if err != nil {
		return nil, nil, 0, err
	}
	probeReq.Header.Set("Content-Type", "application/json")
	probeResp, err := s.httpClient.Do(probeReq)
	if err != nil {
		return nil, nil, 0, err
	}
	powSol := ""
	switch probeResp.StatusCode {
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		chal := extractChallenge(probeResp)
		if chal == "" {
			return nil, nil, 0, fmt.Errorf("sponsor %s returned %d without X-Nektar-PoW-Challenge", endpoint, probeResp.StatusCode)
		}
		sol, pErr := core.SolvePoW(chal)
		if pErr != nil {
			return nil, nil, 0, fmt.Errorf("solve sponsor PoW: %w", pErr)
		}
		powSol = sol
	default:
		_ = probeResp.Body.Close()
	}

	// Step 2: Mutually authenticated BRC-104 request proving ownership of the 0-sat caller's identity key.
	resp, err := doAuthPost(powSol)
	if err != nil {
		return nil, nil, 0, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if chal := extractChallenge(resp); chal != "" {
			sol, pErr := core.SolvePoW(chal)
			if pErr != nil {
				return nil, nil, 0, fmt.Errorf("solve escalated sponsor PoW: %w", pErr)
			}
			resp, err = doAuthPost(sol)
			if err != nil {
				return nil, nil, 0, err
			}
		} else {
			return nil, nil, 0, fmt.Errorf("sponsor %s rate limited (HTTP 429)", endpoint)
		}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode != http.StatusOK {
		return nil, nil, 0, fmt.Errorf("sponsor %s HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		OK      bool   `json:"ok"`
		TxID    string `json:"txid"`
		BEEFHex string `json:"beefHex"`
	}
	if err := json.Unmarshal(body, &out); err != nil || !out.OK || out.BEEFHex == "" {
		return nil, nil, 0, fmt.Errorf("sponsor %s invalid response", endpoint)
	}
	rawBeef, err := hex.DecodeString(strings.TrimSpace(out.BEEFHex))
	if err != nil {
		return nil, nil, 0, fmt.Errorf("sponsor %s invalid beefHex: %w", endpoint, err)
	}
	_, tx, _, err := guard.ParseBEEF(rawBeef, guard.DefaultBound)
	if err != nil || tx == nil {
		return nil, nil, 0, fmt.Errorf("sponsor %s parse BEEF: %w", endpoint, err)
	}
	var mp *transaction.MerklePath
	var h uint32
	if tx.MerklePath != nil {
		mp = tx.MerklePath
		h = mp.BlockHeight
	}
	return tx, mp, h, nil
}
