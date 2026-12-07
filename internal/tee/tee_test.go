package tee

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/stretchr/testify/require"

	"github.com/kryptokrates/nektar/internal/sandbox"
)

func TestSEVSNPQuoteVerification_BlocksDebugMigrateMAAndBadMeasurement(t *testing.T) {
	var goodMeas [MeasurementBytes]byte
	for i := range goodMeas {
		goodMeas[i] = 0x42
	}
	sim, err := NewSimulatorProvider(SimulatorConfig{
		Measurement: goodMeas,
		Debug:       false,
		MigrateMA:   false,
		VMPL:        0,
	})
	require.NoError(t, err)

	vault, err := NewEnclaveVault()
	require.NoError(t, err)
	defer vault.Close()

	wasmBytes := sandbox.DemoDecisionSkillWasm()
	wasmSum := sha256.Sum256(wasmBytes)
	wasmHash := hex.EncodeToString(wasmSum[:])
	rd := UnsealReportData(vault.EphemeralPubHex(), wasmHash, "nonce-1234")

	rawQuote, measHex, err := sim.GetRawQuote(rd)
	require.NoError(t, err)
	require.Equal(t, sim.MeasurementHex(), measHex)

	// 1. Valid SEV-SNP quote passes ARK->ASK->VCEK + policy + measurement + reportData check.
	vq, err := VerifyQuote(context.Background(), rawQuote, VerifyOpts{
		ExpectedReportData:     rd,
		AllowedMeasurementsHex: []string{measHex},
		TrustedRoots:           sim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.NoError(t, err)
	require.Equal(t, SchemeAMDSEVSNPV1, vq.Scheme)
	require.Equal(t, measHex, vq.MeasurementHex)

	// 2. Wrong allowedMeasurementsHex -> rejected fail-closed!
	var wrongMeas [MeasurementBytes]byte
	wrongMeas[0] = 0x99
	_, err = VerifyQuote(context.Background(), rawQuote, VerifyOpts{
		ExpectedReportData:     rd,
		AllowedMeasurementsHex: []string{hex.EncodeToString(wrongMeas[:])},
		TrustedRoots:           sim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.ErrorIs(t, err, ErrAttestationRejected)
	require.Contains(t, err.Error(), "not in allowedMeasurementsHex")

	// 3. Wrong ReportData (e.g. MITM substituting attacker pubkey) -> rejected!
	badRD := UnsealReportData("02"+hex.EncodeToString(make([]byte, 32)), wasmHash, "nonce-1234")
	_, err = VerifyQuote(context.Background(), rawQuote, VerifyOpts{
		ExpectedReportData:     badRD,
		AllowedMeasurementsHex: []string{measHex},
		TrustedRoots:           sim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.ErrorIs(t, err, ErrAttestationRejected)

	// 4. Debug=true guest policy -> rejected fail-closed!
	debugSim, err := NewSimulatorProvider(SimulatorConfig{Measurement: goodMeas, Debug: true})
	require.NoError(t, err)
	debugQuote, _, err := debugSim.GetRawQuote(rd)
	require.NoError(t, err)
	_, err = VerifyQuote(context.Background(), debugQuote, VerifyOpts{
		ExpectedReportData:     rd,
		AllowedMeasurementsHex: []string{measHex},
		TrustedRoots:           debugSim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.ErrorIs(t, err, ErrAttestationRejected)
	require.Contains(t, err.Error(), "Debug")

	// 5. MigrateMA=true guest policy -> rejected fail-closed!
	migSim, err := NewSimulatorProvider(SimulatorConfig{Measurement: goodMeas, MigrateMA: true})
	require.NoError(t, err)
	migQuote, _, err := migSim.GetRawQuote(rd)
	require.NoError(t, err)
	_, err = VerifyQuote(context.Background(), migQuote, VerifyOpts{
		ExpectedReportData:     rd,
		AllowedMeasurementsHex: []string{measHex},
		TrustedRoots:           migSim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.ErrorIs(t, err, ErrAttestationRejected)
	require.Contains(t, err.Error(), "MigrateMA")

	// 6. VMPL > 0 -> rejected fail-closed!
	vmplSim, err := NewSimulatorProvider(SimulatorConfig{Measurement: goodMeas, VMPL: 2})
	require.NoError(t, err)
	vmplQuote, _, err := vmplSim.GetRawQuote(rd)
	require.NoError(t, err)
	_, err = VerifyQuote(context.Background(), vmplQuote, VerifyOpts{
		ExpectedReportData:     rd,
		AllowedMeasurementsHex: []string{measHex},
		TrustedRoots:           vmplSim.TrustedRoots(),
		DisableCertFetching:    true,
	})
	require.ErrorIs(t, err, ErrAttestationRejected)
}

func TestEnclaveVault_SealUnsealAndRAMZeroingOnClose(t *testing.T) {
	ctx := context.Background()
	vault, err := NewEnclaveVault()
	require.NoError(t, err)

	sellerPriv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	sellerPubHex := hex.EncodeToString(sellerPriv.PubKey().Compressed())
	sellerWallet, err := sdkwallet.NewProtoWallet(sdkwallet.ProtoWalletArgs{
		Type:       sdkwallet.ProtoWalletArgsTypePrivateKey,
		PrivateKey: sellerPriv,
	})
	require.NoError(t, err)

	impostorPriv, err := ec.NewPrivateKey()
	require.NoError(t, err)
	impostorPubHex := hex.EncodeToString(impostorPriv.PubKey().Compressed())

	wasmPlain := sandbox.DemoDecisionSkillWasm()
	sum := sha256.Sum256(wasmPlain)
	wasmHash := hex.EncodeToString(sum[:])

	var kWasm [32]byte
	_, err = rand.Read(kWasm[:])
	require.NoError(t, err)

	encWasm, err := EncryptWasmAESGCM(kWasm[:], wasmHash, wasmPlain)
	require.NoError(t, err)
	require.NotContains(t, string(encWasm), "\x00asm")

	wrappedKey, err := WrapWasmKeyForEnclave(ctx, sellerWallet, vault.EphemeralPubHex(), wasmHash, kWasm[:])
	require.NoError(t, err)

	// Spoofed/impostor seller identity MUST fail BRC-78 counterparty authentication!
	_, err = vault.UnsealAndCache(ctx, impostorPubHex, wasmHash, wrappedKey, encWasm)
	require.Error(t, err)

	unsealed, err := vault.UnsealAndCache(ctx, sellerPubHex, wasmHash, wrappedKey, encWasm)
	require.NoError(t, err)
	require.Equal(t, wasmPlain, unsealed)

	cached, ok := vault.GetWasm(wasmHash)
	require.True(t, ok)
	require.Equal(t, wasmPlain, cached)

	// Close() zeroes in-RAM modules and rejects subsequent reads/unseals.
	vault.Close()
	_, ok = vault.GetWasm(wasmHash)
	require.False(t, ok)
	_, err = vault.UnsealAndCache(ctx, sellerPubHex, wasmHash, wrappedKey, encWasm)
	require.Error(t, err)
}
