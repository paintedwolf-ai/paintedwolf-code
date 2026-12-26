package native

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

type workerCoordSpy struct {
	before     int
	path       string
	after      int
	writeFacts []tools.WorkerFileObservationFacts
}

func (s *workerCoordSpy) BeforeWorkerWrite(_ context.Context, _ tools.ToolContext, path string) error {
	s.before++
	s.path = path
	return nil
}

func (s *workerCoordSpy) BeginWorkerProcess(string) func(bool) { return nil }

func (s *workerCoordSpy) ObserveWorkerRead(context.Context, tools.ToolContext, tools.WorkerFileObservationFacts) {
}

func (s *workerCoordSpy) AfterWorkerWrite(_ context.Context, _ tools.ToolContext, facts tools.WorkerFileObservationFacts) {
	s.after++
	s.writeFacts = append(s.writeFacts, facts)
}

func (s *workerCoordSpy) ReleaseReservations(context.Context, string, string) error {
	return nil
}

func (s *workerCoordSpy) EnsureBranch(_ context.Context, tctx tools.ToolContext) (tools.ToolContext, error) {
	return tctx, nil
}

func TestWorkerMutationHooksTrackOnlyTheWorkerBranch(t *testing.T) {
	for _, surface := range []string{toolcontract.SurfaceImplementInvestigate, "implement_dispatch"} {
		t.Run(surface, func(t *testing.T) {
			branch := t.TempDir()
			spy := &workerCoordSpy{}
			tc := tools.ToolContext{
				Turn: tools.InvocationTurn{TurnSurfaceID: surface},
				Source: tools.InvocationSource{
					WorkerCoord: spy, WorkerBranchRoot: branch,
					Roots: []projectroot.RootRef{{ID: "primary", Path: branch, IsPrimary: true}},
				},
			}
			path := filepath.Join(branch, "item.txt")
			testutil.FailErr(t, "coordinator write", beforeWorkerMutation(t.Context(), tc, "item.txt"))
			observeCommittedWorkerWrite(t.Context(), tc, path, "other", 23)
			tc.Identity.WorkerJobID = "worker"
			testutil.FailErr(t, "worker write", beforeWorkerMutation(t.Context(), tc, "item.txt"))
			observeCommittedWorkerWrite(t.Context(), tc, filepath.Join(t.TempDir(), "outside"), "outside", 17)
			observeCommittedWorkerWrite(t.Context(), tc, path, "digest", 42)
			if spy.before != 1 || spy.after != 1 || len(spy.writeFacts) != 1 {
				t.Fatalf("worker hooks: %+v", spy)
			}
			got := spy.writeFacts[0]
			if got.RootID != "primary" || got.RelPath != "item.txt" || got.SHA256 != "digest" || got.Size != 42 || !got.Complete || got.Layer != "private" {
				t.Fatalf("worker facts: %+v", got)
			}
		})
	}
}

func TestWorkerMutationHookMapsNativeAbsolutePaths(t *testing.T) {
	branch := t.TempDir()
	spy := &workerCoordSpy{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "job-1"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "primary", Path: branch, IsPrimary: true}},
			ActiveRootID: "primary", WorkerBranchRoot: branch,
			BranchWorkspace: testutil.CompleteBranchWorkspace{}, WorkerCoord: spy,
		},
	}
	testutil.FailErr(t, "reserve native worker path", beforeWorkerMutation(t.Context(), tc, filepath.Join(branch, "main.go")))
	if spy.before != 1 || spy.path != "main.go" {
		t.Fatalf("reservation = %d %q", spy.before, spy.path)
	}
	if err := beforeWorkerMutation(t.Context(), tc, filepath.Join(filepath.Dir(branch), "outside.go")); err == nil {
		t.Fatal("outside branch path admitted to reservation")
	}
	if spy.before != 1 {
		t.Fatal("outside branch path reached reservation")
	}
}
