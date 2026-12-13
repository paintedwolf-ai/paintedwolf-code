// Package wireschema reads the OpenAPI schema facts that decide a wire
// value's JSON shape. The Go DTO generator (cmd/codegen-operations) and the
// wire tests both classify schemas here.
package wireschema

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// Kind returns a schema's one non-null type and whether it admits null.
func Kind(schema *yaml.Node) (kind string, nullable bool, err error) {
	node := value(schema, "type")
	if node == nil {
		return "", false, nil
	}
	if node.Kind != yaml.SequenceNode {
		return node.Value, false, nil
	}
	for _, t := range node.Content {
		switch {
		case t.Value == "null":
			nullable = true
		case kind != "":
			return "", false, fmt.Errorf("multiple non-null types need an explicit Go representation")
		default:
			kind = t.Value
		}
	}
	return kind, nullable, nil
}

// Collection returns "array" or "object" when the property schema is an
// inline array or map that does not admit null, so a required one always
// encodes as that JSON collection; otherwise it returns "".
func Collection(schema *yaml.Node) (string, error) {
	if value(schema, "$ref") != nil || value(schema, "properties") != nil {
		return "", nil
	}
	kind, nullable, err := Kind(schema)
	if err != nil || nullable || (kind != "array" && kind != "object") {
		return "", err
	}
	return kind, nil
}

func value(node *yaml.Node, key string) *yaml.Node {
	if node == nil {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}
