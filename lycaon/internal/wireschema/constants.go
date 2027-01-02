package wireschema

import (
	"fmt"
	"go/token"
	"strings"

	"gopkg.in/yaml.v3"
)

// Constant is a string schema marked x-wire-constant: one declared wire
// value that Go and Den both read from the contract.
type Constant struct {
	Schema, GoName, Value, Description string
}

// Constants returns the component schemas marked x-wire-constant, in
// declaration order.
func Constants(raw []byte) ([]Constant, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 {
		return nil, fmt.Errorf("expected one OpenAPI document")
	}
	schemas := value(value(document.Content[0], "components"), "schemas")
	var out []Constant
	for i := 0; schemas != nil && i+1 < len(schemas.Content); i += 2 {
		name, schema := schemas.Content[i].Value, schemas.Content[i+1]
		if scalar(schema, "x-wire-constant") != "true" {
			continue
		}
		constant := value(schema, "const")
		if scalar(schema, "type") != "string" || constant == nil || constant.Kind != yaml.ScalarNode || constant.ShortTag() != "!!str" {
			return nil, fmt.Errorf("%s: x-wire-constant needs a string schema with const", name)
		}
		goName := scalar(schema, "x-go-name")
		if goName == "" {
			goName = name
		}
		if !ExportedGoName(goName) {
			return nil, fmt.Errorf("%s: invalid Go constant name %q", name, goName)
		}
		out = append(out, Constant{Schema: name, GoName: goName, Value: constant.Value, Description: strings.Join(strings.Fields(scalar(schema, "description")), " ")})
	}
	return out, nil
}

// ExportedGoName reports whether name can declare an exported Go identifier.
func ExportedGoName(name string) bool {
	return token.IsIdentifier(name) && token.IsExported(name)
}

func scalar(node *yaml.Node, key string) string {
	if v := value(node, key); v != nil {
		return v.Value
	}
	return ""
}
