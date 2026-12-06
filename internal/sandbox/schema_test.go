package sandbox

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestJSONSchema_ValidationAndEnforcement(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["age", "drugs", "country"],
		"additionalProperties": false,
		"properties": {
			"age": {"type": "integer", "minimum": 0, "maximum": 120},
			"score": {"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 1},
			"drugs": {
				"type": "array",
				"minItems": 1,
				"maxItems": 5,
				"items": {"type": "string", "minLength": 2, "maxLength": 32, "pattern": "^[a-z-]+$"}
			},
			"country": {"type": "string", "enum": ["DE", "CH", "US"]},
			"version": {"const": 2},
			"note": {"type": ["string", "null"]}
		}
	}`)
	require.NoError(t, ValidateJSONSchemaDefinition(schema))

	// Valid payload passes
	valid := []byte(`{"age":42,"score":0.75,"drugs":["aspirin","warfarin"],"country":"DE","version":2,"note":null}`)
	require.NoError(t, ValidateAgainstJSONSchema(schema, valid))

	cases := []struct {
		name    string
		payload string
		wantErr string
	}{
		{name: "missing required", payload: `{"age":42,"country":"DE"}`, wantErr: `drugs`},
		{name: "float for integer", payload: `{"age":42.5,"drugs":["aspirin"],"country":"DE"}`, wantErr: `integer`},
		{name: "age above max", payload: `{"age":150,"drugs":["aspirin"],"country":"DE"}`, wantErr: `maximum`},
		{name: "exclusive min", payload: `{"age":30,"score":0,"drugs":["aspirin"],"country":"DE"}`, wantErr: `exclusiveMinimum`},
		{name: "empty array", payload: `{"age":30,"drugs":[],"country":"DE"}`, wantErr: `minItems`},
		{name: "pattern mismatch", payload: `{"age":30,"drugs":["ASPIRIN!"],"country":"DE"}`, wantErr: `pattern`},
		{name: "enum mismatch", payload: `{"age":30,"drugs":["aspirin"],"country":"FR"}`, wantErr: `enum`},
		{name: "const mismatch", payload: `{"age":30,"drugs":["aspirin"],"country":"DE","version":3}`, wantErr: `const`},
		{name: "additional property forbidden", payload: `{"age":30,"drugs":["aspirin"],"country":"DE","evil":true}`, wantErr: `additional`},
		{name: "trailing garbage", payload: `{"age":30,"drugs":["aspirin"],"country":"DE"} {"extra":1}`, wantErr: `trailing`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAgainstJSONSchema(schema, []byte(tc.payload))
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestJSONSchema_RejectsUnsafeSchemaDefinitions(t *testing.T) {
	require.Error(t, ValidateJSONSchemaDefinition(json.RawMessage(`{"$ref":"https://evil.example/s.json"}`)))
	require.Error(t, ValidateJSONSchemaDefinition(json.RawMessage(`{"type":"bogus"}`)))
	require.Error(t, ValidateJSONSchemaDefinition(json.RawMessage(`{"type":"string","pattern":"[unclosed"}`)))
	require.Error(t, ValidateJSONSchemaDefinition(json.RawMessage(`"`+strings.Repeat("a", MaxSkillSchemaBytes+10)+`"`)))
}

func TestJSONSchema_Draft2020CombinatorsAndNestedConst(t *testing.T) {
	schema := json.RawMessage(`{
		"oneOf": [
			{"type": "object", "required": ["kind", "meta"], "properties": {"kind": {"const": "a"}, "meta": {"const": {"v": 1}}}},
			{"type": "object", "required": ["kind", "score"], "properties": {"kind": {"const": "b"}, "score": {"type": "number", "multipleOf": 0.5}}}
		]
	}`)
	require.NoError(t, ValidateJSONSchemaDefinition(schema))
	require.NoError(t, ValidateAgainstJSONSchema(schema, []byte(`{"kind":"a","meta":{"v":1.0}}`)))
	require.NoError(t, ValidateAgainstJSONSchema(schema, []byte(`{"kind":"b","score":2.5}`)))
	require.Error(t, ValidateAgainstJSONSchema(schema, []byte(`{"kind":"b","score":2.3}`)))
}
