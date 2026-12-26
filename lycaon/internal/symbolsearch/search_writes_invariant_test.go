package symbolsearch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
)

// momentSource counts the moments at which a search touches its project: every
// source read asks for the roots first.
type momentSource struct {
	*project.Project
	moment func()
}

func (s momentSource) SourceRoots() []projectroot.RootRef {
	s.moment()
	return s.Project.SourceRoots()
}

// writeDuringSearch searches the fixture and runs change at the given moment.
// It returns how many moments the search had, and how many had passed when
// every file in the fixture had been read once.
func writeDuringSearch(t *testing.T, p *project.Project, files, at int, change func()) (result Result, moments, allRead int) {
	t.Helper()
	moment := func() {
		if moments == at {
			change()
		}
		moments++
	}
	read := map[string]bool{}
	discover := func(ctx context.Context, q projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		moment()
		hits, coverage, err := testDeclarationSearch(ctx, q)
		moment()
		return hits, coverage, err
	}
	result, err := Run(t.Context(), momentSource{p, moment}, Request{
		Query: "Target", Limit: MaxLimit, Progress: &Progress{},
		Wall: testSymbolWall, AbbreviationWall: testSymbolWall, OutlineWall: testSymbolWall,
		Admits: func(_, path, _ string) bool {
			moment()
			if read[path] = true; allRead == 0 && len(read) == files {
				allRead = moments
			}
			return true
		},
	}, discover)
	testutil.FailErr(t, "search during a write", err)
	return result, moments, allRead
}

func symbolRowsByPath(result Result) map[string][]string {
	rows := map[string][]string{}
	for i, name := range symbolNames(result.Symbols) {
		path := result.Symbols[i].Path
		rows[path] = append(rows[path], name)
	}
	return rows
}

// Whatever moment a write falls on, every other file keeps its declarations
// and the written file shows those of one state, never of two.
func TestSymbolSearchAnswersEachFileFromOneStateAtEveryMoment(t *testing.T) {
	const files, written = 5, "f2.go"
	const before = "package p\n\nfunc TargetA() {}\n\nfunc TargetB() {}\n"
	fixture := func(t *testing.T) *project.Project {
		contents := map[string]string{}
		for i := range files {
			contents[fmt.Sprintf("f%d.go", i)] = before
		}
		return symbolSearchFixture(t, contents)
	}
	rewrite := func(content string) func(string) error {
		return func(path string) error { return os.WriteFile(path, []byte(content), 0o644) }
	}
	for _, tc := range []struct {
		name  string
		write func(path string) error
	}{
		{"declaration renamed at the same size", rewrite("package p\n\nfunc TargetC() {}\n\nfunc TargetD() {}\n")},
		{"declarations moved", rewrite("package p\n\n\n\nfunc TargetB() {}\n\nfunc TargetA() {}\n")},
		{"declarations gone", rewrite("package p\n\nfunc Other() {}\n")},
		{"file removed", os.Remove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, total, _ := writeDuringSearch(t, fixture(t), files, -1, func() {})
			for at := range total {
				p := fixture(t)
				path := filepath.Join(p.Roots[0].Path, written)
				old := symbolRowsByPath(searchSymbols(t, p, Request{Query: "Target"}))
				result, moments, allRead := writeDuringSearch(t, p, files, at, func() {
					testutil.FailErr(t, "write during the search", tc.write(path))
				})
				if moments <= at {
					continue
				}
				got := symbolRowsByPath(result)
				want := symbolRowsByPath(searchSymbols(t, p, Request{Query: "Target"}))
				if at >= allRead && allRead > 0 && reflect.DeepEqual(got[written], old[written]) {
					want[written] = old[written] // the write came after the file's last read
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("write at moment %d of %d: got %v, want %v", at, moments, got, want)
				}
			}
		})
	}
}

// The abbreviation pass reads files the first pass has read already.
func TestSymbolSearchReplacesTheMatchesOfAFileReadInTwoPasses(t *testing.T) {
	p := symbolSearchFixture(t, map[string]string{"a.go": "package p\n\nfunc bigTop() {}\n\nfunc getThing() {}\n"})
	path := filepath.Join(p.Roots[0].Path, "a.go")
	passes := 0
	result, err := Run(t.Context(), p, Request{
		Query: "gt", Progress: &Progress{},
		Wall: testSymbolWall, AbbreviationWall: testSymbolWall, OutlineWall: testSymbolWall,
	}, func(ctx context.Context, q projectsource.DeclarationSearchQuery) ([]projectsource.DeclarationSearchHit, projectsource.DeclarationCoverage, error) {
		if passes++; passes == 2 {
			testutil.FailErr(t, "write between the passes", os.WriteFile(path, []byte("package p\n\nfunc getTotal() {}\n"), 0o644))
		}
		return testDeclarationSearch(ctx, q)
	})
	testutil.FailErr(t, "search in two passes", err)
	if got := symbolNames(result.Symbols); passes != 2 || !reflect.DeepEqual(got, []string{"getTotal function a.go:3"}) {
		t.Fatalf("after %d passes got %q, want only the file's present declaration", passes, got)
	}
}
