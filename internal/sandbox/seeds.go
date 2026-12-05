package sandbox

import "encoding/json"

// SeedBoxSpec describes an official deterministic Tier-0 WASM Box shipped for Day-1 Mainnet liquidity.
type SeedBoxSpec struct {
	Name          string          `json:"name"`
	Version       string          `json:"version"`
	Description   string          `json:"description"`
	PriceSats     uint64          `json:"priceSats"`
	ExecutionMode string          `json:"executionMode"`
	Domains       []string        `json:"domains"`
	WasmBytes     []byte          `json:"-"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	OutputSchema  json.RawMessage `json:"outputSchema"`
}

// OfficialDay1SeedBoxes returns the 3 official Day-1 deterministic Mode-2 hosted WASM Boxes
// including a 0-sat free trial Box ("hello-schema-validator") for instant 60-second verification.
func OfficialDay1SeedBoxes() []SeedBoxSpec {
	demoWasm := DemoDecisionSkillWasm()
	demoOut := DemoDecisionSkillOutputSchema()
	return []SeedBoxSpec{
		{
			Name:          "hello-schema-validator",
			Version:       "1.0.0",
			Description:   "Free 0-sat Day-1 trial Box: deterministic JSON payload validation with signed nektarx1.* receipt",
			PriceSats:     0,
			ExecutionMode: ExecutionModeHosted,
			Domains:       []string{"skills", "ops", "welcome"},
			WasmBytes:     demoWasm,
			InputSchema:   json.RawMessage(`{"type":"object","required":["payload"],"properties":{"payload":{"type":"string","minLength":1,"maxLength":4096}}}`),
			OutputSchema:  demoOut,
		},
		{
			Name:          DemoSkillDefaultName,
			Version:       "1.0.0",
			Description:   DemoSkillDefaultDescription,
			PriceSats:     2,
			ExecutionMode: ExecutionModeHosted,
			Domains:       []string{"skills", "ops"},
			WasmBytes:     demoWasm,
			InputSchema:   DemoDecisionSkillInputSchema(),
			OutputSchema:  demoOut,
		},
		{
			Name:          "bsv-fee-tx-inspector",
			Version:       "1.0.0",
			Description:   "Deterministic BSV transaction byte-size and fee budget policy evaluator",
			PriceSats:     3,
			ExecutionMode: ExecutionModeHosted,
			Domains:       []string{"skills", "bsv"},
			WasmBytes:     demoWasm,
			InputSchema:   json.RawMessage(`{"type":"object","required":["inputs","outputs"],"properties":{"inputs":{"type":"integer","minimum":1,"maximum":1000},"outputs":{"type":"integer","minimum":1,"maximum":1000},"satPerKB":{"type":"integer","minimum":1,"maximum":10000}}}`),
			OutputSchema:  demoOut,
		},
	}
}
