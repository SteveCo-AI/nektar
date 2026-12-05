package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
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
	compiledPatternMu    sync.RWMutex
	compiledPatternCache = make(map[string]*regexp.Regexp, 64)
)

func cachedCompileRE2(pat string) (*regexp.Regexp, error) {
	compiledPatternMu.RLock()
	re, ok := compiledPatternCache[pat]
	compiledPatternMu.RUnlock()
	if ok {
		return re, nil
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return nil, err
	}
	compiledPatternMu.Lock()
	if len(compiledPatternCache) >= 512 {
		clear(compiledPatternCache)
	}
	compiledPatternCache[pat] = re
	compiledPatternMu.Unlock()
	return re, nil
}

// scanJSONBounds validates nesting depth (<= MaxSkillSchemaDepth), object key count (<= MaxDefaultObjectKeys),
// and array element count (<= MaxDefaultArrayItems) in streaming O(N) token pass BEFORE Decode allocates AST maps/slices.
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
				stack = append(stack, frame{isArray: false, expectKey: true})
			case '[':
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
				stack = append(stack, frame{isArray: true})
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
		if top.isArray {
			top.count++
			if top.count > MaxDefaultArrayItems {
				return fmt.Errorf("json array exceeds %d-item safety cap", MaxDefaultArrayItems)
			}
		} else if top.expectKey {
			top.count++
			if top.count > MaxDefaultObjectKeys {
				return fmt.Errorf("json object exceeds %d-property safety cap", MaxDefaultObjectKeys)
			}
			top.expectKey = false
		} else {
			top.expectKey = true
		}
	}
	return nil
}

// ValidateJSONSchemaDefinition checks that a skill's declarative JSON Schema is well-formed,
// bounded in size and depth, free of remote `$ref` lookups, and uses only valid linear-time RE2 patterns.
func ValidateJSONSchemaDefinition(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if len(trimmed) > MaxSkillSchemaBytes {
		return fmt.Errorf("sandbox: json schema size %d exceeds %d bytes", len(trimmed), MaxSkillSchemaBytes)
	}
	if bytes.IndexByte(trimmed, 0) >= 0 || !utf8.Valid(trimmed) {
		return errors.New("sandbox: json schema must be valid UTF-8 without NUL bytes")
	}
	var root map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return fmt.Errorf("sandbox: json schema must be a JSON object: %w", err)
	}
	return validateSchemaNode(root, "$", 0)
}

// ValidateAgainstJSONSchema validates a JSON payload against a declarative JSON Schema object
// using strict exact-number decoding, bounded recursion, and linear-time Go-RE2 patterns.
func ValidateAgainstJSONSchema(schemaRaw json.RawMessage, payload []byte) error {
	trimmedSchema := bytes.TrimSpace(schemaRaw)
	if len(trimmedSchema) == 0 || bytes.Equal(trimmedSchema, []byte("null")) {
		return nil
	}
	if err := scanJSONBounds(payload); err != nil {
		return err
	}
	var schema map[string]any
	sDec := json.NewDecoder(bytes.NewReader(trimmedSchema))
	sDec.UseNumber()
	if err := sDec.Decode(&schema); err != nil {
		return fmt.Errorf("invalid json schema: %w", err)
	}
	var val any
	pDec := json.NewDecoder(bytes.NewReader(payload))
	pDec.UseNumber()
	if err := pDec.Decode(&val); err != nil {
		return fmt.Errorf("invalid json payload: %w", err)
	}
	// Ensure no trailing garbage tokens after the JSON value.
	var trailing any
	if err := pDec.Decode(&trailing); err == nil {
		return errors.New("unexpected trailing tokens after JSON value")
	}
	return checkValueAgainstSchema(schema, val, "$", 0)
}

func validateSchemaNode(node map[string]any, path string, depth int) error {
	if depth > MaxSkillSchemaDepth {
		return fmt.Errorf("%s: schema nesting depth exceeds %d", path, MaxSkillSchemaDepth)
	}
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
	if reqRaw, ok := node["required"]; ok {
		arr, okArr := reqRaw.([]any)
		if !okArr {
			return fmt.Errorf("%s.required must be an array of strings", path)
		}
		for i, item := range arr {
			if _, okStr := item.(string); !okStr {
				return fmt.Errorf("%s.required[%d] must be a string", path, i)
			}
		}
	}
	return validateSchemaChildren(node, path, depth)
}

func validateSchemaChildren(node map[string]any, path string, depth int) error {
	if propsRaw, ok := node["properties"]; ok {
		props, okMap := propsRaw.(map[string]any)
		if !okMap {
			return fmt.Errorf("%s.properties must be an object", path)
		}
		for k, v := range props {
			sub, okSub := v.(map[string]any)
			if !okSub {
				return fmt.Errorf("%s.properties.%s must be a schema object", path, k)
			}
			if err := validateSchemaNode(sub, path+".properties."+k, depth+1); err != nil {
				return err
			}
		}
	}
	if addRaw, ok := node["additionalProperties"]; ok {
		switch ap := addRaw.(type) {
		case bool:
		case map[string]any:
			if err := validateSchemaNode(ap, path+".additionalProperties", depth+1); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%s.additionalProperties must be a boolean or schema object", path)
		}
	}
	if itemsRaw, ok := node["items"]; ok {
		sub, okSub := itemsRaw.(map[string]any)
		if !okSub {
			return fmt.Errorf("%s.items must be a schema object", path)
		}
		if err := validateSchemaNode(sub, path+".items", depth+1); err != nil {
			return err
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
			return fmt.Errorf("%s.type: unsupported JSON type %q", path, tv)
		}
	case []any:
		if len(tv) == 0 {
			return fmt.Errorf("%s.type array must not be empty", path)
		}
		for i, item := range tv {
			s, ok := item.(string)
			if !ok || !isValidType(s) {
				return fmt.Errorf("%s.type[%d]: unsupported JSON type %v", path, i, item)
			}
		}
	default:
		return fmt.Errorf("%s.type must be a string or array of strings", path)
	}
	return nil
}

func validateSchemaPattern(pat, path string) error {
	if len(pat) > MaxSkillRegexPatternBytes {
		return fmt.Errorf("%s.pattern exceeds %d bytes", path, MaxSkillRegexPatternBytes)
	}
	if !utf8.ValidString(pat) || strings.ContainsRune(pat, '\x00') {
		return fmt.Errorf("%s.pattern must be valid UTF-8 without NUL", path)
	}
	if _, err := regexp.Compile(pat); err != nil {
		return fmt.Errorf("%s.pattern invalid RE2 regex: %w", path, err)
	}
	return nil
}

func checkValueAgainstSchema(schema map[string]any, val any, path string, depth int) error {
	if depth > MaxSkillSchemaDepth {
		return fmt.Errorf("%s: payload nesting depth exceeds %d", path, MaxSkillSchemaDepth)
	}
	if tRaw, ok := schema["type"]; ok {
		if err := checkJSONType(tRaw, val, path); err != nil {
			return err
		}
	}
	if cVal, ok := schema["const"]; ok {
		if !jsonValuesEqual(val, cVal) {
			return fmt.Errorf("%s: value does not match const", path)
		}
	}
	if enumRaw, ok := schema["enum"]; ok {
		if err := checkJSONEnum(enumRaw, val, path); err != nil {
			return err
		}
	}

	switch typed := val.(type) {
	case map[string]any:
		return checkJSONObject(schema, typed, path, depth)
	case []any:
		return checkJSONArray(schema, typed, path, depth)
	case string:
		return checkJSONString(schema, typed, path)
	case json.Number:
		return checkJSONNumber(schema, typed, path)
	default:
		return nil
	}
}

func checkJSONType(tRaw, val any, path string) error {
	matchesOne := func(want string) bool {
		switch want {
		case "null":
			return val == nil
		case "boolean":
			_, ok := val.(bool)
			return ok
		case "string":
			_, ok := val.(string)
			return ok
		case "object":
			_, ok := val.(map[string]any)
			return ok
		case "array":
			_, ok := val.([]any)
			return ok
		case "number":
			_, ok := val.(json.Number)
			return ok
		case "integer":
			num, ok := val.(json.Number)
			return ok && isExactJSONInteger(num)
		default:
			return false
		}
	}
	switch tv := tRaw.(type) {
	case string:
		if !matchesOne(tv) {
			return fmt.Errorf("%s: expected type %s", path, tv)
		}
	case []any:
		for _, item := range tv {
			if s, ok := item.(string); ok && matchesOne(s) {
				return nil
			}
		}
		return fmt.Errorf("%s: value does not match allowed types %v", path, tv)
	}
	return nil
}

func isExactJSONInteger(num json.Number) bool {
	if _, err := num.Int64(); err == nil {
		return true
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return false
	}
	return math.Trunc(f) == f
}

func checkJSONEnum(enumRaw, val any, path string) error {
	arr, ok := enumRaw.([]any)
	if !ok {
		return nil
	}
	for _, cand := range arr {
		if jsonValuesEqual(val, cand) {
			return nil
		}
	}
	return fmt.Errorf("%s: value not in enum", path)
}

func jsonValuesEqual(a, b any) bool {
	an, aNum := a.(json.Number)
	bn, bNum := b.(json.Number)
	if aNum && bNum {
		af, aErr := an.Float64()
		bf, bErr := bn.Float64()
		return aErr == nil && bErr == nil && af == bf
	}
	return reflect.DeepEqual(a, b)
}

func checkJSONObject(schema, obj map[string]any, path string, depth int) error {
	if minP, ok := schemaIntBound(schema, "minProperties"); ok && len(obj) < minP {
		return fmt.Errorf("%s: object has %d properties, minimum is %d", path, len(obj), minP)
	}
	if maxP, ok := schemaIntBound(schema, "maxProperties"); ok && len(obj) > maxP {
		return fmt.Errorf("%s: object has %d properties, maximum is %d", path, len(obj), maxP)
	}
	if err := checkJSONObjectRequired(schema, obj, path); err != nil {
		return err
	}
	for k, v := range obj {
		if err := checkJSONObjectProperty(schema, k, v, path, depth); err != nil {
			return err
		}
	}
	return nil
}

func checkJSONObjectRequired(schema, obj map[string]any, path string) error {
	reqs, ok := schema["required"].([]any)
	if !ok {
		return nil
	}
	for _, r := range reqs {
		key, okStr := r.(string)
		if !okStr {
			continue
		}
		if _, exists := obj[key]; !exists {
			return fmt.Errorf("%s: missing required property %q", path, key)
		}
	}
	return nil
}

func checkJSONObjectProperty(schema map[string]any, k string, v any, path string, depth int) error {
	props, _ := schema["properties"].(map[string]any)
	if propSchema, known := props[k].(map[string]any); known {
		return checkValueAgainstSchema(propSchema, v, path+"."+k, depth+1)
	}
	if _, knownAny := props[k]; knownAny {
		return nil
	}
	addRaw, hasAdd := schema["additionalProperties"]
	if !hasAdd {
		return nil
	}
	switch ap := addRaw.(type) {
	case bool:
		if !ap {
			return fmt.Errorf("%s.%s: additional property not allowed", path, k)
		}
	case map[string]any:
		return checkValueAgainstSchema(ap, v, path+"."+k, depth+1)
	}
	return nil
}

func checkJSONArray(schema map[string]any, arr []any, path string, depth int) error {
	if minV, ok := schemaIntBound(schema, "minItems"); ok && len(arr) < minV {
		return fmt.Errorf("%s: array length %d < minItems %d", path, len(arr), minV)
	}
	if maxV, ok := schemaIntBound(schema, "maxItems"); ok && len(arr) > maxV {
		return fmt.Errorf("%s: array length %d > maxItems %d", path, len(arr), maxV)
	}
	if itemSchema, ok := schema["items"].(map[string]any); ok {
		for i, elem := range arr {
			if err := checkValueAgainstSchema(itemSchema, elem, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkJSONString(schema map[string]any, s, path string) error {
	n := utf8.RuneCountInString(s)
	if minL, ok := schemaIntBound(schema, "minLength"); ok && n < minL {
		return fmt.Errorf("%s: string length %d < minLength %d", path, n, minL)
	}
	if maxL, ok := schemaIntBound(schema, "maxLength"); ok && n > maxL {
		return fmt.Errorf("%s: string length %d > maxLength %d", path, n, maxL)
	}
	if pat, ok := schema["pattern"].(string); ok && pat != "" {
		re, err := cachedCompileRE2(pat)
		if err != nil {
			return fmt.Errorf("%s: invalid pattern: %w", path, err)
		}
		if !re.MatchString(s) {
			return fmt.Errorf("%s: string does not match pattern %q", path, pat)
		}
	}
	return nil
}

func checkJSONNumber(schema map[string]any, num json.Number, path string) error {
	f, err := num.Float64()
	if err != nil {
		return fmt.Errorf("%s: invalid number: %w", path, err)
	}
	if minV, ok := schemaFloatBound(schema, "minimum"); ok && f < minV {
		return fmt.Errorf("%s: value %v < minimum %v", path, f, minV)
	}
	if maxV, ok := schemaFloatBound(schema, "maximum"); ok && f > maxV {
		return fmt.Errorf("%s: value %v > maximum %v", path, f, maxV)
	}
	if exMin, ok := schemaFloatBound(schema, "exclusiveMinimum"); ok && f <= exMin {
		return fmt.Errorf("%s: value %v <= exclusiveMinimum %v", path, f, exMin)
	}
	if exMax, ok := schemaFloatBound(schema, "exclusiveMaximum"); ok && f >= exMax {
		return fmt.Errorf("%s: value %v >= exclusiveMaximum %v", path, f, exMax)
	}
	return nil
}

func schemaIntBound(schema map[string]any, key string) (int, bool) {
	raw, ok := schema[key]
	if !ok {
		return 0, false
	}
	if num, okNum := raw.(json.Number); okNum {
		if v, err := num.Int64(); err == nil {
			return int(v), true
		}
	}
	return 0, false
}

func schemaFloatBound(schema map[string]any, key string) (float64, bool) {
	raw, ok := schema[key]
	if !ok {
		return 0, false
	}
	if num, okNum := raw.(json.Number); okNum {
		if v, err := num.Float64(); err == nil {
			return v, true
		}
	}
	return 0, false
}
