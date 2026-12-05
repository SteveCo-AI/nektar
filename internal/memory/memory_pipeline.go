package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/sandbox"
)

// PipelineBoxExecOutput is the verified output returned by a local or remote WASM Box step.
type PipelineBoxExecOutput struct {
	SkillName         string
	WasmSHA256        string
	ManifestSHA256    string
	InputJSON         []byte
	OutputJSON        []byte
	ReceiptToken      string
	ExecutorPubHex    string
	PaymentTxID       string
	PaidSats          uint64
	TEEMeasurementHex string
}

// PipelineBoxExecutor executes one WASM Box step (local RunBox or remote pay-per-call CallBox).
type PipelineBoxExecutor func(ctx context.Context, boxName string, inputJSON []byte, inputMemoryRoot string, inputLeaves []string) (*PipelineBoxExecOutput, error)

// PipelineInput defines a declarative composable pipeline: Recall -> WASM Box -> GroundedAnswer.
type PipelineInput struct {
	Query                string         `json:"query"`
	Shard                string         `json:"shard,omitempty"` // omit to recall across all readable memories
	RecallLimit          int            `json:"recallLimit,omitempty"`
	BoxName              string         `json:"boxName"`
	BoxInputExtra        map[string]any `json:"boxInputExtra,omitempty"`
	AnswerTemplate       string         `json:"answerTemplate,omitempty"`
	AllowUnanchoredDraft bool           `json:"allowUnanchoredDraft,omitempty"`
	AutoAnchor           bool           `json:"autoAnchor,omitempty"`
}

// PipelineResult binds recalled memories, the verified WASM Box execution (`nektarx1.*`),
// and the composite signed GroundedAnswer receipt (`nektarr1.*`).
type PipelineResult struct {
	Recalled        []RecalledFragment                 `json:"recalled"`
	InputMemoryRoot string                             `json:"inputMemoryRoot"`
	BoxOutput       json.RawMessage                    `json:"boxOutput"`
	BoxReceiptToken string                             `json:"boxReceiptToken"`
	BoxExecution    reasoning.BoxExecutionAttestation  `json:"boxExecution"`
	Grounded        *GroundedAnswerResult              `json:"grounded"`
	Answer          string                             `json:"answer"`
	ReceiptToken    string                             `json:"receiptToken"`
	VerifyURL       string                             `json:"verifyUrl"`
	Footer          string                             `json:"footer"`
}

// ComputeInputMemoryRoot computes a deterministic Merkle root committing to the exact recalled
// `(Shard, Seq, Leaf, HDP)` fragments fed into a WASM Box pipeline step.
func ComputeInputMemoryRoot(items []RecalledFragment) string {
	if len(items) == 0 {
		return ""
	}
	leaves := make([][]byte, len(items))
	for i, it := range items {
		h := sha256.New()
		_, _ = h.Write([]byte("nektar/pipeline-input/v1"))
		_, _ = h.Write([]byte(it.Shard))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(fmt.Sprintf("%d", it.Seq)))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(it.Leaf))))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(it.HDP))))
		sum := h.Sum(nil)
		leaves[i] = sum
	}
	root, err := core.MerkleRoot(leaves)
	if err != nil || len(root) == 0 {
		return ""
	}
	return core.ToHex(root)
}

// RunPipeline executes a cryptographically chained Memory -> WASM Box -> GroundedAnswer pipeline
// producing a single composite `nektarr1.*` receipt whose `BoxExecutions` bind both `nektarx1.*`
// and the recalled `InputMemoryRoot`.
func (s *Service) RunPipeline(ctx context.Context, in PipelineInput, execFn PipelineBoxExecutor) (*PipelineResult, error) {
	if s == nil {
		return nil, errors.New("memory: nil service")
	}
	if strings.TrimSpace(in.Query) == "" {
		return nil, errors.New("memory: pipeline query is required")
	}
	if strings.TrimSpace(in.BoxName) == "" {
		return nil, errors.New("memory: pipeline boxName is required")
	}
	if execFn == nil {
		return nil, errors.New("memory: pipeline box executor is required")
	}
	limit := in.RecallLimit
	if limit <= 0 {
		limit = 5
	}

	var recalled []RecalledFragment
	var err error
	if strings.TrimSpace(in.Shard) != "" {
		recalled, err = s.Recall(ctx, RecallInput{
			Shard:                in.Shard,
			Query:                in.Query,
			Limit:                limit,
			AllowUnanchoredDraft: in.AllowUnanchoredDraft,
		})
	} else {
		_, recalled, err = s.RecallAllShards(ctx, RecallInput{
			Query:                in.Query,
			Limit:                limit,
			AllowUnanchoredDraft: in.AllowUnanchoredDraft,
		})
	}
	if err != nil {
		return nil, fmt.Errorf("pipeline recall: %w", err)
	}
	if len(recalled) == 0 {
		return nil, errors.New("pipeline: no grounded memory fragments matched query")
	}

	inputMemoryRoot := ComputeInputMemoryRoot(recalled)
	inputRefs := make([]reasoning.FragmentRef, 0, len(recalled))
	inputLeaves := make([]string, 0, len(recalled))
	fragSummaries := make([]map[string]any, 0, len(recalled))
	for _, it := range recalled {
		inputRefs = append(inputRefs, reasoning.FragmentRef{Shard: it.Shard, Seq: it.Seq})
		if it.Leaf != "" {
			inputLeaves = append(inputLeaves, it.Leaf)
		}
		fragSummaries = append(fragSummaries, map[string]any{
			"shard": it.Shard,
			"seq":   it.Seq,
			"text":  it.Text,
			"leaf":  it.Leaf,
			"hdp":   it.HDP,
		})
	}

	// Build canonical deterministic JSON input for the Box (extra fields top-level so strict schema Boxes validate cleanly).
	boxInputMap := make(map[string]any, len(in.BoxInputExtra)+3)
	for k, v := range in.BoxInputExtra {
		boxInputMap[k] = v
	}
	if _, hasQuery := boxInputMap["query"]; !hasQuery {
		boxInputMap["query"] = in.Query
	}
	if _, hasMemRoot := boxInputMap["inputMemoryRoot"]; !hasMemRoot {
		boxInputMap["inputMemoryRoot"] = inputMemoryRoot
	}
	if _, hasFrags := boxInputMap["fragments"]; !hasFrags {
		boxInputMap["fragments"] = fragSummaries
	}
	canonInput, err := core.CanonicalJSON(boxInputMap)
	if err != nil {
		return nil, fmt.Errorf("pipeline: canonical box input: %w", err)
	}

	boxRes, err := execFn(ctx, strings.TrimSpace(in.BoxName), canonInput, inputMemoryRoot, inputLeaves)
	if err != nil {
		return nil, fmt.Errorf("pipeline box %q: %w", in.BoxName, err)
	}
	if boxRes == nil || strings.TrimSpace(boxRes.ReceiptToken) == "" {
		return nil, errors.New("pipeline: box execution did not return a signed nektarx1 receipt")
	}

	netName := ""
	if s.port != nil {
		netName = s.port.Network()
	}
	verifiedBox, err := sandbox.VerifyExecutionReceiptForNetwork(boxRes.ReceiptToken, netName)
	if err != nil {
		return nil, fmt.Errorf("pipeline: verify box receipt: %w", err)
	}
	if len(boxRes.InputJSON) > 0 {
		inHash := sha256.Sum256(boxRes.InputJSON)
		if !strings.EqualFold(hex.EncodeToString(inHash[:]), verifiedBox.InputSHA256) {
			return nil, errors.New("pipeline: box receipt inputSha256 mismatch")
		}
	}
	if len(boxRes.OutputJSON) > 0 {
		outHash := sha256.Sum256(boxRes.OutputJSON)
		if !strings.EqualFold(hex.EncodeToString(outHash[:]), verifiedBox.OutputSHA256) {
			return nil, errors.New("pipeline: box receipt outputSha256 mismatch")
		}
	}

	att := reasoning.BoxExecutionAttestation{
		BoxReceiptToken:   boxRes.ReceiptToken,
		SkillName:         verifiedBox.SkillName,
		WasmSHA256:        verifiedBox.WasmSHA256,
		ManifestSHA256:    verifiedBox.ManifestSHA256,
		InputSHA256:       verifiedBox.InputSHA256,
		OutputSHA256:      verifiedBox.OutputSHA256,
		InputFragmentRefs: inputRefs,
		InputMemoryRoot:   inputMemoryRoot,
		ExecutorPubHex:    verifiedBox.ExecutorPubHex,
		PaymentTxID:       verifiedBox.PaymentTxID,
		PaidSats:          verifiedBox.PaidSats,
		TEEMeasurementHex: verifiedBox.TEEMeasurementHex,
	}
	if att.PaymentTxID == "" {
		att.PaymentTxID = boxRes.PaymentTxID
	}
	if att.PaidSats == 0 {
		att.PaidSats = boxRes.PaidSats
	}

	// Ground claims citing the recalled memory facts alongside the verified Box output.
	claims := make([]reasoning.Claim, 0, len(recalled))
	for _, it := range recalled {
		qText := strings.TrimSpace(it.Text)
		if len(qText) > 220 {
			qText = qText[:220]
		}
		claims = append(claims, reasoning.Claim{
			Text:   qText,
			Cites:  []reasoning.FragmentRef{{Shard: it.Shard, Seq: it.Seq}},
			Quotes: []reasoning.QuoteCite{{Shard: it.Shard, Seq: it.Seq, Quote: qText}},
		})
	}
	ga, err := s.GroundedAnswer(ctx, GroundedAnswerInput{
		Claims:               claims,
		AllowUnanchoredDraft: in.AllowUnanchoredDraft,
		AutoAnchor:           in.AutoAnchor,
		BoxExecutions:        []reasoning.BoxExecutionAttestation{att},
	})
	if err != nil {
		return nil, fmt.Errorf("pipeline groundedAnswer: %w", err)
	}
	if ga.Ungrounded || ga.ReceiptToken == "" {
		return nil, fmt.Errorf("pipeline: failed to ground pipeline answer: %s", ga.UngroundedReason)
	}

	return &PipelineResult{
		Recalled:        recalled,
		InputMemoryRoot: inputMemoryRoot,
		BoxOutput:       json.RawMessage(boxRes.OutputJSON),
		BoxReceiptToken: boxRes.ReceiptToken,
		BoxExecution:    att,
		Grounded:        ga,
		Answer:          ga.Answer,
		ReceiptToken:    ga.ReceiptToken,
		VerifyURL:       ga.VerifyURL,
		Footer:          ga.Footer,
	}, nil
}

// verifyReceiptBoxExecutions offline-verifies every attached `nektarx1.*` BoxExecutionAttestation
// on a composite `nektarr1.*` receipt.
func (s *Service) verifyReceiptBoxExecutions(rcp *reasoning.Receipt, out *ReceiptVerification) bool {
	if rcp == nil || len(rcp.BoxExecutions) == 0 {
		return true
	}
	netName := ""
	if s != nil && s.port != nil {
		netName = s.port.Network()
	}
	for i, bx := range rcp.BoxExecutions {
		ver, err := sandbox.VerifyExecutionReceiptForNetwork(bx.BoxReceiptToken, netName)
		if err != nil {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("composite box execution #%d failed verification: %v", i+1, err)
			return false
		}
		if !strings.EqualFold(ver.WasmSHA256, bx.WasmSHA256) ||
			!strings.EqualFold(ver.InputSHA256, bx.InputSHA256) ||
			!strings.EqualFold(ver.OutputSHA256, bx.OutputSHA256) ||
			!strings.EqualFold(ver.ExecutorPubHex, bx.ExecutorPubHex) {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("composite box execution #%d metadata does not match signed nektarx1 receipt", i+1)
			return false
		}
		if ver.InputMemoryRoot != "" && bx.InputMemoryRoot != "" && !strings.EqualFold(ver.InputMemoryRoot, bx.InputMemoryRoot) {
			out.Verdict = "red"
			out.OK = false
			out.Reason = fmt.Sprintf("composite box execution #%d inputMemoryRoot mismatch", i+1)
			return false
		}
		out.BoxExecutionsVerified++
	}
	return true
}
