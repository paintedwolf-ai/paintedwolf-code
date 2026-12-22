package graph_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/testutil"
)

type gitCapTestView struct {
	id      graph.Identity
	hasRepo bool
	calls   atomic.Int32
}

func (v *gitCapTestView) Identity() graph.Identity                          { return v.id }
func (v *gitCapTestView) Validate(context.Context) error                    { return nil }
func (v *gitCapTestView) Files(context.Context) ([]graph.File, error)       { return nil, nil }
func (v *gitCapTestView) ValidateCapture(context.Context, graph.File) error { return nil }
func (v *gitCapTestView) Read(context.Context, graph.File) ([]byte, error)  { return nil, nil }
func (v *gitCapTestView) HasGitRepository(context.Context) bool {
	v.calls.Add(1)
	return v.hasRepo
}

type noopBudget struct{}

func (noopBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

func TestCapabilitiesRecordsGitInapplicableForNonRepoRoot(t *testing.T) {
	parser := sourceparse.NewParser()
	cache := graph.NewCache(noopBudget{}, 1<<20)
	defer func() { _ = cache.Close() }()

	for _, tc := range []struct {
		name       string
		hasRepo    bool
		wantStatus string
	}{
		{name: "non_repo_inapplicable", hasRepo: false, wantStatus: "inapplicable"},
		{name: "repo_supported", hasRepo: true, wantStatus: "supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := &gitCapTestView{
				id:      graph.Identity{RootID: "r-" + tc.name, Label: tc.name, SnapshotID: "s1", Visibility: "v1"},
				hasRepo: tc.hasRepo,
			}
			src := graph.NewSourceWithBudget(cache, view, parser, noopBudget{})
			defer func() { _ = src.Close() }()

			// Querying snapshot without capabilities does zero Git repository checks.
			_, err := src.Load(t.Context(), []string{"snapshot"})
			testutil.FailErr(t, "load snapshot", err)
			if view.calls.Load() != 0 {
				t.Fatalf("snapshot load called HasGitRepository %d times, want 0", view.calls.Load())
			}

			snap, err := src.Load(t.Context(), []string{"capabilities"})
			testutil.FailErr(t, "load capabilities", err)
			seen := map[string]string{}
			for _, row := range snap.Rows["capabilities"] {
				if len(row) >= 4 && row[0] == "git" {
					rel, _ := row[1].(string)
					status, _ := row[3].(string)
					seen[rel] = status
				}
			}
			for _, rel := range []string{"git_commits", "git_commit_files", "git_refs", "git_status"} {
				if seen[rel] != tc.wantStatus {
					t.Errorf("capabilities(%s) = %q, want %q", rel, seen[rel], tc.wantStatus)
				}
			}
		})
	}
}
