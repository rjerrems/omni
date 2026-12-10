// Package schema loads JSON schemas and validates structured responses.
package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Schema supports local references, object/array/string/number constraints and
// logical composition. Unsupported assertion keywords fail closed at load time.
type Schema struct {
	Raw      json.RawMessage
	root     any
	patterns map[string]*regexp.Regexp
}

// Load parses a JSON schema from inline JSON or a file path and validates
// that it uses only supported keywords. An empty source returns nil, nil.
func Load(ctx context.Context, source string) (*Schema, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, nil
	}
	data := []byte(source)
	// Inspect inline JSON before any filesystem operation (including Stat).
	if !strings.HasPrefix(source, "{") && !strings.HasPrefix(source, "[") && source != "true" && source != "false" {
		var err error
		data, err = os.ReadFile(source)
		if err != nil {
			return nil, fmt.Errorf("read schema: %w", err)
		}
	}
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}
	patterns := make(map[string]*regexp.Regexp)
	seen := map[string]bool{"#": true}
	if err := check(root, root, patterns, seen); err != nil {
		return nil, err
	}
	return &Schema{Raw: data, root: root, patterns: patterns}, nil
}

func check(root, node any, patterns map[string]*regexp.Regexp, seen map[string]bool) error {
	if _, ok := node.(bool); ok {
		return nil
	}
	m, isObject := node.(map[string]any)
	if !isObject {
		return fmt.Errorf("schema must be an object or boolean")
	}
	for key, value := range m {
		switch key {
		case "$schema", "$id", "$comment", "title", "description", "format", "default", "examples", "readOnly", "writeOnly", "deprecated":
		case "$ref":
			s, ok := value.(string)
			if !ok || (s != "#" && !strings.HasPrefix(s, "#/")) {
				return fmt.Errorf("only local schema references are supported")
			}
			if seen[s] {
				continue
			}
			seen[s] = true
			target, err := resolveRef(root, s)
			if err != nil {
				return err
			}
			if err := check(root, target, patterns, seen); err != nil {
				return err
			}
		case "type":
			types, ok := value.([]any)
			if !ok {
				types = []any{value}
			}
			if len(types) == 0 {
				return fmt.Errorf("empty type list")
			}
			for _, typ := range types {
				switch typ {
				case "object", "array", "string", "number", "integer", "boolean", "null":
				default:
					return fmt.Errorf("invalid schema type %v", typ)
				}
			}
		case "properties", "$defs", "definitions", "patternProperties":
			children, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("%s must be an object", key)
			}
			for name, child := range children {
				if key == "patternProperties" {
					if err := compilePattern(name, patterns); err != nil {
						return err
					}
				}
				if err := check(root, child, patterns, seen); err != nil {
					return err
				}
			}
		case "items", "additionalProperties", "not", "contains", "if", "then", "else":
			if err := check(root, value, patterns, seen); err != nil {
				return err
			}
		case "allOf", "anyOf", "oneOf", "prefixItems":
			children, ok := value.([]any)
			if !ok || len(children) == 0 {
				return fmt.Errorf("%s must be a nonempty array", key)
			}
			for _, child := range children {
				if err := check(root, child, patterns, seen); err != nil {
					return err
				}
			}
		case "required":
			values, ok := value.([]any)
			if !ok {
				return fmt.Errorf("required must be an array")
			}
			for _, v := range values {
				if _, isString := v.(string); !isString {
					return fmt.Errorf("required entries must be strings")
				}
			}
		case "enum":
			values, ok := value.([]any)
			if !ok || len(values) == 0 {
				return fmt.Errorf("enum must be a nonempty array")
			}
		case "const":
		case "pattern":
			s, ok := value.(string)
			if !ok {
				return fmt.Errorf("pattern must be a string")
			}
			if err := compilePattern(s, patterns); err != nil {
				return err
			}
		case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties":
			n, ok := value.(float64)
			if !ok {
				return fmt.Errorf("%s must be numeric", key)
			}
			if key == "multipleOf" && n <= 0 {
				return fmt.Errorf("multipleOf must be positive")
			}
			if strings.HasPrefix(key, "min") && key != "minimum" || strings.HasPrefix(key, "max") && key != "maximum" {
				if n < 0 || n != math.Trunc(n) {
					return fmt.Errorf("%s must be a nonnegative integer", key)
				}
			}
		case "uniqueItems":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("uniqueItems must be boolean")
			}
		default:
			return fmt.Errorf("unsupported schema keyword %q", key)
		}
	}
	return nil
}

// WriteTemp creates a private schema file; the caller must remove the returned path.
func (s *Schema) WriteTemp(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s == nil || s.root == nil {
		return "", fmt.Errorf("schema is not initialized")
	}
	f, err := os.CreateTemp("", "agent-runner-schema-*.json")
	if err != nil {
		return "", err
	}
	name := f.Name()
	if _, err = f.Write(s.Raw); err != nil {
		return "", errors.Join(err, f.Close(), os.Remove(name))
	}
	if err = f.Close(); err != nil {
		return "", errors.Join(err, os.Remove(name))
	}
	return name, nil
}

// ExtractJSON returns the JSON document embedded in a model response. Models
// often wrap JSON in Markdown code fences or surround it with commentary, so
// the whole response, then each fenced block, then the longest balanced
// top-level object or array is tried in turn. When nothing parses, data is
// returned unchanged so callers report the original decoding error.
func ExtractJSON(data []byte) []byte {
	trimmed := bytes.TrimSpace(data)
	if json.Valid(trimmed) {
		return trimmed
	}
	for _, match := range fencePattern.FindAllSubmatch(trimmed, -1) {
		if body := bytes.TrimSpace(match[1]); json.Valid(body) {
			return body
		}
	}
	var best []byte
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != '{' && trimmed[i] != '[' {
			continue
		}
		end := balancedEnd(trimmed[i:])
		if end < 0 {
			continue
		}
		if candidate := trimmed[i : i+end]; json.Valid(candidate) {
			if len(candidate) > len(best) {
				best = candidate
			}
			i += end - 1
		}
	}
	if best != nil {
		return best
	}
	return data
}

var fencePattern = regexp.MustCompile("(?s)```[A-Za-z0-9_+-]*[ \t]*\r?\n(.*?)\r?\n?```")

// balancedEnd returns the length of the bracketed value starting at data[0],
// ignoring brackets inside JSON strings, or -1 if it is unterminated or
// mismatched.
func balancedEnd(data []byte) int {
	var closers []byte
	inString, escaped := false, false
	for i, c := range data {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			closers = append(closers, '}')
		case '[':
			closers = append(closers, ']')
		case '}', ']':
			if len(closers) == 0 || closers[len(closers)-1] != c {
				return -1
			}
			closers = closers[:len(closers)-1]
			if len(closers) == 0 {
				return i + 1
			}
		}
	}
	return -1
}

// Validate decodes data, after extracting any JSON wrapped in Markdown fences
// or commentary, and checks it against the schema.
func (s *Schema) Validate(data []byte) (any, error) {
	if s == nil || s.root == nil {
		return nil, fmt.Errorf("schema is not initialized")
	}
	data = ExtractJSON(data)
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, fmt.Errorf("response is not json: %w", err)
	}
	if err := s.validate(s.root, value, "$", 0); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *Schema) validate(node, value any, path string, depth int) error {
	if depth > 128 {
		return fmt.Errorf("%s: schema recursion limit", path)
	}
	if allowed, ok := node.(bool); ok {
		if allowed {
			return nil
		}
		return fmt.Errorf("%s: rejected by schema", path)
	}
	m := node.(map[string]any)
	fail := func(key string) error { return fmt.Errorf("%s: violates %s", path, key) }
	if ref, hasRef := m["$ref"].(string); hasRef {
		target, err := resolveRef(s.root, ref)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := s.validate(target, value, path, depth+1); err != nil {
			return err
		}
	}
	if typ, hasType := m["type"]; hasType {
		types, ok := typ.([]any)
		if !ok {
			types = []any{typ}
		}
		matched := false
		for _, t := range types {
			matched = matched || matches(t.(string), value)
		}
		if !matched {
			return fail("type")
		}
	}
	if values, ok := m["enum"].([]any); ok {
		found := false
		for _, v := range values {
			found = found || reflect.DeepEqual(v, value)
		}
		if !found {
			return fail("enum")
		}
	}
	if v, ok := m["const"]; ok && !reflect.DeepEqual(v, value) {
		return fail("const")
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		if nodes, ok := m[key].([]any); ok {
			count := 0
			for _, n := range nodes {
				if s.validate(n, value, path, depth+1) == nil {
					count++
				}
			}
			if key == "allOf" && count != len(nodes) || key == "anyOf" && count == 0 || key == "oneOf" && count != 1 {
				return fail(key)
			}
		}
	}
	if n, ok := m["not"]; ok && s.validate(n, value, path, depth+1) == nil {
		return fail("not")
	}
	if n, ok := m["if"]; ok {
		key := "else"
		if s.validate(n, value, path, depth+1) == nil {
			key = "then"
		}
		if branch, hasBranch := m[key]; hasBranch {
			if err := s.validate(branch, value, path, depth+1); err != nil {
				return err
			}
		}
	}
	switch v := value.(type) {
	case map[string]any:
		if err := bounds(m, float64(len(v)), "minProperties", "maxProperties", path); err != nil {
			return err
		}
		if required, ok := m["required"].([]any); ok {
			for _, key := range required {
				if _, present := v[key.(string)]; !present {
					return fmt.Errorf("%s: missing required property %s", path, key)
				}
			}
		}
		properties, _ := m["properties"].(map[string]any)
		patterns, _ := m["patternProperties"].(map[string]any)
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var patternKeys []string
		if len(patterns) > 0 {
			patternKeys = make([]string, 0, len(patterns))
			for pattern := range patterns {
				patternKeys = append(patternKeys, pattern)
			}
			sort.Strings(patternKeys)
		}
		for _, key := range keys {
			val := v[key]
			matched := false
			if child, ok := properties[key]; ok {
				matched = true
				if err := s.validate(child, val, path+"."+key, depth+1); err != nil {
					return err
				}
			}
			for _, pattern := range patternKeys {
				child := patterns[pattern]
				patternMatches, patternErr := s.matchPattern(pattern, key)
				if patternErr != nil {
					return patternErr
				}
				if patternMatches {
					matched = true
					if err := s.validate(child, val, path+"."+key, depth+1); err != nil {
						return err
					}
				}
			}
			if child, ok := m["additionalProperties"]; ok && !matched {
				if err := s.validate(child, val, path+"."+key, depth+1); err != nil {
					return err
				}
			}
		}
	case []any:
		if err := bounds(m, float64(len(v)), "minItems", "maxItems", path); err != nil {
			return err
		}
		prefix, _ := m["prefixItems"].([]any)
		contains := false
		for i, val := range v {
			child, ok := m["items"]
			if i < len(prefix) {
				child, ok = prefix[i], true
			}
			if ok {
				if err := s.validate(child, val, fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
			if containsSchema, hasContains := m["contains"]; hasContains && s.validate(containsSchema, val, path, depth+1) == nil {
				contains = true
			}
			if m["uniqueItems"] == true {
				for j := 0; j < i; j++ {
					if reflect.DeepEqual(val, v[j]) {
						return fail("uniqueItems")
					}
				}
			}
		}
		if _, ok := m["contains"]; ok && !contains {
			return fail("contains")
		}
	case string:
		if err := bounds(m, float64(utf8.RuneCountInString(v)), "minLength", "maxLength", path); err != nil {
			return err
		}
		if pattern, ok := m["pattern"].(string); ok {
			match, patternErr := s.matchPattern(pattern, v)
			if patternErr != nil {
				return patternErr
			}
			if !match {
				return fail("pattern")
			}
		}
	case float64:
		if err := bounds(m, v, "minimum", "maximum", path); err != nil {
			return err
		}
		if n, ok := m["exclusiveMinimum"].(float64); ok && v <= n {
			return fail("exclusiveMinimum")
		}
		if n, ok := m["exclusiveMaximum"].(float64); ok && v >= n {
			return fail("exclusiveMaximum")
		}
		if n, ok := m["multipleOf"].(float64); ok && math.Abs(v/n-math.Round(v/n)) > 1e-9 {
			return fail("multipleOf")
		}
	}
	return nil
}

func bounds(m map[string]any, n float64, min, max, path string) error {
	if limit, ok := m[min].(float64); ok && n < limit {
		return fmt.Errorf("%s: violates %s", path, min)
	}
	if limit, ok := m[max].(float64); ok && n > limit {
		return fmt.Errorf("%s: violates %s", path, max)
	}
	return nil
}

func matches(typ string, value any) bool {
	switch typ {
	case "null":
		return value == nil
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		_, ok := value.(float64)
		return ok
	case "integer":
		n, ok := value.(float64)
		return ok && n == math.Trunc(n)
	}
	return false
}

func resolveRef(root any, ref string) (any, error) {
	target := root
	if ref != "#" {
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			obj, isObject := target.(map[string]any)
			if !isObject {
				return nil, fmt.Errorf("unresolved $ref %q", ref)
			}
			var exists bool
			target, exists = obj[part]
			if !exists {
				return nil, fmt.Errorf("unresolved $ref %q", ref)
			}
		}
	}
	if _, isObject := target.(map[string]any); !isObject {
		if _, isBoolean := target.(bool); !isBoolean {
			return nil, fmt.Errorf("invalid $ref %q", ref)
		}
	}
	return target, nil
}

func compilePattern(pattern string, patterns map[string]*regexp.Regexp) error {
	if _, ok := patterns[pattern]; ok {
		return nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	patterns[pattern] = re
	return nil
}

func (s *Schema) matchPattern(pattern, target string) (bool, error) {
	if re, ok := s.patterns[pattern]; ok {
		return re.MatchString(target), nil
	}
	return regexp.MatchString(pattern, target)
}
