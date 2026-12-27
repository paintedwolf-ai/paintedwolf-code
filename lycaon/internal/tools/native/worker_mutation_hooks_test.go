package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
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
	pending    bool
	untracked  bool
}

func (s *workerCoordSpy) BeforeWorkerWrite(_ context.Context, _ tools.ToolContext, path string) error {
	s.before++
	s.path = path
	return nil
}

func (s *workerCoordSpy) BeginWorkerEffect(string) func(bool) {
	s.pending = true
	return func(untracked bool) {
		s.pending = false
		s.untracked = s.untracked || untracked
	}
}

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
			if !spy.untracked || spy.before != 1 || spy.after != 1 || len(spy.writeFacts) != 1 {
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

func TestWorkerMutationSeparatesRefusalFromUncertainPublication(t *testing.T) {
	branch := t.TempDir()
	spy := &workerCoordSpy{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "worker"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}},
			WorkerBranchRoot: branch, WorkerCoord: spy,
		},
	}
	path := filepath.Join(branch, "item")
	refused := errors.New("refused before publication")
	err := applyAgentFileAdmitted(t.Context(), tc, testMutationTarget(path), []byte("blocked"), nil, "", func() error {
		return refused
	})
	if !errors.Is(err, refused) || spy.after != 0 || spy.pending || spy.untracked {
		t.Fatalf("refusal changed observations: err=%v observer=%+v", err, spy)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused destination: %v", err)
	}

	syncErr := errors.New("sync failed")
	err = applyPreparedAgentMutation(t.Context(), tc, agentMutation{AbsPath: path}, nil, func() (writeOutcome, error) {
		testutil.FailErr(t, "publish", os.WriteFile(path, []byte("published"), 0o600))
		if !spy.pending {
			t.Fatal("coverage was complete during publication")
		}
		return entryOutcome(syncErr)
	})
	if !errors.Is(err, syncErr) || spy.after != 0 || spy.pending || !spy.untracked {
		t.Fatalf("uncertain publication: err=%v observer=%+v", err, spy)
	}
}

type observingWorker struct {
	workerCoordSpy
	t *testing.T
}

func (s *observingWorker) AfterWorkerWrite(ctx context.Context, tc tools.ToolContext, facts tools.WorkerFileObservationFacts) {
	if _, err := os.Stat(facts.AbsPath); err != nil || !s.pending {
		s.t.Errorf("observing %q after publication: pending=%v stat=%v", facts.AbsPath, s.pending, err)
	}
	s.workerCoordSpy.AfterWorkerWrite(ctx, tc, facts)
}

func TestWorkerPublicationTracksParentsAndPendingWrites(t *testing.T) {
	branch := t.TempDir()
	spy := &observingWorker{t: t}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "worker"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}},
			WorkerBranchRoot: branch, WorkerCoord: spy,
		},
	}
	target := func(rel string) mutationTarget {
		return mutationTarget{Abs: filepath.Join(branch, rel), Location: fseffect.Location{Root: branch, Rel: rel}}
	}
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, facts := range spy.writeFacts {
			got = append(got, facts.RelPath)
		}
		if !slices.Equal(got, want) || spy.pending || spy.untracked {
			t.Errorf("commits %q want %q pending %v gap %v", got, want, spy.pending, spy.untracked)
		}
		spy.writeFacts = nil
	}
	_, err := mkdirAgentPath(t.Context(), tc, target("a/b"), 0o755)
	testutil.FailErr(t, "nested directories", err)
	check("a/b")
	_, err = mkdirAgentPath(t.Context(), tc, target("a/c"), 0o755)
	testutil.FailErr(t, "existing parent", err)
	check("a/c")
	testutil.FailErr(t, "text", applyAgentFile(t.Context(), tc, target("a/file"), []byte("data"), nil, ""))
	check("a/file")
	_, err = applyAgentStream(t.Context(), tc, agentStreamRequest{Target: target("nested/file"), Source: strings.NewReader("data"), KnownAbsent: true})
	testutil.FailErr(t, "stream", err)
	check("nested/file")
	refusal := errors.New("refused")
	err = applyAgentFileAdmitted(t.Context(), tc, target("other/sub/no"), []byte("blocked"), nil, "", func() error { return refusal })
	if !errors.Is(err, refusal) {
		t.Fatalf("expected refusal, got %v", err)
	}
		if _, err := os.Stat(filepath.Join(branch, "other", "sub")); err != nil {
		t.Fatalf("expected implicit parent before refusal: %v", err)
	}
	check()
	syncErr := errors.New("directory sync failed")
	late := target("late")
	delivered := false
	_, err = publishReplacement(t.Context(), tc, late.Abs, func() (fseffect.Result, error) {
		testutil.FailErr(t, "publish before sync failure", os.WriteFile(late.Abs, []byte("changed"), 0o600))
		if !spy.pending || len(spy.writeFacts) != 0 {
			t.Fatal("missing pending interval after publication")
		}
		return fseffect.Result{Publication: fseffect.PublicationReplaced}, syncErr
	}, func() {
		delivered = true
		if !spy.pending {
			t.Fatal("coverage restored during delivery")
		}
	})
	if !errors.Is(err, syncErr) || !delivered {
		t.Fatalf("committed publication error=%v delivered=%v", err, delivered)
	}
	check("late")
}
