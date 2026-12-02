package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/server"
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/tee"
	"github.com/kryptokrates/nektar/internal/testkit"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func TestHosted402_ZeroHardwareLaptop_EndToEnd_PrePayGate_And_IdempotentRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	office := overlay.BboxOffice()

	// BOTH Seller and Buyer are normal laptops with ZERO AMD SEV-SNP hardware!
	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "laptop-seller", office, overlay.Objects(), true)
	buyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "laptop-buyer", office, overlay.Objects(), true)
	seller.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	buyer.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	_, err := spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	// 1. Seller publishes demo blackbox WASM skill with ZERO --allow-measurement -> defaults to Mode 2 (`hosted`).
	pubEntry, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:      "laptop-decision",
		Version:   "1.0.0",
		Demo:      true,
		PriceSats: 50,
	})
	require.NoError(t, err)
	require.Equal(t, sandbox.ExecutionModeHosted, pubEntry.Manifest.EffectiveExecutionMode())

	// Sweep Seller to exact 0 sats so earned HTTP 402 sats are unambiguous.
	burnNode := openTEETestNode(t, ctx, shared, nil, "hosted-burn", office, nil, false)
	burnAddr, err := burnNode.mem.Chain().FundAddress()
	require.NoError(t, err)
	_, err = seller.mem.Chain().Sweep(ctx, nwallet.SweepArgs{ToAddress: burnAddr, OverrideGuard: true})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seller.mem.Chain().BalanceSats())

	// 2. Pre-pay Input-Gate: invalid non-JSON input spends 0 sats (both locally and directly against Seller).
	buyerBalBeforeBad := buyer.mem.Chain().BalanceSats()
	_, err = buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "laptop-decision",
		Input:     []byte("not-a-json-object"),
		MaxSats:   50,
	})
	require.ErrorIs(t, err, sandbox.ErrInputValidation)
	require.Equal(t, buyerBalBeforeBad, buyer.mem.Chain().BalanceSats(), "invalid input must spend 0 sats")

	badReq, err := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/boxes/invoke",
		bytes.NewReader([]byte(`{"box":"laptop-decision","input":"not-a-json-object"}`)))
	require.NoError(t, err)
	badResp, err := http.DefaultClient.Do(badReq)
	require.NoError(t, err)
	_ = badResp.Body.Close()
	require.Equal(t, http.StatusBadRequest, badResp.StatusCode, "server must reject bad input with 400 BEFORE 402")

	// 3. Normal Buyer on a normal laptop calls the box -> pays 50 sats over HTTP 402 -> gets signed nektarx1.* receipt!
	res, err := buyer.app.Toolbox().ExecCallSkill(ctx, server.CallSkillToolInput{
		SellerURL: seller.ts.URL,
		Box:       "laptop-decision",
		Input:     `{"claim":"hospital-triage","severity":9}`,
		MaxSats:   100,
	})
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, sandbox.ExecutionModeHosted, res.ExecutionMode)
	require.Equal(t, uint64(50), res.PaidSats)
	require.NotEmpty(t, res.PaymentTxID)
	require.NotEmpty(t, res.ReceiptToken)

	// Offline verify returned receipt!
	verRec, err := sandbox.VerifyExecutionReceipt(res.ReceiptToken)
	require.NoError(t, err)
	require.Equal(t, 2, verRec.Version)
	require.Equal(t, res.PaymentTxID, verRec.PaymentTxID)
	require.Equal(t, uint64(50), verRec.PaidSats)

	// 4. Seller received exact 50 sats and can genuinely SPEND them on-chain!
	require.Equal(t, uint64(50), seller.mem.Chain().BalanceSats())
	_, spendTxID, err := seller.mem.Chain().SendToAddress(ctx, burnAddr, 10)
	require.NoError(t, err)
	require.NotEmpty(t, spendTxID)

	// 5. Idempotent Retry + Replay-Attack Protection on POST /v1/skills/invoke:
	// Build one raw BRC-29 payment manually and send it twice with the SAME input (200 cached),
	// then a third time with a DIFFERENT input (409 payment_replay)!
	pref := base64.StdEncoding.EncodeToString([]byte("idem-prefix1"))
	suff := base64.StdEncoding.EncodeToString([]byte("idem-suffix1"))
	sendRes, err := buyer.mem.Chain().Send(ctx, nwallet.SendArgs{
		ToIdentityKey:    seller.mem.Chain().IdentityPubHex(),
		DerivationPrefix: pref,
		DerivationSuffix: suff,
		Satoshis:         50,
		Description:      "idempotent retry test",
	})
	require.NoError(t, err)
	ab, err := nwallet.SafeAtomicBEEF(sendRes.Tx)
	require.NoError(t, err)
	hdrBytes, err := json.Marshal(server.BRC105PaymentHeader{
		TxID:              sendRes.TxID,
		AmountSats:        50,
		BEEFHex:           hex.EncodeToString(ab),
		OutputIndex:       sendRes.OutputIndex,
		DerivationPrefix:  pref,
		DerivationSuffix:  suff,
		SenderIdentityKey: buyer.mem.Chain().IdentityPubHex(),
	})
	require.NoError(t, err)

	sameBody := []byte(`{"box":"laptop-decision","input":{"idempotent":1}}`)
	doInvoke := func(body []byte) (int, []byte) {
		r, rErr := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/boxes/invoke", bytes.NewReader(body))
		require.NoError(t, rErr)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-BSV-Payment", string(hdrBytes))
		resp, dErr := http.DefaultClient.Do(r)
		require.NoError(t, dErr)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	code1, body1 := doInvoke(sameBody)
	require.Equal(t, http.StatusOK, code1, string(body1))
	code2, body2 := doInvoke(sameBody)
	require.Equal(t, http.StatusOK, code2, "idempotent retry with same txid+input must return cached 200 OK")
	var r1, r2 server.HostedSkillInvokeResponse
	require.NoError(t, json.Unmarshal(body1, &r1))
	require.NoError(t, json.Unmarshal(body2, &r2))
	require.Equal(t, r1.ReceiptToken, r2.ReceiptToken, "cached retry must return identical signed receipt")

	diffBody := []byte(`{"box":"laptop-decision","input":{"tampered":2}}`)
	code3, body3 := doInvoke(diffBody)
	require.Equal(t, http.StatusConflict, code3, "reusing txid with different input must fail 409: %s", string(body3))
}

func TestHybridMode_BothTEEAndHosted402_AndStrictTEEOnlyEnforcement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	office := overlay.BboxOffice()
	sim := newPinnedSEVSimulator(t, 0x88)

	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "hybrid-seller", office, overlay.Objects(), true)
	seller.mem.SetTEETrustedRoots(sim.TrustedRoots())

	// Publish Skill A in "both" mode (supports Mode 3 SEV-SNP AND Mode 2 HTTP 402!)
	_, err := seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "hybrid-scorer",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              20,
		ExecutionMode:          sandbox.ExecutionModeBoth,
		AllowedMeasurementsHex: []string{sim.MeasurementHex()},
	})
	require.NoError(t, err)

	// Publish Skill B in strict "tee-only" mode
	_, err = seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:                   "strict-vault-box",
		Version:                "1.0.0",
		Demo:                   true,
		PriceSats:              20,
		ExecutionMode:          sandbox.ExecutionModeTEEOnly,
		AllowedMeasurementsHex: []string{sim.MeasurementHex()},
	})
	require.NoError(t, err)

	// 1. Direct HTTP POST /v1/boxes/invoke against strict tee-only box MUST return 403 tee_only_skill!
	reqStrict, err := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/boxes/invoke",
		bytes.NewReader([]byte(`{"box":"strict-vault-box","input":{"x":1}}`)))
	require.NoError(t, err)
	respStrict, err := http.DefaultClient.Do(reqStrict)
	require.NoError(t, err)
	_ = respStrict.Body.Close()
	require.Equal(t, http.StatusForbidden, respStrict.StatusCode)

	// 2. TEE Buyer calls "hybrid-scorer" -> automatically picks Mode 3 (Buyer-TEE SEV-SNP)!
	teeBuyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "tee-buyer", office, overlay.Objects(), true)
	teeBuyer.mem.SetTEEProvider(sim)
	_, err = spendpolicy.ApprovePolicyPreset(teeBuyer.mem.DB(), teeBuyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	teeRes, err := teeBuyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "hybrid-scorer",
		Input:     []byte(`{"tier":"enclave"}`),
		MaxSats:   50,
	})
	require.NoError(t, err)
	require.Equal(t, sandbox.ExecutionModeTEEOnly, teeRes.ExecutionMode)
	require.Equal(t, tee.SchemeAMDSEVSNPV1, teeRes.TEEScheme)

	// 3. Normal Laptop Buyer (NO SEV-SNP) calls the EXACT SAME "hybrid-scorer" -> automatically uses Mode 2 (HTTP 402)!
	laptopBuyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "laptop-buyer-2", office, overlay.Objects(), true)
	laptopBuyer.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	_, err = spendpolicy.ApprovePolicyPreset(laptopBuyer.mem.DB(), laptopBuyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	// Fire 16 concurrent calls from the normal laptop over Mode 2 HTTP 402!
	const burstN = 16
	errs := make([]error, burstN)
	modes := make([]string, burstN)
	var wg sync.WaitGroup
	wg.Add(burstN)
	for i := range burstN {
		go func(idx int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]any{"laptopCall": idx})
			r, cErr := laptopBuyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
				SellerURL: seller.ts.URL,
				Skill:     "hybrid-scorer",
				Input:     payload,
				MaxSats:   50,
			})
			errs[idx] = cErr
			if r != nil {
				modes[idx] = r.ExecutionMode
			}
		}(i)
	}
	wg.Wait()

	for i := range burstN {
		require.NoError(t, errs[i], "hosted HTTP 402 concurrent call %d failed", i)
		require.Equal(t, sandbox.ExecutionModeHosted, modes[i])
	}
}

func TestSkillSchema_EnforcedPrePayAndExposedInCatalog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shared := chain.NewSharedMemoryChain()
	overlay := testkit.NewLightBSVOverlay(t, shared)
	office := overlay.BboxOffice()

	seller := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "schema-seller", office, overlay.Objects(), true)
	buyer := openTEETestNode(t, ctx, shared, []string{overlay.URL()}, "schema-buyer", office, overlay.Objects(), true)
	seller.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	buyer.mem.SetTEEProvider(&unavailableTestTEEProvider{})
	_, err := spendpolicy.ApprovePolicyPreset(buyer.mem.DB(), buyer.eng.Policy(), "buyer", nil, "test")
	require.NoError(t, err)

	strictInSchema := json.RawMessage(`{
		"type": "object",
		"required": ["patientAge", "drugs"],
		"additionalProperties": false,
		"properties": {
			"patientAge": {"type": "integer", "minimum": 0, "maximum": 120},
			"drugs": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 2}}
		}
	}`)
	strictOutSchema := json.RawMessage(`{
		"type": "object",
		"required": ["ok", "decision", "engine", "inputBytes"],
		"properties": {
			"ok": {"type": "boolean"},
			"decision": {"type": "string", "enum": ["approved", "rejected"]},
			"engine": {"type": "string"},
			"inputBytes": {"type": "integer", "minimum": 1}
		}
	}`)

	_, err = seller.app.Toolbox().ExecPublishSkill(ctx, server.PublishSkillToolInput{
		Name:         "med-schema-box",
		Version:      "1.0.0",
		Demo:         true,
		PriceSats:    40,
		InputSchema:  strictInSchema,
		OutputSchema: strictOutSchema,
	})
	require.NoError(t, err)

	// 1. Verify GET /v1/boxes/catalog exposes inputSchema & outputSchema directly to AI agents!
	catResp, err := http.Get(seller.ts.URL + "/v1/boxes/catalog")
	require.NoError(t, err)
	catBody, _ := io.ReadAll(catResp.Body)
	_ = catResp.Body.Close()
	require.Equal(t, http.StatusOK, catResp.StatusCode)
	require.Contains(t, string(catBody), `"boxes"`)
	require.Contains(t, string(catBody), `"patientAge"`)
	require.Contains(t, string(catBody), `"approved"`)

	// 2. Invalid schema payload (wrong type + missing required field) fails BEFORE payment (0 sats spent)!
	balBefore := buyer.mem.Chain().BalanceSats()
	_, err = buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "med-schema-box",
		Input:     []byte(`{"patientAge":"forty-two"}`),
		MaxSats:   100,
	})
	require.ErrorIs(t, err, sandbox.ErrInputValidation)
	require.Equal(t, balBefore, buyer.mem.Chain().BalanceSats(), "schema-invalid input must spend 0 sats")

	// Also verify direct HTTP POST to Seller rejects schema-invalid input with 400 BEFORE 402!
	badReq, err := http.NewRequestWithContext(ctx, http.MethodPost, seller.ts.URL+"/v1/boxes/invoke",
		bytes.NewReader([]byte(`{"box":"med-schema-box","input":{"patientAge":42,"drugs":["aspirin"],"extra":"nope"}}`)))
	require.NoError(t, err)
	badResp, err := http.DefaultClient.Do(badReq)
	require.NoError(t, err)
	_ = badResp.Body.Close()
	require.Equal(t, http.StatusBadRequest, badResp.StatusCode)

	// 3. Schema-compliant payload succeeds, pays 40 sats, validates outputSchema, and returns signed nektarx1.* receipt!
	okRes, err := buyer.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL: seller.ts.URL,
		Skill:     "med-schema-box",
		Input:     []byte(`{"patientAge":42,"drugs":["aspirin","warfarin"]}`),
		MaxSats:   100,
	})
	require.NoError(t, err)
	require.True(t, okRes.OK)
	require.Equal(t, uint64(40), okRes.PaidSats)
	require.NotEmpty(t, okRes.ReceiptToken)
}
