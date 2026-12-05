package sandbox

import (
	"encoding/json"
	"testing"
)

func FuzzJSONSchemaDefinitionAndValidation(f *testing.F) {
	f.Add(`{"type":"object","required":["age"],"properties":{"age":{"type":"integer","minimum":0,"maximum":150}}}`, `{"age":42}`)
	f.Add(`{"type":"array","items":{"type":"string","minLength":1,"maxLength":16}}`, `["a","bc"]`)
	f.Add(`{"type":"object","additionalProperties":false}`, `{"extra":true}`)
	f.Fuzz(func(t *testing.T, schemaJSON, payloadJSON string) {
		if len(schemaJSON) > 4096 || len(payloadJSON) > 4096 {
			return
		}
		rawSchema := json.RawMessage(schemaJSON)
		if err := ValidateJSONSchemaDefinition(rawSchema); err == nil {
			_ = ValidateAgainstJSONSchema(rawSchema, []byte(payloadJSON))
		}
	})
}

func FuzzVerifyExecutionReceipt(f *testing.F) {
	f.Add("nektarx1.invalid")
	f.Add("")
	f.Fuzz(func(t *testing.T, token string) {
		if len(token) > 8192 {
			return
		}
		_, _ = VerifyExecutionReceipt(token)
	})
}
