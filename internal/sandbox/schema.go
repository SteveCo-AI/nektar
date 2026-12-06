package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	// MaxSkillSchemaBytes caps a single InputSchema or OutputSchema definition at 32 KiB.
	MaxSkillSchemaBytes = 32 << 10
	// MaxSkillSchemaDepth caps recursive schema/payload nesting depth to prevent stack exhaustion.
	MaxSkillSchemaDepth = 16
	// MaxDefaultObjectKeys caps object property fan-out per JSON object before heap materialization.
	MaxDefaultObjectKeys = 512
	// MaxDefaultArrayItems caps array element fan-out per JSON array before heap materialization.
	MaxDefaultArrayItems = 4096
)

var (
	compiledPatternCache, _ = lru.New[string, *regexp.Regexp](512)
	resolvedSchemaCache, _  = lru.New[[32]byte, *jsonschema.Resolved](256)
)

func cachedCompileRE2(pat string) (*regexp.Regexp, error) {
	if re, ok := compiledPatternCache.Get(pat); ok {
		return re, nil
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, err
	}
	compiledPatternCache.Add(pat, re)
	return re, nil
}

// scanJSONBounds validates nesting depth (<= MaxSkillSchemaDepth), object key count (<= MaxDefaultObjectKeys),
// and array element count (<= MaxDefaultArrayItems) in a streaming O(N) token pass BEFORE Decode allocates AST maps/slices.
func scanJSONBounds(payload []byte) error {
	type frame struct {
		isArray   bool
		expectKey bool
		count     int
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	stack := make([]frame, 0, MaxSkillSchemaDepth+1)
	sawRoot := false

	pushContainer := func(isArray bool) error {
		if len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.isArray {
				top.count++
				if top.count > MaxDefaultArrayItems {
					return fmt.Errorf("json array exceeds %d-item safety cap", MaxDefaultArrayItems)
				}
			} else {
				top.expectKey = true
			}
		}
		if len(stack)+1 > MaxSkillSchemaDepth {
			return fmt.Errorf("json nesting depth exceeds %d", MaxSkillSchemaDepth)
		}
		stack = append(stack, frame{isArray: isArray, expectKey: !isArray})
		return nil
	}

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("invalid json payload: %w", err)
		}
		if len(stack) == 0 && sawRoot {
			return errors.New("unexpected trailing tokens after JSON value")
		}
		if d, isDelim := tok.(json.Delim); isDelim {
			switch d {
			case '{':
				if err := pushContainer(false); err != nil {
					return err
				}
			case '[':
				if err := pushContainer(true); err != nil {
					return err
				}
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				if len(stack) == 0 {
					sawRoot = true
				}
			}
			continue
		}
		if len(stack) == 0 {
			sawRoot = true
			continue
		}
		top := &stack[len(stack)-1]
		switch {
		case top.isArray:
			top.count++
			if top.count > MaxDefaultArrayItems {
				return fmt.Errorf("json array exceeds %d-item safety cap", MaxDefaultArrayItems)
			}
		case top.expectKey:
			top.count++
			if top.count > MaxDefaultObjectKeys {
				return fmt.Errorf("json object exceeds %d-property safety cap", MaxDefaultObjectKeys)
			}
			top.expectKey = false
		default:
			top.expectKey = true
		}
	}
	return nil
}

// ValidateJSONSchemaDefinition checks that a skill's declarative JSON Schema is well-formed,
// bounded in size and depth, free of remote/local `$ref` lookups, uses only valid linear-time RE2 patterns,
// and compiles cleanly under google/jsonschema-go (Draft 2020-12 / Draft 7).
func ValidateJSONSchemaDefinition(raw json.RawMessage) error {
	_, err := compileSchemaCached(raw)
	return err
}

// ValidateAgainstJSONSchema validates a JSON payload against a compiled declarative JSON Schema
// using streaming pre-decode DoS bounds and google/jsonschema-go (Draft 2020-12, linear-time RE2).
func ValidateAgainstJSONSchema(schemaRaw json.RawMessage, payload []byte) error {
	trimmedSchema := bytes.TrimSpace(schemaRaw)
	if len(trimmedSchema) == 0 || bytes.Equal(trimmedSchema, []byte("null")) {
		return nil
	}
	if err := scanJSONBounds(payload); err != nil {
		return err
	}
	resolved, err := compileSchemaCached(trimmedSchema)
	if err != nil {
		return fmt.Errorf("invalid json schema: %w", err)
	}
	var val any
	pDec := json.NewDecoder(bytes.NewReader(payload))
	if err := pDec.Decode(&val); err != nil {
		return fmt.Errorf("invalid json payload: %w", err)
	}
	var trailing any
	if err := pDec.Decode(&trailing); err == nil {
		return errors.New("unexpected trailing tokens after JSON value")
	}
	return resolved.Validate(val)
}

func compileSchemaCached(raw json.RawMessage) (*jsonschema.Resolved, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	key := sha256.Sum256(trimmed)
	if cached, ok := resolvedSchemaCache.Get(key); ok {
		return cached, nil
	}
	if len(trimmed) > MaxSkillSchemaBytes {
		return nil, fmt.Errorf("sandbox: json schema size %d exceeds %d bytes", len(trimmed), MaxSkillSchemaBytes)
	}
	if bytes.IndexByte(trimmed, 0) >= 0 || !utf8.Valid(trimmed) {
		return nil, errors.New("sandbox: json schema must be valid UTF-8 without NUL bytes")
	}
	if err := scanJSONBounds(trimmed); err != nil {
		return nil, fmt.Errorf("sandbox: json schema bounds: %w", err)
	}
	var rawObj map[string]any
	if err := json.Unmarshal(trimmed, &rawObj); err != nil || rawObj == nil {
		return nil, fmt.Errorf("sandbox: json schema must be a JSON object: %w", err)
	}
	if err := checkSelfContainedSchemaTree(rawObj, "$", 0); err != nil {
		return nil, err
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return nil, fmt.Errorf("sandbox: parse json schema: %w", err)
	}
	resolved, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolve json schema: %w", err)
	}
	resolvedSchemaCache.Add(key, resolved)
	return resolved, nil
}

// checkSelfContainedSchemaTree rejects `$ref` anywhere in the schema tree (zero external/SSRF loads)
// and verifies RE2 pattern bounds before compiling with google/jsonschema-go.
func checkSelfContainedSchemaTree(v any, path string, depth int) error {
	if depth > MaxSkillSchemaDepth {
		return fmt.Errorf("%s: schema nesting depth exceeds %d", path, MaxSkillSchemaDepth)
	}
	switch node := v.(type) {
	case map[string]any:
		if _, hasRef := node["$ref"]; hasRef {
			return fmt.Errorf("%s: $ref is forbidden in self-contained skill schemas", path)
		}
		if tRaw, ok := node["type"]; ok {
			if err := validateSchemaTypeSpec(tRaw, path); err != nil {
				return err
			}
		}
		if patRaw, ok := node["pattern"]; ok {
			pat, okStr := patRaw.(string)
			if !okStr {
				return fmt.Errorf("%s.pattern must be a string", path)
			}
			if err := validateSchemaPattern(pat, path); err != nil {
				return err
			}
		}
		for k, child := range node {
			if err := checkSelfContainedSchemaTree(child, path+"."+k, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for i, child := range node {
			if err := checkSelfContainedSchemaTree(child, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateSchemaTypeSpec(tRaw any, path string) error {
	isValidType := func(s string) bool {
		switch s {
		case "object", "array", "string", "number", "integer", "boolean", "null":
			return true
		default:
			return false
		}
	}
	switch tv := tRaw.(type) {
	case string:
		if !isValidType(tv) {
			return fmt.Errorf("%s.type %q is not a valid JSON Schema type", path, tv)
		}
	case []any:
		if len(tv) == 0 {
			return fmt.Errorf("%s.type array must not be empty", path)
		}
		for i, elem := range tv {
			s, ok := elem.(string)
			if !ok || !isValidType(s) {
				return fmt.Errorf("%s.type[%d] is not a valid JSON Schema type", path, i)
			}
		}
	default:
		return fmt.Errorf("%s.type must be a string or array of strings", path)
	}
	return nil
}

const maxSchemaPatternLen = 512

func validateSchemaPattern(pat, path string) error {
	if len(pat) > maxSchemaPatternLen {
		return fmt.Errorf("%s.pattern exceeds %d chars", path, maxSchemaPatternLen)
	}
	if _, err := cachedCompileRE2(pat); err != nil {
		return fmt.Errorf("%s.pattern invalid Go-RE2 regex: %w", path, err)
	}
	return nil
}
