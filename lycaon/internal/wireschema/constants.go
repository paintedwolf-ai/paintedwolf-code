package wireschema

import (
	"errors"
	"fmt"
	"go/token"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Constant is a string or integer schema marked x-wire-constant: one declared
// wire value that Go and Den both read from the contract. Literal is its
// spelling in both languages.
type Constant struct {
	Schema, GoName, Literal, Description string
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
		literal, err := constantLiteral(scalar(schema, "type"), constant)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		goName := scalar(schema, "x-go-name")
		if goName == "" {
			goName = name
		}
		if !ExportedGoName(goName) {
			return nil, fmt.Errorf("%s: invalid Go constant name %q", name, goName)
		}
		out = append(out, Constant{Schema: name, GoName: goName, Literal: literal, Description: strings.Join(strings.Fields(scalar(schema, "description")), " ")})
	}
	return out, nil
}

func constantLiteral(kind string, constant *yaml.Node) (string, error) {
	if constant != nil && constant.Kind == yaml.ScalarNode {
		switch kind {
		case "string":
			return strconv.Quote(constant.Value), nil
		case "integer":
			if constant.Tag != "!!int" {
				return "", fmt.Errorf("x-wire-constant integer const %q is not an integer", constant.Value)
			}
			var number int64
			if err := constant.Decode(&number); err != nil {
				return "", err
			}
			return strconv.FormatInt(number, 10), nil
		}
	}
	return "", errors.New("x-wire-constant needs a string or integer schema with const")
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
