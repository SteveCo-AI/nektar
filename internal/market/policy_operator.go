package market

import (
	"github.com/kryptokrates/nektar/internal/spendpolicy"
	"github.com/kryptokrates/nektar/internal/store"
)

type PolicyProfile = spendpolicy.PolicyProfile
type PolicyLimitsOverride = spendpolicy.PolicyLimitsOverride

func PolicyProfileDefaults(tier string) (PolicyProfile, bool) {
	return spendpolicy.PolicyProfileDefaults(tier)
}

//nolint:revive // exported signature preserved for cross-package callers
func ApprovePolicyCustom(
	db *store.DB,
	pol *Policy,
	preset string,
	domains []string,
	limits *PolicyLimitsOverride,
	approvedBy string,
	aiPol *AIMatchingPolicy,
) (store.OperatorPolicyRecord, error) {
	return spendpolicy.ApprovePolicyCustom(db, pol, preset, domains, limits, approvedBy, aiPol)
}

func ApprovePolicyPresetWithAI(db *store.DB, pol *Policy, preset string, domains []string, approvedBy string, aiPol *AIMatchingPolicy) (store.OperatorPolicyRecord, error) {
	return spendpolicy.ApprovePolicyPresetWithAI(db, pol, preset, domains, approvedBy, aiPol)
}

func SyncPolicyFromDB(db *store.DB, pol *Policy) error {
	return spendpolicy.SyncPolicyFromDB(db, pol)
}
