package workerplan_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/plantasks"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

func tasksDoc(tasksJSON string) *api.Blueprint {
	return &api.Blueprint{Content: "<!-- lycaon:tasks " + tasksJSON + " -->"}
}

func TestBlueprintWithoutTasksPlansOneWriteLeg(t *testing.T) {
	for name, doc := range map[string]*api.Blueprint{
		"no task block":    {Title: "Add caching", Content: "# Plan\nNo task block."},
		"empty task block": tasksDoc("  "),
	} {
		legs, err := workerplan.ParseBlueprintLegs(doc)
		testutil.FailErr(t, name, err)
		if len(legs) != 1 || legs[0].WorkID != "plan-1" || !slices.Equal(legs[0].Files, []string{"**/*"}) {
			t.Fatalf("%s: legs = %+v, want one leg over the whole tree", name, legs)
		}
	}
}

func TestMalformedTaskGraphIsRefusedByReason(t *testing.T) {
	for _, tc := range []struct {
		doc    *api.Blueprint
		reason string
		task   string
		other  string
	}{
		{doc: &api.Blueprint{Content: `<!-- lycaon:tasks [{"id":"a"}]`}, reason: "tasks_block_unclosed"},
		{doc: &api.Blueprint{Content: "```markdown\n<!-- lycaon:tasks [{\"id\":\"a\",\"files\":[\"a.go\"]}] -->\n```\n"}, reason: "tasks_block_in_fence"},
		{doc: &api.Blueprint{Content: "<!-- lycaon:tasks [{\"id\":\"a\",\"files\":[\"a.go\"]}] -->\n<!-- lycaon:tasks [{\"id\":\"b\",\"files\":[\"b.go\"]}] -->"}, reason: "tasks_block_multiple"},
		{doc: tasksDoc(`{bad`), reason: "tasks_json_invalid"},
		{doc: tasksDoc(`[{"id":" bad ","files":["a.go"]}]`), reason: "task_id_invalid", task: " bad "},
		{doc: tasksDoc(`[{"id":"a","files":["a.go"]},{"id":"a","files":["b.go"]}]`), reason: "task_id_duplicate", task: "a"},
		{doc: tasksDoc(`[{"id":"a","files":["a.go"],"depends_on":[" b"]},{"id":"b","files":["b.go"]}]`), reason: "dependency_invalid", task: "a", other: " b"},
		{doc: tasksDoc(`[{"id":"a","files":["a.go"],"depends_on":["a"]}]`), reason: "dependency_self", task: "a"},
		{doc: tasksDoc(`[{"id":"a","files":["a.go"],"depends_on":["b","b"]},{"id":"b","files":["b.go"]}]`), reason: "dependency_repeated", task: "a", other: "b"},
		{doc: tasksDoc(`[{"id":"a","files":["a.go"],"depends_on":["missing"]}]`), reason: "dependency_unknown", task: "a", other: "missing"},
		{doc: tasksDoc(`[{"id":"a","files":["a.go"],"depends_on":["b"]},{"id":"b","files":["b.go"],"depends_on":["a"]}]`), reason: "dependency_cycle", task: "a"},
		{doc: tasksDoc(`[{"id":"a","files":["pkg/x.go"]},{"id":"b","files":["pkg/*"]}]`), reason: "write_paths_overlap", task: "a", other: "b"},
	} {
		_, err := workerplan.ParseBlueprintLegs(tc.doc)
		var graph *plantasks.GraphError
		if !errors.As(err, &graph) {
			t.Fatalf("%s: error = %v, want a GraphError", tc.reason, err)
		}
		if got := (plantasks.GraphError{Reason: tc.reason, Task: tc.task, Other: tc.other}); *graph != got {
			t.Fatalf("graph error = %+v, want %+v", *graph, got)
		}
	}
}

func TestOrderedTasksMayWriteTheSamePaths(t *testing.T) {
	legs, err := workerplan.ParseBlueprintLegs(tasksDoc(`[
		{"id":"leg-a","title":"Write core","files":["internal/core/a.go"],"verify":["go test ./internal/core/..."]},
		{"id":"leg-b","title":"Extend core","files":["internal/core/*"],"depends_on":["leg-a"]}
	]`))
	testutil.FailErr(t, "ordered overlap", err)
	if len(legs) != 2 || !slices.Equal(legs[1].DependsOn, []string{"leg-a"}) {
		t.Fatalf("legs = %+v", legs)
	}
	want := []string{"job:complete", "summary:present", "file:modified:internal/core/a.go", "test:pass:go test ./internal/core/..."}
	if !slices.Equal(legs[0].Criteria, want) {
		t.Fatalf("criteria = %v, want %v", legs[0].Criteria, want)
	}
}

func TestInlineBacktickLineBeforeTasksBlockIsAccepted(t *testing.T) {
	doc := &api.Blueprint{
		Content: "```inline code```\n\n<!-- lycaon:tasks [{\"id\":\"a\",\"files\":[\"a.go\"]}] -->\n",
	}
	legs, err := workerplan.ParseBlueprintLegs(doc)
	testutil.FailErr(t, "inline backticks before tasks block", err)
	if len(legs) != 1 || legs[0].WorkID != "a" || !slices.Equal(legs[0].Files, []string{"a.go"}) {
		t.Fatalf("legs = %+v, want single task a on a.go", legs)
	}
}

func TestPathsOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b []string
		want bool
	}{
		{[]string{"internal/a/**"}, []string{"internal/a/b/c.go"}, true},
		{[]string{"internal/a"}, []string{"internal/a/b.go"}, true},
		{[]string{"pkg/*.go"}, []string{"pkg/x.go"}, true},
		{[]string{"./pkg/x.go"}, []string{"pkg/x.go"}, true},
		{[]string{"internal/a/x.go"}, []string{"internal/b/y.go"}, false},
		{[]string{"internal/ab/x.go"}, []string{"internal/a"}, false},
		{nil, []string{"pkg/x.go"}, true},
		{[]string{"**/*"}, []string{"pkg/x.go"}, true},
		{[]string{"pkg/a?.go"}, []string{"pkg/ab*.*"}, true},
		{[]string{"pkg/[ab]*.go"}, []string{"pkg/a?.go"}, true},
		{[]string{"pkg/*.go"}, []string{"pkg/*.rs"}, false},
		{[]string{"pkg/foo*"}, []string{"pkg/bar*"}, false},
		{[]string{"internal/a/*.go"}, []string{"internal/b/*.go"}, false},
	} {
		if got := plantasks.PathsOverlap(tc.a, tc.b); got != tc.want {
			t.Fatalf("PathsOverlap(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := plantasks.PathsOverlap(tc.b, tc.a); got != tc.want {
			t.Fatalf("PathsOverlap(%v, %v) = %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
}

func TestParseBlueprintLegsRefusesAmbiguousGlobOverlapAndAllowsDisjointGlobs(t *testing.T) {
	_, err := workerplan.ParseBlueprintLegs(tasksDoc(`[
		{"id":"a","files":["pkg/a?.go"]},
		{"id":"b","files":["pkg/ab*.*"]}
	]`))
	var graph *plantasks.GraphError
	if !errors.As(err, &graph) || graph.Reason != "write_paths_overlap" {
		t.Fatalf("ambiguous glob overlap error = %v, want write_paths_overlap", err)
	}

	legs, err := workerplan.ParseBlueprintLegs(tasksDoc(`[
		{"id":"a","files":["pkg/*.go"]},
		{"id":"b","files":["pkg/*.rs"]}
	]`))
	testutil.FailErr(t, "disjoint globs must be admitted", err)
	if len(legs) != 2 {
		t.Fatalf("len(legs) = %d, want 2", len(legs))
	}
}

func TestParseBlueprintLegsDetectsNegatedCharClassOverlap(t *testing.T) {
	for name, doc := range map[string]*api.Blueprint{
		"glob_first": tasksDoc(`[
			{"id":"a","files":["pkg/[!a].go"]},
			{"id":"b","files":["pkg/b.go"]}
		]`),
		"literal_first": tasksDoc(`[
			{"id":"a","files":["pkg/b.go"]},
			{"id":"b","files":["pkg/[!a].go"]}
		]`),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := workerplan.ParseBlueprintLegs(doc)
			var graph *plantasks.GraphError
			if !errors.As(err, &graph) || graph.Reason != "write_paths_overlap" {
				t.Fatalf("%s: error = %v, want write_paths_overlap", name, err)
			}
		})
	}
}

func TestPathsOverlapConsistentWithPathglobCovers(t *testing.T) {
	patterns := []string{
		".",
		"pkg",
		"pkg/a",
		"internal/a",
		"pkg/a.go",
		"pkg/b.go",
		"pkg/*.go",
		"pkg/a?.go",
		"pkg/[ab].go",
		"pkg/[!a].go",
		"**/*.go",
		"internal/**/x.go",
		"internal/a/**",
		"internal/[!a]/*.go",
		"internal/a/*.go",
	}
	paths := []string{
		"notes.md",
		"pkg/a.go",
		"pkg/b.go",
		"pkg/c.go",
		"pkg/ab.go",
		"pkg/a/file.go",
		"internal/a/x.go",
		"internal/a/y.go",
		"internal/a/sub/x.go",
		"internal/b/x.go",
	}
	for _, a := range patterns {
		for _, b := range patterns {
			for _, p := range paths {
				if pathglob.Covers(a, p) && pathglob.Covers(b, p) {
					if !plantasks.PathsOverlap([]string{a}, []string{b}) {
						t.Fatalf("Covers(%q, %q) and Covers(%q, %q) both hold, but PathsOverlap returned false", a, p, b, p)
					}
				}
			}
		}
	}
}
