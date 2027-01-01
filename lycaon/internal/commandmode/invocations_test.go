package commandmode

import (
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestChildArgvsAndMutatingMixedModeDispatchers(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	if err != nil {
		t.Fatalf("ReadOnlyLanguageV1: %v", err)
	}
	var findSpec, xargsSpec toolcontract.CommandSpecification
	for _, spec := range catalog.Commands {
		switch spec.Name {
		case "find":
			findSpec = spec
		case "xargs":
			xargsSpec = spec
		}
	}

	toFields := func(words ...string) commandprogram.Fields {
		out := make(commandprogram.Fields, len(words))
		for i, w := range words {
			out[i] = commandprogram.Field{Value: w}
		}
		return out
	}

	// Signed count operand (-depth -2) falls back to BindSearchArgv and extracts -exec child.
	children, dispatches := ChildArgvs(commandprogram.CatalogBinder{}, findSpec, toFields("find", ".", "-depth", "-2", "-exec", "rm", "{}", ";"))
	if !dispatches || len(children) != 1 || len(children[0]) == 0 || children[0][0] != "rm" {
		t.Fatalf("find -depth -2 -exec = (%v, %v), want [[rm ...]], true", children, dispatches)
	}

	// xargs with no child command produces nil children.
	emptyChildren, ok := ChildArgvs(commandprogram.CatalogBinder{}, xargsSpec, toFields("xargs"))
	if !ok || len(emptyChildren) != 0 {
		t.Fatalf("bare xargs = (%v, %v), want nil, true", emptyChildren, ok)
	}

	// MutatingMixedModeInvocationsIn flags mixed-mode commands that mutate or dispatch mutating children.
	hits := MutatingMixedModeInvocationsIn("Use `sed -i s/a/b/ f` or `find . -name '*.go' -delete` to clean up.")
	if len(hits) != 2 {
		t.Fatalf("MutatingMixedModeInvocationsIn = %v, want 2 hits", hits)
	}
}
