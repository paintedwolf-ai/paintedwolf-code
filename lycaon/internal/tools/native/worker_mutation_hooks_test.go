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
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerCoordSpy struct {
	before         int
	targets        []tools.WorkerWriteTarget
	after          int
	writeFacts     []tools.WorkerFileObservationFacts
	pending        bool
	untracked      bool
	pendingByJob   map[string]int
	untrackedByJob map[string]bool
	kept           []string
}

func (s *workerCoordSpy) isPending(job string) bool {
	return s.pendingByJob[job] > 0
}

func (s *workerCoordSpy) isUntracked(job string) bool {
	return s.untrackedByJob[job]
}

func (s *workerCoordSpy) BeforeWorkerWrite(_ context.Context, _ tools.ToolContext, targets ...tools.WorkerWriteTarget) error {
	s.before++
	s.targets = append(s.targets, targets...)
	return nil
}

func (s *workerCoordSpy) BeginWorkerEffect(job string) func(bool) {
	if s.pendingByJob == nil {
		s.pendingByJob = map[string]int{}
	}
	if s.untrackedByJob == nil {
		s.untrackedByJob = map[string]bool{}
	}
	s.pendingByJob[job]++
	s.pending = true
	return func(untracked bool) {
		s.pendingByJob[job]--
		if s.pendingByJob[job] <= 0 {
			delete(s.pendingByJob, job)
		}
		s.pending = len(s.pendingByJob) > 0
		if untracked {
			s.untrackedByJob[job] = true
			s.untracked = true
		}
	}
}

func (s *workerCoordSpy) ObserveWorkerRead(context.Context, tools.ToolContext, tools.WorkerFileObservationFacts) {
}

func (s *workerCoordSpy) CheckWorkerScope(context.Context, tools.ToolContext, string) error {
	return nil
}

func (s *workerCoordSpy) UnconfirmedWorkerWrite(_, _, path string) { s.kept = append(s.kept, path) }

func (s *workerCoordSpy) EndWorkerCall(context.Context, tools.ToolContext) {}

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
	branch, scratch := t.TempDir(), t.TempDir()
	spy := &workerCoordSpy{}
	tc := tools.ToolContext{
		Source: tools.InvocationSource{
			WorkerCoord: spy, WorkerBranchRoot: branch, BranchWorkspace: testutil.CompleteBranchWorkspace{},
			Roots: []projectroot.RootRef{{ID: "primary", Path: branch, IsPrimary: true}},
		},
		Host: tools.InvocationHost{SessionScratchDir: scratch},
	}
	path := filepath.Join(branch, "item.txt")
	observeCommittedWorkerWrite(t.Context(), tc, path, "other", 23)
	tc.Identity.WorkerJobID = "worker"
	observeCommittedWorkerWrite(t.Context(), tc, path, "digest", 42)
	observeCommittedWorkerWrite(t.Context(), tc, filepath.Join(scratch, "note"), "note", 4)
	if spy.untracked || spy.after != 1 || len(spy.writeFacts) != 1 {
		t.Fatalf("worker hooks: %+v", spy)
	}
	got := spy.writeFacts[0]
	if got.RootID != "primary" || got.RelPath != "item.txt" || got.SHA256 != "digest" || got.Size != 42 || !got.Complete || got.Layer != "private" {
		t.Fatalf("worker facts: %+v", got)
	}
	observeCommittedWorkerWrite(t.Context(), tc, filepath.Join(t.TempDir(), "outside"), "outside", 17)
	if !spy.untracked || spy.after != 1 {
		t.Fatalf("a write to an unknown place left no gap: %+v", spy)
	}
}

func TestEveryChangeReservesTheWorkersFiles(t *testing.T) {
	branch, scratch, outside := t.TempDir(), t.TempDir(), t.TempDir()
	at := func(names ...string) string { return filepath.Join(names...) }
	reserved := func(path string) tools.WorkerWriteTarget {
		return tools.WorkerWriteTarget{RootID: "primary", Path: path}
	}
	for name, tt := range map[string]struct {
		change tools.FileChange
		want   []tools.WorkerWriteTarget
	}{
		"write":       {tools.FileChange{Path: at(branch, "a")}, []tools.WorkerWriteTarget{reserved("a")}},
		"move":        {tools.FileChange{Path: at(branch, "b"), FromPath: at(branch, "a")}, []tools.WorkerWriteTarget{reserved("b"), reserved("a")}},
		"removal":     {tools.FileChange{Path: at(branch, "a"), Removes: true}, []tools.WorkerWriteTarget{reserved("a")}},
		"to scratch":  {tools.FileChange{Path: at(scratch, "a"), FromPath: at(branch, "a")}, []tools.WorkerWriteTarget{reserved("a")}},
		"in scratch":  {tools.FileChange{Path: at(scratch, "a")}, nil},
		"new folder":  {tools.FileChange{Path: at(branch, "d"), Folder: true, Preview: api.ApprovalFileChange{Operation: string(api.SourceChangeOpCreate)}}, []tools.WorkerWriteTarget{{Path: at(branch, "d")}}},
		"outside":     {tools.FileChange{Path: at(outside, "a")}, []tools.WorkerWriteTarget{{Path: at(outside, "a")}}},
		"index entry": {tools.FileChange{Path: at(branch, "a"), Preview: api.ApprovalFileChange{Target: tools.FileChangeTargetIndex}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			spy := &workerCoordSpy{}
			tc := tools.ToolContext{
				Source: tools.InvocationSource{
					WorkerCoord: spy, WorkerBranchRoot: branch, BranchWorkspace: testutil.CompleteBranchWorkspace{},
					Roots: []projectroot.RootRef{{ID: "primary", Path: branch, IsPrimary: true}}, ActiveRootID: "primary",
				},
				Host: tools.InvocationHost{SessionScratchDir: scratch},
			}
			testutil.FailErr(t, "coordinator change", tc.ReviewFileChanges(t.Context(), tt.change))
			if spy.before != 0 {
				t.Fatal("the coordinator reserved a file")
			}
			tc.Identity.WorkerJobID = "worker"
			declined := tc
			declined.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return errors.New("declined") }
			if err := declined.ReviewFileChanges(t.Context(), tt.change); err == nil || spy.before != 0 {
				t.Fatalf("a declined change reserved %+v: %v", spy.targets, err)
			}
			testutil.FailErr(t, "worker change", tc.ReviewFileChanges(t.Context(), tt.change))
			if !slices.Equal(spy.targets, tt.want) {
				t.Fatalf("reserved %+v, want %+v", spy.targets, tt.want)
			}
		})
	}
}

func TestWorkerMutationSeparatesRefusalFromUncertainPublication(t *testing.T) {
	branch := t.TempDir()
	spy := &workerCoordSpy{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "worker"},
		Source: tools.InvocationSource{
			WorkerBranchRoot: branch, WorkerCoord: spy,
			Roots: []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}},
		},
	}
	path := filepath.Join(branch, "item")
	refused := errors.New("refused before publication")
	err := applyAgentFileAdmitted(t.Context(), tc, nothingUnread(path), testMutationTarget(path), []byte("blocked"), nil, "", func() error {
		return refused
	})
	if !errors.Is(err, refused) || spy.after != 0 || spy.pending || spy.untracked || len(spy.kept) != 0 {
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
	if !errors.Is(err, syncErr) || spy.after != 0 || spy.pending || !spy.untracked || !slices.Equal(spy.kept, []string{"item"}) {
		t.Fatalf("uncertain publication: err=%v observer=%+v", err, spy)
	}
}

type observingWorker struct {
	workerCoordSpy
	t *testing.T
}

func (s *observingWorker) AfterWorkerWrite(ctx context.Context, tc tools.ToolContext, facts tools.WorkerFileObservationFacts) {
	if _, err := os.Stat(facts.AbsPath); err != nil || !s.isPending(tc.Identity.WorkerJobID) {
		s.t.Errorf("observing %q after publication: job=%q pendingForJob=%v stat=%v", facts.AbsPath, tc.Identity.WorkerJobID, s.isPending(tc.Identity.WorkerJobID), err)
	}
	s.workerCoordSpy.AfterWorkerWrite(ctx, tc, facts)
}

func TestWorkerPublicationTracksParentsAndPendingWrites(t *testing.T) {
	branch := t.TempDir()
	spy := &observingWorker{t: t}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "worker"},
		Source: tools.InvocationSource{
			WorkerBranchRoot: branch, WorkerCoord: spy,
			Roots: []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}},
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
	_, err := mkdirAgentPath(t.Context(), tc, target("a/b"), nil)
	testutil.FailErr(t, "nested directories", err)
	check("a/b")
	_, err = mkdirAgentPath(t.Context(), tc, target("a/c"), nil)
	testutil.FailErr(t, "existing parent", err)
	check("a/c")
	testutil.FailErr(t, "text", applyAgentFile(t.Context(), tc, nothingUnread(target("a/file").Abs), target("a/file"), []byte("data"), nil, ""))
	check("a/file")
	_, err = applyAgentStream(t.Context(), tc, sourceview.NewEntry(target("nested/file").Abs), agentStreamRequest{Target: target("nested/file"), Source: strings.NewReader("data")})
	testutil.FailErr(t, "stream", err)
	check("nested/file")
	refusal := errors.New("refused")
	err = applyAgentFileAdmitted(t.Context(), tc, nothingUnread(target("other/sub/no").Abs), target("other/sub/no"), []byte("blocked"), nil, "", func() error { return refusal })
	if !errors.Is(err, refusal) {
		t.Fatalf("expected refusal, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(branch, "other")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused write left its parent folder: %v", err)
	}
	check()
	syncErr := errors.New("directory sync failed")
	late := target("late")
	delivered := false
	_, err = publishReplacement(t.Context(), tc, late.Abs, func() (fseffect.Result, error) {
		testutil.FailErr(t, "publish before sync failure", os.WriteFile(late.Abs, []byte("changed"), 0o600))
		if !spy.isPending("worker") || spy.isPending("") || len(spy.writeFacts) != 0 {
			t.Fatal("missing job-scoped pending interval after publication")
		}
		return fseffect.Result{Publication: fseffect.PublicationReplaced}, syncErr
	}, func() {
		delivered = true
		if !spy.isPending("worker") || spy.isPending("") {
			t.Fatal("coverage restored for originating job during delivery")
		}
	})
	if !errors.Is(err, syncErr) || !delivered {
		t.Fatalf("committed publication error=%v delivered=%v", err, delivered)
	}
	check("late")

	// Pending effects and unconfirmed uncertainty stay scoped to the originating job.
	tcA := tc
	tcA.Identity.WorkerJobID = "worker-a"
	tcB := tc
	tcB.Identity.WorkerJobID = "worker-b"
	fileA := target("job-a")
	_, err = publishReplacement(t.Context(), tcA, fileA.Abs, func() (fseffect.Result, error) {
		testutil.FailErr(t, "publish job-a", os.WriteFile(fileA.Abs, []byte("a"), 0o600))
		if !spy.isPending("worker-a") || spy.isPending("worker-b") || spy.isPending("") {
			t.Fatalf("pending during worker-a publish: %v", spy.pendingByJob)
		}
		return fseffect.Result{Publication: fseffect.PublicationReplaced}, nil
	}, func() {})
	testutil.FailErr(t, "worker-a committed publication", err)
	if spy.isPending("worker-a") || spy.isUntracked("worker-a") || spy.isUntracked("worker-b") || spy.isUntracked("") {
		t.Fatalf("unexpected post-commit job state: pending=%v untracked=%v", spy.pendingByJob, spy.untrackedByJob)
	}

	unconfirmedErr := errors.New("unconfirmed write")
	err = applyWorkerEffect(t.Context(), tcB, agentMutation{AbsPath: target("job-b").Abs}, func() (writeOutcome, error) {
		if !spy.isPending("worker-b") || spy.isPending("worker-a") || spy.isPending("") {
			t.Fatalf("pending during worker-b unconfirmed write: %v", spy.pendingByJob)
		}
		return writeUnconfirmed, unconfirmedErr
	})
	if !errors.Is(err, unconfirmedErr) {
		t.Fatalf("worker-b unconfirmed error = %v, want %v", err, unconfirmedErr)
	}
	if spy.isPending("worker-b") || !spy.isUntracked("worker-b") || spy.isUntracked("worker-a") || spy.isUntracked("") {
		t.Fatalf("unconfirmed uncertainty misattributed: pending=%v untracked=%v", spy.pendingByJob, spy.untrackedByJob)
	}
}

type checkoutUsageSpy struct {
	recorded []string
}

func (s *checkoutUsageSpy) RecordCheckoutActivity(_ context.Context, _ tools.ToolContext, targetPath, activityID string, relation tools.CheckoutUsageRelation) string {
	s.recorded = append(s.recorded, string(relation)+":"+targetPath+":"+activityID)
	return activityID
}

func (*checkoutUsageSpy) NotifyCheckoutChange(context.Context, tools.ToolContext, string) {}

func (*checkoutUsageSpy) ResolvePathCheckout(string, string) (tools.ResolvedCheckoutPath, bool) {
	return tools.ResolvedCheckoutPath{}, false
}

type recordingPending struct {
	id          string
	finished    bool
	committed   int
	publication *fseffect.PublicationState
}

var _ sourceeffect.Pending = (*recordingPending)(nil)

func (p *recordingPending) ID() string { return p.id }

func (p *recordingPending) Finish(_ context.Context, publication *fseffect.PublicationState, err error) error {
	p.finished = true
	p.publication = publication
	if publication != nil && publication.Committed() || publication == nil && err == nil {
		p.committed++
	}
	return err
}

func TestApplyPreparedMutationUnchangedDoesNotCommitOrRecordCheckout(t *testing.T) {
	root := t.TempDir()
	spy := &workerCoordSpy{}
	checkouts := &checkoutUsageSpy{}
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", ToolCallID: "call-1", WorkerJobID: "worker"},
		Source: tools.InvocationSource{
			WorkerBranchRoot: root, WorkerCoord: spy, CheckoutUsage: checkouts,
			Roots: []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
		},
		Effects: tools.InvocationEffects{Out: out},
	}
	dirPath := filepath.Join(root, "already-there")
	unchangedJournal := &recordingPending{id: "op-unchanged"}
	err := applyPreparedAgentMutation(t.Context(), tc, agentMutation{Op: api.SourceChangeOpCreate, AbsPath: dirPath, IsDir: true}, unchangedJournal, func() (writeOutcome, error) {
		return writeUnchanged, nil
	})
	testutil.FailErr(t, "unchanged mkdir should succeed without error", err)
	if !unchangedJournal.finished || unchangedJournal.committed != 0 || unchangedJournal.publication == nil || unchangedJournal.publication.Committed() {
		t.Fatalf("unchanged journal = %+v, want finished non-committed", unchangedJournal)
	}
	if len(checkouts.recorded) != 0 || len(out.ChangedFiles.Paths) != 0 || spy.after != 0 || spy.untracked {
		t.Fatalf("unchanged mutation recorded side effects: checkouts=%v changed=%v spy=%+v", checkouts.recorded, out.ChangedFiles.Paths, spy)
	}

	// Contrast: a committed mutation records the journal, checkout, changed path, and worker write.
	createdPath := filepath.Join(root, "created-by-us")
	testutil.FailErr(t, "mkdir created", os.Mkdir(createdPath, 0o755))
	committedJournal := &recordingPending{id: "op-committed"}
	err = applyPreparedAgentMutation(t.Context(), tc, agentMutation{Op: api.SourceChangeOpCreate, AbsPath: createdPath, IsDir: true}, committedJournal, func() (writeOutcome, error) {
		return writeCommitted, nil
	})
	testutil.FailErr(t, "committed mkdir", err)
	if !committedJournal.finished || committedJournal.committed != 1 {
		t.Fatalf("committed journal = %+v, want committed=1", committedJournal)
	}
	if len(checkouts.recorded) != 1 || checkouts.recorded[0] != string(tools.CheckoutUsageUsed)+":"+createdPath+":op-committed" {
		t.Fatalf("committed checkouts = %v", checkouts.recorded)
	}
	if !slices.Equal(out.ChangedFiles.Paths, []string{createdPath}) || spy.after != 1 {
		t.Fatalf("committed side effects: changed=%v spy.after=%d", out.ChangedFiles.Paths, spy.after)
	}
}

func TestPublishAgentStreamsRecordsCheckoutUsed(t *testing.T) {
	root := t.TempDir()
	checkouts := &checkoutUsageSpy{}
	journal := &policyFenceJournal{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "proj-1", ToolCallID: "call-batch"},
		Source: tools.InvocationSource{
			SourceMutations: journal,
			CheckoutUsage:   checkouts,
			Roots:           []projectroot.RootRef{{ID: "root", Path: root, IsPrimary: true}},
			ActiveRootID:    "root",
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	var stages []*agentStreamStage
	var wantPaths []string
	for _, name := range []string{"a.txt", "b.txt"} {
		abs := filepath.Join(root, name)
		wantPaths = append(wantPaths, abs)
		stage, _, err := stageAgentStream(t.Context(), tc, sourceview.NewEntry(abs), agentStreamRequest{
			Target: testMutationTarget(abs), Source: strings.NewReader("batch " + name),
		})
		testutil.FailErr(t, "stage "+name, err)
		t.Cleanup(stage.Close)
		stages = append(stages, stage)
	}
	_, pending, err := publishAgentStreams(t.Context(), tc, nil, stages)
	testutil.FailErr(t, "publishAgentStreams", err)
	if pending != nil {
		pending.Close()
	}
	if len(checkouts.recorded) != len(wantPaths) {
		t.Fatalf("batch checkout records = %v, want %d entries for %v", checkouts.recorded, len(wantPaths), wantPaths)
	}
	for i, abs := range wantPaths {
		// The journal's own operation is the activity, as for a single file.
		if want := string(tools.CheckoutUsageUsed) + ":" + abs + ":intent"; checkouts.recorded[i] != want {
			t.Fatalf("checkout[%d] = %q, want %q", i, checkouts.recorded[i], want)
		}
	}
}
