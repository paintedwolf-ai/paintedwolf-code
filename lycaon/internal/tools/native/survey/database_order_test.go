package survey

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// orderProject is a project whose sources are larger than the state accounts
// the tests below give it, and differ from its last commit.
func orderProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(name, text string) {
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
	}
	padding := strings.Repeat("# "+strings.Repeat("x", 1<<10)+"\n", 95)
	write("go.mod", "module example.org/app\ngo 1.25.0\nrequire example.org/lib v1.2.3\n")
	write("app.go", "package main\nimport \"example.org/lib\"\nvar _ = lib.Value\n")
	for i := range 20 {
		write(fmt.Sprintf("m%02d.py", i), fmt.Sprintf("def shared(): pass\ndef removed_%d(): pass\n%s", i, padding))
	}
	for _, dir := range []string{"bin", ".ci", "gen"} {
		testutil.FailErr(t, "fixture", os.Mkdir(filepath.Join(root, dir), 0700))
	}
	write(".gitignore", "gen/\n")
	write("bin/deploy", "#!/bin/bash\ndeploy() { :; }\n")
	write("bin/notes", "nothing to see\n")
	write(".ci/release.py", "def release(): pass\n")
	write("gen/api.py", "def api(): pass\n")
	gittest.InitCommit(t, root, "base")
	for i := range 20 {
		write(fmt.Sprintf("m%02d.py", i), fmt.Sprintf("import m00\ndef added_%d(): m00.shared()\ndef shared(): pass\n%s", i, padding))
	}
	return root
}

// A state account smaller than the sources keeps the text of only some files.
// Which files those are depends on earlier queries, and no answer may show it.
func TestDatabaseAnswersIgnoreEarlierQueries(t *testing.T) {
	t.Parallel()
	root := orderProject(t)
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	type query func(context.Context, *graph.Source) (relation.Snapshot, error)
	whole := func(table string) query {
		return func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			return s.Load(ctx, []string{table})
		}
	}
	at := func(path string) query {
		return func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			return s.LoadPath(ctx, []string{"definitions"}, path)
		}
	}
	queries := map[string]query{
		"files": whole("files"), "definitions": whole("definitions"), "calls": whole("calls"),
		"changes": whole("changes"), "package evidence": whole("package_evidence"),
		"first path": at("m00.py"), "last path": at("m19.py"),
		"first line": at("bin/deploy"), "no language": at("bin/notes"), "hidden path": at(".ci/release.py"), "ignored path": at("gen/api.py"),
		"prefix": func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			return s.LoadPrefix(ctx, []string{"definitions"}, "m1")
		},
		"hidden prefix": func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			return s.LoadPrefix(ctx, []string{"definitions"}, ".ci/")
		},
		"ignored prefix": func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			return s.LoadPrefix(ctx, []string{"definitions"}, "gen/")
		},
		"named prefix": func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			return s.LoadPrefix(ctx, []string{"calls"}, "bin/notes")
		},
		"callee": func(ctx context.Context, s *graph.Source) (relation.Snapshot, error) {
			snap, _, err := s.LoadQuestion(ctx, []string{"calls"}, relation.Question{Callee: "m00.shared"})
			return snap, err
		},
	}
	ask := func(t *testing.T, state int64, q query, earlier ...query) string {
		_, src, _ := scopedSourceWithin(t, root, tc, toolcontract.ProgramMemoryLimits{Working: 256 << 20, State: state})
		for _, first := range earlier {
			if _, err := first(t.Context(), src); err != nil && !errors.Is(err, graph.ErrLimit) {
				t.Fatalf("state %d: earlier query: %v", state, err)
			}
		}
		snap, err := q(t.Context(), src)
		if err != nil && !errors.Is(err, graph.ErrLimit) {
			t.Fatalf("state %d: %v", state, err)
		}
		return fmt.Sprint(err, snap.Tables)
	}
	all := []query{}
	for _, name := range slices.Sorted(maps.Keys(queries)) {
		all = append(all, queries[name])
	}
	for name, q := range queries {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			enough := ask(t, 64<<20, q)
			if name == "package evidence" && !strings.Contains(enough, "v1.2.3") {
				t.Fatalf("no evidence of the required package: %s", enough)
			}
			// Room for a few files, and for a few beside an open repository.
			for _, state := range []int64{400 << 10, 1400 << 10} {
				want := ask(t, state, q)
				if want != enough && (name != "changes" || state > 1<<20) {
					t.Errorf("state %d leaves files out:\n%.600s\nwith room for all:\n%.600s", state, want, enough)
				}
				for earlier, first := range queries {
					if got := ask(t, state, q, first); got != want {
						t.Errorf("state %d after %s:\n%.600s\nalone:\n%.600s", state, earlier, got, want)
					}
				}
				if got := ask(t, state, q, all...); got != want {
					t.Errorf("state %d after every query:\n%.600s\nalone:\n%.600s", state, got, want)
				}
			}
		})
	}
}
