package sourceparse

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type unknownResultUseParser struct {
	base       graph.Parser
	targetPath string
}

func (p unknownResultUseParser) Version() string { return p.base.Version() + "-unknown-use" }
func (p unknownResultUseParser) Parse(ctx context.Context, f graph.File, src []byte) (graph.Syntax, error) {
	if f.Path != p.targetPath {
		return p.base.Parse(ctx, f, src)
	}
	// Root "expression" with a single "call" child exercises d.result(i) -> (nil, "unknown")
	// while the nested function_definition binds f in module scope so the call resolves.
	return graph.Syntax{
		Nodes: []graph.Node{
			{Kind: "expression", Parent: -1, Start: 0, End: len(src), Line: 1, Column: 1},
			{Kind: "call", Parent: 0, Start: 0, End: 10, Line: 1, Column: 1},
			{Kind: "identifier", Field: "function", Parent: 1, Start: 0, End: 1, Line: 1, Column: 1},
			{Kind: "argument_list", Field: "arguments", Parent: 1, Start: 1, End: 10, Line: 1, Column: 2},
			{Kind: "function_definition", Parent: 3, Start: 2, End: 9, Line: 1, Column: 3},
			{Kind: "identifier", Field: "name", Parent: 4, Start: 6, End: 7, Line: 1, Column: 7},
		},
	}, nil
}

// A resolved call whose result use is unknown has a gap of its own. It does
// not count as unresolved, and an unresolved call beside it does not count as
// an unknown use.
func TestUnknownResultUseIsNoUnresolvedCall(t *testing.T) {
	files := workspace{
		"unknown_use.py": "f(def f())\n",
		"unresolved.py":  "def g():\n    return missing()\n",
	}
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	src := graph.NewSourceWithBudget(cache, files, unknownResultUseParser{base: New(), targetPath: "unknown_use.py"}, nil)
	defer func() { testutil.FailErr(t, "close source", src.Close()) }()
	snap, err := src.Load(t.Context(), []string{"calls", "unresolved_calls"})
	testutil.FailErr(t, "load", err)
	paths := func(snap relation.Snapshot, table string) (out []any) {
		for _, row := range snap.Tables[table] {
			out = append(out, row[schemaCols(t, table)["path"]])
		}
		return out
	}
	if got := paths(snap, "calls"); len(got) != 1 || got[0] != "unknown_use.py" {
		t.Errorf("calls in %v, want one in unknown_use.py", got)
	}
	if got := paths(snap, "unresolved_calls"); len(got) != 1 || got[0] != "unresolved.py" {
		t.Errorf("unresolved calls in %v, want one in unresolved.py", got)
	}
	cols, unknown := schemaCols(t, "diagnostics"), 0
	for _, row := range snap.Tables["diagnostics"] {
		if optString(t, row, cols, "reason") == "unknown_result_use" && optString(t, row, cols, "path") == "unknown_use.py" {
			unknown++
		}
	}
	if unknown != 1 {
		t.Errorf("%d gaps for the unknown use, want 1", unknown)
	}
}
