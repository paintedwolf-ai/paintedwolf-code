package main

import (
	"bytes"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// wireConstant is a string schema marked x-wire-constant: one declared wire
// value that Go and Den both read from the contract.
type wireConstant struct {
	schema, goName, value, description string
}

func loadWireConstants(raw []byte) ([]wireConstant, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	if len(document.Content) != 1 {
		return nil, fmt.Errorf("expected one OpenAPI document")
	}
	schemas := mappingValue(mappingValue(document.Content[0], "components"), "schemas")
	var out []wireConstant
	for i := 0; schemas != nil && i+1 < len(schemas.Content); i += 2 {
		name, schema := schemas.Content[i].Value, schemas.Content[i+1]
		if scalarValue(schema, "x-wire-constant") != "true" {
			continue
		}
		value := mappingValue(schema, "const")
		if scalarValue(schema, "type") != "string" || value == nil || value.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s: x-wire-constant needs a string schema with const", name)
		}
		goName := scalarValue(schema, "x-go-name")
		if goName == "" {
			goName = name
		}
		if !validExportedName(goName) {
			return nil, fmt.Errorf("%s: invalid Go constant name %q", name, goName)
		}
		out = append(out, wireConstant{schema: name, goName: goName, value: value.Value, description: strings.Join(strings.Fields(scalarValue(schema, "description")), " ")})
	}
	return out, nil
}

func renderGoConstants(out *bytes.Buffer, constants []wireConstant) {
	for _, constant := range constants {
		if constant.description != "" {
			fmt.Fprintf(out, "\n// %s is %s\n", constant.goName, lowerFirst(constant.description))
		}
		fmt.Fprintf(out, "const %s = %q\n", constant.goName, constant.value)
	}
}

func renderTSConstants(out *bytes.Buffer, constants []wireConstant) {
	if len(constants) == 0 {
		return
	}
	out.WriteString("\n/** Wire values declared by the schemas marked x-wire-constant, by schema. */\n")
	out.WriteString("export const SCHEMA_CONSTANTS = {\n")
	for _, constant := range constants {
		fmt.Fprintf(out, "  %s: %q,\n", constant.schema, constant.value)
	}
	out.WriteString("} as const;\n")
}

func lowerFirst(text string) string {
	if text == "" {
		return text
	}
	return strings.ToLower(text[:1]) + text[1:]
}
