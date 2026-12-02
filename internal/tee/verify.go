package tee

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-sev-guest/abi"
	"github.com/google/go-sev-guest/verify"
	"github.com/google/go-sev-guest/verify/trust"

	"github.com/kryptokrates/nektar/internal/core"
)

// VerifyOpts configures strict cryptographic verification of an AMD SEV-SNP extended quote.
type VerifyOpts struct {
	ExpectedReportData       [64]byte
	AllowedMeasurementsHex   []string
	TrustedRoots             map[string][]*trust.AMDRootCerts
	Getter                   trust.HTTPSGetter
	DisableCertFetching      bool
	CheckRevocations         bool
	Now                      time.Time
}

// VerifiedQuote summarizes a cryptographically verified AMD SEV-SNP attestation report.
type VerifiedQuote struct {
	Scheme         string
	MeasurementHex string
	Policy         abi.SnpPolicy
	ReportData     [64]byte
	VMPL           uint32
}

type safeHTTPSGetter struct {
	cli *http.Client
}

func newSafeHTTPSGetter() *safeHTTPSGetter {
	return &safeHTTPSGetter{
		cli: core.SafeHTTPClient(core.SafeHTTPOpts{
			Timeout:      10 * time.Second,
			RequireHTTPS: true,
		}),
	}
}

func (g *safeHTTPSGetter) Get(url string) ([]byte, error) {
	return g.GetContext(context.Background(), url)
}

func (g *safeHTTPSGetter) GetContext(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tee: KDS HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// NormalizeMeasurementHex validates and lowercases a 48-byte (96-hex-char) SHA-384 launch measurement.
func NormalizeMeasurementHex(raw string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if len(clean) != MeasurementHexLen {
		return "", fmt.Errorf("tee: measurement must be %d hex chars (48-byte SHA-384), got %d", MeasurementHexLen, len(clean))
	}
	if b, err := hex.DecodeString(clean); err != nil || len(b) != MeasurementBytes {
		return "", fmt.Errorf("tee: invalid measurement hex: %w", err)
	}
	return clean, nil
}

// VerifyQuote parses and cryptographically verifies rawQuote against AMD ARK->ASK->VCEK roots,
// enforcing VMPL==0, Debug==false, MigrateMA==false, exact 64-byte ReportData binding, and
// launch Measurement membership in opts.AllowedMeasurementsHex.
func VerifyQuote(ctx context.Context, rawQuote []byte, opts VerifyOpts) (*VerifiedQuote, error) {
	if len(rawQuote) == 0 {
		return nil, fmt.Errorf("%w: empty quote", ErrAttestationRejected)
	}
	if len(opts.AllowedMeasurementsHex) == 0 {
		return nil, fmt.Errorf("%w: allowedMeasurementsHex must not be empty", ErrAttestationRejected)
	}
	att, err := abi.ReportCertsToProto(rawQuote)
	if err != nil {
		return nil, fmt.Errorf("%w: parse extended report: %w", ErrAttestationRejected, err)
	}
	if att == nil || att.GetReport() == nil {
		return nil, fmt.Errorf("%w: missing report in extended quote", ErrAttestationRejected)
	}
	rep := att.GetReport()
	if rep.GetVmpl() != 0 {
		return nil, fmt.Errorf("%w: untrusted VMPL %d (must be 0)", ErrAttestationRejected, rep.GetVmpl())
	}
	pol, err := abi.ParseSnpPolicy(rep.GetPolicy())
	if err != nil {
		return nil, fmt.Errorf("%w: parse guest policy: %w", ErrAttestationRejected, err)
	}
	if pol.Debug {
		return nil, fmt.Errorf("%w: guest Debug policy bit is enabled (host memory inspection allowed)", ErrAttestationRejected)
	}
	if pol.MigrateMA {
		return nil, fmt.Errorf("%w: guest MigrateMA policy bit is enabled (VM state cloning/migration allowed)", ErrAttestationRejected)
	}
	if !bytes.Equal(rep.GetReportData(), opts.ExpectedReportData[:]) {
		return nil, fmt.Errorf("%w: 64-byte ReportData mismatch", ErrAttestationRejected)
	}
	measBytes := rep.GetMeasurement()
	if len(measBytes) != MeasurementBytes {
		return nil, fmt.Errorf("%w: invalid measurement length %d", ErrAttestationRejected, len(measBytes))
	}
	measHex := strings.ToLower(hex.EncodeToString(measBytes))
	matched := false
	for _, allow := range opts.AllowedMeasurementsHex {
		if norm, nErr := NormalizeMeasurementHex(allow); nErr == nil && norm == measHex {
			matched = true
			break
		}
	}
	if !matched {
		return nil, fmt.Errorf("%w: launch measurement %s not in allowedMeasurementsHex", ErrAttestationRejected, measHex)
	}

	getter := opts.Getter
	if getter == nil {
		getter = newSafeHTTPSGetter()
	}
	vOpts := &verify.Options{
		CheckRevocations:    opts.CheckRevocations,
		DisableCertFetching: opts.DisableCertFetching,
		Getter:              getter,
		Now:                 opts.Now,
		TrustedRoots:        opts.TrustedRoots,
	}
	if err := verify.SnpAttestationContext(ctx, att, vOpts); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAttestationRejected, err)
	}

	var rd [64]byte
	copy(rd[:], rep.GetReportData())
	return &VerifiedQuote{
		Scheme:         SchemeAMDSEVSNPV1,
		MeasurementHex: measHex,
		Policy:         pol,
		ReportData:     rd,
		VMPL:           rep.GetVmpl(),
	}, nil
}
