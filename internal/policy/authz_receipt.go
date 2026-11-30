package policy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/lightwebinc/bcommon/authz"

	"github.com/kryptokrates/nektar/internal/core"
)

// AuthzReceiptInput describes a Cedar/Borg authorization verdict to seal into a
// canonical Lightweb `bcommon/authz.Receipt` (`azr\x01`, RFC-005 Phase 2).
type AuthzReceiptInput struct {
	ServicePubHex string
	OrgPubHex     string
	Hall          string
	SubjectPubHex string
	Permission    string
	Allow         bool
	Seq           uint64
	TokenTxID     [32]byte
	PolicyHashHex string
	Reason        string
	TimeUnix      uint64
}

// SignAuthzReceipt builds and signs a Lightweb `bcommon/authz.Signed` decision receipt
// verifiable offline by any third-party auditor from the service identity key alone.
func SignAuthzReceipt(ctx context.Context, w sdkwallet.Interface, originator string, in AuthzReceiptInput) (*authz.Signed, error) {
	if w == nil {
		return nil, errors.New("policy authz: wallet interface required")
	}
	_, by, err := core.ParseStrictCompressedPubKey(in.ServicePubHex)
	if err != nil {
		return nil, fmt.Errorf("policy authz: invalid service pubkey: %w", err)
	}
	orgHex := in.OrgPubHex
	if orgHex == "" {
		orgHex = in.ServicePubHex
	}
	_, org, err := core.ParseStrictCompressedPubKey(orgHex)
	if err != nil {
		return nil, fmt.Errorf("policy authz: invalid org pubkey: %w", err)
	}
	subjHex := in.SubjectPubHex
	if subjHex == "" {
		subjHex = in.ServicePubHex
	}
	_, subj, err := core.ParseStrictCompressedPubKey(subjHex)
	if err != nil {
		return nil, fmt.Errorf("policy authz: invalid subject pubkey: %w", err)
	}
	hall := in.Hall
	if hall == "" {
		hall = "nektar-local"
	}
	perm := in.Permission
	if perm == "" {
		perm = "read"
	}
	ts := in.TimeUnix
	if ts == 0 {
		ts = uint64(max(time.Now().Unix(), 1))
	}
	var policies [][32]byte
	if in.PolicyHashHex != "" {
		policies = append(policies, sha256.Sum256([]byte(in.PolicyHashHex)))
	}
	reason := in.Reason
	if in.Allow {
		reason = ""
	} else if len(reason) > authz.MaxReason {
		reason = reason[:authz.MaxReason]
	}
	rec := &authz.Receipt{
		By:         by,
		Org:        org,
		Hall:       hall,
		Subject:    subj,
		Permission: perm,
		Allow:      in.Allow,
		Seq:        in.Seq,
		Token:      in.TokenTxID,
		Policies:   policies,
		Time:       ts,
		Reason:     reason,
	}
	return authz.Sign(ctx, w, originator, rec)
}

// VerifyAuthzReceipt verifies a Lightweb `bcommon/authz.Signed` receipt offline.
func VerifyAuthzReceipt(signed *authz.Signed) (*authz.Receipt, error) {
	if signed == nil {
		return nil, errors.New("policy authz: nil signed receipt")
	}
	return signed.Verify()
}
