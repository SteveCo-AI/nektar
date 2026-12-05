package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/sandbox"
)

// PublishSkillToolInput drives `publishBox` across MCP, REST `/v1/tools/publishBox`, and `nektar box publish`.
type PublishSkillToolInput struct {
	Memory                 string   `json:"memory,omitempty"`
	Shard                  string   `json:"shard,omitempty"`
	Name                   string   `json:"name,omitempty"`
	Version                string   `json:"version,omitempty"`
	Description            string   `json:"description,omitempty"`
	WasmPath               string   `json:"wasmPath,omitempty"`
	WasmBase64             string   `json:"wasmBase64,omitempty"`
	Demo                   bool     `json:"demo,omitempty"`
	PriceSats              uint64   `json:"priceSats"`
	ZeroConfMaxSats        uint64   `json:"zeroConfMaxSats,omitempty"`
	TextMode               bool     `json:"text,omitempty"`
	InputRegex             string          `json:"inputRegex,omitempty"`
	OutputRegex            string          `json:"outputRegex,omitempty"`
	InputSchema            json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema           json.RawMessage `json:"outputSchema,omitempty"`
	MaxInputBytes          uint32          `json:"maxInputBytes,omitempty"`
	MaxOutputBytes         uint32          `json:"maxOutputBytes,omitempty"`
	ExecutionMode          string          `json:"executionMode,omitempty"` // hosted | tee-only | both
	AllowedMeasurementsHex []string        `json:"allowedMeasurementsHex,omitempty"`
	Domains                []string        `json:"domains,omitempty"`
}

// FlexJSONInput accepts either a JSON string ("{\"age\":42}") or a raw JSON object/array/primitive
// ({"age":42}) when unmarshaled from MCP / REST callers, preventing cold-agent type mismatch failures.
type FlexJSONInput string

// UnmarshalJSON decodes either a quoted string or any raw JSON value into FlexJSONInput.
func (f *FlexJSONInput) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err == nil {
			*f = FlexJSONInput(s)
			return nil
		}
	}
	*f = FlexJSONInput(trimmed)
	return nil
}

// CallSkillToolInput drives `callBox` across MCP, REST `/v1/tools/callBox`, and `nektar box call`.
type CallSkillToolInput struct {
	SellerURL   string        `json:"sellerUrl,omitempty" jsonschema:"Seller or Hub catalog origin URL (e.g. https://seller.example.com)"`
	Box         string        `json:"box,omitempty" jsonschema:"Published WASM Box name"`
	Skill       string        `json:"skill,omitempty" jsonschema:"Legacy alias for box"`
	Version     string        `json:"version,omitempty" jsonschema:"Optional pinned Box semver"`
	CommitHash  string        `json:"commitHash,omitempty" jsonschema:"Optional pinned Git-DAG commitHash"`
	Input       FlexJSONInput `json:"input,omitempty" jsonschema:"JSON object or string payload passed to the Box stdin"`
	InputBase64 string        `json:"inputBase64,omitempty" jsonschema:"Optional base64-encoded binary stdin payload"`
	MaxSats     uint64        `json:"maxSats,omitempty" jsonschema:"Maximum satoshis willing to pay for this call (default 100)"`
	Domains     []string      `json:"domains,omitempty" jsonschema:"Optional discovery domains"`
	HubHosts    []string      `json:"hubHosts,omitempty" jsonschema:"Optional Hub URLs for discovery/NAT relay"`
}

// ExecPublishSkill encrypts and publishes a Buyer-TEE Pay-Per-Call WASM skill in 1 call.
func (tb *Toolbox) ExecPublishSkill(ctx context.Context, in PublishSkillToolInput) (*memory.PublishedSkillEntry, error) {
	if tb == nil || tb.mem == nil {
		return nil, errors.New("server: memory service unavailable")
	}
	cc := CallerContextFor(ctx, policy.Principal{})
	if cc.FromHTTP && !cc.IsOperator {
		return nil, errors.New("operator token required to publish encrypted TEE skills")
	}

	wasmBytes, name, desc, err := resolvePublishWasmBytes(in, !cc.FromHTTP || cc.IsOperator)
	if err != nil {
		return nil, err
	}
	allowed := in.AllowedMeasurementsHex
	execMode := strings.ToLower(strings.TrimSpace(in.ExecutionMode))
	if len(allowed) == 0 && execMode != sandbox.ExecutionModeHosted {
		if prov := tb.mem.TEEProvider(); prov != nil && prov.Available() {
			var zeroRD [64]byte
			if _, measHex, qErr := prov.GetRawQuote(zeroRD); qErr == nil && measHex != "" {
				allowed = []string{measHex}
			}
		}
	}
	ioFormat := ""
	if in.TextMode {
		ioFormat = sandbox.IOFormatUTF8Text
	}
	bboxOffice := ""
	bboxPub := ""
	if tb.broker != nil {
		bboxOffice = tb.broker.PrimaryBboxOffice()
		bboxPub = tb.broker.PubHex()
	} else if tb.mkt != nil {
		bboxPub = tb.mkt.SalePubHex()
	}

	outSchema := in.OutputSchema
	if in.Demo && len(outSchema) == 0 {
		outSchema = json.RawMessage(`{"type":"object","required":["ok","decision","engine","inputBytes"],"properties":{"ok":{"type":"boolean"},"decision":{"type":"string"},"engine":{"type":"string"},"inputBytes":{"type":"integer","minimum":0}}}`)
	}

	targetMem := strings.TrimSpace(in.Memory)
	if targetMem == "" {
		targetMem = strings.TrimSpace(in.Shard)
	}
	entry, err := tb.mem.PublishTEESkill(ctx, memory.PublishTEESkillInput{
		Shard:                  targetMem,
		Name:                   name,
		Version:                in.Version,
		Description:            desc,
		WasmBytes:              wasmBytes,
		IOFormat:               ioFormat,
		MaxInputBytes:          in.MaxInputBytes,
		MaxOutputBytes:         in.MaxOutputBytes,
		InputRegex:             in.InputRegex,
		OutputRegex:            in.OutputRegex,
		InputSchema:            in.InputSchema,
		OutputSchema:           outSchema,
		CallPriceSats:          in.PriceSats,
		ZeroConfMaxSats:        in.ZeroConfMaxSats,
		SellerBboxPubHex:       bboxPub,
		SellerBboxOffice:       bboxOffice,
		ExecutionMode:          execMode,
		AllowedMeasurementsHex: allowed,
		Domains:                normalizeCapsuleDomains(in.Domains, ""),
	})
	if err != nil {
		return nil, err
	}
	if tb.broker != nil {
		if bErr := tb.broker.PublishBoxAd(ctx, *entry); bErr != nil {
			log.Printf("server: PublishBoxAd(%s) warning: %v", entry.Name, bErr)
		}
		_, _ = tb.broker.AnnounceSelf(ctx)
	}
	return entry, nil
}

func resolvePublishWasmBytes(in PublishSkillToolInput, allowLocalFile bool) ([]byte, string, string, error) {
	name := strings.TrimSpace(in.Name)
	desc := strings.TrimSpace(in.Description)
	switch {
	case in.Demo:
		if name == "" {
			name = sandbox.DemoSkillDefaultName
		}
		if desc == "" {
			desc = sandbox.DemoSkillDefaultDescription
		}
		return sandbox.DemoDecisionSkillWasm(), name, desc, nil
	case strings.TrimSpace(in.WasmBase64) != "":
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.WasmBase64))
		if err != nil {
			return nil, "", "", fmt.Errorf("invalid wasmBase64: %w", err)
		}
		return raw, name, desc, nil
	case strings.TrimSpace(in.WasmPath) != "":
		if !allowLocalFile {
			return nil, "", "", errors.New("wasmPath requires local/operator execution; pass wasmBase64 instead")
		}
		raw, err := os.ReadFile(strings.TrimSpace(in.WasmPath))
		if err != nil {
			return nil, "", "", err
		}
		return raw, name, desc, nil
	default:
		return nil, "", "", errors.New("specify wasmBase64, wasmPath, or demo:true")
	}
}

// ExecCallSkill invokes an encrypted Pay-Per-Call WASM skill inside this Buyer's AMD SEV-SNP enclave.
func (tb *Toolbox) ExecCallSkill(ctx context.Context, in CallSkillToolInput) (*market.CallTEESkillResult, error) {
	if tb == nil || tb.broker == nil {
		return nil, errors.New("server: market broker required for callSkill")
	}
	var payload []byte
	if strings.TrimSpace(in.InputBase64) != "" {
		dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(in.InputBase64))
		if err != nil {
			return nil, fmt.Errorf("invalid inputBase64: %w", err)
		}
		payload = dec
	} else {
		payload = []byte(in.Input)
	}
	targetBox := strings.TrimSpace(in.Box)
	if targetBox == "" {
		targetBox = strings.TrimSpace(in.Skill)
	}
	return tb.broker.CallTEESkill(ctx, market.CallTEESkillRequest{
		SellerURL:  in.SellerURL,
		Skill:      targetBox,
		Version:    in.Version,
		CommitHash: in.CommitHash,
		Input:      payload,
		MaxSats:    in.MaxSats,
		Domains:    in.Domains,
		HubHosts:   in.HubHosts,
	})
}
