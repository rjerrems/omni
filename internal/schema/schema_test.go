package schema

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestLargeInlineSchema(t *testing.T) {
	source := `{"type":"object","description":"` + strings.Repeat("a", 100000) + `","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false}`
	s, err := Load(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Validate([]byte(`{"answer":42}`)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Validate([]byte(`{"answer":"42"}`)); err == nil {
		t.Fatal("accepted invalid type")
	}
	_, err = Load(context.Background(), "["+strings.Repeat(" ", 10000)+"]")
	if err == nil || strings.Contains(err.Error(), "file name too long") {
		t.Fatalf("inline array: %v", err)
	}
}

func TestPrivateTempFile(t *testing.T) {
	s, err := Load(context.Background(), `{"type":"string"}`)
	if err != nil {
		t.Fatal(err)
	}
	path, err := s.WriteTemp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if removeErr := os.Remove(path); removeErr != nil {
			t.Error(removeErr)
		}
	}()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("permissions %o", info.Mode().Perm())
	}
	loaded, err := Load(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = loaded.Validate([]byte(`"ok"`)); err != nil {
		t.Fatal(err)
	}
}

func TestValidation(t *testing.T) {
	for _, test := range []struct{ name, schema, good, bad string }{
		{"object", `{"type":"object","required":["x"],"additionalProperties":false,"properties":{"x":{"type":"number","minimum":2}}}`, `{"x":3}`, `{"x":3,"y":1}`},
		{"reference", `{"$defs":{"x":{"type":"integer"}},"$ref":"#/$defs/x"}`, `2`, `2.1`},
		{"array", `{"type":"array","minItems":1,"uniqueItems":true,"items":{"type":"integer"}}`, `[1,2]`, `[1,1]`},
		{"string", `{"type":"string","minLength":2,"pattern":"^a"}`, `"ab"`, `"bc"`},
		{"composition", `{"oneOf":[{"const":1},{"const":2}]}`, `1`, `3`},
		{"conditional", `{"if":{"type":"number"},"then":{"minimum":5},"else":{"type":"string"}}`, `6`, `2`},
		{"false", `false`, "", `null`},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, err := Load(context.Background(), test.schema)
			if err != nil {
				t.Fatal(err)
			}
			if test.good != "" {
				if _, err = s.Validate([]byte(test.good)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = s.Validate([]byte(test.bad)); err == nil {
				t.Fatal("accepted invalid response")
			}
		})
	}
}

func TestInvalidSchemasDoNotPanic(t *testing.T) {
	for _, s := range []*Schema{nil, {}} {
		if _, err := s.Validate([]byte(`null`)); err == nil {
			t.Fatal("accepted uninitialized schema")
		}
		if _, err := s.WriteTemp(context.Background()); err == nil {
			t.Fatal("wrote uninitialized schema")
		}
	}
	for _, source := range []string{`[]`, `{"type":{}}`, `{"required":[1]}`, `{"minLength":-1}`, `{"pattern":"["}`, `{"unevaluatedProperties":false}`, `{"$ref":"https://example.com"}`} {
		if _, err := Load(context.Background(), source); err == nil {
			t.Errorf("accepted %s", source)
		}
	}
}

func TestValidateExtractsWrappedJSON(t *testing.T) {
	s, err := Load(context.Background(), `{"type":"object","required":["verdict"],"additionalProperties":false,"properties":{"verdict":{"type":"string"},"notes":{"type":"array"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, response string }{
		{"plain", `{"verdict":"approve"}`},
		{"surrounding whitespace", "\n  {\"verdict\":\"approve\"}\n\n"},
		{"json fence", "```json\n{\"verdict\":\"approve\"}\n```"},
		{"bare fence", "```\n{\"verdict\":\"approve\"}\n```"},
		{"fence with commentary", "Here is the review:\n\n```json\n{\"verdict\":\"approve\"}\n```\n\nLet me know if you need more."},
		{"crlf fence", "```json\r\n{\"verdict\":\"approve\"}\r\n```"},
		{"unfenced commentary", `Sure. {"verdict":"approve"} That is all.`},
		{"bracketed prose before object", `See [notes] below: {"verdict":"approve","notes":["a]b"]}`},
		{"braces inside strings", "```json\n{\"verdict\":\"use {x} and [y]\"}\n```"},
		{"fenced invalid then valid", "```text\nnot json\n```\n```json\n{\"verdict\":\"approve\"}\n```"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.Validate([]byte(tc.response))
			if err != nil {
				t.Fatalf("Validate(%q) error = %v", tc.response, err)
			}
			if fields, ok := got.(map[string]any); !ok || fields["verdict"] == nil {
				t.Fatalf("Validate(%q) = %#v; want object with verdict", tc.response, got)
			}
		})
	}
	for _, tc := range []struct{ name, response string }{
		{"no json", "How can I help you today?"},
		{"unterminated fence", "```json\n{\"verdict\":"},
		{"schema violation inside fence", "```json\n{\"verdict\":\"approve\",\"extra\":true}\n```"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := s.Validate([]byte(tc.response)); err == nil {
				t.Fatalf("Validate(%q) = %#v; want error", tc.response, got)
			}
		})
	}
}

func TestExtractJSON(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"array fence", "```json\n[1, 2]\n```", "[1, 2]"},
		{"longest candidate wins", `Steps [1] then {"a":[1,2,3]}`, `{"a":[1,2,3]}`},
		{"escaped quote in string", `x {"a":"\"}"} y`, `{"a":"\"}"}`},
		{"unchanged when invalid", "no json here", "no json here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(ExtractJSON([]byte(tc.in))); got != tc.want {
				t.Errorf("ExtractJSON(%q) = %q; want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSchemaFormatAndPatterns(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name    string
		schema  string
		input   string
		wantErr bool
	}{
		{
			name:   "format annotation accepted",
			schema: `{"type":"object","properties":{"ts":{"type":"string","format":"date-time"}}}`,
			input:  `{"ts":"2026-01-01T00:00:00Z"}`,
		},
		{
			name:   "pattern matches",
			schema: `{"type":"string","pattern":"^[a-z]+-[0-9]+$"}`,
			input:  `"abc-123"`,
		},
		{
			name:    "pattern rejects",
			schema:  `{"type":"string","pattern":"^[a-z]+-[0-9]+$"}`,
			input:   `"ABC-123"`,
			wantErr: true,
		},
		{
			name:   "patternProperties matches",
			schema: `{"type":"object","patternProperties":{"^x-":{"type":"integer"}},"additionalProperties":false}`,
			input:  `{"x-count":2}`,
		},
		{
			name:    "patternProperties rejects value type",
			schema:  `{"type":"object","patternProperties":{"^x-":{"type":"integer"}},"additionalProperties":false}`,
			input:   `{"x-count":"two"}`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := Load(ctx, tc.schema)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			_, err = s.Validate([]byte(tc.input))
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate(%s) error = %v, wantErr %v", tc.input, err, tc.wantErr)
			}
		})
	}
}

func TestSchemaNilAndZeroValue(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		s    *Schema
	}{
		{"nil schema", nil},
		{"zero value schema", &Schema{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.s.Validate([]byte(`{}`)); err == nil {
				t.Fatal("Validate() error = nil; want error")
			}
			if _, err := tc.s.WriteTemp(ctx); err == nil {
				t.Fatal("WriteTemp() error = nil; want error")
			}
		})
	}
}

func TestConcurrentRefValidation(t *testing.T) {
	s, err := Load(t.Context(), `{"$ref":"#/default","default":{"type":"string","pattern":"^x"}}`)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, valErr := s.Validate([]byte(`"x1"`)); valErr != nil {
					t.Errorf("Validate(valid) error = %v", valErr)
					return
				}
				if _, valErr := s.Validate([]byte(`"y1"`)); valErr == nil {
					t.Error("Validate(invalid) error = nil; want error")
					return
				}
			}
		}()
	}
	wg.Wait()
}
