package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/core"
)

const (
	// RepSubjectSeller scopes reputation vectors to Seller performance (Capsules & WASM Boxes).
	RepSubjectSeller = "seller"
	// RepSubjectBuyer scopes reputation vectors to Buyer collaboration performance.
	RepSubjectBuyer = "buyer"
)

var (
	// ErrStaleOrConflictingAttestation rejects rollback replays (seq < existing) and same-seq equivocations.
	ErrStaleOrConflictingAttestation = errors.New("store: stale or conflicting attestation sequence")
	// ErrDuplicatePaymentAttestation rejects reusing the same (net, payment_txid, payment_vout, role) across distinct deals.
	ErrDuplicatePaymentAttestation = errors.New("store: payment outpoint already bound to another deal attestation")
)

type cachedTrustItem struct {
	val       any
	epoch     uint64
	expiresAt int64
}

// TrustEpoch returns the monotonic epoch bumped whenever reputation attestations, 6D vectors, or lineage links mutate.
func (d *DB) TrustEpoch() uint64 {
	if d == nil {
		return 0
	}
	return d.trustEpoch.Load()
}

// BumpTrustEpoch invalidates all instance-scoped cached Mangle/EigenTrust evaluations on d.
func (d *DB) BumpTrustEpoch() {
	if d != nil {
		d.trustEpoch.Add(1)
	}
}

// GetCachedTrust looks up an instance-scoped cached trust evaluation valid for the current TrustEpoch.
func (d *DB) GetCachedTrust(key string, nowUnixMilli int64) (any, bool) {
	if d == nil || d.trustCache == nil {
		return nil, false
	}
	ep := d.trustEpoch.Load()
	item, ok := d.trustCache.Get(key)
	if !ok || item.epoch != ep || nowUnixMilli >= item.expiresAt {
		return nil, false
	}
	return item.val, true
}

// SetCachedTrust stores an instance-scoped cached trust evaluation bounded to 64 LRU entries per DB instance.
func (d *DB) SetCachedTrust(key string, val any, epoch uint64, expiresAtUnixMilli int64) {
	if d == nil || d.trustCache == nil {
		return
	}
	d.trustCache.Add(key, cachedTrustItem{
		val:       val,
		epoch:     epoch,
		expiresAt: expiresAtUnixMilli,
	})
}

// NormalizeRepSubjectRole maps attestation roles or role labels onto strict ('seller' | 'buyer') buckets.
func NormalizeRepSubjectRole(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RepSubjectBuyer, "seller_rates_buyer":
		return RepSubjectBuyer
	default:
		return RepSubjectSeller
	}
}

// ReputationAttestationRow stores one verified nektarrep2.* attestation with SPV-settled volume and monotonic seq.
type ReputationAttestationRow struct {
	Net             string `json:"net"`
	AttestHash      string `json:"attestHash"`
	Seq             uint32 `json:"seq"`
	Role            string `json:"role"`         // buyer_rates_seller | buyer_rates_box_seller | buyer_unilateral_fault | seller_rates_buyer
	SubjectRole     string `json:"subjectRole"`  // seller | buyer
	EvidenceKind    uint8  `json:"evidenceKind"` // 1=bilateral_deal, 2=bilateral_box, 3=unilateral_fault
	IssuerPub       string `json:"issuerPub"`
	SubjectPub      string `json:"subjectPub"`
	IssuerLineage   string `json:"issuerLineage,omitempty"`
	SubjectLineage  string `json:"subjectLineage,omitempty"`
	OntologyID      string `json:"ontologyId"`
	DealID          string `json:"dealId"`
	DealReceiptHash string `json:"dealReceiptHash"`
	PaymentTxID     string `json:"paymentTxid,omitempty"`
	PaymentVout     uint32 `json:"paymentVout,omitempty"`
	SettledSats     uint64 `json:"settledSats"`
	Token           string `json:"token"`
	EvidenceHash    string `json:"evidenceHash,omitempty"`
	BlogsSeq        uint64 `json:"blogsSeq,omitempty"`
	AccBP           int64  `json:"accBp"`
	ConsBP          int64  `json:"consBp"`
	DispBP          int64  `json:"dispBp"`
	PredBP          int64  `json:"predBp"`
	CollabBP        int64  `json:"collabBp"`
	ProvBP          int64  `json:"provBp"`
	CompositeBP     int64  `json:"compositeBp"`
	CreatedAt       int64  `json:"createdAt"`
}

// Reputation6DRow stores the computed Personalized EigenTrust + 6D reputation vector per (Net, SubjectPub, OntologyID, SubjectRole).
type Reputation6DRow struct {
	Net                  string `json:"net"`
	SubjectPub           string `json:"subjectPub"`
	OntologyID           string `json:"ontologyId"`
	SubjectRole          string `json:"subjectRole"` // seller | buyer
	AccBP                int64  `json:"accBp"`
	ConsBP               int64  `json:"consBp"`
	DispBP               int64  `json:"dispBp"`
	PredBP               int64  `json:"predBp"`
	CollabBP             int64  `json:"collabBp"`
	ProvBP               int64  `json:"provBp"`
	EigenTrustBP         int64  `json:"eigenTrustBp"`
	CompositeBP          int64  `json:"compositeBp"`
	DirectDeals          int64  `json:"directDeals"`
	AttestCount          int64  `json:"attestCount"`
	UniqueCounterparties int64  `json:"uniqueCounterparties"`
	SettledVolumeSats    uint64 `json:"settledVolumeSats"`
	UpdatedAt            int64  `json:"updatedAt"`
}

// IdentityLineageRow links a rotated bfinger/borg successor pubkey to its parent and canonical root pubkey.
type IdentityLineageRow struct {
	Net        string `json:"net"`
	ChildPub   string `json:"childPub"`
	ParentPub  string `json:"parentPub"`
	RootPub    string `json:"rootPub"`
	Handle     string `json:"handle,omitempty"`
	BfingerTx  string `json:"bfingerTxid"`
	Seq        uint64 `json:"seq"`
	VerifiedAt int64  `json:"verifiedAt"`
}

// UnilateralCounterProofRow records a verified seller delivery proof refuting a unilateral non-delivery claim.
type UnilateralCounterProofRow struct {
	Net        string `json:"net"`
	DealID     string `json:"dealId"`
	SellerPub  string `json:"sellerPub"`
	ProofToken string `json:"proofToken"`
	VerifiedAt int64  `json:"verifiedAt"`
}

// DealOutcomeRow persists a downstream task outcome (`nektar hook outcome`) linked to a settled deal.
type DealOutcomeRow struct {
	DealID     string `json:"dealId"`
	SubjectPub string `json:"subjectPub"`
	OntologyID string `json:"ontologyId"`
	ExitCode   int    `json:"exitCode"`
	Note       string `json:"note,omitempty"`
	RecordedAt int64  `json:"recordedAt"`
}

const reputationV13DDL = `
CREATE TABLE IF NOT EXISTS reputation_attestations (
	net               TEXT NOT NULL DEFAULT 'testnet',
	attest_hash       TEXT PRIMARY KEY,
	seq               INTEGER NOT NULL DEFAULT 1,
	role              TEXT NOT NULL,
	subject_role      TEXT NOT NULL DEFAULT 'seller',
	evidence_kind     INTEGER NOT NULL DEFAULT 1,
	issuer_pub        TEXT NOT NULL,
	subject_pub       TEXT NOT NULL,
	issuer_lineage    TEXT NOT NULL DEFAULT '',
	subject_lineage   TEXT NOT NULL DEFAULT '',
	ontology_id       TEXT NOT NULL,
	deal_id           TEXT NOT NULL,
	deal_receipt_hash TEXT NOT NULL,
	payment_txid      TEXT NOT NULL DEFAULT '',
	payment_vout      INTEGER NOT NULL DEFAULT 0,
	settled_sats      INTEGER NOT NULL DEFAULT 0,
	token             TEXT NOT NULL,
	evidence_hash     TEXT NOT NULL DEFAULT '',
	blogs_seq         INTEGER NOT NULL DEFAULT 0,
	acc_bp            INTEGER NOT NULL DEFAULT 0,
	cons_bp           INTEGER NOT NULL DEFAULT 0,
	disp_bp           INTEGER NOT NULL DEFAULT 0,
	pred_bp           INTEGER NOT NULL DEFAULT 0,
	collab_bp         INTEGER NOT NULL DEFAULT 0,
	prov_bp           INTEGER NOT NULL DEFAULT 0,
	composite_bp      INTEGER NOT NULL DEFAULT 0,
	created_at        INTEGER NOT NULL,
	UNIQUE (net, issuer_pub, subject_pub, deal_receipt_hash, role)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_rep_att_payment_unique
	ON reputation_attestations(net, payment_txid, payment_vout, role)
	WHERE payment_txid != '';
CREATE INDEX IF NOT EXISTS idx_rep_att_ont_role
	ON reputation_attestations(net, ontology_id, subject_role, settled_sats DESC, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_rep_att_compute
	ON reputation_attestations(net, subject_role, ontology_id, issuer_lineage, settled_sats DESC, created_at DESC, attest_hash ASC);
CREATE INDEX IF NOT EXISTS idx_rep_att_subj
	ON reputation_attestations(net, subject_pub, ontology_id, subject_role);
CREATE INDEX IF NOT EXISTS idx_rep_att_deal
	ON reputation_attestations(net, issuer_pub, deal_id, role);

CREATE TABLE IF NOT EXISTS reputation_6d (
	net                   TEXT NOT NULL DEFAULT 'testnet',
	subject_pub           TEXT NOT NULL,
	ontology_id           TEXT NOT NULL,
	subject_role          TEXT NOT NULL DEFAULT 'seller',
	acc_bp                INTEGER NOT NULL DEFAULT 0,
	cons_bp               INTEGER NOT NULL DEFAULT 0,
	disp_bp               INTEGER NOT NULL DEFAULT 0,
	pred_bp               INTEGER NOT NULL DEFAULT 0,
	collab_bp             INTEGER NOT NULL DEFAULT 0,
	prov_bp               INTEGER NOT NULL DEFAULT 0,
	eigentrust_bp         INTEGER NOT NULL DEFAULT 0,
	composite_bp          INTEGER NOT NULL DEFAULT 0,
	direct_deals          INTEGER NOT NULL DEFAULT 0,
	attest_count          INTEGER NOT NULL DEFAULT 0,
	unique_counterparties INTEGER NOT NULL DEFAULT 0,
	settled_volume_sats   INTEGER NOT NULL DEFAULT 0,
	updated_at            INTEGER NOT NULL,
	PRIMARY KEY (net, subject_pub, ontology_id, subject_role)
);
CREATE INDEX IF NOT EXISTS idx_rep6d_ont_role_comp
	ON reputation_6d(net, ontology_id, subject_role, composite_bp DESC, eigentrust_bp DESC);

CREATE TABLE IF NOT EXISTS identity_lineage (
	net         TEXT NOT NULL DEFAULT 'testnet',
	child_pub   TEXT NOT NULL,
	parent_pub  TEXT NOT NULL,
	root_pub    TEXT NOT NULL,
	handle      TEXT NOT NULL DEFAULT '',
	bfinger_tx  TEXT NOT NULL DEFAULT '',
	seq         INTEGER NOT NULL DEFAULT 0,
	verified_at INTEGER NOT NULL,
	PRIMARY KEY (net, child_pub)
);
CREATE INDEX IF NOT EXISTS idx_identity_lineage_root ON identity_lineage(net, root_pub);

CREATE TABLE IF NOT EXISTS unilateral_fault_counterproofs (
	net         TEXT NOT NULL DEFAULT 'testnet',
	deal_id     TEXT NOT NULL,
	seller_pub  TEXT NOT NULL,
	proof_token TEXT NOT NULL,
	verified_at INTEGER NOT NULL,
	PRIMARY KEY (net, deal_id)
);

CREATE TABLE IF NOT EXISTS deal_outcomes (
	deal_id     TEXT PRIMARY KEY,
	subject_pub TEXT NOT NULL,
	ontology_id TEXT NOT NULL,
	exit_code   INTEGER NOT NULL,
	note        TEXT NOT NULL DEFAULT '',
	recorded_at INTEGER NOT NULL
);
`

func migrateReputationTx(tx *sql.Tx) error {
	_, err := tx.ExecContext(context.Background(), reputationV13DDL)
	return err
}

func migrateReputationV13Tx(tx *sql.Tx) error {
	const dropPreV13 = `
DROP TABLE IF EXISTS reputation;
DROP TABLE IF EXISTS reputation_attestations;
DROP TABLE IF EXISTS reputation_6d;
`
	if _, err := tx.ExecContext(context.Background(), dropPreV13); err != nil {
		return err
	}
	return migrateReputationTx(tx)
}

func normalizeAttestationRow(r *ReputationAttestationRow) {
	r.Net = core.NormalizeNetworkDefault(r.Net)
	r.AttestHash = strings.ToLower(strings.TrimSpace(r.AttestHash))
	if r.Seq == 0 {
		r.Seq = 1
	}
	if r.EvidenceKind == 0 {
		r.EvidenceKind = 1
	}
	if r.SubjectRole == "" {
		r.SubjectRole = NormalizeRepSubjectRole(r.Role)
	} else {
		r.SubjectRole = NormalizeRepSubjectRole(r.SubjectRole)
	}
	r.IssuerPub = strings.ToLower(strings.TrimSpace(r.IssuerPub))
	r.SubjectPub = strings.ToLower(strings.TrimSpace(r.SubjectPub))
	r.IssuerLineage = strings.ToLower(strings.TrimSpace(r.IssuerLineage))
	if r.IssuerLineage == "" {
		r.IssuerLineage = r.IssuerPub
	}
	r.SubjectLineage = strings.ToLower(strings.TrimSpace(r.SubjectLineage))
	if r.SubjectLineage == "" {
		r.SubjectLineage = r.SubjectPub
	}
	r.OntologyID = strings.ToLower(strings.TrimSpace(r.OntologyID))
	if r.OntologyID == "" {
		r.OntologyID = "global"
	}
	r.DealReceiptHash = strings.ToLower(strings.TrimSpace(r.DealReceiptHash))
	r.PaymentTxID = strings.ToLower(strings.TrimSpace(r.PaymentTxID))
	r.EvidenceHash = strings.ToLower(strings.TrimSpace(r.EvidenceHash))
	if r.CreatedAt == 0 {
		r.CreatedAt = time.Now().Unix()
	}
}

// SaveReputationAttestation persists a verified nektarrep2.* attestation, enforcing strict monotonic Seq
// progression per (net, issuer, subject, receipt, role) and rejecting payment-outpoint reuse across deals.
func (d *DB) SaveReputationAttestation(r ReputationAttestationRow) error {
	normalizeAttestationRow(&r)
	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	if r.PaymentTxID != "" {
		var existingReceipt string
		err := d.sql.QueryRowContext(ctx, `
			SELECT deal_receipt_hash FROM reputation_attestations
			WHERE net = ? AND payment_txid = ? AND payment_vout = ? AND role = ? LIMIT 1`,
			r.Net, r.PaymentTxID, r.PaymentVout, r.Role).Scan(&existingReceipt)
		if err == nil && existingReceipt != r.DealReceiptHash {
			return ErrDuplicatePaymentAttestation
		}
	}

	if idempotent, err := d.checkAttestationSeqGuardLocked(ctx, r); err != nil || idempotent {
		return err
	}

	_, err := d.sql.ExecContext(ctx, `
		INSERT INTO reputation_attestations (
			net, attest_hash, seq, role, subject_role, evidence_kind,
			issuer_pub, subject_pub, issuer_lineage, subject_lineage,
			ontology_id, deal_id, deal_receipt_hash, payment_txid, payment_vout, settled_sats,
			token, evidence_hash, blogs_seq,
			acc_bp, cons_bp, disp_bp, pred_bp, collab_bp, prov_bp, composite_bp, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(net, issuer_pub, subject_pub, deal_receipt_hash, role) DO UPDATE SET
			attest_hash     = excluded.attest_hash,
			seq             = excluded.seq,
			subject_role    = excluded.subject_role,
			evidence_kind   = excluded.evidence_kind,
			issuer_lineage  = excluded.issuer_lineage,
			subject_lineage = excluded.subject_lineage,
			payment_txid    = CASE WHEN excluded.payment_txid != '' THEN excluded.payment_txid ELSE reputation_attestations.payment_txid END,
			payment_vout    = CASE WHEN excluded.payment_txid != '' THEN excluded.payment_vout ELSE reputation_attestations.payment_vout END,
			settled_sats    = CASE WHEN excluded.settled_sats > 0 THEN excluded.settled_sats ELSE reputation_attestations.settled_sats END,
			token           = excluded.token,
			evidence_hash   = excluded.evidence_hash,
			blogs_seq       = excluded.blogs_seq,
			acc_bp          = excluded.acc_bp,
			cons_bp         = excluded.cons_bp,
			disp_bp         = excluded.disp_bp,
			pred_bp         = excluded.pred_bp,
			collab_bp       = excluded.collab_bp,
			prov_bp         = excluded.prov_bp,
			composite_bp    = excluded.composite_bp,
			created_at      = excluded.created_at
		WHERE excluded.seq > reputation_attestations.seq`,
		r.Net, r.AttestHash, r.Seq, r.Role, r.SubjectRole, r.EvidenceKind,
		r.IssuerPub, r.SubjectPub, r.IssuerLineage, r.SubjectLineage,
		r.OntologyID, r.DealID, r.DealReceiptHash, r.PaymentTxID, r.PaymentVout, r.SettledSats,
		r.Token, r.EvidenceHash, r.BlogsSeq,
		r.AccBP, r.ConsBP, r.DispBP, r.PredBP, r.CollabBP, r.ProvBP, r.CompositeBP, r.CreatedAt,
	)
	if err == nil {
		d.trustEpoch.Add(1)
	}
	return err
}

func (d *DB) checkAttestationSeqGuardLocked(ctx context.Context, r ReputationAttestationRow) (bool, error) {
	var prevSeq uint32
	var prevHash string
	err := d.sql.QueryRowContext(ctx, `
		SELECT seq, attest_hash FROM reputation_attestations
		WHERE net = ? AND issuer_pub = ? AND subject_pub = ? AND deal_receipt_hash = ? AND role = ?`,
		r.Net, r.IssuerPub, r.SubjectPub, r.DealReceiptHash, r.Role).Scan(&prevSeq, &prevHash)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.Seq < prevSeq {
		return false, ErrStaleOrConflictingAttestation
	}
	if r.Seq == prevSeq && prevHash == r.AttestHash {
		return true, nil
	}
	if r.Seq == prevSeq {
		return false, ErrStaleOrConflictingAttestation
	}
	return false, nil
}

const selectAttestationCols = `
	net, attest_hash, seq, role, subject_role, evidence_kind,
	issuer_pub, subject_pub, issuer_lineage, subject_lineage,
	ontology_id, deal_id, deal_receipt_hash, payment_txid, payment_vout, settled_sats,
	token, evidence_hash, blogs_seq,
	acc_bp, cons_bp, disp_bp, pred_bp, collab_bp, prov_bp, composite_bp, created_at`

// selectAttestationComputeCols omits the up-to-64 KiB `token` blob (projecting '') so
// EigenTrust recomputes never drag hundreds of MB of serialized BEEF tokens off disk.
const selectAttestationComputeCols = `
	net, attest_hash, seq, role, subject_role, evidence_kind,
	issuer_pub, subject_pub, issuer_lineage, subject_lineage,
	ontology_id, deal_id, deal_receipt_hash, payment_txid, payment_vout, settled_sats,
	'' AS token, evidence_hash, blogs_seq,
	acc_bp, cons_bp, disp_bp, pred_bp, collab_bp, prov_bp, composite_bp, created_at`

func scanAttestationRow(s scanner) (ReputationAttestationRow, error) {
	var r ReputationAttestationRow
	err := s.Scan(
		&r.Net, &r.AttestHash, &r.Seq, &r.Role, &r.SubjectRole, &r.EvidenceKind,
		&r.IssuerPub, &r.SubjectPub, &r.IssuerLineage, &r.SubjectLineage,
		&r.OntologyID, &r.DealID, &r.DealReceiptHash, &r.PaymentTxID, &r.PaymentVout, &r.SettledSats,
		&r.Token, &r.EvidenceHash, &r.BlogsSeq,
		&r.AccBP, &r.ConsBP, &r.DispBP, &r.PredBP, &r.CollabBP, &r.ProvBP, &r.CompositeBP, &r.CreatedAt,
	)
	return r, err
}

// GetOwnAttestationForDeal loads the latest per-deal attestation issued by issuerPub for dealID + role.
func (d *DB) GetOwnAttestationForDeal(net, issuerPub, dealID, role string) (ReputationAttestationRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	issuer := strings.ToLower(strings.TrimSpace(issuerPub))
	if n := core.NormalizeNetwork(net); n != "" {
		row := rdb.QueryRowContext(context.Background(),
			`SELECT `+selectAttestationCols+` FROM reputation_attestations
			 WHERE net = ? AND issuer_pub = ? AND deal_id = ? AND role = ?
			 ORDER BY seq DESC LIMIT 1`, n, issuer, strings.TrimSpace(dealID), role)
		return scanAttestationRow(row)
	}
	row := rdb.QueryRowContext(context.Background(),
		`SELECT `+selectAttestationCols+` FROM reputation_attestations
		 WHERE issuer_pub = ? AND deal_id = ? AND role = ?
		 ORDER BY seq DESC LIMIT 1`, issuer, strings.TrimSpace(dealID), role)
	return scanAttestationRow(row)
}

// ListReputationAttestations returns verified attestations filtered by ontologyID (empty = all), newest first.
func (d *DB) ListReputationAttestations(ontologyID string, limit int) ([]ReputationAttestationRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	var (
		rows *sql.Rows
		err  error
	)
	ont := strings.ToLower(strings.TrimSpace(ontologyID))
	if ont != "" && ont != "global" {
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+selectAttestationCols+` FROM reputation_attestations
			 WHERE ontology_id = ? ORDER BY created_at DESC LIMIT ?`, ont, limit)
	} else {
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+selectAttestationCols+` FROM reputation_attestations
			 ORDER BY created_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReputationAttestationRow
	for rows.Next() {
		r, sErr := scanAttestationRow(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListReputationAttestationsForCompute loads attestations for (net, ontologyID, subjectRole) using a
// 3-tier Sybil-resistant window:
//   - Tier 0: ALL attestations issued by selfPub (never evicted by third-party overlay traffic);
//   - Tier 1: Attestations from operator-pinned or direct-trusted 1-hop peers (capped at 64 per issuer);
//   - Tier 2: Remaining overlay attestations ordered by settled_sats DESC, created_at DESC (capped at 16 per issuer).
func (d *DB) ListReputationAttestationsForCompute(
	net, ontologyID, subjectRole, selfPub string,
	pinnedPeers map[string]bool,
	totalLimit int,
) ([]ReputationAttestationRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	if totalLimit <= 0 || totalLimit > 5000 {
		totalLimit = 2000
	}
	normNet := core.NormalizeNetworkDefault(net)
	ont := strings.ToLower(strings.TrimSpace(ontologyID))
	sRole := NormalizeRepSubjectRole(subjectRole)
	self := strings.ToLower(strings.TrimSpace(selfPub))

	var (
		rows *sql.Rows
		err  error
	)
	// Per-issuer SQLite window ranking guarantees a single Sybil issuer flooding 50,000 rows
	// never consumes more than 64 candidate slots before Go-side Tier 0/1/2 selection,
	// without loading up-to-64 KiB raw `token` blobs into memory.
	if ont != "" && ont != "global" {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT `+selectAttestationCols+` FROM (
				SELECT `+selectAttestationComputeCols+`,
					ROW_NUMBER() OVER (
						PARTITION BY issuer_lineage
						ORDER BY settled_sats DESC, created_at DESC, attest_hash ASC
					) AS issuer_rn
				FROM reputation_attestations
				WHERE net = ? AND ontology_id = ? AND subject_role = ?
			)
			WHERE issuer_pub = ? OR issuer_rn <= 64
			ORDER BY CASE WHEN issuer_pub = ? THEN 0 ELSE 1 END ASC, settled_sats DESC, created_at DESC
			LIMIT ?`, normNet, ont, sRole, self, self, totalLimit*2)
	} else {
		rows, err = rdb.QueryContext(context.Background(), `
			SELECT `+selectAttestationCols+` FROM (
				SELECT `+selectAttestationComputeCols+`,
					ROW_NUMBER() OVER (
						PARTITION BY issuer_lineage
						ORDER BY settled_sats DESC, created_at DESC, attest_hash ASC
					) AS issuer_rn
				FROM reputation_attestations
				WHERE net = ? AND subject_role = ?
			)
			WHERE issuer_pub = ? OR issuer_rn <= 64
			ORDER BY CASE WHEN issuer_pub = ? THEN 0 ELSE 1 END ASC, settled_sats DESC, created_at DESC
			LIMIT ?`, normNet, sRole, self, self, totalLimit*2)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	all, directTrusted, err := scanCandidateComputeRows(rows, self, pinnedPeers)
	if err != nil {
		return nil, err
	}
	return selectTieredAttestations(all, self, directTrusted, totalLimit), nil
}

func scanCandidateComputeRows(
	rows *sql.Rows,
	self string,
	pinnedPeers map[string]bool,
) ([]ReputationAttestationRow, map[string]bool, error) {
	var all []ReputationAttestationRow
	directTrusted := make(map[string]bool)
	for p, ok := range pinnedPeers {
		if ok {
			directTrusted[strings.ToLower(strings.TrimSpace(p))] = true
		}
	}
	for rows.Next() {
		r, sErr := scanAttestationRow(rows)
		if sErr != nil {
			return nil, nil, sErr
		}
		if r.IssuerPub == self && r.CompositeBP > 4000 && r.DispBP >= 4000 {
			directTrusted[r.SubjectPub] = true
			directTrusted[r.SubjectLineage] = true
		}
		all = append(all, r)
	}
	return all, directTrusted, rows.Err()
}

func selectTieredAttestations(
	all []ReputationAttestationRow,
	self string,
	directTrusted map[string]bool,
	totalLimit int,
) []ReputationAttestationRow {
	var tier0, tier1, tier2 []ReputationAttestationRow
	issuerCounts := make(map[string]int, 64)
	for _, r := range all {
		if r.IssuerPub == self {
			tier0 = append(tier0, r)
			continue
		}
		key := r.IssuerLineage
		if key == "" {
			key = r.IssuerPub
		}
		capPerIssuer := 16
		isTier1 := directTrusted[r.IssuerPub] || directTrusted[key]
		if isTier1 {
			capPerIssuer = 64
		}
		if issuerCounts[key] >= capPerIssuer {
			continue
		}
		issuerCounts[key]++
		if isTier1 {
			tier1 = append(tier1, r)
		} else {
			tier2 = append(tier2, r)
		}
	}

	out := make([]ReputationAttestationRow, 0, min(totalLimit, len(tier0)+len(tier1)+len(tier2)))
	out = append(out, tier0...)
	for _, slice := range [][]ReputationAttestationRow{tier1, tier2} {
		for _, r := range slice {
			if len(out) >= totalLimit {
				return out
			}
			out = append(out, r)
		}
	}
	return out
}

// UpsertReputation6D saves or replaces a computed 6D reputation vector for (net, subject_pub, ontology_id, subject_role).
func (d *DB) UpsertReputation6D(r Reputation6DRow) error {
	return d.UpsertReputation6DBatch([]Reputation6DRow{r})
}

// UpsertReputation6DBatch atomically upserts a slice of role-scoped 6D reputation vectors inside ONE SQLite transaction.
func (d *DB) UpsertReputation6DBatch(rows []Reputation6DRow) error {
	if len(rows) == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	tx, err := d.sql.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(context.Background(), `
		INSERT OR REPLACE INTO reputation_6d (
			net, subject_pub, ontology_id, subject_role,
			acc_bp, cons_bp, disp_bp, pred_bp, collab_bp, prov_bp,
			eigentrust_bp, composite_bp, direct_deals, attest_count,
			unique_counterparties, settled_volume_sats, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, r := range rows {
		upd := r.UpdatedAt
		if upd == 0 {
			upd = now
		}
		ont := strings.ToLower(strings.TrimSpace(r.OntologyID))
		if ont == "" {
			ont = "global"
		}
		sRole := NormalizeRepSubjectRole(r.SubjectRole)
		normNet := core.NormalizeNetworkDefault(r.Net)
		if _, err := stmt.ExecContext(context.Background(),
			normNet, strings.ToLower(strings.TrimSpace(r.SubjectPub)), ont, sRole,
			r.AccBP, r.ConsBP, r.DispBP, r.PredBP, r.CollabBP, r.ProvBP,
			r.EigenTrustBP, r.CompositeBP, r.DirectDeals, r.AttestCount,
			r.UniqueCounterparties, r.SettledVolumeSats, upd,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.trustEpoch.Add(1)
	return nil
}

// ReplaceReputation6DForScope atomically replaces all computed reputation_6d rows for
// (net, ontologyID, subjectRole) so decayed, refuted, or removed peers never retain stale scores.
func (d *DB) ReplaceReputation6DForScope(net, ontologyID, subjectRole string, rows []Reputation6DRow) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	normNet := core.NormalizeNetworkDefault(net)
	ont := strings.ToLower(strings.TrimSpace(ontologyID))
	if ont == "" {
		ont = "global"
	}
	sRole := NormalizeRepSubjectRole(subjectRole)
	tx, err := d.sql.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(context.Background(),
		`DELETE FROM reputation_6d WHERE net = ? AND ontology_id = ? AND subject_role = ?`,
		normNet, ont, sRole,
	); err != nil {
		return err
	}
	if len(rows) > 0 {
		stmt, err := tx.PrepareContext(context.Background(), `
			INSERT OR REPLACE INTO reputation_6d (
				net, subject_pub, ontology_id, subject_role,
				acc_bp, cons_bp, disp_bp, pred_bp, collab_bp, prov_bp,
				eigentrust_bp, composite_bp, direct_deals, attest_count,
				unique_counterparties, settled_volume_sats, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		now := time.Now().Unix()
		for _, r := range rows {
			upd := r.UpdatedAt
			if upd == 0 {
				upd = now
			}
			if _, err := stmt.ExecContext(context.Background(),
				normNet, strings.ToLower(strings.TrimSpace(r.SubjectPub)), ont, sRole,
				r.AccBP, r.ConsBP, r.DispBP, r.PredBP, r.CollabBP, r.ProvBP,
				r.EigenTrustBP, r.CompositeBP, r.DirectDeals, r.AttestCount,
				r.UniqueCounterparties, r.SettledVolumeSats, upd,
			); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.trustEpoch.Add(1)
	return nil
}

// PruneReputationStorage compacts raw 64 KiB token blobs on fully-decayed attestations
// (older than maxAgeSec, default 14*60d = 840d where DecayWeightBP == 0) and prunes expired
// deal_outcomes rows to prevent unbounded SQLite bloat.
func (d *DB) PruneReputationStorage(nowUnix, maxAgeSec int64, maxOutcomes int) (int64, error) {
	if nowUnix <= 0 {
		nowUnix = time.Now().Unix()
	}
	if maxAgeSec <= 0 {
		maxAgeSec = 14 * 60 * 86400
	}
	if maxOutcomes <= 0 {
		maxOutcomes = 10_000
	}
	cutoff := nowUnix - maxAgeSec
	d.mu.Lock()
	defer d.mu.Unlock()
	res, err := d.sql.ExecContext(context.Background(),
		`UPDATE reputation_attestations SET token = '' WHERE created_at < ? AND token != ''`, cutoff)
	if err != nil {
		return 0, err
	}
	n1, _ := res.RowsAffected()
	res2, err := d.sql.ExecContext(context.Background(), `
		DELETE FROM deal_outcomes WHERE recorded_at < ? OR deal_id IN (
			SELECT deal_id FROM deal_outcomes ORDER BY recorded_at DESC LIMIT -1 OFFSET ?
		)`, cutoff, maxOutcomes)
	if err != nil {
		return n1, err
	}
	n2, _ := res2.RowsAffected()
	return n1 + n2, nil
}

const selectRep6DCols = `
	net, subject_pub, ontology_id, subject_role,
	acc_bp, cons_bp, disp_bp, pred_bp, collab_bp, prov_bp,
	eigentrust_bp, composite_bp, direct_deals, attest_count,
	unique_counterparties, settled_volume_sats, updated_at`

func scanRep6DRow(s scanner) (Reputation6DRow, error) {
	var r Reputation6DRow
	err := s.Scan(
		&r.Net, &r.SubjectPub, &r.OntologyID, &r.SubjectRole,
		&r.AccBP, &r.ConsBP, &r.DispBP, &r.PredBP, &r.CollabBP, &r.ProvBP,
		&r.EigenTrustBP, &r.CompositeBP, &r.DirectDeals, &r.AttestCount,
		&r.UniqueCounterparties, &r.SettledVolumeSats, &r.UpdatedAt,
	)
	return r, err
}

// GetReputation6DForRole fetches the role-scoped 6D reputation vector for (net, subjectPub, ontologyID, subjectRole).
func (d *DB) GetReputation6DForRole(net, subjectPub, ontologyID, subjectRole string) (Reputation6DRow, error) {
	d.invokeReputationReadHook()
	rdb, unlock := d.rdb()
	defer unlock()
	ont := strings.ToLower(strings.TrimSpace(ontologyID))
	if ont == "" {
		ont = "global"
	}
	sRole := NormalizeRepSubjectRole(subjectRole)
	sub := strings.ToLower(strings.TrimSpace(subjectPub))
	if n := core.NormalizeNetwork(net); n != "" {
		row := rdb.QueryRowContext(context.Background(),
			`SELECT `+selectRep6DCols+` FROM reputation_6d
			 WHERE net = ? AND subject_pub = ? AND ontology_id = ? AND subject_role = ?`,
			n, sub, ont, sRole)
		return scanRep6DRow(row)
	}
	row := rdb.QueryRowContext(context.Background(),
		`SELECT `+selectRep6DCols+` FROM reputation_6d
		 WHERE subject_pub = ? AND ontology_id = ? AND subject_role = ?
		 ORDER BY updated_at DESC LIMIT 1`,
		sub, ont, sRole)
	return scanRep6DRow(row)
}

// GetReputation6D fetches the Seller-role 6D reputation vector for (subjectPub, ontologyID).
// Buyer-role ratings NEVER leak into Seller lookups.
func (d *DB) GetReputation6D(subjectPub, ontologyID string) (Reputation6DRow, error) {
	return d.GetReputation6DForRole("", subjectPub, ontologyID, RepSubjectSeller)
}

// ListReputation6DForRole lists computed role-scoped 6D vectors filtered by net and ontologyID (empty = all).
func (d *DB) ListReputation6DForRole(net, ontologyID, subjectRole string, limit int) ([]Reputation6DRow, error) {
	d.invokeReputationReadHook()
	rdb, unlock := d.rdb()
	defer unlock()
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	ont := strings.ToLower(strings.TrimSpace(ontologyID))
	sRole := NormalizeRepSubjectRole(subjectRole)
	normNet := core.NormalizeNetwork(net)

	var (
		rows *sql.Rows
		err  error
	)
	switch {
	case normNet != "" && ont != "":
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+selectRep6DCols+` FROM reputation_6d
			 WHERE net = ? AND ontology_id = ? AND subject_role = ?
			 ORDER BY composite_bp DESC, eigentrust_bp DESC LIMIT ?`, normNet, ont, sRole, limit)
	case normNet != "":
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+selectRep6DCols+` FROM reputation_6d
			 WHERE net = ? AND subject_role = ?
			 ORDER BY composite_bp DESC, eigentrust_bp DESC LIMIT ?`, normNet, sRole, limit)
	case ont != "":
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+selectRep6DCols+` FROM reputation_6d
			 WHERE ontology_id = ? AND subject_role = ?
			 ORDER BY composite_bp DESC, eigentrust_bp DESC LIMIT ?`, ont, sRole, limit)
	default:
		rows, err = rdb.QueryContext(context.Background(),
			`SELECT `+selectRep6DCols+` FROM reputation_6d
			 WHERE subject_role = ?
			 ORDER BY composite_bp DESC, eigentrust_bp DESC LIMIT ?`, sRole, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reputation6DRow
	for rows.Next() {
		r, sErr := scanRep6DRow(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListReputation6D lists Seller-role computed 6D vectors filtered by ontologyID (empty = all), highest composite first.
func (d *DB) ListReputation6D(ontologyID string, limit int) ([]Reputation6DRow, error) {
	return d.ListReputation6DForRole("", ontologyID, RepSubjectSeller, limit)
}

// SaveIdentityLineage records a verified bfinger KindRotate or borg key rotation transition (ParentPub -> ChildPub),
// resolving RootPub transitively and rejecting cycles.
func (d *DB) SaveIdentityLineage(row IdentityLineageRow) error {
	normNet := core.NormalizeNetworkDefault(row.Net)
	child := strings.ToLower(strings.TrimSpace(row.ChildPub))
	parent := strings.ToLower(strings.TrimSpace(row.ParentPub))
	if child == "" || parent == "" || child == parent {
		return errors.New("store: invalid identity lineage pubkeys")
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	ctx := context.Background()
	root := parent
	var parentRoot string
	if err := d.sql.QueryRowContext(ctx,
		`SELECT root_pub FROM identity_lineage WHERE net = ? AND child_pub = ?`, normNet, parent).Scan(&parentRoot); err == nil && parentRoot != "" {
		root = parentRoot
	}
	if root == child {
		return errors.New("store: cyclic identity lineage rotation rejected")
	}
	now := row.VerifiedAt
	if now == 0 {
		now = time.Now().Unix()
	}
	if _, err := d.sql.ExecContext(ctx, `
		INSERT INTO identity_lineage (net, child_pub, parent_pub, root_pub, handle, bfinger_tx, seq, verified_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(net, child_pub) DO UPDATE SET
			parent_pub  = excluded.parent_pub,
			root_pub    = excluded.root_pub,
			handle      = CASE WHEN excluded.handle != '' THEN excluded.handle ELSE identity_lineage.handle END,
			bfinger_tx  = CASE WHEN excluded.bfinger_tx != '' THEN excluded.bfinger_tx ELSE identity_lineage.bfinger_tx END,
			seq         = excluded.seq,
			verified_at = excluded.verified_at
		WHERE excluded.seq >= identity_lineage.seq`,
		normNet, child, parent, root, strings.ToLower(strings.TrimSpace(row.Handle)),
		strings.ToLower(strings.TrimSpace(row.BfingerTx)), row.Seq, now); err != nil {
		return err
	}
	// Update any downstream descendants that previously pointed at child as root.
	_, _ = d.sql.ExecContext(ctx,
		`UPDATE identity_lineage SET root_pub = ? WHERE net = ? AND root_pub = ?`, root, normNet, child)
	d.trustEpoch.Add(1)
	return nil
}

// ListIdentityLineage returns all verified key rotation links for net.
func (d *DB) ListIdentityLineage(net string) ([]IdentityLineageRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	normNet := core.NormalizeNetworkDefault(net)
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT net, child_pub, parent_pub, root_pub, handle, bfinger_tx, seq, verified_at
		FROM identity_lineage WHERE net = ? ORDER BY seq ASC, verified_at ASC`, normNet)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IdentityLineageRow
	for rows.Next() {
		var r IdentityLineageRow
		if err := rows.Scan(&r.Net, &r.ChildPub, &r.ParentPub, &r.RootPub, &r.Handle, &r.BfingerTx, &r.Seq, &r.VerifiedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveUnilateralCounterProof persists a verified seller delivery proof refuting a unilateral non-delivery claim.
func (d *DB) SaveUnilateralCounterProof(row UnilateralCounterProofRow) error {
	normNet := core.NormalizeNetworkDefault(row.Net)
	if strings.TrimSpace(row.DealID) == "" || strings.TrimSpace(row.ProofToken) == "" {
		return errors.New("store: counterproof missing dealId or proofToken")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := row.VerifiedAt
	if now == 0 {
		now = time.Now().Unix()
	}
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT OR REPLACE INTO unilateral_fault_counterproofs (net, deal_id, seller_pub, proof_token, verified_at)
		VALUES (?, ?, ?, ?, ?)`,
		normNet, strings.TrimSpace(row.DealID), strings.ToLower(strings.TrimSpace(row.SellerPub)), row.ProofToken, now)
	if err == nil {
		d.trustEpoch.Add(1)
	}
	return err
}

// GetUnilateralCounterProof loads one verified seller counter-proof for (net, dealID).
func (d *DB) GetUnilateralCounterProof(net, dealID string) (*UnilateralCounterProofRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	normNet := core.NormalizeNetworkDefault(net)
	var r UnilateralCounterProofRow
	err := rdb.QueryRowContext(context.Background(), `
		SELECT net, deal_id, seller_pub, proof_token, verified_at
		FROM unilateral_fault_counterproofs WHERE net = ? AND deal_id = ?`,
		normNet, strings.TrimSpace(dealID)).Scan(&r.Net, &r.DealID, &r.SellerPub, &r.ProofToken, &r.VerifiedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListUnilateralCounterProofs returns verified seller delivery counter-proofs keyed by deal_id for net.
func (d *DB) ListUnilateralCounterProofs(net string) (map[string]UnilateralCounterProofRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	normNet := core.NormalizeNetworkDefault(net)
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT net, deal_id, seller_pub, proof_token, verified_at
		FROM unilateral_fault_counterproofs WHERE net = ?`, normNet)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]UnilateralCounterProofRow)
	for rows.Next() {
		var r UnilateralCounterProofRow
		if err := rows.Scan(&r.Net, &r.DealID, &r.SellerPub, &r.ProofToken, &r.VerifiedAt); err != nil {
			return nil, err
		}
		out[r.DealID] = r
	}
	return out, rows.Err()
}

// GetDealOutcome loads the recorded downstream task outcome for a specific deal_id, if any.
func (d *DB) GetDealOutcome(dealID string) (DealOutcomeRow, bool, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	id := strings.TrimSpace(dealID)
	if id == "" {
		return DealOutcomeRow{}, false, nil
	}
	var r DealOutcomeRow
	err := rdb.QueryRowContext(context.Background(), `
		SELECT deal_id, subject_pub, ontology_id, exit_code, note, recorded_at
		FROM deal_outcomes WHERE deal_id = ?`, id,
	).Scan(&r.DealID, &r.SubjectPub, &r.OntologyID, &r.ExitCode, &r.Note, &r.RecordedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DealOutcomeRow{}, false, nil
	}
	if err != nil {
		return DealOutcomeRow{}, false, err
	}
	return r, true, nil
}

// RecordDealOutcome records a downstream task outcome linked to a deal.
func (d *DB) RecordDealOutcome(row DealOutcomeRow) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if row.RecordedAt == 0 {
		row.RecordedAt = time.Now().Unix()
	}
	_, err := d.sql.ExecContext(context.Background(), `
		INSERT OR REPLACE INTO deal_outcomes (deal_id, subject_pub, ontology_id, exit_code, note, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		row.DealID, strings.ToLower(strings.TrimSpace(row.SubjectPub)),
		strings.ToLower(strings.TrimSpace(row.OntologyID)), row.ExitCode, row.Note, row.RecordedAt,
	)
	return err
}

// ListDealOutcomes returns recent deal outcome records newest first.
func (d *DB) ListDealOutcomes(limit int) ([]DealOutcomeRow, error) {
	rdb, unlock := d.rdb()
	defer unlock()
	if limit <= 0 {
		limit = 50
	}
	rows, err := rdb.QueryContext(context.Background(), `
		SELECT deal_id, subject_pub, ontology_id, exit_code, note, recorded_at
		FROM deal_outcomes ORDER BY recorded_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DealOutcomeRow
	for rows.Next() {
		var r DealOutcomeRow
		if err := rows.Scan(&r.DealID, &r.SubjectPub, &r.OntologyID, &r.ExitCode, &r.Note, &r.RecordedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
