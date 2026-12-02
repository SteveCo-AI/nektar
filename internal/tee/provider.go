package tee

import (
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	sevclient "github.com/google/go-sev-guest/client"
	"github.com/google/go-sev-guest/abi"
)

const (
	// SchemeAMDSEVSNPV1 identifies the AMD SEV-SNP v1 attestation quote wire scheme.
	SchemeAMDSEVSNPV1 = "amd-sev-snp-v1"
	// MeasurementBytes is the exact byte length of an AMD SEV-SNP SHA-384 launch measurement.
	MeasurementBytes = 48
	// MeasurementHexLen is the hex character length of a 48-byte SHA-384 launch measurement.
	MeasurementHexLen = MeasurementBytes * 2
)

var (
	// ErrTEENotAvailable is returned fail-closed when /dev/sev-guest hardware is absent.
	ErrTEENotAvailable = errors.New("tee: AMD SEV-SNP hardware (/dev/sev-guest) is not available; refusing unencrypted execution")
	// ErrAttestationRejected is returned when an SEV-SNP quote fails signature, policy, or measurement checks.
	ErrAttestationRejected = errors.New("tee: AMD SEV-SNP attestation verification failed")
)

// Provider abstracts AMD SEV-SNP hardware quote generation (/dev/sev-guest in production,
// google/go-sev-guest/testing simulator in explicit unit/E2E tests).
type Provider interface {
	Scheme() string
	Available() bool
	GetRawQuote(reportData [64]byte) (rawQuote []byte, measurementHex string, err error)
}

// UnsealReportData computes the domain-separated 64-byte SHA-512 ReportData binding an
// EnclaveVault's ephemeral in-RAM ECDH public key, target WASM SHA-256, and anti-replay nonce.
func UnsealReportData(enclavePubHex, wasmSHA256, nonce string) [64]byte {
	msg := fmt.Sprintf("nektar/tee-unseal/v1|%s|%s|%s",
		strings.ToLower(strings.TrimSpace(enclavePubHex)),
		strings.ToLower(strings.TrimSpace(wasmSHA256)),
		strings.ToLower(strings.TrimSpace(nonce)),
	)
	return sha512.Sum512([]byte(msg))
}

// ExecReceiptReportData computes the domain-separated 64-byte SHA-512 ReportData binding an
// SEV-SNP hardware quote to one specific paid WASM execution (skill, wasm, input, output, paymentTxid).
func ExecReceiptReportData(skillName, wasmSHA256, inputSHA256, outputSHA256, paymentTxID string) [64]byte {
	msg := fmt.Sprintf("nektar/tee-exec/v1|%s|%s|%s|%s|%s",
		strings.TrimSpace(skillName),
		strings.ToLower(strings.TrimSpace(wasmSHA256)),
		strings.ToLower(strings.TrimSpace(inputSHA256)),
		strings.ToLower(strings.TrimSpace(outputSHA256)),
		strings.ToLower(strings.TrimSpace(paymentTxID)),
	)
	return sha512.Sum512([]byte(msg))
}

type hardwareSEVProvider struct {
	qp sevclient.QuoteProvider
}

// NewHardwareProvider constructs a production AMD SEV-SNP Provider backed by
// github.com/google/go-sev-guest/client (/dev/sev-guest). Returns an unavailable
// fail-closed provider on machines without SEV-SNP hardware.
func NewHardwareProvider() Provider {
	qp, err := sevclient.GetQuoteProvider()
	if err != nil || qp == nil || !qp.IsSupported() {
		return &hardwareSEVProvider{qp: nil}
	}
	return &hardwareSEVProvider{qp: qp}
}

func (h *hardwareSEVProvider) Scheme() string {
	return SchemeAMDSEVSNPV1
}

func (h *hardwareSEVProvider) Available() bool {
	return h != nil && h.qp != nil && h.qp.IsSupported()
}

func (h *hardwareSEVProvider) GetRawQuote(reportData [64]byte) ([]byte, string, error) {
	if !h.Available() {
		return nil, "", ErrTEENotAvailable
	}
	raw, err := h.qp.GetRawQuote(reportData)
	if err != nil {
		return nil, "", fmt.Errorf("tee: get /dev/sev-guest raw quote: %w", err)
	}
	att, err := abi.ReportCertsToProto(raw)
	if err != nil || att.GetReport() == nil {
		return nil, "", fmt.Errorf("tee: parse raw quote report: %w", err)
	}
	measHex := strings.ToLower(hex.EncodeToString(att.GetReport().GetMeasurement()))
	return raw, measHex, nil
}
