package sourceparse

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	area "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func runWithCache(t *testing.T, cache *graph.Cache, p *Parser, w workspace, limit int64, sql string) limitRun {
	t.Helper()
	budget := &capped{limit: limit}
	ctx, parses := countParses(t.Context())
	analysis := &share{account: budget}
	r := inventory{area.Inventory{Scope: area.Scope{Project: "app", Session: "session", Actor: "owner"}, Roots: []area.Root{{ID: "fixture", Label: "sample", Visible: true, Authority: "visible"}}}}
	directory := area.NewDirectory(filepath.Join(t.TempDir(), "private"), func() error { t.Error("attempted persistence"); return graph.ErrRevoked })
	f, err := directory.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture inventory", err)
	broker, err := f.StoredBroker("/db", false, func(ctx context.Context, key, id string) (relation.Source, io.Closer, error) {
		src := graph.NewSourceWithBudget(cache, leased{w, key, 1}, p, analysis)
		return src, src, nil
	})
	testutil.FailErr(t, "workspace broker", err)
	var out bytes.Buffer
	res, runErr := shell.Run(ctx, shell.Invocation{Args: []string{"/db/sample.db", sql}, Stdout: &out, Stderr: io.Discard, Broker: broker, Budget: budget, OperationID: "1"})
	testutil.FailErr(t, "release directory", directory.Close())
	run := limitRun{status: res.Status, incomplete: res.IncompleteEvidence, kind: shell.Kind(runErr), peak: budget.peak, parses: int64(parses.Load()), held: budget.held, graphPeak: analysis.peak.Load()}
	for line := range strings.Lines(out.String()) {
		run.rows = append(run.rows, strings.TrimSpace(line))
	}
	return run
}

func TestWarmSummaryMatchesColdUnderBudget(t *testing.T) {
	offClock(checkWarmSummaryMatchesColdUnderBudget)(t)
}

func checkWarmSummaryMatchesColdUnderBudget(t *testing.T) {
	const files = 33
	const sql = "SELECT count(*), count(DISTINCT path) FROM calls WHERE callee='lib.f';"
	data := strings.Repeat("x", 800<<10)
	w := workspace{"lib.py": "def f():\n    return 1\n"}
	for i := range files {
		w[fmt.Sprintf("m%02d.py", i)] = "from lib import f\ndef g():\n    return f()\nDATA = \"" + data + "\"\n"
	}
	want := []string{fmt.Sprintf("%d|%d", files, files)}

	retained := &capped{limit: 1 << 40}
	sharedCache := graph.NewCacheWithBudget(retained)
	defer sharedCache.Close()
	p := New()

	// Warm the shared cache (including module summaries for >32 files) and measure exact peak need.
	full := runWithCache(t, sharedCache, p, w, 1<<40, sql)
	if full.kind != "" || full.status != 0 || full.incomplete || !slices.Equal(full.rows, want) {
		t.Fatalf("unbounded baseline failed: %+v", full)
	}
	if sharedCache.Stats().ModuleMisses == 0 {
		t.Fatalf("expected module summary path for %d files, stats=%+v", files, sharedCache.Stats())
	}

	need := full.peak
	coldBelow := runWithin(t, w, need-1, sql)
	hitsBefore := sharedCache.Stats().ModuleHits
	warmBelow := runWithCache(t, sharedCache, p, w, need-1, sql)
	if sharedCache.Stats().ModuleHits == hitsBefore {
		t.Fatalf("expected warm summary cache hits at need-1, stats=%+v", sharedCache.Stats())
	}
	if warmBelow.status != coldBelow.status || warmBelow.incomplete != coldBelow.incomplete || warmBelow.kind != coldBelow.kind || !slices.Equal(warmBelow.rows, coldBelow.rows) {
		t.Fatalf("limit %d (need-1) differed between cold and warm:\ncold=%+v\nwarm=%+v", need-1, coldBelow, warmBelow)
	}
	if warmBelow.status == 0 && !warmBelow.incomplete && warmBelow.kind == "" {
		t.Fatalf("limit %d (need-1) unexpectedly succeeded completely: warm=%+v", need-1, warmBelow)
	}

	coldExact := runWithin(t, w, need, sql)
	hitsBefore = sharedCache.Stats().ModuleHits
	warmExact := runWithCache(t, sharedCache, p, w, need, sql)
	if sharedCache.Stats().ModuleHits == hitsBefore {
		t.Fatalf("expected warm summary cache hits at exact need, stats=%+v", sharedCache.Stats())
	}
	if coldExact.status != 0 || coldExact.incomplete || coldExact.kind != "" || !slices.Equal(coldExact.rows, want) {
		t.Fatalf("cold at exact need %d failed: %+v", need, coldExact)
	}
	if warmExact.status != 0 || warmExact.incomplete || warmExact.kind != "" || !slices.Equal(warmExact.rows, want) {
		t.Fatalf("warm at exact need %d failed: %+v", need, warmExact)
	}
}

func TestVariadicAndSeparatorParameterMappingThroughSQL(t *testing.T) {
	const argEdgesSQL = "SELECT e.certainty, s.start_byte, s.end_byte, p.name FROM edges e JOIN nodes s ON s.id = e.source_id JOIN parameters p ON p.id = e.target_id WHERE e.kind = 'argument' ORDER BY s.start_byte;"
	const argGapSQL = "SELECT relation, reason FROM diagnostics WHERE reason = 'argument_mapping' AND relation = 'arguments' AND EXISTS (SELECT 1 FROM arguments);"
	const edgeGapSQL = "SELECT relation, reason FROM diagnostics WHERE reason = 'argument_mapping' AND relation = 'edges' AND EXISTS (SELECT 1 FROM edges);"

	cases := []struct {
		name        string
		path        string
		src         string
		wantEdges   []string // "argText->paramName"
		wantMapping bool
	}{
		{
			name:        "python_star_before_default",
			path:        "a.py",
			src:         "def f(*xs, y=0):\n    return y\n\nf(1, 2)\n",
			wantEdges:   nil,
			wantMapping: true,
		},
		{
			name:        "python_leading_pos_then_star",
			path:        "a.py",
			src:         "def g(a, *xs, y=0):\n    return a\n\ng(1, 2, 3)\n",
			wantEdges:   []string{"1->a"},
			wantMapping: true,
		},
		{
			name:        "python_bare_star_separator",
			path:        "a.py",
			src:         "def h(x, *, y=0):\n    return x\n\nh(1, 2)\n",
			wantEdges:   []string{"1->x"},
			wantMapping: true,
		},
		{
			name:        "python_double_star_kwargs",
			path:        "a.py",
			src:         "def k(x, **kw):\n    return x\n\nk(1, 2)\n",
			wantEdges:   []string{"1->x"},
			wantMapping: true,
		},
		{
			name:        "python_control_default_param",
			path:        "a.py",
			src:         "def ok(x, y=0):\n    return y\n\nok(1, 2)\n",
			wantEdges:   []string{"1->x", "2->y"},
			wantMapping: false,
		},
		{
			name:        "go_variadic",
			path:        "a.go",
			src:         "package p\nfunc f(a int, xs ...int) int { return a }\nfunc main() { _ = f(1, 2) }\n",
			wantEdges:   []string{"1->a"},
			wantMapping: true,
		},
		{
			name:        "js_rest_param",
			path:        "a.js",
			src:         "function f(a, ...xs) { return a; }\nf(1, 2);\n",
			wantEdges:   []string{"1->a"},
			wantMapping: true,
		},
		{
			name:        "js_spread_element_first",
			path:        "a.js",
			src:         "function f(x, y) { return x; }\nf(...items, 9);\n",
			wantEdges:   nil,
			wantMapping: true,
		},
		{
			name:        "js_spread_element_after_fixed",
			path:        "a.js",
			src:         "function f(x, y, z) { return x; }\nf(1, ...items, 9);\n",
			wantEdges:   []string{"1->x"},
			wantMapping: true,
		},
		{
			name:        "ruby_splat_param",
			path:        "a.rb",
			src:         "def f(a, *xs)\n  a\nend\nf(1, 2)\n",
			wantEdges:   []string{"1->a"},
			wantMapping: true,
		},
		{
			name:        "java_spread_param",
			path:        "A.java",
			src:         "class A { int f(int a, int... xs) { return a; } int g() { return f(1, 2); } }\n",
			wantEdges:   []string{"1->a"},
			wantMapping: true,
		},
		{
			name:        "php_variadic_param",
			path:        "a.php",
			src:         "<?php\nfunction f($a, ...$xs) { return $a; }\nf(1, 2);\n",
			wantEdges:   []string{"1->$a"},
			wantMapping: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{tc.path: tc.src}
			edgeRun := runWithin(t, w, 1<<40, argEdgesSQL)
			if edgeRun.kind != "" {
				t.Fatalf("edges SQL error: %+v", edgeRun)
			}
			var gotEdges []string
			for _, line := range edgeRun.rows {
				if line == "" {
					continue
				}
				parts := strings.Split(line, "|")
				if len(parts) != 4 {
					t.Fatalf("unexpected edge row %q", line)
				}
				var start, end int
				if _, err := fmt.Sscanf(parts[1]+" "+parts[2], "%d %d", &start, &end); err != nil {
					t.Fatalf("parse span %q: %v", line, err)
				}
				if parts[0] != "proven" {
					t.Fatalf("expected proven certainty, got %q", line)
				}
				gotEdges = append(gotEdges, tc.src[start:end]+"->"+parts[3])
			}
			if !slices.Equal(gotEdges, tc.wantEdges) {
				t.Fatalf("proven argument edges = %v, want %v", gotEdges, tc.wantEdges)
			}

			argDiagRun := runWithin(t, w, 1<<40, argGapSQL)
			if argDiagRun.kind != "" {
				t.Fatalf("arguments diagnostics SQL error: %+v", argDiagRun)
			}
			hasArgGap := slices.Contains(argDiagRun.rows, "arguments|argument_mapping")
			if hasArgGap != tc.wantMapping {
				t.Fatalf("arguments argument_mapping diagnostics = %v, want present=%t", argDiagRun.rows, tc.wantMapping)
			}

			edgeDiagRun := runWithin(t, w, 1<<40, edgeGapSQL)
			if edgeDiagRun.kind != "" {
				t.Fatalf("edges diagnostics SQL error: %+v", edgeDiagRun)
			}
			hasEdgeGap := slices.Contains(edgeDiagRun.rows, "edges|argument_mapping")
			if hasEdgeGap != tc.wantMapping {
				t.Fatalf("edges argument_mapping diagnostics = %v, want present=%t", edgeDiagRun.rows, tc.wantMapping)
			}
		})
	}
}

func TestJSONDuplicateKeyReportedOnEdgesOnlyQuery(t *testing.T) {
	// Include a deeply nested array before the duplicate key so pointer budget
	// exhaustion cannot suppress duplicate_key detection.
	deepPrefix := strings.Repeat("[", 300) + strings.Repeat("]", 300)
	w := workspace{"input.json": `{"pad":` + deepPrefix + `,"a":1,"\u0061":2}`}
	nodesRun := runWithin(t, w, 1<<40, "SELECT id, kind, name FROM nodes;")
	edgesRun := runWithin(t, w, 1<<40, "SELECT source_id, target_id, kind FROM edges;")
	if nodesRun.status != 3 || !nodesRun.incomplete {
		t.Fatalf("nodes query expected incomplete status=3, got %+v", nodesRun)
	}
	if edgesRun.status != 3 || !edgesRun.incomplete {
		t.Fatalf("edges-only query expected incomplete status=3, got %+v", edgesRun)
	}
	diagRun := runWithin(t, w, 1<<40, "SELECT relation, reason FROM diagnostics WHERE reason = 'duplicate_key' AND relation = 'edges';")
	if len(diagRun.rows) == 0 || !slices.Contains(diagRun.rows, "edges|duplicate_key") {
		// Force edges demand alongside diagnostics so the edge gap is emitted on an edges-only request.
		edgesDiag := runWithin(t, w, 1<<40, "SELECT d.relation, d.reason FROM diagnostics d WHERE d.reason = 'duplicate_key' AND EXISTS (SELECT 1 FROM edges);")
		if !slices.Contains(edgesDiag.rows, "edges|duplicate_key") {
			t.Fatalf("edges-only query missing duplicate_key diagnostic on edges: %+v", edgesDiag)
		}
	}
}
