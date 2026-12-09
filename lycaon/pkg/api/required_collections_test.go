package api_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

// openAPISchema is the part of a bundled schema that decides its wire shape.
type openAPISchema struct {
	Generate   bool                       `yaml:"x-go-generate"`
	Required   []string                   `yaml:"required"`
	Properties map[string]openAPIProperty `yaml:"properties"`
}

type openAPIProperty struct {
	Ref        string         `yaml:"$ref"`
	Type       yaml.Node      `yaml:"type"`
	Properties map[string]any `yaml:"properties"`
}

// collectionOpening is the first byte of the JSON value a required,
// non-nullable array or map property must always encode as.
func (p openAPIProperty) collectionOpening() byte {
	if p.Ref != "" || p.Properties != nil {
		return 0
	}
	kinds := []string{p.Type.Value}
	if p.Type.Kind == yaml.SequenceNode {
		kinds = nil
		for _, kind := range p.Type.Content {
			if kind.Value == "null" {
				return 0
			}
			kinds = append(kinds, kind.Value)
		}
	}
	if len(kinds) != 1 {
		return 0
	}
	switch kinds[0] {
	case "array":
		return '['
	case "object":
		return '{'
	}
	return 0
}

func bundledSchemas(t *testing.T) map[string]openAPISchema {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", "docs", "openapi.yaml"))
	testutil.FailErr(t, "read OpenAPI bundle", err)
	var bundle struct {
		Components struct {
			Schemas map[string]openAPISchema `yaml:"schemas"`
		} `yaml:"components"`
	}
	testutil.FailErr(t, "parse OpenAPI bundle", yaml.Unmarshal(data, &bundle))
	return bundle.Components.Schemas
}

// A generated DTO's zero value holds every slice and map nil; each property
// the bundle declares as a required array or map still encodes as one.
func TestGeneratedDTOsEncodeRequiredCollectionsWhenNil(t *testing.T) {
	t.Parallel()
	checked := 0
	for name, schema := range bundledSchemas(t) {
		if !schema.Generate {
			continue
		}
		value, ok := generatedDTOs[name]
		if !ok {
			t.Errorf("%s: no generated DTO", name)
			continue
		}
		var openings map[string]byte
		for _, key := range schema.Required {
			if opening := schema.Properties[key].collectionOpening(); opening != 0 {
				if openings == nil {
					openings = make(map[string]byte)
				}
				openings[key] = opening
			}
		}
		if openings == nil {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Errorf("%s: encode zero value: %v", name, err)
			continue
		}
		var fields map[string]json.RawMessage
		testutil.FailErr(t, name+": decode", json.Unmarshal(encoded, &fields))
		for key, opening := range openings {
			checked++
			if raw := fields[key]; len(raw) == 0 || raw[0] != opening {
				t.Errorf("%s.%s encoded as %s, want a JSON value starting %q", name, key, raw, opening)
			}
		}
		checkCallerEscaping(t, name, value)
	}
	if checked == 0 {
		t.Fatal("the bundle declares no required array or map on a generated DTO")
	}
}

// checkCallerEscaping sets each top-level string field to HTML characters and
// checks that the calling encoder alone decides whether they are escaped.
func checkCallerEscaping(t *testing.T, name string, zero any) {
	t.Helper()
	const text = "<&>"
	value := reflect.New(reflect.TypeOf(zero)).Elem()
	set := false
	for i := 0; i < value.NumField(); i++ {
		if field := value.Field(i); field.Kind() == reflect.String && value.Type().Field(i).IsExported() {
			field.SetString(text)
			set = true
		}
	}
	if !set {
		return
	}
	for _, escape := range []bool{false, true} {
		var out bytes.Buffer
		encoder := json.NewEncoder(&out)
		encoder.SetEscapeHTML(escape)
		testutil.FailErr(t, name+": encode", encoder.Encode(value.Interface()))
		literal := bytes.Contains(out.Bytes(), []byte(text))
		if literal == escape {
			t.Errorf("%s with HTML escaping %v encoded %s", name, escape, out.Bytes())
		}
	}
}
