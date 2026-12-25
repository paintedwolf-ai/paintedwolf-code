package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/coordinationrecords"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/findings"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerseed"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubCheckpointLoader struct {
	manifests map[string]checkpoint.Manifest
	errs      map[string]error
}

func (s stubCheckpointLoader) LoadManifest(checkpointID string) (checkpoint.Manifest, error) {
	if err, ok := s.errs[checkpointID]; ok {
		return checkpoint.Manifest{}, err
	}
	m, ok := s.manifests[checkpointID]
	if !ok {
		return checkpoint.Manifest{}, checkpoint.ErrCheckpointNotFound
	}
	return m, nil
}

const recordsSeedTime = "2026-12-22T00:00:00Z"

// workerPair is two workers of sess-coord, recorded by a real store.
type workerPair struct {
	database      *db.Store
	queue         *worker.SQLQueue
	records       *workerrecords.Store
	coordinator   workerrecords.Actor
	first, second workerChat
}

type workerChat struct{ workerID, sessionID, jobID string }

// newWorkerPair starts two workers of sess-coord with their first round.
func newWorkerPair(t *testing.T, sqlDB *db.Store, first, second api.WorkerTask) *workerPair {
	t.Helper()
	p := &workerPair{
		database:    sqlDB,
		queue:       worker.NewSQLServices(sqlDB, 2).Queue,
		records:     workerrecords.New(sqlDB),
		coordinator: workerrecords.Actor{SessionID: "sess-coord", Role: workerrecords.RoleCoordinator, PrincipalID: "sess-coord"},
	}
	start := func(name string, task api.WorkerTask) workerChat {
		task.WorkerName, task.ParentSessionID, task.AgentType, task.Prompt, task.Brief = name, "sess-coord", "implementer", "p", "b"
		task.Scope = &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}}
		sent := workerseed.Send(t, sqlDB, p.queue, task)
		return workerChat{sent.WorkerID, workerseed.OpenChat(t, sqlDB, p.queue, sent.JobID).ID, sent.JobID}
	}
	p.first, p.second = start("builder-a", first), start("builder-b", second)
	return p
}

// finish completes a worker's first round and returns its result.
func (p *workerPair) finish(t *testing.T, chat workerChat) string {
	t.Helper()
	return workerseed.Finish(t, p.database, p.queue, workerseed.Claim(t, p.queue, chat.jobID), api.WorkerResult{
		Status:           "complete",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "completed work"},
	}).ResultID
}

// overlayFixture gives each worker one settled round with a result and one
// still open. The first worker's checkpoint is readable and the second's is not.
type overlayFixture struct {
	*workerPair
	tasks       *worker.TaskReads
	checkpoints stubCheckpointLoader
	// The results of the settled rounds, and the overlays of the open ones.
	firstResult, secondResult, firstOpen, secondOpen string
}

func newOverlayFixture(t *testing.T) *overlayFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "overlay-adapter.db")
	testdbseed.InsertSessionWithRoot(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID, t.TempDir())
	f := &overlayFixture{workerPair: newWorkerPair(t, sqlDB, api.WorkerTask{}, api.WorkerTask{})}
	settle := func(chat workerChat, checkpointID string) string {
		// No branch runs here: the stub below serves the checkpoint.
		return workerseed.FinishWithChanges(t, sqlDB, workerseed.Claim(t, f.queue, chat.jobID), api.WorkerResult{
			Status:           "complete",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete", Brief: "completed work"},
		}, checkpointID).ResultID
	}
	f.firstResult, f.secondResult = settle(f.first, "ckpt-1"), settle(f.second, "ckpt-missing")
	next := func(chat workerChat) string {
		return workerseed.SendNext(t, sqlDB, f.queue, chat.workerID, api.WorkerTask{
			ParentSessionID: "sess-coord", ChildSessionID: chat.sessionID, AgentType: "implementer", Prompt: "p", Brief: "b",
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		}).JobID
	}
	f.firstOpen, f.secondOpen = next(f.first), next(f.second)
	f.tasks = worker.NewSQLServices(sqlDB, 2).Tasks

	entry := func(rootID, rel string, base layeredfs.EntryKind, deleted bool) checkpoint.ManifestEntry {
		return checkpoint.ManifestEntry{
			Path: layeredfs.QualifiedPath{RootID: rootID, Rel: rel}, Kind: layeredfs.EntryRegular,
			Deleted: deleted, Base: layeredfs.BaseCapture{Kind: base},
		}
	}
	f.checkpoints = stubCheckpointLoader{
		manifests: map[string]checkpoint.Manifest{"ckpt-1": {
			CheckpointID: "ckpt-1",
			Entries: []checkpoint.ManifestEntry{
				entry("root-vis", "main.go", layeredfs.EntryAbsent, false),
				entry("root-vis", "edited.go", layeredfs.EntryRegular, false),
				entry("root-vis", "removed.go", layeredfs.EntryRegular, true),
				entry("root-hid", "main.go", layeredfs.EntryAbsent, false),
			},
		}},
		errs: map[string]error{"ckpt-missing": errors.New("corrupt manifest")},
	}
	return f
}

// overlayPaths reads overlay_paths for a merge plan, as the first worker or as
// the coordinator, with only root-vis visible.
func (f *overlayFixture) overlayPaths(t *testing.T, asWorker bool, plan ...api.OverlayMergePlanEntry) ([]recordrelations.OverlayPathsRow, error) {
	t.Helper()
	source := appOverlaySource{
		projectID:   testdbseed.DefaultProjectID,
		tasks:       f.tasks,
		records:     f.records,
		checkpoints: f.checkpoints,
		mergePlan: func(context.Context, string, []api.WorkerTask) *api.OverlayMergePlan {
			return &api.OverlayMergePlan{PendingCount: len(plan), Entries: plan}
		},
	}
	deps := coordinationrecords.Deps{SessionID: "sess-coord", VisibleRoots: map[string]bool{"root-vis": true}}
	if asWorker {
		source.isWorker, source.workerID, source.childSessionID = true, f.first.workerID, f.first.sessionID
		deps.SessionID, deps.RootSessionID = f.first.sessionID, "sess-coord"
		deps.IsWorker, deps.WorkerID = true, f.first.workerID
	}
	deps.Overlays = source
	readers := &recordrelations.Readers{}
	coordinationrecords.Bind(readers, deps)
	rows, _, err := readers.OverlayPaths(t.Context(), recordrelations.Request{})
	return rows, err
}

func TestOverlayPathsFailWhenAReadableOverlayHasNoData(t *testing.T) {
	f := newOverlayFixture(t)
	readable := api.OverlayMergePlanEntry{OverlayID: f.firstResult, Worker: "wrong-display-name", ChangedPaths: []string{"main.go"}}
	for _, tc := range []struct {
		name      string
		asWorker  bool
		missing   api.OverlayMergePlanEntry
		wantStage string
	}{
		{"coordinator without a manifest", false, api.OverlayMergePlanEntry{OverlayID: f.secondResult, Worker: "builder-b", ChangedPaths: []string{"phantom.go"}}, "manifest"},
		{"coordinator without a result yet", false, api.OverlayMergePlanEntry{OverlayID: f.secondOpen, Worker: "builder-b", ChangedPaths: []string{"lost.go"}}, "result"},
		{"worker without its own result yet", true, api.OverlayMergePlanEntry{OverlayID: f.firstOpen, Worker: "builder-a", ChangedPaths: []string{"own-lost.go"}}, "result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.overlayPaths(t, tc.asWorker, readable, tc.missing)
			var unavail *coordinationrecords.OverlayDataUnavailableError
			if !errors.As(err, &unavail) || unavail.OverlayID != tc.missing.OverlayID || unavail.Stage != tc.wantStage {
				t.Fatalf("err = %v, want OverlayDataUnavailableError(%s, %s)", err, tc.missing.OverlayID, tc.wantStage)
			}
		})
	}
}

// A peer's unreadable overlays never disturb a worker's own rows, which name
// the recorded worker rather than the plan's display name.
func TestWorkerOverlayPathsCoverOnlyItsOwnVisibleChanges(t *testing.T) {
	f := newOverlayFixture(t)
	for _, tc := range []struct {
		name         string
		stale        bool
		wantComplete int64
	}{
		{"fresh preview", false, 1},
		{"stale preview", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := f.overlayPaths(t, true,
				api.OverlayMergePlanEntry{OverlayID: f.firstResult, Worker: "wrong-display-name", PreviewStale: tc.stale, ChangedPaths: []string{"main.go"}},
				api.OverlayMergePlanEntry{OverlayID: f.secondResult, Worker: "builder-b", ChangedPaths: []string{"phantom.go"}},
				api.OverlayMergePlanEntry{OverlayID: f.secondOpen, Worker: "builder-b", ChangedPaths: []string{"lost.go"}},
			)
			if err != nil {
				t.Fatalf("worker OverlayPaths failed due to denied peer: %v", err)
			}
			if len(rows) != 3 {
				t.Fatalf("got %d overlay_paths rows, want 3: %+v", len(rows), rows)
			}
			gotKinds := map[string]string{}
			for _, r := range rows {
				if r.WorkerId != f.first.workerID {
					t.Fatalf("row %s WorkerId = %q, want durable %q", r.Path, r.WorkerId, f.first.workerID)
				}
				if r.RootId != "root-vis" {
					t.Fatalf("row %s leaked RootId %q, want only root-vis", r.Path, r.RootId)
				}
				if r.Complete != tc.wantComplete {
					t.Fatalf("row %s Complete = %d, want %d", r.Path, r.Complete, tc.wantComplete)
				}
				gotKinds[r.Path] = r.ChangeKind
			}
			if gotKinds["main.go"] != "added" || gotKinds["edited.go"] != "modified" || gotKinds["removed.go"] != "deleted" {
				t.Fatalf("change kinds = %v, want main.go=added edited.go=modified removed.go=deleted", gotKinds)
			}
		})
	}
}

type stubReviewAssignmentsRepo struct {
	runstate.AssignmentsRepository
	bindings []reviewcoverage.Binding
	byID     map[string]reviewcoverage.Binding
}

func (r stubReviewAssignmentsRepo) ReviewBinding(_ context.Context, id string) (*reviewcoverage.Binding, error) {
	b, ok := r.byID[id]
	if !ok {
		return nil, nil
	}
	cp := b
	return &cp, nil
}

func (r stubReviewAssignmentsRepo) ReviewBindings(_ context.Context, runID, phase, after string, limit int) ([]reviewcoverage.Binding, error) {
	var out []reviewcoverage.Binding
	for _, b := range r.bindings {
		if b.RunID != runID || b.Phase != phase {
			continue
		}
		if after != "" && b.ID <= after {
			continue
		}
		out = append(out, b)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// TestAppReviewSourceRootProjectionCandidateAndKeyedLookup exercises
// appReviewSource and resolveReviewPathRoot:
//   - binds paths through canonical projectroot owner and positive task bindings;
//   - handles overlapping roots in either order;
//   - rejects unresolved task ownership, unbound @label qualified paths, and traversal escapes;
//   - preserves legitimate punctuation (including ':') and legitimate rootless facts;
//   - preserves authorized structured candidate items without carrying opaque subject across redaction;
//   - handles >100 bindings without silent truncation and resolves worker assignment via keyed lookup.
func TestAppReviewSourceRootProjectionCandidateAndKeyedLookup(t *testing.T) {
	ctx := t.Context()
	run := &api.WorkflowRun{ID: "run-9", SessionID: "sess-coord", CurrentPhase: "review"}

	// Create real overlapping directories so projectroot.MatchRoot canonicalizes them identically.
	parentDir := t.TempDir()
	childDir := filepath.Join(parentDir, "sub")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatalf("mkdir childDir: %v", err)
	}
	hidDir := t.TempDir()

	// Verify overlapping roots resolve to the most specific root in EITHER slice order.
	childFile := filepath.Join(childDir, "main.go")
	orders := [][]projectroot.RootRef{
		{{ID: "root-parent", Label: "parent", Path: parentDir}, {ID: "root-vis", Label: "vis", Path: childDir}},
		{{ID: "root-vis", Label: "vis", Path: childDir}, {ID: "root-parent", Label: "parent", Path: parentDir}},
	}
	for i, roots := range orders {
		gotRoot, gotRel := resolveReviewPathRoot(childFile, nil, nil, roots)
		if gotRoot != "root-vis" || gotRel != "main.go" {
			t.Fatalf("overlapping root order %d: got (%q, %q), want (root-vis, main.go)", i, gotRoot, gotRel)
		}
	}

	// Build 105 bindings to prove pagination past 100 and keyed lookup on binding #105.
	bindings := make([]reviewcoverage.Binding, 0, 105)
	byID := make(map[string]reviewcoverage.Binding, 105)
	for i := 1; i <= 104; i++ {
		id := fmt.Sprintf("job-%03d", i)
		b := reviewcoverage.Binding{
			ID: id, RunID: run.ID, Phase: run.CurrentPhase, WorkID: "wk-" + id, Agent: "reviewer",
			Purpose: reviewcoverage.IndependentReview,
		}
		bindings = append(bindings, b)
		byID[id] = b
	}
	targetBinding := reviewcoverage.Binding{
		ID:      "job-105",
		RunID:   run.ID,
		Phase:   run.CurrentPhase,
		WorkID:  "wk-105",
		Agent:   "reviewer",
		Purpose: reviewcoverage.IndependentReview,
		Subject: reviewcoverage.Assignment{
			Facts: reviewcoverage.Facts{
				Revision: "rev-105",
				Obligations: []reviewcoverage.Fact{
					{ID: "ob-vis", Kind: "worker_scope", Subject: "opaque-visible-subject-leaking-secret.go", Paths: []string{"main.go", "dir/file:v2.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-hid", Kind: "worker_scope", Subject: "opaque-hidden-subject", Paths: []string{"main.go"}, Tasks: []string{"task-hid"}},
					{ID: "ob-unresolved-task", Kind: "worker_scope", Subject: "unresolved-task-must-fail-closed", Paths: []string{"partial.go"}, Tasks: []string{"task-vis", "task-missing"}},
					{ID: "ob-unbound-qual", Kind: "worker_scope", Subject: "unbound-qualified-must-fail-closed", Paths: []string{"@unknown/escape.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-escape", Kind: "worker_scope", Subject: "traversal-must-fail-closed", Paths: []string{"../outside.go"}, Tasks: []string{"task-vis"}},
					{ID: "ob-unbound", Kind: "worker_scope", Subject: "opaque-unbound-subject", Paths: []string{"unbound.go"}},
					{ID: "ob-rootless", Kind: "policy", Subject: "legitimate rootless policy check"},
				},
			},
			Candidate: api.CoverageReview{
				Revision: "cand-rev-105",
				Assessments: []api.CoverageAssessment{
					{ID: "ob-vis", Disposition: "satisfied", Reason: "visible reason"},
					{ID: "ob-hid", Disposition: "material_open", Reason: "hidden reason must not leak"},
					{ID: "ob-unresolved-task", Disposition: "material_open", Reason: "unresolved task reason must not leak"},
					{ID: "ob-rootless", Disposition: "satisfied", Reason: "rootless reason survives"},
				},
			},
		},
	}
	bindings = append(bindings, targetBinding)
	byID[targetBinding.ID] = targetBinding

	assigns := &workflowreview.Assignments{
		Runs:    stubWorkflowRunRepo{run: run},
		Records: stubReviewAssignmentsRepo{bindings: bindings, byID: byID},
		WorkerTasks: func(_ context.Context, _ string) ([]api.WorkerTask, error) {
			return []api.WorkerTask{
				{ID: "task-vis", WorkspaceRootID: "root-vis"},
				{ID: "task-hid", WorkspaceRootID: "root-hid"},
				{ID: "job-105", ChildSessionID: "sess-worker-105", WorkspaceRootID: "root-vis"},
			}, nil
		},
	}

	// 2. appReviewSource paginates past 100 bindings and projects structured roots & candidate.
	revSrc := appReviewSource{
		assignments: assigns,
		roots: []projectroot.RootRef{
			{ID: "root-parent", Label: "parent", Path: parentDir},
			{ID: "root-vis", Label: "vis", Path: childDir},
			{ID: "root-hid", Label: "hid", Path: hidDir},
		},
	}
	allAssigns, err := revSrc.Assignments(ctx, "sess-coord")
	if err != nil || len(allAssigns) != 105 {
		t.Fatalf("Assignments count = %d err=%v, want 105 (no silent 100 cap)", len(allAssigns), err)
	}

	workerReaders := &recordrelations.Readers{}
	coordinationrecords.Bind(workerReaders, coordinationrecords.Deps{
		SessionID:         "sess-worker-105",
		RootSessionID:     "sess-coord",
		IsWorker:          true,
		WorkerID:          "w-105",
		WorkerJobID:       "job-105",
		ActiveRunID:       run.ID,
		VisibleRoots:      map[string]bool{"root-vis": true},
		ReviewAssignments: map[string]bool{"job-105": true},
		Reviews:           revSrc,
	})
	subjs, _, err := workerReaders.ReviewSubjects(ctx, recordrelations.Request{})
	if err != nil || len(subjs) != 1 || subjs[0].AssignmentId != "job-105" {
		t.Fatalf("worker ReviewSubjects = %+v err=%v", subjs, err)
	}
	s := subjs[0]
	if s.Facts == nil || !strings.Contains(*s.Facts, `"root_id":"root-vis"`) || !strings.Contains(*s.Facts, `"path":"main.go"`) {
		t.Fatalf("visible path fact missing: %v", s.Facts)
	}
	if !strings.Contains(*s.Facts, `"path":"dir/file:v2.go"`) {
		t.Fatalf("legitimate colon punctuation in filename was mangled or dropped: %s", *s.Facts)
	}
	for _, forbidden := range []string{"root-hid", "unbound.go", "partial.go", "escape.go", "outside.go", "opaque-visible-subject"} {
		if strings.Contains(*s.Facts, forbidden) || strings.Contains(s.Subject, forbidden) {
			t.Fatalf("forbidden token %q leaked into review subject: facts=%s subject=%s", forbidden, *s.Facts, s.Subject)
		}
	}
	if !strings.Contains(*s.Facts, "legitimate rootless policy check") {
		t.Fatalf("legitimate rootless fact missing: %s", *s.Facts)
	}
	if s.Candidate == nil || !strings.Contains(*s.Candidate, `"id":"ob-vis"`) || !strings.Contains(*s.Candidate, `"disposition":"satisfied"`) || !strings.Contains(*s.Candidate, `"id":"ob-rootless"`) {
		t.Fatalf("authorized structured candidate items missing: %v", s.Candidate)
	}
	for _, forbidden := range []string{"ob-hid", "hidden reason", "ob-unresolved-task", "unresolved task reason"} {
		if strings.Contains(*s.Candidate, forbidden) {
			t.Fatalf("forbidden candidate token %q leaked: %s", forbidden, *s.Candidate)
		}
	}
}

// boundWorkerFixture runs SQL as a worker through the readers and reach the
// host binds. Each worker finished one job in a workspace with two visible roots
// and one outside root.
type boundWorkerFixture struct {
	*workerPair
	host     *serveBuilder
	boundary *sandbox.Boundary
	roots    []projectroot.RootRef
}

func newBoundWorkerFixture(t *testing.T) *boundWorkerFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "bound-worker-reach.db")
	testdbseed.InsertSession(t, sqlDB, "sess-coord", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, sqlDB, "sess-child-anon", "sess-coord")

	rootA, rootB, rootHidden := t.TempDir(), t.TempDir(), t.TempDir()
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-a", rootA)
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-b", rootB)
	files := []string{
		"pkg/a.go",
		"@beta/pkg/b.go",
		filepath.Join(rootB, "abs.go"),
		"@hidden/secret.go",
		filepath.Join(rootHidden, "secret_abs.go"),
		"../escape.go",
	}
	f := &boundWorkerFixture{workerPair: newWorkerPair(t, sqlDB,
		api.WorkerTask{ID: "job-1", WorkspaceRootID: "root-a", Files: files},
		api.WorkerTask{ID: "job-2", WorkspaceRootID: "root-a", Files: []string{"peer/other.go"}},
	)}
	f.roots = []projectroot.RootRef{
		{ID: "root-a", Label: "alpha", Path: rootA},
		{ID: "root-b", Label: "beta", Path: rootB},
		{ID: "root-hid", Label: "hidden", Path: rootHidden, Outside: true},
	}
	for _, chat := range []workerChat{f.first, f.second} {
		f.message(t, chat.workerID, "op-message-"+chat.jobID, "round one of "+chat.jobID)
		f.finish(t, chat)
	}

	findingsStore := findings.NewSQLStore(sqlDB)
	_, err := findingsStore.Append(t.Context(), "sess-coord", "builder-a", "shared finding visible to team", "ref-1", "body")
	testutil.FailErr(t, "append finding", err)

	f.host = &serveBuilder{
		sessions: &sessions.Runtime{Manager: &session.Host{}},
		boards: &boards.Runtime{
			Findings: findingsStore,
			Snapshot: &board.SnapshotBuilder{
				NamedWorkers: func(_ context.Context, _ string) ([]api.BoardWorker, error) {
					return []api.BoardWorker{
						{WorkerID: f.first.workerID, Name: "builder-a", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-1", ChildSessionID: f.first.sessionID, UpdatedAt: recordsSeedTime},
						{WorkerID: f.second.workerID, Name: "builder-b", AgentType: "implementer", State: api.WorkerStateIdle, LatestJobID: "job-2", ChildSessionID: f.second.sessionID, UpdatedAt: recordsSeedTime},
					}, nil
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{Tasks: worker.NewSQLServices(sqlDB, 2).Tasks, Records: f.records},
	}
	f.boundary = sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{recordsWorkerProfile()})
	return f
}

func (f *boundWorkerFixture) message(t *testing.T, workerID, opID, body string) {
	t.Helper()
	_, err := f.records.AppendMessage(t.Context(), f.coordinator, workerrecords.Op{ID: opID}, workerID, workerrecords.MessageSpec{Body: body})
	testutil.FailErr(t, "append message "+opID, err)
}

// open connects to records.db as one child session of the coordinator.
func (f *boundWorkerFixture) open(t *testing.T, childSessionID, jobID, workerID string) *shell.Reader {
	t.Helper()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:       childSessionID,
			ParentSessionID: "sess-coord",
			RootSessionID:   "sess-coord",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkerJobID:     jobID,
			WorkerRecordID:  workerID,
		},
		Source: tools.InvocationSource{Roots: f.roots},
	}
	readers := &recordrelations.Readers{}
	f.host.recordReaders().bindCoordination(t.Context(), tctx, readers)
	reach, ok := f.boundary.RecordsReach(t.Context(), childSessionID, recordsWorkerProfile().ID, nil, nil, recordaccess.Topology(tctx))
	if !ok {
		t.Fatalf("RecordsReach returned ok=false for %s", childSessionID)
	}
	return openAppRecords(t, readers, &reach)
}

// queryRecords returns every row of a query, its columns joined by "|".
func queryRecords(t *testing.T, conn *shell.Reader, sql string) []string {
	t.Helper()
	cur, err := conn.Execute(sql, shell.Parameters{})
	testutil.FailErr(t, sql, err)
	defer func() { _ = cur.Close() }()
	var rows []string
	for {
		row, err := cur.Next()
		testutil.FailErr(t, "next row of "+sql, err)
		if len(row) == 0 {
			return rows
		}
		columns := make([]string, len(row))
		for i, value := range row {
			columns[i] = fmt.Sprint(value)
		}
		rows = append(rows, strings.Join(columns, "|"))
	}
}

func TestWorkerWithoutARecordReadsOnlySharedFindings(t *testing.T) {
	conn := newBoundWorkerFixture(t).open(t, "sess-child-anon", "job-unlinked", "")
	for table, want := range map[string]string{
		"workers":         "0",
		"worker_rounds":   "0",
		"worker_reports":  "0",
		"worker_paths":    "0",
		"shared_findings": "1",
	} {
		if got := queryRecords(t, conn, "SELECT COUNT(*) FROM "+table); !slices.Equal(got, []string{want}) {
			t.Errorf("worker without a record counted %v rows in %s, want %s", got, table, want)
		}
	}
}

func TestWorkerPathsNameTheRootThatHoldsEachFile(t *testing.T) {
	f := newBoundWorkerFixture(t)
	got := queryRecords(t, f.open(t, f.first.sessionID, "job-1", f.first.workerID), `SELECT task_id, root_id, path, kind FROM worker_paths ORDER BY root_id, path, kind`)
	want := []string{
		"job-1|root-a|pkg/a.go|file",
		"job-1|root-b|abs.go|file",
		"job-1|root-b|pkg/b.go|file",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("multi-root worker_paths = %v, want %v", got, want)
	}
}

func TestLongWorkerConversationKeepsItsFirstMessage(t *testing.T) {
	f := newBoundWorkerFixture(t)
	workerseed.SendNext(t, f.database, f.queue, f.first.workerID, api.WorkerTask{
		ParentSessionID: "sess-coord", ChildSessionID: f.first.sessionID, AgentType: "implementer", Prompt: "p", Brief: "b",
	})
	for i := range workerrecords.MaxPageMessages + 5 {
		f.message(t, f.first.workerID, fmt.Sprintf("op-long-%d", i), "more")
	}
	_, history, err := f.host.recordReaders().newWorkerRosterSource(testdbseed.DefaultProjectID, "sess-coord").WorkerRounds(t.Context(), f.first.workerID)
	if err != nil || len(history) != workerrecords.MaxPageMessages+6 || history[len(history)-1].Body != "round one of job-1" {
		t.Fatalf("history has %d messages (%v), want every one back to the first", len(history), err)
	}
}
