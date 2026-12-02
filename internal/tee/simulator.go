package tee

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/google/go-sev-guest/abi"
	"github.com/google/go-sev-guest/kds"
	spb "github.com/google/go-sev-guest/proto/sevsnp"
	sevdata "github.com/google/go-sev-guest/testing/data"
	"github.com/google/go-sev-guest/verify/trust"
)

// SimulatorConfig configures a deterministic, cryptographically signed AMD SEV-SNP quote simulator
// for cross-OS (Windows, macOS, Linux) unit, E2E, and chaos tests.
type SimulatorConfig struct {
	Measurement [MeasurementBytes]byte
	Debug       bool
	MigrateMA   bool
	VMPL        uint32
	Now         time.Time
}

type cachedSimChain struct {
	arkCert   *x509.Certificate
	askCert   *x509.Certificate
	certTable []byte
	hwid      [abi.ChipIDSize]byte
}

var (
	simChainOnce sync.Once
	simChain     *cachedSimChain
	simChainErr  error
)

func getSimCertChain() (*cachedSimChain, error) {
	simChainOnce.Do(func() {
		simChain, simChainErr = buildSimMilanCertChain(time.Now().Add(-time.Hour))
	})
	return simChain, simChainErr
}

func amdSimName(cn, sn string) pkix.Name {
	return pkix.Name{
		Organization:       []string{"Advanced Micro Devices"},
		Country:            []string{"US"},
		OrganizationalUnit: []string{"Engineering"},
		Locality:           []string{"Santa Clara"},
		Province:           []string{"CA"},
		SerialNumber:       sn,
		CommonName:         cn,
	}
}

func buildSimMilanCertChain(now time.Time) (*cachedSimChain, error) {
	const productLine = "Milan"
	productName := kds.ProductName(abi.DefaultSevProduct())
	sn := big.NewInt(0xc0dec0de)
	snHex := fmt.Sprintf("%x", sn)
	crl := kds.CrlLinkByKey(productLine, abi.VcekReportSigner)

	arkTmpl := &x509.Certificate{
		Version:               3,
		SerialNumber:          sn,
		Issuer:                amdSimName("ARK-"+productLine, snHex),
		Subject:               amdSimName("ARK-"+productLine, snHex),
		NotBefore:             now,
		NotAfter:              now.Add(25 * 365 * 24 * time.Hour),
		SignatureAlgorithm:    x509.SHA384WithRSAPSS,
		PublicKeyAlgorithm:    x509.RSA,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		CRLDistributionPoints: []string{crl},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	arkRaw, err := x509.CreateCertificate(rand.Reader, arkTmpl, arkTmpl, sevdata.ARKPrivateKey.Public(), sevdata.ARKPrivateKey)
	if err != nil {
		return nil, err
	}
	arkCert, err := x509.ParseCertificate(arkRaw)
	if err != nil {
		return nil, err
	}

	askTmpl := &x509.Certificate{
		Version:               3,
		SerialNumber:          sn,
		Issuer:                arkCert.Subject,
		Subject:               amdSimName("SEV-"+productLine, snHex),
		NotBefore:             now,
		NotAfter:              now.Add(25 * 365 * 24 * time.Hour),
		SignatureAlgorithm:    x509.SHA384WithRSAPSS,
		PublicKeyAlgorithm:    x509.RSA,
		KeyUsage:              x509.KeyUsageCertSign,
		CRLDistributionPoints: []string{crl},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	askRaw, err := x509.CreateCertificate(rand.Reader, askTmpl, arkCert, sevdata.ASKPrivateKey.Public(), sevdata.ARKPrivateKey)
	if err != nil {
		return nil, err
	}
	askCert, err := x509.ParseCertificate(askRaw)
	if err != nil {
		return nil, err
	}

	var hwid [abi.ChipIDSize]byte
	vcekTmpl := &x509.Certificate{
		Version:            3,
		SerialNumber:       big.NewInt(0),
		Issuer:             amdSimName("SEV-"+productLine, askCert.Subject.SerialNumber),
		Subject:            amdSimName("SEV-VCEK", "0"),
		NotBefore:          now.Add(-24 * time.Hour),
		NotAfter:           now.Add(7 * 365 * 24 * time.Hour),
		SignatureAlgorithm: x509.SHA384WithRSAPSS,
		PublicKeyAlgorithm: x509.ECDSA,
		ExtraExtensions:    buildVCEKExtensions(hwid[:], productName),
	}
	vcekRaw, err := x509.CreateCertificate(rand.Reader, vcekTmpl, askCert, sevdata.VCEKPrivateKey.Public(), sevdata.ASKPrivateKey)
	if err != nil {
		return nil, err
	}
	ct := abi.CertsFromProto(&spb.CertificateChain{
		ArkCert:  arkRaw,
		AskCert:  askRaw,
		VcekCert: vcekRaw,
	})
	return &cachedSimChain{
		arkCert:   arkCert,
		askCert:   askCert,
		certTable: ct.Marshal(),
		hwid:      hwid,
	}, nil
}

func buildVCEKExtensions(hwid []byte, productName string) []pkix.Extension {
	asn1Zero, _ := asn1.Marshal(0)
	prodASN1, _ := asn1.MarshalWithParams(productName, "ia5")
	hwidASN1, _ := asn1.Marshal(hwid)
	return []pkix.Extension{
		{Id: kds.OidStructVersion, Value: asn1Zero},
		{Id: kds.OidProductName1, Value: prodASN1},
		{Id: kds.OidBlSpl, Value: asn1Zero},
		{Id: kds.OidTeeSpl, Value: asn1Zero},
		{Id: kds.OidSnpSpl, Value: asn1Zero},
		{Id: kds.OidSpl4, Value: asn1Zero},
		{Id: kds.OidSpl5, Value: asn1Zero},
		{Id: kds.OidSpl6, Value: asn1Zero},
		{Id: kds.OidSpl7, Value: asn1Zero},
		{Id: kds.OidUcodeSpl, Value: asn1Zero},
		{Id: kds.OidHwid, Value: hwidASN1},
	}
}

// SimulatorProvider implements Provider using RSA-4096 ARK/ASK + ECDSA-P384 VCEK certificates
// so VerifyQuote runs the exact production google/go-sev-guest/verify verifier on all platforms.
type SimulatorProvider struct {
	cfg   SimulatorConfig
	chain *cachedSimChain
	roots map[string][]*trust.AMDRootCerts
}

// NewSimulatorProvider constructs a cross-OS signed SEV-SNP quote simulator and root bundle.
func NewSimulatorProvider(cfg SimulatorConfig) (*SimulatorProvider, error) {
	ch, err := getSimCertChain()
	if err != nil {
		return nil, fmt.Errorf("tee: build SEV-SNP cert chain: %w", err)
	}
	roots := map[string][]*trust.AMDRootCerts{
		"Milan": {{
			ProductLine: "Milan",
			ProductCerts: &trust.ProductCerts{
				Ark: ch.arkCert,
				Ask: ch.askCert,
			},
		}},
	}
	return &SimulatorProvider{
		cfg:   cfg,
		chain: ch,
		roots: roots,
	}, nil
}

// Scheme returns SchemeAMDSEVSNPV1.
func (s *SimulatorProvider) Scheme() string { return SchemeAMDSEVSNPV1 }

// Available returns true for the simulator.
func (s *SimulatorProvider) Available() bool { return s != nil && s.chain != nil }

// MeasurementHex returns the 96-char lowercase hex SHA-384 launch measurement configured on s.
func (s *SimulatorProvider) MeasurementHex() string {
	return strings.ToLower(hex.EncodeToString(s.cfg.Measurement[:]))
}

// TrustedRoots returns the simulator's ARK/ASK trust bundle for VerifyQuote.
func (s *SimulatorProvider) TrustedRoots() map[string][]*trust.AMDRootCerts {
	return s.roots
}

// GetRawQuote produces a real ABI-encoded, VCEK-signed extended SEV-SNP quote (report + cert table).
func (s *SimulatorProvider) GetRawQuote(reportData [64]byte) ([]byte, string, error) {
	if !s.Available() {
		return nil, "", ErrTEENotAvailable
	}
	polBytes := abi.SnpPolicyToBytes(abi.SnpPolicy{
		ABIMajor:  1,
		ABIMinor:  55,
		SMT:       true,
		Debug:     s.cfg.Debug,
		MigrateMA: s.cfg.MigrateMA,
	})
	repProto := &spb.Report{
		Version:         2,
		GuestSvn:        1,
		Policy:          polBytes,
		FamilyId:        make([]byte, 16),
		ImageId:         make([]byte, 16),
		Vmpl:            s.cfg.VMPL,
		SignatureAlgo:   abi.SignEcdsaP384Sha384,
		SignerInfo:      abi.ComposeSignerInfo(abi.SignerInfo{SigningKey: abi.VcekReportSigner}),
		ReportData:      append([]byte(nil), reportData[:]...),
		Measurement:     append([]byte(nil), s.cfg.Measurement[:]...),
		HostData:        make([]byte, 32),
		IdKeyDigest:     make([]byte, 48),
		AuthorKeyDigest: make([]byte, 48),
		ReportId:        make([]byte, 32),
		ReportIdMa:      make([]byte, 32),
		ChipId:          append([]byte(nil), s.chain.hwid[:]...),
		Signature:       make([]byte, 512),
	}
	rawRep, err := abi.ReportToAbiBytes(repProto)
	if err != nil {
		return nil, "", fmt.Errorf("tee: encode ABI report: %w", err)
	}
	h := crypto.SHA384.New()
	_, _ = h.Write(abi.SignedComponent(rawRep))
	rSig, sSig, err := ecdsa.Sign(rand.Reader, sevdata.VCEKPrivateKey, h.Sum(nil))
	if err != nil {
		return nil, "", fmt.Errorf("tee: VCEK sign report: %w", err)
	}
	if err := abi.SetSignature(rSig, sSig, rawRep); err != nil {
		return nil, "", fmt.Errorf("tee: attach VCEK signature: %w", err)
	}
	ext := make([]byte, 0, len(rawRep)+len(s.chain.certTable))
	ext = append(ext, rawRep...)
	ext = append(ext, s.chain.certTable...)
	return ext, s.MeasurementHex(), nil
}
