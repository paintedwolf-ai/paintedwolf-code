package vocabsets

import (
	"testing"

	"go.yaml.in/yaml/v3"
)

// The generator rewrites the one list on a marked line, wherever that list sits
// in the line, so the line's marker is the list's domain.
func TestAMarkerNamesTheListOnItsLine(t *testing.T) {
	for name, source := range map[string]string{
		"list":             "enum: [a, b]  # codegen:Example\nnext: 1\n",
		"last in mapping":  "column: { kind: text, values: [a, b] }  # codegen:Example\nnext: 1\n",
		"first in mapping": "column: { values: [a, b], omitted: true }  # codegen:Example\nnext: 1\n",
		"another key":      "allowed: [a, b]  # codegen:Example\n",
	} {
		t.Run(name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
				t.Fatal(err)
			}
			var sets []LiteralSet
			walkYAMLNode(&doc, "example.yaml", "", "", &sets)
			if len(sets) != 1 || sets[0].Domain != "Example" {
				t.Fatalf("sets = %+v, want one of the domain Example", sets)
			}
		})
	}
}
